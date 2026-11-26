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
		       -- D-0177's CAUSAL half, and the only durable half there is. A successor is not handed
		       -- out while an EARLIER event of the same incident is undelivered, so one batch cannot
		       -- carry both ends of a lifecycle and two workers cannot race them. A CLAIMED row is
		       -- not a delivered one, so a claim in flight keeps blocking until it succeeds.
		       --
		       -- A DEAD predecessor blocks too, deliberately: releasing past it delivers a resolution
		       -- whose opening was parked for an operator, an ending to an announcement nobody
		       -- received. The stream waits for the replay, and the dead row is already the thing an
		       -- operator looks at.
		       AND NOT EXISTS (
		           SELECT 1 FROM outbox_events pr
		            WHERE pr.topic = 'incident_event' AND o.topic = 'incident_event'
		              AND pr.status <> 'delivered'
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
	// same incident is undelivered, so the two ends of one incident cannot be in a batch together for
	// this sort to get wrong (D-0177). The delivery-time sequence gate that used to be the other half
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
func (s *Store) ReplayDeadOutbox(ctx context.Context, id string) error {
	// The claimable class is restored from the IMMUTABLE fenced column — a fenced
	// row replays as 'pending_fenced', never legacy 'pending' (the demotion CHECK
	// would reject that anyway; this is the write that stays inside the contract).
	tag, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		   SET status = CASE WHEN fenced THEN 'pending_fenced' ELSE 'pending' END,
		       attempts = 0, next_attempt_at = now(), last_error = '', updated_at = now()
		 WHERE id = $1 AND status = 'dead'`, id)
	if err != nil {
		return fmt.Errorf("store: replay dead outbox: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ReplayAllDeadOutbox requeues every dead event and returns how many were reset.
func (s *Store) ReplayAllDeadOutbox(ctx context.Context) (int, error) {
	// Same class restoration as ReplayDeadOutbox, for every dead row at once.
	tag, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		   SET status = CASE WHEN fenced THEN 'pending_fenced' ELSE 'pending' END,
		       attempts = 0, next_attempt_at = now(), last_error = '', updated_at = now()
		 WHERE status = 'dead'`)
	if err != nil {
		return 0, fmt.Errorf("store: replay all dead outbox: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// FailOutbox records a failed delivery attempt. The row stays pending (it becomes
// due again at its leased next_attempt_at) until attempts reaches maxAttempts, at
// which point it is parked as dead for operator inspection. attempts was already
// incremented by ClaimDueOutbox.
func (s *Store) FailOutbox(ctx context.Context, id, claimToken, lastErr string, maxAttempts int) (bool, error) {
	// Same claimToken CAS as MarkOutboxDelivered: a stale worker's failure must not
	// regress a row another worker already delivered (or re-claimed).
	tag, err := s.pool.Exec(ctx,
		`UPDATE outbox_events
		    SET status = CASE WHEN attempts >= $4 THEN 'dead'
		                      WHEN fenced THEN 'pending_fenced'
		                      ELSE 'pending' END,
		        last_error = $3,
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
