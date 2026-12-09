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

// Durable repair ranges (func-service-reliability §10.8).
//
// Work is a SET OF RANGES, not "the current job". The distinction is what keeps a newer
// epoch from stranding buckets an older one was still filling: a newer epoch queues its own
// disjoint range and never cancels unfinished historical work, because cancelling it would
// leave buckets no later job is scoped to fill and the contiguity watermark would stall at
// that hole permanently.
//
// `NOTIFY` is only a wake hint. Everything that decides what still needs doing lives in the
// table, so a missed notification costs latency and never correctness.

// RepairReason records why a range exists. It is diagnostic, but ranges only coalesce with
// others of the SAME reason — merging them would erase the origin story of work that is
// about to change a number someone will ask about.
type RepairReason string

const (
	ReasonDeclaration RepairReason = "declaration"
	ReasonEpoch       RepairReason = "epoch"
	ReasonLateData    RepairReason = "late_data"
	ReasonMaintenance RepairReason = "maintenance"
	ReasonAdmin       RepairReason = "admin"
	ReasonBackfill    RepairReason = "backfill"
)

// RepairRange is one unit of durable work.
type RepairRange struct {
	ID         string
	ServiceID  string
	ProjectID  string
	From, To   time.Time
	Reason     RepairReason
	Cursor     time.Time
	Generation int64
	Attempts   int
	// State and LastError are read-surface fields: a range still being computed must show as
	// work in progress rather than as missing data.
	State     string
	LastError string
}

// ErrRangeSuperseded is returned when a batch finds the world moved under it.
var ErrRangeSuperseded = errors.New("store: repair range superseded")

// dbConn is the shape a pool, a single connection and a leader session's fencedDB satisfy. Repair
// work is written against it rather than against the pool, because the leader must run its batches
// FENCED (FR-049): on a session's fencedDB every transaction begins through the session's fenced
// opening (beginEnvelope), whose fence statement refuses a deposed leader's epoch, so a deposed
// leader cannot commit behind its successor. A pooled write has no such property — it would commit
// happily after another node had already taken over.
type dbConn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// EnqueueRepairRange records work over [from, to), coalescing with pending ranges of the
// same service and reason.
//
// Coalescing preserves the UNION exactly: the merged row spans the outermost bounds of
// everything it absorbed. A running range is never absorbed — it carries a cursor, and
// widening it under a worker would either replay finished buckets or skip unfinished ones.
func (s *Store) EnqueueRepairRange(ctx context.Context, projectID, serviceID string, from, to time.Time, reason RepairReason) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin enqueue range: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The tenant first (lock_order.go): the absorbed pending ranges are deleted before the new range's
	// foreign key key-shares the service, and a deletion of the project or the organization holds the
	// service before its cascade reaches those ranges (they are the service's children). Only this
	// operator's door takes it: ingest queues its correction inside its own write (enqueueRepairRangeTx)
	// and takes no new lock (owner's decision on hot paths, iter-0220).
	if err := keyShareTenantTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := enqueueRepairRangeTx(ctx, tx, projectID, serviceID, from, to, reason, ""); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// enqueueRepairRangeTx is the body, so a caller already inside a transaction — ingest
// discovering late data behind the watermark — can queue the correction atomically with the
// write that made it necessary. A late heartbeat committed without its repair is a sealed
// number that is now wrong and has nothing scheduled to fix it.
//
// originID scopes the work to the row that asked for it, and is empty for work nobody in the
// declaration axis owns.
func enqueueRepairRangeTx(
	ctx context.Context, tx pgx.Tx, projectID, serviceID string,
	from, to time.Time, reason RepairReason, originID string,
) error {
	if !to.After(from) {
		return fmt.Errorf("store: repair range end %s is not after start %s", to, from)
	}
	from = domain.FloorToBucket(from)
	to = domain.CeilToBucket(to)

	// Absorb every pending range of this reason that overlaps or abuts, and take the union.
	// The merged row keeps an origin ONLY when provenance is unambiguous: if any absorbed row
	// was required by a DIFFERENT origin (or by none), the union belongs to no single origin
	// and cancel-by-origin must not be able to discard the part someone else still requires —
	// §10.8 preserves the union exactly, and a union stamped with the latest origin would be
	// cancellable by that origin alone.
	var mergedFrom, mergedTo time.Time
	var absorbed int
	var distinctOrigins []string
	if err := tx.QueryRow(ctx,
		`SELECT LEAST(COALESCE(MIN(range_start), $3), $3), GREATEST(COALESCE(MAX(range_end), $4), $4),
		        count(*), COALESCE(array_agg(DISTINCT COALESCE(origin_id::text, '')), '{}')
		   FROM service_repair_ranges
		  WHERE service_id = $1 AND reason = $2 AND state = 'pending'
		    AND range_start <= $4 AND range_end >= $3`,
		serviceID, string(reason), from, to).Scan(&mergedFrom, &mergedTo, &absorbed, &distinctOrigins); err != nil {
		return fmt.Errorf("store: compute range union: %w", err)
	}
	mergedOrigin := originID
	if absorbed > 0 {
		for _, o := range distinctOrigins {
			if o != originID {
				mergedOrigin = ""
				break
			}
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM service_repair_ranges
		  WHERE service_id = $1 AND reason = $2 AND state = 'pending'
		    AND range_start <= $4 AND range_end >= $3`,
		serviceID, string(reason), from, to); err != nil {
		return fmt.Errorf("store: absorb pending ranges: %w", err)
	}

	var generation int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE((SELECT generation FROM project_maintenance_generation WHERE project_id=$1), 0)`,
		projectID).Scan(&generation); err != nil {
		return fmt.Errorf("store: read maintenance generation: %w", err)
	}
	var origin *string
	if mergedOrigin != "" {
		origin = &mergedOrigin
	}
	if _, err := tx.Exec(ctx,
		// lock-order: one service row, the range's; a caller that enqueues for several services (the ingest, a
		// maintenance mutation) takes them in ascending id order.
		`INSERT INTO service_repair_ranges
		   (service_id, project_id, range_start, range_end, reason, maintenance_generation, cursor_at, origin_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$3,$7)`,
		serviceID, projectID, mergedFrom, mergedTo, string(reason), generation, origin); err != nil {
		return fmt.Errorf("store: enqueue repair range: %w", err)
	}
	return nil
}

// ClaimRepairRange takes the next runnable range and marks it running.
//
// Ordering is `(next_attempt_at, service_id)` and the claim is `FOR UPDATE SKIP LOCKED`, so
// two leaders overlapping during a handover pick different rows rather than fighting over
// one — the same pattern the pull-job queue already uses.
func (s *Store) ClaimRepairRange(ctx context.Context) (RepairRange, bool, error) {
	return s.claimRepairRangeOn(ctx, s.pool)
}

func (s *Store) claimRepairRangeOn(ctx context.Context, db dbConn) (RepairRange, bool, error) {
	// No deadline known: bound by the lifecycle cap alone, so a table lock on the queue
	// cannot hold the caller's connection open-endedly.
	return s.claimRepairRangeBounded(ctx, db, time.Now().Add(lifecycleWriteBound))
}

// claimRepairRangeBounded is the claim under a caller deadline. SKIP LOCKED dodges row-lock
// waits and nothing else: an ACCESS EXCLUSIVE table lock — vacuum full, a migration, an
// operator's LOCK TABLE — parks the claim itself, and the claim used to run on the root
// context, before any envelope existed. On the leader path that parked statement sat on the
// advisory-lock connection while the scheduler's dispatch tick waited behind it.
//
// `claimBy` is ONE absolute instant fixed BEFORE BEGIN: min(caller deadline, now + cap). An
// earlier revision measured a duration first, ran BEGIN on the caller's root context, and
// only then minted time.Now().Add(remaining) — so a stalled BEGIN was unbounded AND whatever
// time it consumed was granted a second time to the statements after it.
//
// The cut lands AT the budget everywhere, and the tolerance only ever covers observing it.
// For the statements the SERVER cuts (bounds derived from the remainder to claimBy) and the
// client net sits one tolerance behind so the server always speaks first. BEGIN has no server
// bound to speak (the SET LOCALs come after it), so ITS net is at claimBy itself — a stalled
// BEGIN dies at the budget, not a tolerance past it, and the flat budget + tolerance
// assertion holds for this phase by the same arithmetic as every other.
func (s *Store) claimRepairRangeBounded(ctx context.Context, db dbConn, deadline time.Time) (RepairRange, bool, error) {
	claimBy := time.Now().Add(lifecycleWriteBound)
	if deadline.Before(claimBy) {
		claimBy = deadline
	}
	if time.Until(claimBy) <= 0 {
		// Past the deadline before the claim could start: a stall between the caller fixing the
		// deadline and this check. That is a refusal for the budget, in the shape every other one
		// has — never "nothing to claim", which callers read as an empty queue (RunServiceSlice
		// would go on to the forward pass with a repair backlog pending). iter-0229 F, D-0294.
		return RepairRange{}, false, fmt.Errorf("store: claim repair range: %w", errSliceBudget)
	}
	// On a leader session the opening is fenced (FR-049 D2): taking the work connection, the Begin
	// and the bounds run under claimBy itself, the fence statement a tolerance later.
	beginCtx, cancelBegin := context.WithDeadline(ctx, claimBy)
	tx, err := beginEnvelope(ctx, db, claimBy, 0, beginCtx)
	cancelBegin()
	if err != nil {
		return RepairRange{}, false, fmt.Errorf("store: begin claim: %w", err)
	}
	ctx, cancel := context.WithDeadline(ctx, claimBy.Add(schedulingTolerance))
	defer cancel()
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var r RepairRange
	var reason string
	// A claim takes a LEASE, and an expired lease is claimable by anyone.
	//
	// Without this, `state='running'` was a one-way door: the claim committed it, the claim
	// query looked only at `pending`, and a leader that lost its backend between claim and
	// release stranded the range forever — with it, the watermark hole it existed to fill.
	// The lease is what makes durable work actually durable rather than merely persisted.
	err = tx.QueryRow(ctx,
		`UPDATE service_repair_ranges
		    SET state = 'running', updated_at = now(), lease_expires_at = now() + $1::interval
		  WHERE id = (
		      SELECT id FROM service_repair_ranges
		       WHERE (state = 'pending' AND next_attempt_at <= now())
		          OR (state = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at < now())
		       ORDER BY next_attempt_at, service_id
		       FOR UPDATE SKIP LOCKED
		       LIMIT 1)
		  RETURNING id, service_id, project_id, range_start, range_end, reason,
		            COALESCE(cursor_at, range_start), maintenance_generation, attempts`,
		repairLease.String()).
		Scan(&r.ID, &r.ServiceID, &r.ProjectID, &r.From, &r.To, &reason, &r.Cursor, &r.Generation, &r.Attempts)
	if noRows(err) {
		return RepairRange{}, false, tx.Commit(ctx)
	}
	if err != nil {
		return RepairRange{}, false, fmt.Errorf("store: claim repair range: %w", err)
	}
	r.Reason = RepairReason(reason)
	return r, true, tx.Commit(ctx)
}

// RunRepairRange processes a claimed range until it finishes or the deadline arrives.
//
// The deadline is enforced CALLER-SIDE over the whole slice. `statement_timeout` bounds each
// STATEMENT, not a transaction, so a batch of four statements finishing just under it blows
// the slice four times over; the per-statement values are therefore re-derived from what is
// LEFT rather than set once.
//
// The batch size adapts. A fixed large batch under a tight deadline times out every slice
// and commits nothing — a livelock in which every individual bound is respected and progress
// is zero.
func (s *Store) RunRepairRange(ctx context.Context, r RepairRange, deadline time.Time) error {
	// Standalone entry, pool-based: no leader cadence rides on this connection, so lifecycle
	// writes may mint the cap even past the caller's deadline (see standaloneLifecycle).
	return s.runRepairRangeOn(ctx, s.pool, r, deadline, standaloneLifecycle)
}

func (s *Store) runRepairRangeOn(ctx context.Context, db dbConn, r RepairRange, deadline time.Time, policy lifecyclePolicy) error {
	// Every slice starts SMALL and grows (adaptRepairBatch doubles a batch that finished well
	// inside its target). What a batch costs is learned only inside a slice, and a slice that runs
	// out of budget rolls its batch back and leaves no record of the size that failed — so a slice
	// that OPENED with a batch too large to fit would fail identically on every retry, the cursor
	// never moving: §10.10's livelock with every bound respected (iter-0198 re-review). Starting
	// at one bucket guarantees progress whenever a single bucket fits what the slice has left.
	// It is a trade, not a free win: each batch pays a fixed persistence cost (generation re-read,
	// cursor write, commit), and a slice that would have afforded one large batch now spends
	// several small transactions growing to it — on a database where that fixed cost is high the
	// slice commits fewer buckets than a 60-bucket opening would have (iter-0198 re-review #4).
	batch := minRepairBatch
	// progressed records whether this slice has already committed a batch. A refusal AFTER that
	// met the slice's tail, not a fresh budget — the bucket in hand may well fit the next slice.
	progressed := false
	cursor := r.Cursor
	if cursor.Before(r.From) {
		cursor = r.From
	}

	for cursor.Before(r.To) {
		// Batches are budgeted to end lifecycleReserve BEFORE the slice deadline: the closing
		// lifecycle write is part of the slice and takes its time FROM the slice — a write
		// that minted its own time after the budget ran out put ~100ms on top of a spent
		// ~250ms, and §10.10 bounds the sum.
		remaining := time.Until(deadline) - lifecycleReserve
		if remaining <= 0 {
			if err := repairStopped(ctx); err != nil {
				return err
			}
			// Out of slice. The cursor is durable, so the next claim resumes rather than
			// restarts — that is the whole reason work is a table and not a goroutine.
			return s.releaseRepairRange(ctx, db, r.ID, cursor, r.Reason, nil, policy.writeDeadline(deadline))
		}

		end := cursor.Add(time.Duration(batch) * domain.CanonicalBucket)
		if end.After(r.To) {
			end = r.To
		}
		started := time.Now()
		err := s.runRepairBatch(ctx, db, r, cursor, end, remaining)
		if err == nil {
			spent := time.Since(started)
			batch = adaptRepairBatch(batch, spent, remaining)
			cursor = end
			progressed = true
			continue
		}
		// FR-049 D4, in this order. A lost leadership writes nothing more and outranks every other
		// answer: no closing record, no failure — the range's lease gives it to the successor.
		if errors.Is(err, ErrLeadershipLost) {
			return err
		}
		// A stop: the caller's context ended. The closing record would be sent on a context that
		// cannot carry it, so none is written; the range stays running for its lease, and the
		// answer wraps the context's error — never nil. Tested BEFORE the batch's error is
		// classified: the batch's client deadline is a budget refusal only while this context lives.
		if stop := repairStopped(ctx); stop != nil {
			return fmt.Errorf("%w (the batch answered: %v)", stop, err)
		}
		writeBy := policy.writeDeadline(deadline)
		switch {
		case errors.Is(err, errSliceBudget):
			// Refused BEFORE a statement: the envelope found no time left and sent nothing, so
			// nothing is known about the bucket. Released at the cursor already held, in every
			// state — the first batch of one bucket included — so the next slice resumes there.
			return s.releaseRepairRange(ctx, db, r.ID, cursor, r.Reason, nil, writeBy)
		case refusedInFlight(err) && (progressed || batch > minRepairBatch):
			// Refused IN FLIGHT — 57014, 55P03 or the batch's own client deadline. The server's
			// bounds are derived from the slice's REMAINDER (and inside a slice the lock bound is
			// that remainder too), so once this slice has committed work, or the batch has grown
			// past one bucket, the refusal means what was left ran out — the slice ending, not the
			// range failing; counting it would back the range off for up to five minutes after
			// every slice that made progress. Released the same way.
			return s.releaseRepairRange(ctx, db, r.ID, cursor, r.Reason, nil, writeBy)
		case errors.Is(err, ErrRangeSuperseded):
			// The declared inputs moved. Re-enqueue what is left rather than finishing on a
			// stale reading: two batches of one range must not commit under two different
			// "current" maintenance declarations. Released like a range out of budget, never an
			// error by itself.
			return s.releaseRepairRange(ctx, db, r.ID, cursor, r.Reason, err, writeBy)
		case errors.Is(err, ErrEvidenceGone):
			// TERMINAL, not a retry: the evidence is destroyed, and every retry would hit
			// the same wall while the range sat in the queue looking like progress-to-be.
			// The `error` state is the honest surface — the sealed facts stay as the record
			// of what was measured, and an operator can see WHY the range will not run.
			return s.markRepairRangeUnrecomputable(ctx, db, r.ID, cursor, r.Reason, err, writeBy)
		default:
			// Any other error — and a single bucket refused in flight in this call's FIRST batch,
			// still classified as the §10.10 fault. That is NOT proof the bucket had a full slice:
			// the claim and a short scheduler-cycle remainder can already have spent part of it, so a
			// healthy bucket can be counted here — a known limitation tracked as BUG-0198-R (D-0267).
			return s.failRepairRange(ctx, db, r, cursor, err, writeBy)
		}
	}
	if err := repairStopped(ctx); err != nil {
		return err
	}
	return s.completeRepairRange(ctx, db, r.ID, cursor, r.Reason, policy.writeDeadline(deadline))
}

// repairStopped is the stop of D4: the context the repair was called with has ended — cancelled or
// expired. Its answer wraps the context's own error.
func repairStopped(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("store: repair range stopped by its caller: %w", err)
	}
	return nil
}

// refusedInFlight is a batch refused for its budget IN FLIGHT (D4): SQLSTATE 57014 or 55P03 — tested
// with isStatementBudgetError — or the batch's own client deadline. The caller has already ruled out
// a stop, so a context deadline here is the batch's, not the caller's.
func refusedInFlight(err error) bool {
	return isStatementBudgetError(err) || errors.Is(err, context.DeadlineExceeded)
}

// errRepairRangeFailed marks a slice answer whose range the store failed — failRepairRange or
// markRepairRangeUnrecomputable changed its row. The answer still carries its cause, so the server's
// error stays readable in the chain; IsSliceBudgetRefusal answers false for it (D4).
var errRepairRangeFailed = errors.New("store: the repair range was failed")

// errRepairBatchFailed marks the answer of a closing record that could not be written after a batch
// that failed for a reason other than its budget: the answer carries the write's error under its
// prefix and the batch's, and IsSliceBudgetRefusal answers false for it (D4).
var errRepairBatchFailed = errors.New("store: the repair batch failed")

// repairMarked is a cause with a marker beside it in the chain. Its text is the cause's.
type repairMarked struct{ cause, marker error }

func (e *repairMarked) Error() string   { return e.cause.Error() }
func (e *repairMarked) Unwrap() []error { return []error{e.cause, e.marker} }

// closingRecordRefused is the answer of a failing batch's closing record — the failure or the
// unrecomputable mark — that could not be written (D4): the write's own error under the function's
// prefix, as today. After a batch whose reason is not its budget it also carries the batch's error
// and errRepairBatchFailed, so a real failure is never taken for a budget refusal. A lost leadership
// is answered alone.
func closingRecordRefused(prefix string, werr, cause error) error {
	if errors.Is(werr, ErrLeadershipLost) || refusedInFlight(cause) {
		return fmt.Errorf("%s: %w", prefix, werr)
	}
	return fmt.Errorf("%s: %w; the range was being closed for: %w: %w", prefix, werr, errRepairBatchFailed, cause)
}

// lifecycleReserve is the slice time the repair loop keeps back for its CLOSING lifecycle
// write — the range-level analogue of advanceCommitReserve inside a batch. Batches end this
// much before the slice deadline, so the release/complete/fail that follows them normally
// runs INSIDE the slice instead of being refused at its edge and left to the lease.
const lifecycleReserve = 40 * time.Millisecond

const (
	maxRepairBatch = 1440 // §10.10 `recompute_batch_buckets`
	minRepairBatch = 1
)

// adaptRepairBatch grows a batch that finished comfortably and shrinks one that did not,
// targeting roughly 60% of the time available.
func adaptRepairBatch(batch int, spent, budget time.Duration) int {
	target := budget * 3 / 5
	switch {
	case spent < target/2 && batch < maxRepairBatch:
		batch *= 2
	case spent > target && batch > minRepairBatch:
		batch /= 2
	}
	if batch > maxRepairBatch {
		batch = maxRepairBatch
	}
	if batch < minRepairBatch {
		batch = minRepairBatch
	}
	return batch
}

// runRepairBatch materializes one batch and advances the cursor in ONE transaction whose
// server-side timeouts are derived from what is left of the slice — as SET LOCAL, inside
// that transaction.
//
// TX-LOCAL is the load-bearing word. An earlier version set session-level timeouts, and on
// the leader path `db` WAS the lock-owning connection: the session then carried this batch's
// 250ms into everything that ran on it afterwards — the leadership Check, the advisory
// unlock, and potentially a pooled connection handed to the next caller while still holding the
// scheduler's lock. SET LOCAL dies with the transaction, so the session after the batch is
// the session before it — which is also what lets a leader's work connection go back to the pool
// (FR-049 D1). The values are re-derived from the REMAINING budget on every batch,
// per D-0159 — a bound set once at slice start would let the last batch inherit the first
// batch's generosity.
func (s *Store) runRepairBatch(ctx context.Context, db dbConn, r RepairRange, from, to time.Time, budget time.Duration) error {
	// The client context is a NET one scheduling tolerance behind the budget — never the
	// mechanism, because a client cancel that beats the server closes the connection (on the
	// leader path the work connection: a reconnect, never the leadership — FR-049). The mechanism
	// is deadlineTx:
	// the remainder is checked before EVERY statement and the server bounds are re-derived
	// as it shrinks, so a bound set once for the whole batch cannot let consecutive
	// statements accumulate past the slice (§10.10).
	deadline := time.Now().Add(budget)
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(schedulingTolerance))
	defer cancel()

	tx, err := beginEnvelope(ctx, db, deadline, advanceCommitReserve, ctx)
	if err != nil {
		return fmt.Errorf("store: begin repair batch: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The tenant before the buckets: a recomputed sealed bucket's audit row asks for the organization
	// (lock_order.go).
	if err := keyShareTenantTx(ctx, tx, r.ProjectID); err != nil {
		return err
	}
	current, err := maintenanceGenerationOn(ctx, tx, r.ProjectID)
	if err != nil {
		return err
	}
	if current != r.Generation {
		return ErrRangeSuperseded
	}

	if _, err := s.materializeRangeTx(ctx, tx, r.ProjectID, r.ServiceID, from, to, modeRecompute); err != nil {
		if errors.Is(err, errSliceBudget) {
			// Budget spent mid-batch: not a failure, a stop. The transaction rolls back —
			// including any half-bucket — and the caller releases the range at the cursor it
			// already held, so the next slice resumes exactly there.
			return errSliceBudget
		}
		return err
	}

	// Re-read the generation INSIDE the transaction, after the write. A mutation that landed
	// while this batch ran means the batch read one declaration and the world now has
	// another — and without this, two batches of one range could commit under two different
	// "current" maintenance declarations.
	// Persistence — the CAS re-check, the cursor and the lease — runs through the persist
	// envelope: reserve zero, per-statement remainder bounds, commit included. A fixed SET
	// across these statements bounded each one and none of their sum.
	persist := tx.persistPhase()
	var after int64
	if err := persist.QueryRow(ctx,
		`SELECT COALESCE((SELECT generation FROM project_maintenance_generation WHERE project_id=$1), 0)`,
		r.ProjectID).Scan(&after); err != nil {
		return fmt.Errorf("store: re-read maintenance generation: %w", err)
	}
	if after != r.Generation {
		return ErrRangeSuperseded
	}

	// The lease is extended in the SAME transaction as the cursor. A separate heartbeat
	// could renew a lease for work that then rolled back, which is a lease outliving the
	// progress it claims to protect.
	if _, err := persist.Exec(ctx,
		`UPDATE service_repair_ranges
		    SET cursor_at = $2, updated_at = now(), lease_expires_at = now() + $3::interval
		  WHERE id = $1`,
		r.ID, to, repairLease.String()); err != nil {
		return fmt.Errorf("store: advance cursor: %w", err)
	}
	return persist.Commit(ctx)
}

// repairLockTimeout caps a single lock wait inside a batch, on top of the slice remainder.
const repairLockTimeout = 3 * time.Second

// repairLease is how long a claim stays exclusive without progress. It has to exceed the
// longest a single batch can legitimately take — the slice budget plus one lock wait — or a
// live worker would have its own range stolen mid-batch; and it has to be short enough that
// a crashed leader's work resumes within a sub-tick or two rather than a maintenance window.
const repairLease = 60 * time.Second

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func maintenanceGenerationOn(ctx context.Context, q queryRower, projectID string) (int64, error) {
	var generation int64
	if err := q.QueryRow(ctx,
		`SELECT COALESCE((SELECT generation FROM project_maintenance_generation WHERE project_id=$1), 0)`,
		projectID).Scan(&generation); err != nil {
		return 0, fmt.Errorf("store: read maintenance generation: %w", err)
	}
	return generation, nil
}

// releaseRepairRange puts a range back as pending, keeping its cursor so the next claim
// continues rather than restarts.
func (s *Store) releaseRepairRange(ctx context.Context, db dbConn, id string, cursor time.Time, reason RepairReason, cause error, writeBy time.Time) error {
	note := ""
	if cause != nil {
		note = cause.Error()
	}
	// Bounded by the CALLER's deadline (policy-capped), and SAFE to miss: what recovers a
	// write the deadline refused is the LEASE — the range stays `running` until its lease
	// lapses and any claimer resumes it at the durable cursor. Unbounded, one table lock here
	// held the leader connection open-endedly; minting a fresh bound after the slice was
	// spent held the scheduler ~100ms past the cadence §10.10 promises it.
	rows, err := boundedLifecycleExec(ctx, db, writeBy,
		`UPDATE service_repair_ranges
		    SET state = 'pending', cursor_at = $2, last_error = $3,
		        maintenance_generation = COALESCE(
		            (SELECT generation FROM project_maintenance_generation p WHERE p.project_id = service_repair_ranges.project_id), 0),
		        updated_at = now()
		  WHERE id = $1`, id, cursor, note)
	if err != nil {
		return fmt.Errorf("store: release repair range: %w", err)
	}
	// rows == 0 means the range vanished under the claim (a cascade-deleted service): no
	// row changed, so no outcome durably happened, and none is counted.
	if rows > 0 {
		if errors.Is(cause, ErrRangeSuperseded) {
			s.recordRepairOutcome("superseded", string(reason))
		} else {
			s.recordRepairOutcome("released", string(reason))
		}
	}
	return nil
}

func (s *Store) completeRepairRange(ctx context.Context, db dbConn, id string, cursor time.Time, reason RepairReason, writeBy time.Time) error {
	rows, err := boundedLifecycleExec(ctx, db, writeBy,
		`UPDATE service_repair_ranges SET state = 'complete', cursor_at = $2, last_error = '', updated_at = now()
		  WHERE id = $1`, id, cursor)
	if err != nil {
		return fmt.Errorf("store: complete repair range: %w", err)
	}
	if rows > 0 {
		s.recordRepairOutcome("complete", string(reason))
	}
	return nil
}

// failRepairRange records an error and backs off. The backoff has a floor so a persistent
// fault cannot become a hot loop, and the range stays claimable rather than being dropped —
// a range nobody retries is a hole in a watermark defined by contiguity.
// markRepairRangeUnrecomputable parks a range whose evidence no longer exists. Unlike a
// failure it does not schedule a retry: retrying cannot bring deleted heartbeats back.
//
// Both answer, per D4: the cause marked errRepairRangeFailed when the write changed the row; the
// cause alone when it changed none (the range is gone with its service); and closingRecordRefused
// when the write itself failed.
func (s *Store) markRepairRangeUnrecomputable(ctx context.Context, db dbConn, id string, cursor time.Time, reason RepairReason, cause error, writeBy time.Time) error {
	rows, err := boundedLifecycleExec(ctx, db, writeBy,
		`UPDATE service_repair_ranges
		    SET state = 'error', cursor_at = $2, last_error = $3, updated_at = now()
		  WHERE id = $1`, id, cursor, cause.Error())
	if err != nil {
		return closingRecordRefused("store: mark range unrecomputable", err, cause)
	}
	if rows == 0 {
		return cause
	}
	s.recordRepairOutcome("unrecomputable", string(reason))
	return &repairMarked{cause: cause, marker: errRepairRangeFailed}
}

func (s *Store) failRepairRange(ctx context.Context, db dbConn, r RepairRange, cursor time.Time, cause error, writeBy time.Time) error {
	backoff := repairBackoff(r.Attempts + 1)
	rows, err := boundedLifecycleExec(ctx, db, writeBy,
		`UPDATE service_repair_ranges
		    SET state = 'pending', cursor_at = $2, attempts = attempts + 1,
		        next_attempt_at = now() + $3::interval, last_error = $4, updated_at = now()
		  WHERE id = $1`, r.ID, cursor, backoff.String(), cause.Error())
	if err != nil {
		return closingRecordRefused("store: fail repair range", err, cause)
	}
	if rows == 0 {
		return cause
	}
	s.recordRepairOutcome("failed", string(r.Reason))
	return &repairMarked{cause: cause, marker: errRepairRangeFailed}
}

// repairBackoff is 5s doubling to a 5m cap (§10.10).
func repairBackoff(attempts int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempts && d < 5*time.Minute; i++ {
		d *= 2
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}
