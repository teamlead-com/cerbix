package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// A phone delivery handed to its channel's fallback (FR-041c §6.3): the claim taken before the message
// is sent, and the outcome recorded after it, on every row that shares the message.
//
// Locks, in this order, in both: FOR KEY SHARE on the project, then FOR KEY SHARE on the fallback
// channel, then the delivery rows FOR UPDATE in id order. The project first, as every writer of
// phone_deliveries takes it (DeleteProject waits for the writer, or the writer for it, before either
// holds anything the other needs); the channel before any delivery row — DeleteNotificationChannel holds
// that channel FOR UPDATE and then locks, in id order, the delivery rows whose fallback it took (T3
// review); the rows in id order, as every multi-row writer of phone_deliveries locks them. Neither ever
// waits for a phone channel's row or a quota counter.

// phoneFallbackStaleSecsSQL is domain.PhoneFallbackClaimStaleAfter in SQL.
var phoneFallbackStaleSecsSQL = fmt.Sprint(int(domain.PhoneFallbackClaimStaleAfter / time.Second))

// ClaimPhoneFallback judges the rows of in.ProjectID that in names and that are handed to a fallback —
// their reason is one of domain.PhoneFallbackReasons; any other row is left alone and not reported —
// and claims for one message those still owed one: fallback_status NULL (never judged) or `failed` (a
// send that failed, which the outbox's retry redoes). In one transaction:
//
//   - another sender holds a fresh claim (younger than domain.PhoneFallbackClaimStaleAfter) on one of
//     them: Busy, nothing written — the caller's event is retried;
//   - the channels name no fallback (FallbackChannelID ""): they become `none`;
//   - the fallback is not live — the caller read it so (FallbackLive false), or under the lock it is
//     gone, disabled, of another project or itself a phone channel: they become `unavailable`;
//   - else they are claimed: fallback_claimed_at is set (a stale claim of a sender that died is taken
//     over) and they are returned in Claimed, in id order, with the claim's token in ClaimedAt.
//
// Rows reports every handed row met, with its status afterwards — `delivered` among them is a fallback
// an earlier attempt delivered (D20). A project deleted meanwhile took its rows with it: nothing to do.
//
// A FINAL claim (in.Final: a voice retry's row, the leader's sweep — FR-041c §5.4, PLAN L15) meets no
// row of an event an outbox attempt will still come back to (pending or pending_fenced: due, or leased
// by a worker), so it never takes a claim over while the event is leased; and a row whose final message
// failed already (spent: `failed` with its claim's time kept) is owed nothing more to it. A spent row
// holds no claim: an outbox attempt of the event — an operator's replay — redoes it without waiting.
func (s *Store) ClaimPhoneFallback(ctx context.Context, in domain.PhoneFallbackClaimInput) (domain.PhoneFallbackClaim, error) {
	out := domain.PhoneFallbackClaim{ProjectID: in.ProjectID, FallbackChannelID: in.FallbackChannelID}
	if len(in.DeliveryIDs) == 0 && (in.OutboxEventID == "" || len(in.ChannelIDs) == 0) {
		return out, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, fmt.Errorf("store: begin claim phone fallback: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	project, _, live, err := lockPhoneFallbackRefsTx(ctx, tx, in.ProjectID, in.FallbackChannelID)
	if err != nil || !project {
		return out, err
	}
	// A claim in flight is a row with no outcome yet and a claim's time (the claim writes the status
	// NULL); a spent row — `failed` with its final claim's time kept (FinishPhoneFallback) — holds no
	// claim. A final claim judges a row of an event only once no attempt of it is due or leased any more
	// (pending or pending_fenced): that attempt hands its rows itself (PLAN L15).
	rows, err := tx.Query(ctx, `SELECT d.id::text, d.channel_id::text, c.name, d.reason, COALESCE(d.fallback_status, ''),
		       d.fallback_status IS NULL AND d.fallback_claimed_at IS NOT NULL
		       AND d.fallback_claimed_at > now() - make_interval(secs => `+phoneFallbackStaleSecsSQL+`),
		       d.fallback_status IS NOT DISTINCT FROM 'failed' AND d.fallback_claimed_at IS NOT NULL
		  FROM phone_deliveries d
		  JOIN notification_channels c ON c.id = d.channel_id
		 WHERE d.project_id = $1 AND d.reason = ANY($2::text[])
		   AND (d.id = ANY($3::uuid[])
		        OR (d.outbox_event_id = NULLIF($4, '')::uuid AND d.channel_id = ANY($5::uuid[])))
		   AND (NOT $6 OR d.outbox_event_id IS NULL OR NOT EXISTS (
		        SELECT 1 FROM outbox_events e
		         WHERE e.id = d.outbox_event_id AND e.status IN ('pending', 'pending_fenced')))
		 ORDER BY d.id
		   FOR UPDATE OF d`,
		in.ProjectID, domain.PhoneFallbackReasons(), nonNilIDs(in.DeliveryIDs), in.OutboxEventID, nonNilIDs(in.ChannelIDs),
		in.Final)
	if err != nil {
		return out, fmt.Errorf("store: lock the handed phone deliveries: %w", err)
	}
	type met struct {
		row          domain.PhoneFallbackRow
		fresh, spent bool
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (met, error) {
		var m met
		err := r.Scan(&m.row.ID, &m.row.ChannelID, &m.row.ChannelName, &m.row.Reason, &m.row.Status, &m.fresh, &m.spent)
		return m, err
	})
	if err != nil {
		return out, fmt.Errorf("store: lock the handed phone deliveries: %w", err)
	}
	// Owed a message: never judged, or failed — by the outbox, whose retry redoes it; a final failure
	// is spent, owed only to an outbox attempt (an operator's replay of the event), never to a final
	// claim.
	owes := func(m met) bool {
		return m.row.Status == "" || (m.row.Status == domain.PhoneFallbackFailed && !(in.Final && m.spent))
	}
	out.Final = in.Final
	var owed []string
	for _, m := range found {
		if owes(m) {
			if m.fresh {
				out.Busy = true
			}
			owed = append(owed, m.row.ID)
		}
	}
	if out.Busy || len(owed) == 0 {
		for _, m := range found {
			out.Rows = append(out.Rows, m.row)
		}
		return out, nil // nothing written; the rollback releases the rows
	}
	status := ""
	switch {
	case in.FallbackChannelID == "":
		status = domain.PhoneFallbackNone
	case !in.FallbackLive || !live:
		status = domain.PhoneFallbackUnavailable
	}
	if status != "" {
		if _, err := tx.Exec(ctx, `UPDATE phone_deliveries SET fallback_status = $2, fallback_claimed_at = NULL
			 WHERE id = ANY($1::uuid[])`, owed, status); err != nil {
			return out, fmt.Errorf("store: record the phone fallback: %w", err)
		}
	} else if err := tx.QueryRow(ctx, `UPDATE phone_deliveries SET fallback_claimed_at = now(), fallback_status = NULL
		 WHERE id = ANY($1::uuid[]) RETURNING fallback_claimed_at`, owed).Scan(&out.ClaimedAt); err != nil {
		return out, fmt.Errorf("store: claim the phone fallback: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return out, fmt.Errorf("store: commit claim phone fallback: %w", err)
	}
	for _, m := range found {
		r := m.row
		if owes(m) {
			r.Status = status
			if status == "" {
				out.Claimed = append(out.Claimed, r)
			}
		}
		out.Rows = append(out.Rows, r)
	}
	return out, nil
}

// FinishPhoneFallback records the outcome of the message a claim sent on every row the claim still
// holds: `delivered` and the channel that took it, or `failed` (the outbox's retry redoes it); the
// claim is cleared — except on a final claim's failure, which is spent: `failed` with the claim's time
// kept, so that no final claim and no sweep takes it again (§5.4 "a fallback that fails is final"). A row whose claim another sender took over meanwhile (this one went stale) is left
// to that sender. The fallback channel deleted meanwhile leaves `delivered` without a channel — found
// gone under the lock, or, should its key refuse the write all the same (23503), written again without
// it. A project deleted meanwhile took its rows with it: nothing to record, and no error.
func (s *Store) FinishPhoneFallback(ctx context.Context, claim domain.PhoneFallbackClaim, delivered bool) error {
	if len(claim.Claimed) == 0 || claim.ClaimedAt.IsZero() {
		return nil
	}
	ids := make([]string, 0, len(claim.Claimed))
	for _, r := range claim.Claimed {
		ids = append(ids, r.ID)
	}
	withChannel := delivered
	for {
		err := s.finishPhoneFallbackTx(ctx, claim, ids, delivered, withChannel)
		if withChannel && isPhoneFallbackChannelGone(err) {
			withChannel = false
			continue
		}
		return err
	}
}

func (s *Store) finishPhoneFallbackTx(ctx context.Context, claim domain.PhoneFallbackClaim, ids []string,
	delivered, withChannel bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin finish phone fallback: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	fallback := ""
	if withChannel {
		fallback = claim.FallbackChannelID
	}
	project, present, _, err := lockPhoneFallbackRefsTx(ctx, tx, claim.ProjectID, fallback)
	if err != nil || !project {
		return err
	}
	if !present {
		fallback = "" // gone under the lock: delivered, by a channel that is not left
	}
	if phoneFallbackFinishStep != nil {
		phoneFallbackFinishStep(claim.FallbackChannelID)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM phone_deliveries WHERE id = ANY($1::uuid[]) AND fallback_claimed_at = $2
		 ORDER BY id FOR UPDATE`, ids, claim.ClaimedAt); err != nil {
		return fmt.Errorf("store: lock the phone fallback's rows: %w", err)
	}
	status := domain.PhoneFallbackFailed
	if delivered {
		status = domain.PhoneFallbackDelivered
	}
	// A final claim's failure is spent: nothing retries it (§5.4 "a fallback that fails is final"), and
	// the claim's time stays on the row to say so — no claim holds it any more, and no final claim takes
	// it again (ClaimPhoneFallback, DuePhoneFallbacks).
	spent := claim.Final && !delivered
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries
		   SET fallback_status = $3, fallback_channel_id = NULLIF($4, '')::uuid,
		       fallback_claimed_at = CASE WHEN $5 THEN fallback_claimed_at END
		 WHERE id = ANY($1::uuid[]) AND fallback_claimed_at = $2`, ids, claim.ClaimedAt, status, fallback, spent); err != nil {
		return fmt.Errorf("store: record the phone fallback: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit finish phone fallback: %w", err)
	}
	return nil
}

// ReleasePhoneFallback gives a final claim's rows back unjudged — no outcome and no claim — when its
// message was cut short by the sender's own deadline or step-down rather than refused by the channel
// (T8 review): a final failure would be spent, and the alert lost. The rows are due again on the leader's
// next sweep. Only rows that still carry the claim's token are touched (a sender that took a stale claim
// over owns the rest); the locks are the project's KEY SHARE and then the rows in id order, as
// FinishPhoneFallback takes them less the channel this write does not name. A project deleted meanwhile
// took its rows with it: nothing to do, and no error.
func (s *Store) ReleasePhoneFallback(ctx context.Context, claim domain.PhoneFallbackClaim) error {
	if len(claim.Claimed) == 0 || claim.ClaimedAt.IsZero() {
		return nil
	}
	ids := make([]string, 0, len(claim.Claimed))
	for _, r := range claim.Claimed {
		ids = append(ids, r.ID)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin release phone fallback: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	project, _, _, err := lockPhoneFallbackRefsTx(ctx, tx, claim.ProjectID, "")
	if err != nil || !project {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM phone_deliveries WHERE id = ANY($1::uuid[]) AND fallback_claimed_at = $2
		 ORDER BY id FOR UPDATE`, ids, claim.ClaimedAt); err != nil {
		return fmt.Errorf("store: lock the phone fallback's rows: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries SET fallback_status = NULL, fallback_claimed_at = NULL
		 WHERE id = ANY($1::uuid[]) AND fallback_claimed_at = $2`, ids, claim.ClaimedAt); err != nil {
		return fmt.Errorf("store: release the phone fallback: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit release phone fallback: %w", err)
	}
	return nil
}

// phoneFallbackFinishStep, when set (tests only), runs inside FinishPhoneFallback's transaction after
// its locks on the project and the fallback channel and before its rows: the seam a test uses to put a
// concurrent writer exactly there.
var phoneFallbackFinishStep func(fallbackChannelID string)

// lockPhoneFallbackRefsTx takes FOR KEY SHARE on the project and then on the fallback channel ("" for
// none), in that order. project is false when the project is gone; found whether the fallback exists in
// the project (and is now held); live whether it is also enabled and not a phone channel (§6.3, D31
// rule 1) — the store's half of "checked again at send".
func lockPhoneFallbackRefsTx(ctx context.Context, tx pgx.Tx, projectID, fallbackID string) (project, found, live bool, err error) {
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, fmt.Errorf("store: lock the phone fallback's project: %w", err)
	}
	if fallbackID == "" {
		return true, false, false, nil
	}
	err = tx.QueryRow(ctx, `SELECT enabled AND type NOT IN ('sms', 'voice') FROM notification_channels
		 WHERE id = $1 AND project_id = $2 FOR KEY SHARE`, fallbackID, projectID).Scan(&live)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return true, false, false, nil
	}
	if err != nil {
		return false, false, false, fmt.Errorf("store: lock the fallback channel: %w", err)
	}
	return true, true, live, nil
}

// isPhoneFallbackChannelGone reports the outcome's write refused because the channel that took the
// fallback no longer exists (23503 on the row's composite key).
func isPhoneFallbackChannelGone(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "phone_deliveries_fallback_channel_fkey"
}

// nonNilIDs is ids, or an empty list: a nil slice would be sent as NULL.
func nonNilIDs(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// Secs of the sweep's margin and window in SQL (domain.PhoneFallbackSweepMargin, ...Window).
var (
	phoneFallbackSweepMarginSecsSQL = fmt.Sprint(int(domain.PhoneFallbackSweepMargin / time.Second))
	phoneFallbackSweepWindowSecsSQL = fmt.Sprint(int(domain.PhoneFallbackSweepWindow / time.Second))
)

// DuePhoneFallbacks lists, by event and then id, about limit rows handed to a fallback that no outbox
// attempt will come back to — the leader's sweep (PLAN L15, owner answer O2): a reason handed over
// (domain.PhoneFallbackReasons); still owed a message — never judged, or `failed` by an outbox attempt
// (a final failure is spent); no claim in flight (none, or one older than
// domain.PhoneFallbackClaimStaleAfter: a sender that died); no event (a voice retry's row) or an event
// no attempt is due or leased for any more (delivered, dead, or purged); unchanged for
// domain.PhoneFallbackSweepMargin (its closer hands it meanwhile) and younger than
// domain.PhoneFallbackSweepWindow. A row the leader's stale pass closed `outcome_unknown` is among
// them once its margin has passed. Each comes with the fallback its channel names now and whether that
// one is live — exists in the project, is enabled and is not a phone channel (D31 rule 1); the claim
// judges it again under its locks.
//
// A row another transaction holds is skipped (FOR UPDATE SKIP LOCKED): it is being written by its
// closer, claimed, or deleted by a cascade, and the next pass sees the outcome. The statement never
// waits, and reads only phone_deliveries rows and the channels and events they name — a project
// without a phone channel has none.
func (s *Store) DuePhoneFallbacks(ctx context.Context, limit int) ([]domain.PhoneFallbackDue, error) {
	if limit <= 0 {
		return nil, nil
	}
	// The rows come by event and then id, a voice retry's (no event) first, and a batch that is full
	// takes the rest of its last event's due rows too: one event's rows naming one fallback are one
	// message (§6.3), and a cut through an event would make them two (T8 review). The batch may so
	// exceed limit by one event's rows — at most its phone channels.
	out, err := s.duePhoneFallbacks(ctx, `ORDER BY d.outbox_event_id NULLS FIRST, d.id LIMIT $2`, limit)
	if err != nil || len(out) < limit {
		return out, err
	}
	last := out[len(out)-1]
	if last.OutboxEventID == "" {
		return out, nil
	}
	rest, err := s.duePhoneFallbacks(ctx, `AND d.outbox_event_id = $2::uuid AND d.id > $3::uuid ORDER BY d.id`,
		last.OutboxEventID, last.ID)
	if err != nil {
		return nil, err
	}
	return append(out, rest...), nil
}

// duePhoneFallbacks runs DuePhoneFallbacks's selection with tail (more conditions, the order, the limit)
// and its arguments from $2 on.
func (s *Store) duePhoneFallbacks(ctx context.Context, tail string, args ...any) ([]domain.PhoneFallbackDue, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.project_id::text, d.channel_id::text,
		       COALESCE(d.outbox_event_id::text, ''), COALESCE(c.fallback_channel_id::text, ''),
		       COALESCE(fb.enabled AND fb.type NOT IN ('sms', 'voice'), false)
		  FROM phone_deliveries d
		  JOIN notification_channels c ON c.id = d.channel_id
		  LEFT JOIN notification_channels fb ON fb.id = c.fallback_channel_id AND fb.project_id = d.project_id
		 WHERE d.reason = ANY($1::text[])
		   AND (d.fallback_status IS NULL
		        OR (d.fallback_status = 'failed' AND d.fallback_claimed_at IS NULL))
		   AND (d.fallback_claimed_at IS NULL
		        OR d.fallback_claimed_at <= now() - make_interval(secs => `+phoneFallbackStaleSecsSQL+`))
		   AND d.updated_at <= now() - make_interval(secs => `+phoneFallbackSweepMarginSecsSQL+`)
		   AND d.created_at > now() - make_interval(secs => `+phoneFallbackSweepWindowSecsSQL+`)
		   AND (d.outbox_event_id IS NULL OR NOT EXISTS (
		        SELECT 1 FROM outbox_events e
		         WHERE e.id = d.outbox_event_id AND e.status IN ('pending', 'pending_fenced')))
		 `+tail+`
		   FOR UPDATE OF d SKIP LOCKED`, append([]any{domain.PhoneFallbackReasons()}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("store: due phone fallbacks: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.PhoneFallbackDue, error) {
		var d domain.PhoneFallbackDue
		err := r.Scan(&d.ID, &d.ProjectID, &d.ChannelID, &d.OutboxEventID, &d.FallbackChannelID, &d.FallbackLive)
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: due phone fallbacks: %w", err)
	}
	return out, nil
}

// PhoneFallbackSource reads what the fallback of the row deliveryID renders its message from (owner
// answer O1): the outbox event its alert came from — its own, or for a voice retry its first call's —
// as it is stored now, the monitor that event's message names (OutboxEventMonitorID) when it still
// exists, and the reference of the row's incident. EventFound is false when there is no event any
// more: purged, or a retry whose first call was purged. ErrNotFound when the row does not exist.
func (s *Store) PhoneFallbackSource(ctx context.Context, deliveryID string) (domain.PhoneFallbackSource, error) {
	var (
		src     domain.PhoneFallbackSource
		topic   *string
		payload []byte
	)
	err := s.pool.QueryRow(ctx, `SELECT e.topic, e.payload, COALESCE(i.ref, '')
		  FROM phone_deliveries d
		  LEFT JOIN phone_deliveries p ON p.id = d.retry_of
		  LEFT JOIN outbox_events e ON e.id = COALESCE(d.outbox_event_id, p.outbox_event_id)
		  LEFT JOIN incidents i ON i.id = d.incident_id
		 WHERE d.id = $1`, deliveryID).Scan(&topic, &payload, &src.IncidentRef)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return src, ErrNotFound
	}
	if err != nil {
		return src, fmt.Errorf("store: phone fallback source: %w", err)
	}
	if topic == nil {
		return src, nil
	}
	src.EventFound, src.Topic, src.Payload = true, *topic, payload
	monitorID, err := domain.OutboxEventMonitorID(src.Topic, src.Payload)
	if err != nil || monitorID == "" {
		return src, nil // the topic names no monitor; the renderer judges the rest
	}
	m, err := s.GetMonitor(ctx, monitorID)
	if errors.Is(err, ErrNotFound) {
		return src, nil
	}
	if err != nil {
		return src, fmt.Errorf("store: phone fallback source monitor: %w", err)
	}
	src.Monitor = &m
	return src, nil
}
