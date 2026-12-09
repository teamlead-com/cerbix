package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// enqueueOutboxTx inserts a pending outbox event inside an existing transaction,
// so the event is durable iff the state change that produced it commits. Payload
// must be valid JSON. The claimable class comes from domain.FencedTopic — the
// one topic→class source of truth (FR-021 §14.3): a fenced topic's rows are
// 'pending_fenced', invisible to the legacy claim shape, and the fenced column
// is immutable from here on (the demotion CHECK forbids legacy 'pending' for
// them through every later transition).
func enqueueOutboxTx(ctx context.Context, tx pgx.Tx, topic string, payload []byte) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO outbox_events (topic, payload, status, fenced)
		 VALUES ($1, $2, CASE WHEN $3 THEN 'pending_fenced' ELSE 'pending' END, $3)`,
		topic, string(payload), domain.FencedTopic(topic)); err != nil {
		return fmt.Errorf("store: enqueue outbox: %w", err)
	}
	return nil
}

// enqueueOutboxAtTx is the same enqueue with the row's timestamps STATED rather than defaulted.
//
// The defaults are `now()`, which is the transaction's start. A writer that waited on a row lock
// therefore schedules its event as though it had been enqueued before the wait — and since
// `next_attempt_at` is what the claim orders by, an event caused by a later action can become due
// before the one it followed. Callers that already own a post-lock instant pass it here so the event
// is scheduled on the same clock as the rows that caused it. It is deliberately a separate function:
// changing the default for every topic would re-time paths that never take a row lock at all.
func enqueueOutboxAtTx(ctx context.Context, tx pgx.Tx, topic string, payload []byte, at time.Time) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO outbox_events (topic, payload, status, fenced, created_at, updated_at, next_attempt_at)
		 VALUES ($1, $2, CASE WHEN $3 THEN 'pending_fenced' ELSE 'pending' END, $3, $4, $4, $4)`,
		topic, string(payload), domain.FencedTopic(topic), at); err != nil {
		return fmt.Errorf("store: enqueue outbox at instant: %w", err)
	}
	return nil
}

// EnqueueOutbox queues a standalone outbound event that isn't tied to a store
// mutation (so it can't ride an existing transaction) — e.g. a subscriber
// confirmation email queued straight from an API handler. Payload must be valid
// JSON; delivery is handled by the outbox worker with retry/backoff. Same
// topic→class rule as enqueueOutboxTx.
func (s *Store) EnqueueOutbox(ctx context.Context, topic string, payload []byte) error {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO outbox_events (topic, payload, status, fenced)
		 VALUES ($1, $2, CASE WHEN $3 THEN 'pending_fenced' ELSE 'pending' END, $3)`,
		topic, string(payload), domain.FencedTopic(topic)); err != nil {
		return fmt.Errorf("store: enqueue outbox: %w", err)
	}
	return nil
}

// ClaimDueOutbox atomically claims up to limit due pending events for delivery.
// It locks candidate rows with FOR UPDATE SKIP LOCKED (so concurrent workers and
// replicas never claim the same row), increments attempts, and pushes
// next_attempt_at forward by an exponential backoff — that doubles as a lease, so
// a worker that crashes mid-delivery leaves the row to become due again on its
// own. The delivery itself happens outside any row lock.
func (s *Store) ClaimDueOutbox(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	// Two claimable classes (FR-021 §14.3): legacy 'pending' rows unconditionally
	// (every deployed owner dispatches those topics), and 'pending_fenced' rows
	// only for topics THIS binary's worker dispatches — so a fenced row enqueued
	// by a newer producer is never claimed, attempt-burned or dead-lettered by an
	// owner that cannot handle it. It just waits for a capable one.
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
		    SELECT o.id, o.next_attempt_at AS was_due
		      FROM outbox_events o
		     WHERE (o.status = 'pending' OR (o.status = 'pending_fenced' AND o.topic = ANY($2)))
		       AND o.next_attempt_at <= now()
		       -- D-0177's CAUSAL half, as FR-048 D3 narrows it: the claim waits for an earlier event's
		       -- ATTEMPT, never for its backoff. A later incident_event is not handed out while an
		       -- earlier event of the same incident is pending (either waiting status) and either
		       -- CLAIMED AND NOT SETTLED (claim_token set: an attempt in flight, a worker that stopped)
		       -- or DUE (new, replayed, released, a backoff run out). So one batch never carries two
		       -- events of one incident, and while the earlier one is due two concurrent claims never
		       -- take a later one beside it: a row another session is claiming is still due in this
		       -- session's snapshot.
		       --
		       -- An earlier event in its backoff, one held and waiting (D5) and a DEAD one do not stop
		       -- the claim: FailOutbox and the held settling clear the token, and the order is kept for
		       -- each target at delivery (D1), where a target that never accepted the earlier event is
		       -- held until it does — or, for a dead one, until the replay.
		       --
		       -- status <> 'delivered' stays, redundant beside the IN list, so that the partial index
		       -- of migration 00087 serves the sub-query.
		       AND NOT EXISTS (
		           SELECT 1 FROM outbox_events pr
		            WHERE pr.topic = 'incident_event' AND o.topic = 'incident_event'
		              AND pr.status <> 'delivered'
		              AND pr.status IN ('pending', 'pending_fenced')
		              AND (pr.claim_token IS NOT NULL OR pr.next_attempt_at <= now())
		              AND pr.id <> o.id
		              AND pr.payload -> 'incident' ->> 'id' = o.payload -> 'incident' ->> 'id'
		              -- (sequence, created_at, id) as one order. A row written by a producer that
		              -- predates the sequence carries none, so every such row of an incident ties at
		              -- zero — and a tie is not a predecessor, which would release the whole legacy
		              -- backlog of one incident in a single batch. The tie-break makes those rows
		              -- ordered by when they were written, which is the only order they have.
		              AND (COALESCE((pr.payload ->> 'seq')::bigint, 0),
		                   pr.created_at, pr.id)
		                < (COALESCE((o.payload ->> 'seq')::bigint, 0),
		                   o.created_at, o.id))
		     ORDER BY o.next_attempt_at
		     FOR UPDATE SKIP LOCKED
		     LIMIT $1
		)
		UPDATE outbox_events e
		   SET attempts = e.attempts + 1,
		       next_attempt_at = now() + least(
		           interval '1 hour',
		           interval '10 seconds' * power(2, least(e.attempts, 12))),
		       claim_token = gen_random_uuid(),
		       updated_at = now()
		  FROM due
		 WHERE e.id = due.id
		 -- was_due is the ORIGINAL due time, captured before this statement rewrote it. Returning
		 -- the new next_attempt_at and sorting on that sorted the fresh LEASE instead: a row on its
		 -- second attempt earns a longer backoff than a first-attempt one, so the older retry came
		 -- back AFTER the newer event and the batch was delivered in the reverse of the order it was
		 -- owed in.
		 RETURNING e.id, e.topic, e.payload, e.attempts, e.claim_token, due.was_due, e.created_at,
		           e.next_attempt_at, now()`,
		limit, domain.FencedTopics())
	if err != nil {
		return nil, fmt.Errorf("store: claim outbox: %w", err)
	}
	defer rows.Close()
	var out []claimed
	for rows.Next() {
		var e domain.OutboxEvent
		var due time.Time
		if err := rows.Scan(&e.ID, &e.Topic, &e.Payload, &e.Attempts, &e.ClaimToken, &due, &e.CreatedAt,
			&e.LeaseUntil, &e.ClaimedAt); err != nil {
			return nil, fmt.Errorf("store: scan outbox: %w", err)
		}
		out = append(out, claimed{e, due})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate outbox: %w", err)
	}
	// `UPDATE … RETURNING` has no defined row order: the ORDER BY inside the sub-select decides which
	// rows are CLAIMED, not the sequence they come back in. Sorting here makes one claim deliver in
	// the order the rows became DUE, which is fairness and determinism — the oldest waiting work goes
	// first, and the same batch replays the same way.
	//
	// It is NOT what keeps an incident's lifecycle in order any more, and it never fully was. The
	// causal NOT EXISTS in the claim above will not release an event while an earlier event of the
	// same incident is due or claimed and not settled (FR-048 D3), so the two ends of one incident
	// cannot be in a batch together for this sort to get wrong (D-0177), and the order for each
	// target is kept at delivery (D1). The delivery-time sequence gate that used to be the other half
	// of the answer is DELETED: it compared against a sequence that could change while the call it
	// authorised was in flight, and it dropped openings nobody had received.
	sort.Slice(out, func(i, j int) bool {
		switch {
		case !out[i].due.Equal(out[j].due):
			return out[i].due.Before(out[j].due)
		case !out[i].CreatedAt.Equal(out[j].CreatedAt):
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		default:
			return out[i].ID < out[j].ID
		}
	})
	events := make([]domain.OutboxEvent, 0, len(out))
	for _, c := range out {
		events = append(events, c.OutboxEvent)
	}
	return events, nil
}

// claimed carries the due time the claim orders by first. It is not part of the domain event: the
// dispatcher has no business knowing when a row became due, only what to do with it. The second key,
// created_at, is the event's own (domain.OutboxEvent.CreatedAt).
type claimed struct {
	domain.OutboxEvent
	due time.Time
}

// ReleaseOutboxClaim gives a claim back UNATTEMPTED: the attempt it consumed is refunded and the row
// becomes due immediately.
//
// A claim takes up to `batchLimit` rows at once and increments every one's `attempts`, but the worker
// delivers them one at a time. A slow event at the front can leave the ones behind it past their
// lease before their turn comes — and returning without delivering, which is correct, used to leave
// the attempt spent. Enough of those in a row and an event dead-letters having NEVER been sent, which
// is the opposite of what a retry budget is for.
//
// Guarded by the claim token, so a row somebody else has already re-claimed is left alone: the CAS
// simply matches nothing, which is the right answer, because the new owner's attempt is not ours to
// refund.
func (s *Store) ReleaseOutboxClaim(ctx context.Context, id, claimToken string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		   SET attempts = greatest(attempts - 1, 0), next_attempt_at = now(),
		       claim_token = NULL, updated_at = now()
		 WHERE id = $1 AND claim_token = $2 AND status IN ('pending', 'pending_fenced')`,
		id, claimToken)
	if err != nil {
		return false, fmt.Errorf("store: release outbox claim: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkOutboxDelivered marks an event delivered (terminal success). The claimToken
// CAS ensures only the CURRENT claim owner can set the state: a stale worker whose
// lease expired (the row was re-claimed with a new token) updates zero rows and is
// silently ignored, so it can't overwrite the owner's result.
func (s *Store) MarkOutboxDelivered(ctx context.Context, id, claimToken string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE outbox_events SET status = 'delivered', last_error = '', updated_at = now()
		  WHERE id = $1 AND claim_token = $2`,
		id, claimToken)
	if err != nil {
		return false, fmt.Errorf("store: mark outbox delivered: %w", err)
	}
	// applied=false means the claim_token CAS matched nothing: another worker re-claimed
	// and owns this row now. The caller must not count it as this worker's delivery.
	return tag.RowsAffected() > 0, nil
}

// PurgeDeliveredOutbox deletes delivered outbox rows older than olderThan — housekeeping
// so the table doesn't grow without bound (delivered events are kept briefly for audit,
// then reclaimed). Dead-lettered rows are NEVER purged here (operators inspect/replay
// them). A non-positive olderThan falls back to 7 days. Returns rows deleted. Leader tick.
func (s *Store) PurgeDeliveredOutbox(ctx context.Context, olderThan time.Duration) (int, error) {
	secs := int(olderThan.Seconds())
	if secs <= 0 {
		secs = 7 * 24 * 3600
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM outbox_events WHERE status = 'delivered' AND updated_at < now() - make_interval(secs => $1)`,
		secs)
	if err != nil {
		return 0, fmt.Errorf("store: purge delivered outbox: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ListDeadOutbox returns dead-lettered events (delivery gave up after max
// attempts), newest failure first, for operator inspection. Each carries the number of its
// outbox_deliveries records (FR-045 §4.4); phone deliveries are not among them.
func (s *Store) ListDeadOutbox(ctx context.Context, limit int) ([]domain.OutboxEventView, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, topic, status, attempts, last_error, payload, created_at, updated_at,
		       (SELECT count(*) FROM outbox_deliveries d WHERE d.outbox_event_id = outbox_events.id)
		  FROM outbox_events
		 WHERE status = 'dead'
		 ORDER BY updated_at DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list dead outbox: %w", err)
	}
	defer rows.Close()
	var out []domain.OutboxEventView
	for rows.Next() {
		var e domain.OutboxEventView
		if err := rows.Scan(&e.ID, &e.Topic, &e.Status, &e.Attempts, &e.LastError, &e.Payload, &e.CreatedAt, &e.UpdatedAt,
			&e.DeliveredTargets); err != nil {
			return nil, fmt.Errorf("store: scan dead outbox: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate dead outbox: %w", err)
	}
	return out, nil
}

// ReplayDeadOutbox requeues a single dead event: it resets to pending with a
// cleared attempt count so the worker delivers it again. ErrNotFound if there is
// no dead event with that id.
//
// FR-048 D6: when that row is an incident_event whose payload names an incident — a non-empty
// `incident.id` — the same statement also requeues every other dead incident_event of that incident,
// so any row of the incident releases its whole dead chain and none is replayed ahead of the one that
// holds it (the claim takes the earliest first, D3; delivery keeps the order for each target, D1). A
// dead row of another topic, or an incident_event naming no incident, is replayed alone. "The same
// incident" is the claim's: equal `payload -> 'incident' ->> 'id'`.
//
// It returns how many rows it set pending — the named row and the rest of its chain — so that what
// the caller reports (the audit row) is what the replay did, not only the id it was given.
//
// It is bounded in time (D-0293): see inBoundedOutboxReplayTx. ErrOutboxReplayTimeout when a bound
// ended it, having changed no row.
//
// Its `outbox.replay` audit row (instance-level) is written in its transaction, naming the actor and
// what the replay did (iter-0232 round 7, step 13). A replay that finds no dead event writes nothing.
func (s *Store) ReplayDeadOutbox(ctx context.Context, id string, actor AuditActor) (int, error) {
	if err := actor.valid(); err != nil {
		return 0, err
	}
	var n int64
	err := s.inBoundedOutboxReplayTx(ctx, "replay dead outbox", func(tctx context.Context, tx pgx.Tx) (err error) {
		if n, err = s.replayDeadOutboxTx(tctx, tx, id, actor); err != nil || n == 0 {
			return err
		}
		return insertAuditTx(tctx, tx, "", actor, "outbox.replay", OutboxReplayAuditTarget(id, int(n)))
	})
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, ErrNotFound
	}
	return int(n), nil
}

// replayDeadOutboxTx is ReplayDeadOutbox's work inside tx: the replay lock, then the one statement.
// It returns the number of rows set pending.
func (s *Store) replayDeadOutboxTx(ctx context.Context, tx pgx.Tx, id string, actor AuditActor) (int64, error) {
	if err := s.lockOutboxReplay(ctx, tx, false); err != nil {
		return 0, fmt.Errorf("store: replay dead outbox: %w", err)
	}
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return 0, err
	}
	// The claimable class is restored from the IMMUTABLE fenced column — a fenced
	// row replays as 'pending_fenced', never legacy 'pending' (the demotion CHECK
	// would reject that anyway; this is the write that stays inside the contract).
	//
	// `chain` is the named row's incident, only when the named row is a dead incident_event naming
	// one; otherwise it is empty and `e.id = $1` alone can match. The named row is matched in every
	// case, so ErrNotFound still means exactly "no dead event with that id".
	tag, err := tx.Exec(ctx, `
		WITH chain AS (
		    SELECT n.payload -> 'incident' ->> 'id' AS incident_id
		      FROM outbox_events n
		     WHERE n.id = $1 AND n.status = 'dead' AND n.topic = 'incident_event'
		       AND COALESCE(n.payload -> 'incident' ->> 'id', '') <> ''
		)
		UPDATE outbox_events e
		   SET status = CASE WHEN fenced THEN 'pending_fenced' ELSE 'pending' END,
		       attempts = 0, next_attempt_at = now(), last_error = '', updated_at = now()
		 WHERE e.status = 'dead'
		   AND (e.id = $1
		        OR (e.topic = 'incident_event'
		            AND e.payload -> 'incident' ->> 'id' = (SELECT incident_id FROM chain)))`, id)
	if err != nil {
		return 0, fmt.Errorf("store: replay dead outbox: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReplayAllDeadOutbox requeues every dead event and returns how many were reset.
//
// It takes the replay lock first, as ReplayDeadOutbox does (FR-048 D5/D6), so an event a held
// settling is parking dead right now is in the set this replay releases.
//
// It is bounded in time as ReplayDeadOutbox is (D-0293): see inBoundedOutboxReplayTx.
//
// Its `outbox.replay_all` audit row (instance-level) is written in its transaction, naming the actor
// and the count, zero included (iter-0232 round 7, step 13).
func (s *Store) ReplayAllDeadOutbox(ctx context.Context, actor AuditActor) (int, error) {
	if err := actor.valid(); err != nil {
		return 0, err
	}
	var n int64
	err := s.inBoundedOutboxReplayTx(ctx, "replay all dead outbox", func(tctx context.Context, tx pgx.Tx) (err error) {
		if n, err = s.replayAllDeadOutboxTx(tctx, tx, actor); err != nil {
			return err
		}
		return insertAuditTx(tctx, tx, "", actor, "outbox.replay_all", OutboxReplayAllAuditTarget(int(n)))
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// replayAllDeadOutboxTx is ReplayAllDeadOutbox's work inside tx: the replay lock, then the statement.
func (s *Store) replayAllDeadOutboxTx(ctx context.Context, tx pgx.Tx, actor AuditActor) (int64, error) {
	if err := s.lockOutboxReplay(ctx, tx, false); err != nil {
		return 0, fmt.Errorf("store: replay all dead outbox: %w", err)
	}
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return 0, err
	}
	// Same class restoration as ReplayDeadOutbox, for every dead row at once.
	tag, err := tx.Exec(ctx, `
		UPDATE outbox_events
		   SET status = CASE WHEN fenced THEN 'pending_fenced' ELSE 'pending' END,
		       attempts = 0, next_attempt_at = now(), last_error = '', updated_at = now()
		 WHERE status = 'dead'`)
	if err != nil {
		return 0, fmt.Errorf("store: replay all dead outbox: %w", err)
	}
	return tag.RowsAffected(), nil
}

// FailOutbox records a failed delivery attempt. The row stays pending (it becomes
// due again at its leased next_attempt_at) until attempts reaches maxAttempts, at
// which point it is parked as dead for operator inspection. attempts was already
// incremented by ClaimDueOutbox.
//
// The claim token is cleared (FR-048 D3): a row that failed and waits for its backoff must not look
// like one being delivered now, or it would stop the claim of its incident's later events for the
// whole backoff. A stale worker's settling with the old token still matches nothing.
func (s *Store) FailOutbox(ctx context.Context, id, claimToken, lastErr string, maxAttempts int) (bool, error) {
	// Same claimToken CAS as MarkOutboxDelivered: a stale worker's failure must not
	// regress a row another worker already delivered (or re-claimed).
	tag, err := s.pool.Exec(ctx,
		`UPDATE outbox_events
		    SET status = CASE WHEN attempts >= $4 THEN 'dead'
		                      WHEN fenced THEN 'pending_fenced'
		                      ELSE 'pending' END,
		        last_error = $3,
		        claim_token = NULL,
		        updated_at = now()
		  WHERE id = $1 AND claim_token = $2`,
		id, claimToken, lastErr, maxAttempts)
	if err != nil {
		return false, fmt.Errorf("store: fail outbox: %w", err)
	}
	// applied=false → the CAS lost (row re-claimed elsewhere); don't count a dead-letter.
	return tag.RowsAffected() > 0, nil
}

// OutboxDeliveredTargets returns an event's outbox_deliveries records by kind (FR-045 §4.2): the text
// targets recorded as having accepted it. An event without records — or without a row — reads as a
// non-nil empty set. One read by the primary key's first column.
func (s *Store) OutboxDeliveredTargets(ctx context.Context, eventID string) (domain.DeliveredTargets, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT target_kind, target_key FROM outbox_deliveries WHERE outbox_event_id = $1`, eventID)
	if err != nil {
		return nil, fmt.Errorf("store: outbox delivered targets: %w", err)
	}
	defer rows.Close()
	out := domain.DeliveredTargets{}
	for rows.Next() {
		var kind, key string
		if err := rows.Scan(&kind, &key); err != nil {
			return nil, fmt.Errorf("store: scan outbox delivered target: %w", err)
		}
		out.Add(domain.DeliveryTargetKind(kind), key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate outbox delivered targets: %w", err)
	}
	return out, nil
}

// RecordOutboxDelivery records that a text target accepted an event (FR-045 §4.2): one INSERT … ON
// CONFLICT DO NOTHING, outside any transaction, so a second record of the same target is a no-op. It
// takes outbox_events(id) FOR KEY SHARE through the foreign key and reads no tenant row, so the lock
// order of lock_order.go is not involved (§4.1).
//
// An event row that no longer exists — purged while its attempt was still sending — is not an error:
// ON CONFLICT does not cover a foreign-key violation, so 23503 on outbox_deliveries_event_fkey is
// answered nil here. Every other error is returned.
func (s *Store) RecordOutboxDelivery(ctx context.Context, eventID string, kind domain.DeliveryTargetKind, key string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO outbox_deliveries (outbox_event_id, target_kind, target_key) VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`, eventID, string(kind), key)
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "outbox_deliveries_event_fkey" {
		return nil
	}
	return fmt.Errorf("store: record outbox delivery: %w", err)
}

// OutboxIncidentOrder is FR-048 D8's read, taken immediately before an incident_event's fan-out:
// the event's own records and, for every earlier unfinished incident_event of the same incident in D1's
// order `(COALESCE(seq, 0), created_at, id)`, its id, status, created_at, payload and records.
//
// ONE statement, so one snapshot: the event's row and the earlier rows are a UNION ALL, and the
// records are LEFT JOINed to it, so an event without earlier events and an earlier event without
// records both come back. "Unfinished" is `status <> 'delivered'` — pending in either class, or dead —
// which is also the partial index of 00087; "the same incident" is the claim's, equal
// `payload -> 'incident' ->> 'id'`; `seq` lives only in the payload (`payload ->> 'seq'`), 0 when it
// carries none. An event that is not an incident_event reads its own records and nothing earlier; an
// event without a row reads as empty sets.
func (s *Store) OutboxIncidentOrder(ctx context.Context, eventID string) (domain.IncidentOrderRead, error) {
	rows, err := s.pool.Query(ctx, `
		WITH me AS (
		    SELECT id, topic, payload -> 'incident' ->> 'id' AS incident_id,
		           COALESCE((payload ->> 'seq')::bigint, 0) AS seq, created_at
		      FROM outbox_events
		     WHERE id = $1
		), events AS (
		    SELECT true AS own, me.id, ''::text AS status, me.created_at, NULL::jsonb AS payload,
		           me.seq
		      FROM me
		    UNION ALL
		    SELECT false, pr.id, pr.status, pr.created_at, pr.payload,
		           COALESCE((pr.payload ->> 'seq')::bigint, 0)
		      FROM me
		      JOIN outbox_events pr
		        ON pr.topic = 'incident_event' AND me.topic = 'incident_event'
		       AND pr.status <> 'delivered'
		       AND pr.id <> me.id
		       AND pr.payload -> 'incident' ->> 'id' = me.incident_id
		       AND (COALESCE((pr.payload ->> 'seq')::bigint, 0), pr.created_at, pr.id)
		         < (me.seq, me.created_at, me.id)
		)
		SELECT ev.own, ev.id::text, ev.status, ev.created_at, ev.payload, ev.seq, d.target_kind, d.target_key
		  FROM events ev
		  LEFT JOIN outbox_deliveries d ON d.outbox_event_id = ev.id
		 ORDER BY ev.own DESC, ev.seq, ev.created_at, ev.id`, eventID)
	if err != nil {
		return domain.IncidentOrderRead{}, fmt.Errorf("store: outbox incident order: %w", err)
	}
	defer rows.Close()
	out := domain.IncidentOrderRead{Own: domain.DeliveredTargets{}}
	for rows.Next() {
		var (
			own       bool
			id        string
			status    string
			createdAt time.Time
			payload   []byte
			seq       int64
			kind, key *string
		)
		if err := rows.Scan(&own, &id, &status, &createdAt, &payload, &seq, &kind, &key); err != nil {
			return domain.IncidentOrderRead{}, fmt.Errorf("store: scan outbox incident order: %w", err)
		}
		recs := out.Own
		if !own {
			// Rows of one earlier event are adjacent: the ORDER BY's keys end in its id.
			if n := len(out.Earlier); n == 0 || out.Earlier[n-1].ID != id {
				out.Earlier = append(out.Earlier, domain.EarlierIncidentEvent{
					ID: id, Status: status, CreatedAt: createdAt, Seq: seq, Payload: payload,
					Delivered: domain.DeliveredTargets{},
				})
			}
			recs = out.Earlier[len(out.Earlier)-1].Delivered
		}
		if kind != nil && key != nil {
			recs.Add(domain.DeliveryTargetKind(*kind), *key)
		}
	}
	if err := rows.Err(); err != nil {
		return domain.IncidentOrderRead{}, fmt.Errorf("store: iterate outbox incident order: %w", err)
	}
	return out, nil
}

// SettleHeldOutbox is FR-048 D5's settling of an attempt that failed nowhere and held targets: the
// claim of event id, guarded by claimToken, given the number of targets held and the ids of the
// holding events (the earlier unfinished events that held at least one target).
//
// ONE statement, deciding by the holding events' state at that moment, not at the read: it gives the
// attempt back (`attempts - 1`), clears the token, keeps the status's class, and
//   - at least one holding event pending (either class): HeldWaiting — stays pending, due five seconds
//     after the latest of now() and the earliest backoff end among the pending holding events, where a
//     claimed and not settled one counts as now() (its next_attempt_at is a lease, not a backoff);
//   - none pending, at least one dead: HeldDead — parked dead at once;
//   - every one delivered, or gone: HeldReleased — stays pending, due at once, last_error empty.
//
// The id named in the sentence is the earliest, by D1's order, of the holding events whose status is
// not 'delivered' at the settling (for HeldDead, the earliest dead one), with its payload `seq`, 0 when
// it carries none. A token that no longer matches changes nothing and answers HeldClaimLost.
func (s *Store) SettleHeldOutbox(ctx context.Context, id, claimToken string, heldTargets int, holdingIDs []string) (domain.HeldSettlement, error) {
	tx, err := s.pool.BeginTx(ctx, outboxReplayTxOptions)
	if err != nil {
		return domain.HeldSettlement{}, fmt.Errorf("store: settle held outbox: begin: %w", err)
	}
	defer rollbackDetached(ctx, tx)
	out, err := s.settleHeldOutboxTx(ctx, tx, id, claimToken, heldTargets, holdingIDs)
	if err != nil {
		return domain.HeldSettlement{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.HeldSettlement{}, fmt.Errorf("store: settle held outbox: commit: %w", err)
	}
	return out, nil
}

// settleHeldOutboxTx is SettleHeldOutbox's work inside tx: the replay lock, shared, then the one
// statement that settles.
func (s *Store) settleHeldOutboxTx(ctx context.Context, tx pgx.Tx, id, claimToken string, heldTargets int, holdingIDs []string) (domain.HeldSettlement, error) {
	if err := s.lockOutboxReplay(ctx, tx, true); err != nil {
		return domain.HeldSettlement{}, fmt.Errorf("store: settle held outbox: %w", err)
	}
	if holdingIDs == nil {
		holdingIDs = []string{}
	}
	var (
		out     domain.HeldSettlement
		outcome string
		named   *string
		seq     *int64
	)
	err := tx.QueryRow(ctx, `
		WITH holding AS (
		    SELECT h.id, h.status, h.claim_token, h.next_attempt_at, h.created_at,
		           COALESCE((h.payload ->> 'seq')::bigint, 0) AS seq
		      FROM outbox_events h
		     WHERE h.id = ANY($4::uuid[]) AND h.status <> 'delivered'
		), verdict AS (
		    SELECT EXISTS (SELECT 1 FROM holding WHERE status IN ('pending', 'pending_fenced')) AS any_pending,
		           EXISTS (SELECT 1 FROM holding WHERE status = 'dead') AS any_dead,
		           (SELECT min(CASE WHEN claim_token IS NOT NULL THEN now() ELSE next_attempt_at END)
		              FROM holding WHERE status IN ('pending', 'pending_fenced')) AS earliest_end
		), named AS (
		    SELECT id, seq FROM holding ORDER BY seq, created_at, id LIMIT 1
		), decided AS (
		    SELECT v.any_pending, v.any_dead, v.earliest_end, n.id AS named_id, n.seq AS named_seq,
		           CASE WHEN v.any_pending THEN 'held' WHEN v.any_dead THEN 'dead' ELSE 'released' END AS outcome
		      FROM verdict v LEFT JOIN named n ON true
		)
		UPDATE outbox_events e
		   SET attempts = greatest(e.attempts - 1, 0),
		       claim_token = NULL,
		       status = CASE WHEN d.outcome = 'dead' THEN 'dead' ELSE e.status END,
		       next_attempt_at = CASE d.outcome
		                             WHEN 'held' THEN greatest(now(), d.earliest_end) + interval '5 seconds'
		                             WHEN 'released' THEN now()
		                             ELSE e.next_attempt_at END,
		       last_error = CASE d.outcome
		                        WHEN 'held' THEN format('held: targets waiting: %s; earliest event holding them: %s (seq %s)',
		                                                $3::int, d.named_id, d.named_seq)
		                        WHEN 'dead' THEN format('held: targets waiting: %s; dead event holding them: %s (seq %s) — replay it',
		                                                $3::int, d.named_id, d.named_seq)
		                        ELSE '' END,
		       updated_at = now()
		  FROM decided d
		 WHERE e.id = $1 AND e.claim_token = $2 AND e.status IN ('pending', 'pending_fenced')
		 RETURNING d.outcome, e.attempts, e.last_error,
		           CASE WHEN d.outcome = 'released' THEN NULL ELSE d.named_id::text END,
		           CASE WHEN d.outcome = 'released' THEN NULL ELSE d.named_seq END`,
		id, claimToken, heldTargets, holdingIDs).Scan(&outcome, &out.Attempts, &out.LastError, &named, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.HeldSettlement{Outcome: domain.HeldClaimLost}, nil
	}
	if err != nil {
		return domain.HeldSettlement{}, fmt.Errorf("store: settle held outbox: %w", err)
	}
	out.Outcome = domain.HeldOutcome(outcome)
	if named != nil {
		out.HoldingEvent = *named
	}
	if seq != nil {
		out.HoldingSeq = *seq
	}
	return out, nil
}

// outboxReplayLockKey is the advisory-lock key that serialises a replay of dead outbox events against
// a held settling (FR-048 D5/D6): slot 5 of the "cerbix" + slot namespace (slot 1 scheduler
// leadership, 2 migrations, 3 gate maintenance, 4 audit retention). One fixed key for the whole
// outbox, taken per transaction; TestTheOutboxReplayLockKeyIsItsOwnSlot keeps it distinct.
const outboxReplayLockKey int64 = 0x6365726269780005

// ErrOutboxReplayTimeout says a replay of dead outbox events was ended by its time bound (D-0293): it
// could not take the replay lock or a row lock within outboxReplayLockTimeout, a statement ran past
// outboxReplayStatementTimeout, or the client net outboxReplayClientNet ran out. The transaction was
// rolled back — the replay lock is transaction-scoped and went with it — and no row changed.
var ErrOutboxReplayTimeout = errors.New("store: the outbox replay timed out")

// The bounds of a replay of dead outbox events (FR-048, D-0293). Package variables only so tests can
// shorten them; production is 5 s, 15 s and 25 s.
//
// The limit chosen: inside the replay's transaction, BEFORE the replay lock is asked for,
// `SET LOCAL lock_timeout = '5s'` and `SET LOCAL statement_timeout = '15s'`; the server speaks first.
// A held settling holds the replay lock shared for one short transaction (milliseconds), so 5 s of
// waiting for that lock, or for a row lock, means something is stuck, and the operator is better
// served by a prompt "try again" than by a request that hangs — the HTTP server deliberately has no
// WriteTimeout (internal/httpsrv/server.go), so nothing else would end it. 15 s covers updating the
// whole dead-letter list in one statement. The client-side net is 25 s, longer than 5 s + 15 s, so the
// server's error always arrives first: when the client cancel wins, pgx closes the connection (the
// D-0159 reasoning in deadlinetx.go's header).
var (
	outboxReplayLockTimeout      = 5 * time.Second
	outboxReplayStatementTimeout = 15 * time.Second
	outboxReplayClientNet        = 25 * time.Second
)

// outboxReplayBeforeCommit is a test seam, nil in production: called with the replay's transaction
// after its statement and before its commit.
var outboxReplayBeforeCommit func(ctx context.Context, tx pgx.Tx)

// inBoundedOutboxReplayTx runs fn — a replay's lock and statement — in one READ COMMITTED transaction
// bounded as the variables above say. The SET LOCALs come before fn takes the replay lock; SET takes no
// snapshot, so lockOutboxReplay's reasoning (each statement's snapshot after the lock) is unchanged.
//
// A bound that ends it — lock_timeout (55P03), statement_timeout (57014) or the client net — answers
// ErrOutboxReplayTimeout. A caller whose context has ended gets its own error, never the sentinel, and
// no commit is sent for it: the context check before the commit closes the window BEFORE the commit,
// so a replay whose request is gone by then changes no row. The replay's audit row is one of fn's
// statements (iter-0232 round 7, step 13): the replay and its row commit together or not at all, and
// the row's insert is bounded like the replay's statement. The rollback runs on a context of its own
// (rollbackDetached), so it is sent even then.
func (s *Store) inBoundedOutboxReplayTx(ctx context.Context, op string, fn func(context.Context, pgx.Tx) error) error {
	tctx, cancel := context.WithTimeout(ctx, outboxReplayClientNet)
	defer cancel()
	tx, err := beginTxUnder(tctx, s.pool, outboxReplayTxOptions)
	if err != nil {
		return outboxReplayTimeoutOr(ctx, tctx, fmt.Errorf("store: %s: begin: %w", op, err))
	}
	defer rollbackDetached(ctx, tx)
	if _, err := tx.Exec(tctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'; SET LOCAL statement_timeout = '%dms'`,
		outboxReplayLockTimeout.Milliseconds(), outboxReplayStatementTimeout.Milliseconds())); err != nil {
		return outboxReplayTimeoutOr(ctx, tctx, fmt.Errorf("store: %s: bounds: %w", op, err))
	}
	if err := fn(tctx, tx); err != nil {
		return outboxReplayTimeoutOr(ctx, tctx, err)
	}
	if outboxReplayBeforeCommit != nil {
		outboxReplayBeforeCommit(tctx, tx)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	if err := tx.Commit(tctx); err != nil {
		return outboxReplayTimeoutOr(ctx, tctx, fmt.Errorf("store: %s: commit: %w", op, err))
	}
	return nil
}

// outboxReplayTimeoutOr wraps err in ErrOutboxReplayTimeout when a replay bound ended the work: the
// server's lock or statement bound, or the client net (tctx over while the caller's ctx lives). A
// caller's ended context is the caller's error, returned as it is.
func outboxReplayTimeoutOr(ctx, tctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	if code := pgErrCode(err); code == "55P03" || code == "57014" || tctx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrOutboxReplayTimeout, err)
	}
	return err
}

// rollbackDetached rolls tx back on a context independent of ctx's cancellation and bounded by one
// second, so the rollback is sent even when the caller's context is gone (the pattern of the gate
// maintenance pass). After a commit it is a no-op (pgx.ErrTxClosed, ignored); a deferred rollback has
// no one to report any other failure to, and a failed one makes pgx close the connection, which ends
// the session and its transaction with it.
func rollbackDetached(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(rctx)
}

// outboxReplayTxOptions begins every transaction that takes the outbox replay lock: READ COMMITTED,
// whatever the session's default, so each statement's snapshot is taken after the lock is granted
// (see lockOutboxReplay).
var outboxReplayTxOptions = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// lockOutboxReplay takes the outbox replay lock for the rest of tx: shared for a held settling,
// exclusive for a replay.
//
// Why it exists. A held settling decides by the holding events' state in its statement's snapshot,
// and a replay releases the dead rows in ITS statement's snapshot. Without an order between them, a
// replay that commits after a settling's snapshot was taken — but before the settling commits — sees
// the held event still pending and does not release it, while the settling sees the holding event
// still dead and parks the held event dead naming it. The holding event is then pending again and the
// held event is stranded dead behind it, its sentence naming an id that is no longer dead: exactly
// what D6's "any row of the incident releases all of them" says cannot happen. A row lock on the
// holding events does not close it, because the replay's snapshot can still miss a row a settling is
// parking dead.
//
// With the lock taken BEFORE the statement in the same READ COMMITTED transaction, each statement's
// snapshot is taken after the other side committed: a settling waits for a replay in flight and then
// sees the holding event pending (held, not dead); a replay waits for settlings in flight and then
// sees the event they parked dead and releases it with the chain. Settlings share the lock and never
// wait for one another; a replay is an operator's action and rare. Nothing else takes this key, so it
// adds no lock-order edge: a replay acquires row locks only after it, a settling only the event's.
//
// READ COMMITTED is pinned, not assumed: every transaction that takes this lock begins with
// outboxReplayTxOptions. Under REPEATABLE READ — a server's or a database's
// `default_transaction_isolation` can make it every transaction's level — the snapshot is the
// transaction's first statement's, which is the lock statement itself, taken BEFORE the wait; the
// statement after the lock would then decide by the state from before the other side committed, and
// the strand above reopens (TestTheReplayLockHoldsUnderARepeatableReadDefault).
func (s *Store) lockOutboxReplay(ctx context.Context, tx pgx.Tx, shared bool) error {
	q := `SELECT pg_advisory_xact_lock($1)`
	if shared {
		q = `SELECT pg_advisory_xact_lock_shared($1)`
	}
	if _, err := tx.Exec(ctx, q, s.lockKeys.outboxReplay); err != nil {
		return fmt.Errorf("outbox replay lock: %w", err)
	}
	return nil
}
