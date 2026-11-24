package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.1, §5.4, P8, R22–R24, R38 — the provider's status callback on its delivery row, and the
// voice retry: scheduled by the callback, claimed by the scheduler leader and COMMITTED before the
// call, checked again at claim time in the order of §5.4, and written as its own row.
//
// Locks. A callback takes its project's FOR KEY SHARE, then its one row, then — FR-041c §6.1 — the
// quota counters; it writes the row in one statement. The retry claim takes, in this order: the
// number's lock (lockPhoneNumberTx — the file's first lock after a monitor's, which the claim never
// needs); then FOR KEY SHARE on the project and the channel the retry row's foreign keys name, and FOR
// SHARE on its incident; then — FR-041c §6.5 — FOR KEY SHARE on the instance's settings and FOR SHARE
// on the project's own telephony block (phoneDeliveryConfigTx; neither a block's writer nor the
// instance's save takes a channel or incident lock, so reading them after these adds no cycle); then
// the parent row FOR UPDATE SKIP LOCKED. So:
//   - against a redelivery of the parent's event (the number's lock, then the row) the claim either
//     waits at the number's lock holding nothing a reservation needs, or holds both first;
//   - against an acknowledgement, a snooze or a resolve (the incident FOR NO KEY UPDATE, then delivery
//     rows in id order, the parent among them for a keypress) FOR SHARE on the incident conflicts: the
//     claim waits for the writer to commit — holding only the number's lock and two key-share locks,
//     none of which that writer needs — and then reads the incident as it committed it; or the writer
//     waits for the claim. Either way the claim's check (§5.4 "still open and unacknowledged", P8) sees
//     every acknowledgement and resolve that committed before its own COMMIT, and none can commit
//     between its check and its COMMIT. The parent is skipped, never waited for, and a claim holding it
//     waits for nothing: the insert's foreign-key check on the incident is covered by the lock it holds;
//   - against a delete of the incident, the channel or the project (which locks that row, then the
//     delivery rows it cascades to or sets NULL), the claim takes its lock before the parent, so it
//     waits — holding only the number's lock, which no delete takes — or the delete waits for it.
//     Taken after the parent, the insert's own foreign-key check would wait for the delete while the
//     delete waited for the parent: 40P01.
// The claim never takes a lock on an incident while holding a delivery row (Task 4 review: that would
// be the cycle). FOR SHARE also waits for AdvanceEscalations' FOR UPDATE OF i — a wait, not a cycle:
// that pass holds nothing of the phone path.
//
// The window that remains, by design: an acknowledgement or a resolve that commits AFTER the claim's
// COMMIT and before the provider call does not stop the call — §5.4 commits the claim first and calls
// after it, so that no transaction is held across the HTTP call.

// phoneCallbackStatusRe is the shape a callback status is stored in (R22, the column's CHECK);
// phoneProviderCodeRe is D34's code shape (the provider_code column's CHECK).
var (
	phoneCallbackStatusRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	phoneProviderCodeRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
)

// phoneVoiceRetrySecsSQL is domain.PhoneVoiceRetryDelay in seconds; phoneRetryAbandonSecsSQL is
// domain.PhoneVoiceRetryAbandonAfter in seconds.
var (
	phoneVoiceRetrySecsSQL   = fmt.Sprint(int(domain.PhoneVoiceRetryDelay / time.Second))
	phoneRetryAbandonSecsSQL = fmt.Sprint(int(domain.PhoneVoiceRetryAbandonAfter / time.Second))
)

// phoneRetryBatch is how many due retries one DuePhoneRetries lists when the caller names no limit
// (R25).
const phoneRetryBatch = 25

// RecordPhoneCallback stores one provider status callback on the row deliveryID names (§5.1, R22), in
// one transaction under the row's lock:
//
//   - callback_status: the status as the provider spelled it, when it has the column's shape (else it
//     is ignored); a status that is not terminal never replaces a terminal one — callbacks arrive out
//     of order, and a late `sent` must not hide `delivered`. Nor does a retryable one (`no-answer`,
//     `busy`, `failed`) replace `completed` or `canceled` (revision 13, the owner's ruling): that is
//     the late callback of an earlier attempt of a re-sent row, or of the call before its answer, and
//     it writes nothing at all — no status, no code, no duration, no retry — however many copies
//     arrive. Stored, it would let its own repeated copy schedule the retry the answer ruled out. A
//     re-arm resets the status, so a later attempt still gets its own retry. Its error code replaces
//     provider_code only when it has D34's shape and arrives with a status that was kept.
//   - duration_s (a call's only): written only by a callback whose status is terminal and was kept
//     (§5.1 revision 13, P1-2) — a `ringing` or `in-progress` carrying a duration, or a malformed
//     status, writes none and must not block the real one — and then once: only while the row has none,
//     read under the row's lock, in the one UPDATE of the row (T6 review); DurationWritten reports whether this callback wrote it — the
//     FR-041c quota adjustment joins this transaction and adjusts only then, so two copies arriving
//     together never adjust twice. A call nobody answered stores 0 (§6.1); the reads return it only
//     for `completed` (§4.5).
//   - the voice retry (§5.4 rev 11, P8): retry_at = now() + 120 s when the row is a call, the status
//     is `no-answer`, `busy` or `failed`, the row is not itself a retry, no retry was scheduled or
//     claimed for it before, and it is not a burn alert — and the row has an incident, or is a
//     monitor DOWN whose monitor opens one by itself (`auto_incident`) — and the status was kept, so
//     never after `completed` or `canceled` (above).
//   - a later answer cancels the retry (§5.4 revision 13, P1-1): `completed` or `canceled` on a row
//     whose retry is scheduled and not yet claimed clears retry_at. retry_claimed_at stays NULL — no
//     retry row was written, and a re-arm (which keeps a claimed retry) must still let a later attempt
//     schedule its own. A claimed retry is not touched: its row exists.
//
// `reason` is never written (§4.5: `sent` is the fact that the provider accepted the request), nor
// updated_at, which times a `sending` row's call (D33). An unknown or malformed id finds nothing
// (Found false, no error): `d` came from a signed URL, but a row may have been purged since. Nor does a
// row the request's route does not cover (FR-041c, domain.TelephonyRoute.Covers): the instance's route
// records the rows sent through the instance's account, a project's route its own project's rows sent
// through its block.
func (s *Store) RecordPhoneCallback(ctx context.Context, deliveryID string, route domain.TelephonyRoute,
	cb domain.PhoneCallback) (domain.PhoneCallbackResult, error) {
	if !validJobUUID(deliveryID) {
		return domain.PhoneCallbackResult{}, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.PhoneCallbackResult{}, fmt.Errorf("store: begin phone callback: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The documented order (phone_deliveries.go): the project's FOR KEY SHARE before the row. A deletion
	// of the project — or its organization — locks the project FOR UPDATE and then cascades into the
	// rows; holding the row first and meeting the project after (a foreign-key check) is 40P01 (T6
	// review). The project is read without a lock first: a row's project never changes.
	var projectID string
	err = tx.QueryRow(ctx, `SELECT project_id::text FROM phone_deliveries WHERE id = $1`, deliveryID).Scan(&projectID)
	if noRows(err) {
		return domain.PhoneCallbackResult{}, nil
	}
	if err != nil {
		return domain.PhoneCallbackResult{}, fmt.Errorf("store: read phone delivery for its callback: %w", err)
	}
	if err := lockPhoneDeliveryProjectTx(ctx, tx, projectID); errors.Is(err, domain.ErrPhoneChannelGone) {
		return domain.PhoneCallbackResult{}, nil // the project is gone, its rows with it
	} else if err != nil {
		return domain.PhoneCallbackResult{}, err
	}

	var (
		kind, alertKind, scope                             string
		current                                            *string
		isRetry, retryScheduled, retryClaimed, hasIncident bool
		autoIncident, noDuration                           bool
		createdAt                                          time.Time
		reserved                                           *int
	)
	// FOR NO KEY UPDATE: the row's key is not changed, so a phone action's foreign key (FOR KEY SHARE)
	// on it does not wait for a callback.
	err = tx.QueryRow(ctx, `SELECT d.kind, d.alert_kind, d.callback_status, d.retry_of IS NOT NULL,
		       d.retry_at IS NOT NULL, d.retry_claimed_at IS NOT NULL, d.incident_id IS NOT NULL,
		       COALESCE((SELECT m.auto_incident FROM monitors m WHERE m.id = d.monitor_id), false),
		       d.provider_scope, d.created_at, d.quota_reserved, d.duration_s IS NULL
		  FROM phone_deliveries d WHERE d.id = $1 FOR NO KEY UPDATE OF d`, deliveryID).
		Scan(&kind, &alertKind, &current, &isRetry, &retryScheduled, &retryClaimed, &hasIncident, &autoIncident,
			&scope, &createdAt, &reserved, &noDuration)
	if noRows(err) {
		return domain.PhoneCallbackResult{}, nil
	}
	if err != nil {
		return domain.PhoneCallbackResult{}, fmt.Errorf("store: lock phone delivery for its callback: %w", err)
	}
	if !route.Covers(projectID, scope) {
		// FR-041c §6.5, PLAN L1: a callback arrives on the route of the account that sent the row; one
		// on another route — verified by another account — finds nothing to record.
		return domain.PhoneCallbackResult{}, nil
	}
	res := domain.PhoneCallbackResult{Found: true}

	keep := phoneCallbackStatusRe.MatchString(cb.Status) &&
		(current == nil || !domain.PhoneTerminalCallbackStatus(*current) || domain.PhoneTerminalCallbackStatus(cb.Status)) &&
		!(current != nil && domain.PhoneAnsweredCallbackStatus(*current) && domain.PhoneRetryableCallbackStatus(cb.Status))
	if !keep {
		return res, nil // nothing is written (above)
	}
	status := &cb.Status
	var code *string
	if phoneProviderCodeRe.MatchString(cb.ErrorCode) {
		code = &cb.ErrorCode
	}
	isCall := kind == string(domain.ChannelVoice)
	res.RetryScheduled = isCall && domain.PhoneRetryableCallbackStatus(cb.Status) &&
		!isRetry && !retryScheduled && !retryClaimed && !domain.IsPhoneBurnAlert(alertKind) &&
		(hasIncident || (alertKind == domain.PhoneAlertMonitorDown && autoIncident))
	cancelRetry := isCall && domain.PhoneAnsweredCallbackStatus(cb.Status) && retryScheduled && !retryClaimed

	// duration_s is written by a CALL's callback only, and only with a terminal status that was kept
	// (§5.1): a message's callback, a status that is not terminal and a malformed one write none — and
	// once: only while the row has none, read under the row's lock, so two copies arriving together
	// write it, and adjust the quota, once.
	var duration *int
	if isCall && domain.PhoneTerminalCallbackStatus(cb.Status) && cb.DurationS != nil && *cb.DurationS >= 0 && noDuration {
		duration = cb.DurationS
		res.DurationWritten = true
	}
	// FR-041c §6.1: the call's minutes become the minutes spoken, rounded up — an unanswered call (0 s)
	// gives its reserved minute back — in the month the call was placed (its created_at), in the scopes
	// it went through, unconditionally past the limit and never below zero. A call whose minute was
	// given back already (finished provider_unreachable, yet placed) counts what was spoken.
	keepReserved, delta := reserved, 0
	if duration != nil {
		minutes := (*duration + 59) / 60
		held := 0
		if reserved != nil {
			held = *reserved
		}
		if reserved != nil || minutes > 0 {
			keepReserved, delta = &minutes, minutes-held
		}
	}
	// ONE statement for the row (T6 review): a second UPDATE of the row version this transaction
	// created would run the row's foreign-key checks again.
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries
		   SET callback_status = $2, provider_code = COALESCE($3, provider_code),
		       retry_at = CASE WHEN $4 THEN now() + make_interval(secs => `+phoneVoiceRetrySecsSQL+`)
		                       WHEN $5 THEN NULL ELSE retry_at END,
		       duration_s = COALESCE(duration_s, $6::int), quota_reserved = $7
		 WHERE id = $1`, deliveryID, status, code, res.RetryScheduled, cancelRetry, duration, keepReserved); err != nil {
		return domain.PhoneCallbackResult{}, fmt.Errorf("store: record phone callback: %w", err)
	}
	if delta != 0 {
		month, err := phoneQuotaMonthTx(ctx, tx, &createdAt)
		if err != nil {
			return domain.PhoneCallbackResult{}, err
		}
		if err := adjustPhoneQuotaTx(ctx, tx, rowQuotaScopes(projectID, scope), domain.PhoneQuotaCallMinutes, delta, month); err != nil {
			return domain.PhoneCallbackResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.PhoneCallbackResult{}, fmt.Errorf("store: commit phone callback: %w", err)
	}
	return res, nil
}

// DuePhoneRetries lists the first calls whose retry is due and not claimed (§5.4), oldest due first,
// at most limit (phoneRetryBatch when limit is not positive), each with its channel — whose target the
// retry pass reads before it claims (R23). A read: the claim decides.
func (s *Store) DuePhoneRetries(ctx context.Context, limit int) ([]domain.PhoneRetryDue, error) {
	if limit <= 0 {
		limit = phoneRetryBatch
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text, channel_id::text, project_id::text FROM phone_deliveries
		 WHERE retry_at IS NOT NULL AND retry_claimed_at IS NULL AND retry_at <= now()
		 ORDER BY retry_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: due phone retries: %w", err)
	}
	defer rows.Close()
	var out []domain.PhoneRetryDue
	for rows.Next() {
		var d domain.PhoneRetryDue
		if err := rows.Scan(&d.ParentID, &d.ChannelID, &d.ProjectID); err != nil {
			return nil, fmt.Errorf("store: scan due phone retry: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: due phone retries: %w", err)
	}
	return out, nil
}

// phoneRetryParent is a first call as the claim reads it.
type phoneRetryParent struct {
	projectID, channelID, incidentID, monitorID, serviceID, alertKind, serviceState string
}

// readPhoneRetryParentTx reads the due, unclaimed call id; locked, FOR UPDATE SKIP LOCKED — a row another
// transaction holds is not waited for (a leader pass never waits for a row, FR-041a review P1-3), the
// next pass comes back to it. pgx.ErrNoRows when it is not due, already claimed, held or gone.
func readPhoneRetryParentTx(ctx context.Context, tx pgx.Tx, id string, locked bool) (phoneRetryParent, error) {
	lock := ""
	if locked {
		lock = ` FOR UPDATE SKIP LOCKED`
	}
	var p phoneRetryParent
	err := tx.QueryRow(ctx, `SELECT project_id::text, channel_id::text, COALESCE(incident_id::text, ''),
		       COALESCE(monitor_id::text, ''), COALESCE(service_id::text, ''), alert_kind, COALESCE(service_state, '')
		  FROM phone_deliveries
		 WHERE id = $1 AND kind = 'voice' AND retry_of IS NULL
		   AND retry_at IS NOT NULL AND retry_at <= now() AND retry_claimed_at IS NULL`+lock, id).
		Scan(&p.projectID, &p.channelID, &p.incidentID, &p.monitorID, &p.serviceID, &p.alertKind, &p.serviceState)
	return p, err
}

// phoneRetryClaimStep is a test-only seam: called with the parent's id and the step the claim reached
// ("parent_locked": the parent row is held, the retry row not written yet). nil in production. It is a
// package variable, so a test that sets it must not run in parallel (no t.Parallel()) with any other
// test that claims a retry.
var phoneRetryClaimStep func(parentID, step string)

// ClaimPhoneRetry claims the due retry of the call parentID (§5.4, R23, R24) and COMMITS before any
// provider call: the leader that claimed it places the call after the commit, and a leader that takes
// over meanwhile never claims it again (P8). target is the parent's channel as PhoneTargets read it a
// moment before (R23): the number it calls now, its person, its verdict.
//
// In one transaction, in the file's lock order: the number's lock, the key-share locks, the parent FOR
// UPDATE SKIP LOCKED — NotClaimed when another claimer has it, it is no longer due or not a first call.
// Then, in §5.4's order (revision 13: "A settled incident is judged first"):
//   - no incident on the row (none opened, or it was deleted): no retry row, retry_at cleared and the
//     parent marked claimed, so a repeated callback cannot schedule it again (R38) — NoIncident;
//   - the incident resolved or acknowledged: the retry row closed `incident_settled`, no call —
//     Closed;
//   - only then the bound (§5.4 "Not later than 10 minutes"): a retry not placed 10 minutes after its
//     retry_at, by the database clock, is abandoned — written as NoIncident is, no retry row —
//     Abandoned. The caller's metric and log line are its trace, so they count only calls that should
//     have been placed; the target's error, if any, is not returned;
//   - else the remaining checks of §5.4, in its order, each closing the retry row with its reason and
//     no call (Closed): the channel no longer a route (D31 rule 1, phoneRouteReasonSQL re-read here,
//     which judges telephony too) → `telephony_disabled`, `voice_unsupported_by_provider` or
//     `not_deliverable` with its cause; this attempt's person's quiet hours (FR-041c §6.4, D17) →
//     `quiet_hours_deferred`; the storm guard → `storm_limited` with the bound's note — the limits of
//     the parent's project's effective configuration (FR-041c §6.2, §6.5); the quota (FR-041c seam);
//   - else Proceed: the retry row `sending` (R24) — with `quiet_hours_broken:<rule>` in its notes when
//     the person's quiet hours are in force and a rule of D17 let the call through — and what its call
//     says — unless used, the
//     configuration the caller's provider was built from, is not the one this transaction reads
//     (FR-041c §6.5): domain.ErrPhoneProviderChanged, nothing claimed, the next pass builds again.
//     Every child records the account it goes through (provider_scope), and a Proceed claim reports the
//     inbound route of that account (the project's own key under its block).
//
// The retry row is the parent's project, channel, incident, monitor, service, alert kind, step and
// state, with this attempt's person, hash and mask, no outbox event, one attempt, retry_of the parent
// and no code. A target whose number exists but could not be opened (D29), or cannot be hashed (no
// key), is an error and nothing is claimed — as an event is retried for an unreadable number, so is
// the retry — but only once the three verdicts that need no number have had their say (final review
// M1, kept in revision 13's order): with no incident the retry is cleared (R38), with a settled one it
// is closed `incident_settled` (a row with no hash or mask when the number could not be read), and
// past the bound it is abandoned. So such a parent is tried again for at most 10 minutes past its
// retry_at, and the incident it belongs to is judged on every one of those passes.
func (s *Store) ClaimPhoneRetry(ctx context.Context, parentID string, target domain.PhoneTarget,
	used domain.PhoneProviderUsed) (domain.PhoneRetryClaim, error) {
	notClaimed := domain.PhoneRetryClaim{Status: domain.PhoneRetryNotClaimed}
	if !validJobUUID(parentID) {
		return notClaimed, nil
	}
	var (
		t         phoneDeliveryTarget
		targetErr error
	)
	switch {
	case target.Unreadable():
		targetErr = fmt.Errorf("store: claim phone retry: %w", target.NumberErr)
	case target.Number != "":
		normalized, hashes, err := s.phoneNumberHashes(target.Number)
		if err != nil {
			targetErr = err
		} else {
			t.hashes, t.masked = hashes, domain.MaskPhone(normalized)
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: begin claim phone retry: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	if err := lockPhoneNumberTx(ctx, tx, t.hashes); err != nil {
		return domain.PhoneRetryClaim{}, err
	}
	seen, err := readPhoneRetryParentTx(ctx, tx, parentID, false)
	if noRows(err) {
		return notClaimed, nil
	}
	if err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: read phone retry: %w", err)
	}
	if target.ChannelID != "" && target.ChannelID != seen.channelID {
		return domain.PhoneRetryClaim{}, errors.New("store: claim phone retry: the target is another channel's")
	}
	// The incident's lock makes the claim wait for an acknowledgement or a resolve in flight and keeps
	// one from committing until the claim has; a reference that is gone is being deleted, its cascade or
	// SET NULL about to reach the parent — the next pass sees the outcome.
	if ok, err := lockPhoneReferencesTx(ctx, tx, seen.projectID, seen.channelID, seen.incidentID); err != nil || !ok {
		return notClaimed, err
	}
	// FR-041c §6.5: the parent's project's effective configuration — its block FOR SHARE, after the
	// project's KEY SHARE and before the parent row (phone_effective.go) — bounds the storm count, names
	// the account the retry goes through and the route its callbacks and keys carry.
	cfg, err := phoneDeliveryConfigTx(ctx, tx, seen.projectID)
	if err != nil {
		return domain.PhoneRetryClaim{}, err
	}
	cfg.log = s.log()
	p, err := readPhoneRetryParentTx(ctx, tx, parentID, true)
	if noRows(err) {
		return notClaimed, nil
	}
	if err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: lock phone retry: %w", err)
	}
	if phoneRetryClaimStep != nil {
		phoneRetryClaimStep(parentID, "parent_locked")
	}
	if p != seen {
		// Attached to an incident (D32), or its incident deleted, between the two reads: the locks
		// taken are not the row's. The next pass claims it as it stands then.
		return notClaimed, nil
	}

	// §5.4 in its order (revision 13): the incident first — none, or settled — and only then the bound,
	// so "abandoned" counts only calls that should have been placed. None of the three needs a number.
	if p.incidentID == "" {
		return clearPhoneRetryTx(ctx, tx, parentID, domain.PhoneRetryNoIncident)
	}
	t.incidentID = p.incidentID
	settled, err := phoneRetryIncidentSettledTx(ctx, tx, p)
	if err != nil {
		return domain.PhoneRetryClaim{}, err
	}
	var (
		reason string
		notes  []string
	)
	if settled {
		reason = domain.PhoneReasonIncidentSettled
	} else {
		// §5.4 "Not later than 10 minutes", whatever held it — the target unreadable on every pass, no
		// leader running: judged by the database clock under the parent's lock, so two leaders cannot
		// both place and abandon it.
		var late bool
		if err := tx.QueryRow(ctx, `SELECT retry_at + make_interval(secs => `+phoneRetryAbandonSecsSQL+`) <= now()
			  FROM phone_deliveries WHERE id = $1`, parentID).Scan(&late); err != nil {
			return domain.PhoneRetryClaim{}, fmt.Errorf("store: phone retry bound: %w", err)
		}
		if late {
			return clearPhoneRetryTx(ctx, tx, parentID, domain.PhoneRetryAbandoned)
		}
		if targetErr != nil {
			// No number to judge the route, the storm or a call by: nothing is written, and the next
			// pass tries again — until the bound abandons it.
			return domain.PhoneRetryClaim{}, targetErr
		}
		if reason, notes, err = phoneRetryVerdictTx(ctx, tx, p, t, target.UserID, cfg); err != nil {
			return domain.PhoneRetryClaim{}, err
		}
		if reason == "" {
			// The call goes through the account the caller built its provider from, or not at all:
			// nothing is claimed, and the next pass builds the provider again (FR-041c §6.5).
			if err := cfg.sends(used); err != nil {
				return domain.PhoneRetryClaim{}, err
			}
		}
	}
	claim := domain.PhoneRetryClaim{Status: domain.PhoneRetryProceed, Notes: notes}
	rowReason := domain.PhoneReasonSending
	if reason != "" {
		claim.Status, claim.Reason, rowReason = domain.PhoneRetryClosed, reason, reason
	}
	// A Proceed child holds the minute its verdict reserved (phoneRetryQuotaTx); a closed one, nothing.
	var held *int
	if claim.Status == domain.PhoneRetryProceed {
		n := phoneRetryQuotaMinutes
		held = &n
	}
	err = tx.QueryRow(ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, incident_id, monitor_id, service_id, user_id, number_hash, number_masked,
		     kind, alert_kind, reason, notes, service_state, escalation_step, retry_of, provider_scope, quota_reserved)
		SELECT project_id, channel_id, incident_id, monitor_id, service_id, NULLIF($2, '')::uuid, $3, NULLIF($4, ''),
		       kind, alert_kind, $5, $6::text[], service_state, escalation_step, id, $7, $8
		  FROM phone_deliveries WHERE id = $1
		RETURNING id::text`,
		parentID, target.UserID, t.hash(), t.masked, rowReason, notesOrEmpty(notes), cfg.used.ScopeOrInstance(),
		held).Scan(&claim.ChildID)
	if isUniqueViolation(err) {
		return notClaimed, nil // retry_of is unique: another claimer's row exists (not expected under the locks)
	}
	if err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: insert phone retry: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries SET retry_claimed_at = now() WHERE id = $1`, parentID); err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: claim phone retry: %w", err)
	}
	if claim.Status == domain.PhoneRetryProceed {
		if err := phoneRetryRenderFactsTx(ctx, tx, parentID, &claim, cfg.route); err != nil {
			return domain.PhoneRetryClaim{}, err
		}
		claim.UserBound = target.UserID != ""
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: commit claim phone retry: %w", err)
	}
	return claim, nil
}

// clearPhoneRetryTx ends the retry of parentID without a retry row and commits: retry_at cleared and
// the parent marked claimed, so a repeated callback cannot schedule it again — what R38 writes for a
// retry with no incident, and what §5.4 writes for one abandoned 10 minutes late. status says which.
func clearPhoneRetryTx(ctx context.Context, tx pgx.Tx, parentID string, status domain.PhoneRetryClaimStatus) (domain.PhoneRetryClaim, error) {
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries SET retry_at = NULL, retry_claimed_at = now() WHERE id = $1`,
		parentID); err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: clear phone retry: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.PhoneRetryClaim{}, fmt.Errorf("store: commit clear phone retry: %w", err)
	}
	return domain.PhoneRetryClaim{Status: status}, nil
}

// phoneRetryVerdictTx runs the checks of §5.4 that follow the incident's (the caller judged it open and
// unacknowledged, and the bound not reached), in its order — the order of a first delivery (§6.3
// "Which obstacle is named"): the route with telephony among its clauses, quiet hours, the storm guard,
// the quota — and returns the reason (and notes) that closes the retry row, or "" when the call may be
// placed, with the notes the placed call carries (a call let through quiet hours names its rule). t is
// this attempt's number and the parent's incident, userID this attempt's person ("" for a `number`
// channel); the caller holds the number's lock (the storm count is exact).
func phoneRetryVerdictTx(ctx context.Context, tx pgx.Tx, p phoneRetryParent, t phoneDeliveryTarget, userID string,
	cfg phoneDeliveryConfig) (string, []string, error) {
	// 2–3. The channel is still a route (D31 rule 1), telephony enabled among its clauses — read here,
	// in this transaction, not from the target read before it.
	var verdict string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(`+phoneRouteReasonSQL("c")+`, '') FROM notification_channels c WHERE c.id = $1`,
		p.channelID).Scan(&verdict); err != nil {
		return "", nil, fmt.Errorf("store: phone retry route: %w", err)
	}
	if verdict == "" && len(t.hashes) == 0 {
		verdict = domain.DeliverableNoVerifiedNumber // a route whose number was gone a moment ago (P1)
	}
	if reason, note := phoneRetryUnrouted(verdict); reason != "" {
		if note == "" {
			return reason, nil, nil
		}
		return reason, []string{note}, nil
	}
	// 4. Quiet hours (FR-041c §6.4): this attempt's person, judged as a first delivery is — the parent's
	// alert, its incident, its monitor and its service's state. A deferred retry is closed
	// `quiet_hours_deferred` before the storm guard counts it.
	quiet, err := phoneQuietHoursTx(ctx, tx, phoneQuietFacts{userID: userID, alertKind: p.alertKind,
		incidentID: p.incidentID, monitorID: p.monitorID, serviceID: p.serviceID, serviceState: p.serviceState,
		log: cfg.log})
	if err != nil {
		return "", nil, err
	}
	if quiet.deferred {
		return domain.PhoneReasonQuietHoursDeferred, nil, nil
	}
	// 5. The storm guard, counted as a reservation counts it (§6.2) — the retry is a call to the number
	// about the incident — with the limits of the parent's project's effective configuration (§6.2, §6.5).
	in := domain.PhoneReserveInput{AlertKind: p.alertKind, MonitorID: p.monitorID, ServiceID: p.serviceID}
	limit, err := phoneStormLimitedTx(ctx, tx, in, t, "", cfg.storm)
	if err != nil {
		return "", nil, err
	}
	if limit != "" {
		return domain.PhoneReasonStormLimited, []string{limit}, nil
	}
	// 6. The quota (FR-041c §6.1): the retry's one minute, last.
	reason, notes, err := phoneRetryQuotaTx(ctx, tx, p, cfg)
	if err != nil || reason != "" {
		return reason, notes, err
	}
	if note := quiet.note(); note != "" {
		return "", []string{note}, nil
	}
	return "", nil, nil
}

// phoneRetryIncidentSettledTx is §5.4's first check: the parent's incident is resolved or
// acknowledged — an auto-incident that recovered is resolved without ever being acknowledged. The
// claim holds the incident FOR SHARE (lockPhoneReferencesTx), so this read is the state no
// acknowledgement or resolve can change before the claim commits.
func phoneRetryIncidentSettledTx(ctx context.Context, tx pgx.Tx, p phoneRetryParent) (bool, error) {
	var settled bool
	if err := tx.QueryRow(ctx, `SELECT status = 'resolved' OR acknowledged_at IS NOT NULL FROM incidents WHERE id = $1`,
		p.incidentID).Scan(&settled); err != nil {
		return false, fmt.Errorf("store: phone retry incident: %w", err)
	}
	return settled, nil
}

// phoneRetryUnrouted maps a channel's rule-1 verdict (R11) to the retry row's reason and, for
// not_deliverable, its cause (§4.5) — as a delivery maps a non-route at send. "" for a route.
func phoneRetryUnrouted(verdict string) (reason, note string) {
	switch verdict {
	case "":
		return "", ""
	case domain.DeliverableTelephonyDisabled:
		return domain.PhoneReasonTelephonyDisabled, ""
	case domain.DeliverableVoiceUnsupportedByProvider:
		return domain.PhoneReasonVoiceUnsupportedByProvider, ""
	case domain.DeliverableRecipientNotEligible, domain.DeliverableRecipientDeleted:
		return domain.PhoneReasonNotDeliverable, domain.PhoneNoteRecipientNotEligible
	case domain.DeliverableNoVerifiedNumber, domain.DeliverableNumberUnverified:
		return domain.PhoneReasonNotDeliverable, domain.PhoneNoteNoVerifiedNumber
	default: // `disabled`: switched off since the call — no cause of §4.5's two applies
		return domain.PhoneReasonNotDeliverable, ""
	}
}

// phoneRetryQuotaTx is the quota in the retry's checks (§5.4, §6.1), the last of them and the claim's
// last locks (after the parent row): the retry's call reserves one minute in this month — the month of
// the child row's created_at — in its project's counter and, through the instance's provider, the
// instance's. Refused, it returns the reason and the note naming the scope that refused, with nothing
// reserved; "" when the minute is reserved (the child then holds it: phoneRetryQuotaMinutes).
func phoneRetryQuotaTx(ctx context.Context, tx pgx.Tx, p phoneRetryParent, cfg phoneDeliveryConfig) (string, []string, error) {
	month, err := phoneQuotaMonthTx(ctx, tx, nil)
	if err != nil {
		return "", nil, err
	}
	qe, err := cfg.reserveQuota(ctx, tx, p.projectID, domain.PhoneQuotaCallMinutes, phoneRetryQuotaMinutes, month)
	if err != nil {
		return "", nil, err
	}
	if qe != nil {
		return domain.PhoneReasonQuotaExceeded, []string{domain.PhoneQuotaNote(qe.Scope)}, nil
	}
	return "", nil, nil
}

// phoneRetryQuotaMinutes is what a retry's call reserves (§6.1): one minute.
const phoneRetryQuotaMinutes = 1

// phoneRetryRenderFactsTx fills what the retry's call says (R24): the parent's alert, spoken again as
// part (a) speaks it — the subject as the alert named it, the project, the incident's reference, the
// escalation step and service state stored on the row — whether the incident has a ladder (key 2), and
// the inbound path for its callbacks, route, read in this transaction (R4; the project's own key under
// its block, FR-041c §6.5).
func phoneRetryRenderFactsTx(ctx context.Context, tx pgx.Tx, parentID string, c *domain.PhoneRetryClaim,
	route domain.PhoneInboundRoute) error {
	err := tx.QueryRow(ctx, `SELECT d.alert_kind, COALESCE(d.service_state, ''), `+phoneSubjectNameSQL+`,
		       d.service_id IS NOT NULL, COALESCE(d.escalation_step, 0), COALESCE(p.name, ''), i.ref,
		       `+incidentHasLadderSQL+`
		  FROM phone_deliveries d
		  JOIN incidents i ON i.id = d.incident_id
		  LEFT JOIN projects p ON p.id = d.project_id
		 WHERE d.id = $1`, parentID).Scan(&c.AlertKind, &c.ServiceState, &c.SubjectName, &c.IsService, &c.Step,
		&c.ProjectName, &c.IncidentRef, &c.HasLadder)
	if err != nil {
		return fmt.Errorf("store: phone retry render facts: %w", err)
	}
	c.Inbound = route
	return nil
}
