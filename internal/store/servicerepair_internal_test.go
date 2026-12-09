package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// openRepairRanges counts the service's ranges not yet complete (pending, running or failed).
func openRepairRanges(t *testing.T, st *Store, ctx context.Context, serviceID string) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_repair_ranges WHERE service_id = $1 AND state <> 'complete'`,
		serviceID).Scan(&n); err != nil {
		t.Fatalf("count open repair ranges: %v", err)
	}
	return n
}

func rangeRows(t *testing.T, st *Store, ctx context.Context, serviceID string) []RepairRange {
	t.Helper()
	rows, err := st.pool.Query(ctx,
		`SELECT id, service_id, project_id, range_start, range_end, reason,
		        COALESCE(cursor_at, range_start), maintenance_generation, attempts
		   FROM service_repair_ranges WHERE service_id=$1 ORDER BY range_start`, serviceID)
	if err != nil {
		t.Fatalf("read ranges: %v", err)
	}
	defer rows.Close()
	var out []RepairRange
	for rows.Next() {
		var r RepairRange
		var reason string
		if err := rows.Scan(&r.ID, &r.ServiceID, &r.ProjectID, &r.From, &r.To, &reason,
			&r.Cursor, &r.Generation, &r.Attempts); err != nil {
			t.Fatalf("scan: %v", err)
		}
		r.Reason = RepairReason(reason)
		out = append(out, r)
	}
	return out
}

func rangeState(t *testing.T, st *Store, ctx context.Context, id string) (string, time.Time) {
	t.Helper()
	var state string
	var cursor time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT state, COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id=$1`,
		id).Scan(&state, &cursor); err != nil {
		t.Fatalf("range state: %v", err)
	}
	return state, cursor
}

// Overlapping and adjacent ranges of the same reason coalesce, and the merged row spans the
// UNION exactly. Losing an edge here means losing buckets nothing will ever recompute.
func TestEnqueueCoalescesPreservingTheUnion(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Overlapping.
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base.Add(30*time.Minute), base.Add(90*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("second: %v", err)
	}
	// Exactly adjacent — abutting ranges must merge too, or the seam becomes two claims.
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base.Add(90*time.Minute), base.Add(2*time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("third: %v", err)
	}

	rs := rangeRows(t, st, ctx, f.serviceID)
	if len(rs) != 1 {
		t.Fatalf("%d ranges, want 1 after coalescing: %+v", len(rs), rs)
	}
	if !rs[0].From.Equal(base) || !rs[0].To.Equal(base.Add(2*time.Hour)) {
		t.Errorf("union = [%s, %s), want [%s, %s)", rs[0].From, rs[0].To, base, base.Add(2*time.Hour))
	}
}

// Ranges of DIFFERENT reasons stay separate. Merging them would erase the origin story of
// work that is about to change a number someone will ask about, and materialization is
// idempotent so the overlap costs nothing but a little work.
func TestDifferentReasonsDoNotCoalesce(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonMaintenance); err != nil {
		t.Fatalf("maintenance: %v", err)
	}
	if rs := rangeRows(t, st, ctx, f.serviceID); len(rs) != 2 {
		t.Errorf("%d ranges, want 2 — different reasons were merged", len(rs))
	}
}

// A RUNNING range is never absorbed: it carries a cursor, and widening it under a worker
// would either replay finished buckets or skip unfinished ones.
func TestRunningRangeIsNotAbsorbed(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(2*time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	rs := rangeRows(t, st, ctx, f.serviceID)
	if len(rs) != 2 {
		t.Fatalf("%d ranges, want 2: the running range was absorbed", len(rs))
	}
	state, _ := rangeState(t, st, ctx, claimed.ID)
	if state != "running" {
		t.Errorf("the claimed range is %q, want running", state)
	}

	// The next claim takes the new pending range and never the running one, whose lease is live; once
	// both run, there is nothing to claim. A claim that stole a live lease left this test green
	// (iter-0227 item 19, iter-0229 F): two leaders would have worked one range at once.
	second, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim of the pending range: %v ok=%v", err, ok)
	}
	if second.ID == claimed.ID {
		t.Fatalf("the claim took the running range %s under its live lease instead of the pending one", claimed.ID)
	}
	if third, ok, err := claimWithinBudget(t, st, ctx, st.pool); err != nil {
		t.Fatalf("claim with both ranges running: %v", err)
	} else if ok {
		t.Fatalf("the claim took range %s under a live lease; both ranges are running", third.ID)
	}
	for _, id := range []string{claimed.ID, second.ID} {
		if state, _ := rangeState(t, st, ctx, id); state != "running" {
			t.Errorf("range %s is %q, want running", id, state)
		}
	}
}

// A claimed range runs to completion and leaves facts behind it.
func TestRunRepairRangeMaterializesAndCompletes(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)
	for i := 0; i < 5; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(5*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}
	if err := runWithinBudget(t, st, ctx, st.pool, r, time.Now().Add(30*time.Second), standaloneLifecycle); err != nil {
		t.Fatalf("run: %v", err)
	}
	state, cursor := rangeState(t, st, ctx, r.ID)
	if state != "complete" {
		t.Errorf("state = %q, want complete", state)
	}
	if !cursor.Equal(base.Add(5 * time.Minute)) {
		t.Errorf("cursor = %s, want the range end %s", cursor, base.Add(5*time.Minute))
	}
	var facts int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_reliability_buckets WHERE service_id=$1`, f.serviceID).Scan(&facts); err != nil {
		t.Fatalf("count facts: %v", err)
	}
	if facts != 5 {
		t.Errorf("%d facts, want 5", facts)
	}
}

// A range that runs out of slice goes back to pending WITH ITS CURSOR, so the next claim
// resumes rather than restarts. That is the whole reason work is a table and not a goroutine.
func TestRangeOutOfSliceResumesFromItsCursor(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(2*time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}
	// A deadline already in the past: the very first check must release rather than run.
	if err := runWithinBudget(t, st, ctx, st.pool, r, time.Now().Add(-time.Second), standaloneLifecycle); err != nil {
		t.Fatalf("run: %v", err)
	}
	state, cursor := rangeState(t, st, ctx, r.ID)
	if state != "pending" {
		t.Fatalf("state = %q, want pending so the next claim picks it up", state)
	}
	if !cursor.Equal(base) {
		t.Errorf("cursor = %s, want the range start %s", cursor, base)
	}

	// A claim resumes from the cursor, and the second run finishes the whole range.
	r2, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("second claim: %v ok=%v", err, ok)
	}
	if !r2.Cursor.Equal(cursor) {
		t.Errorf("the claim resumed at %s, want the stored cursor %s", r2.Cursor, cursor)
	}
	if err := runWithinBudget(t, st, ctx, st.pool, r2, time.Now().Add(60*time.Second), standaloneLifecycle); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if state, _ := rangeState(t, st, ctx, r2.ID); state != "complete" {
		t.Errorf("state = %q, want complete", state)
	}
}

// A maintenance mutation landing mid-range makes the batch stale: it read one declaration
// and the world now has another. The range goes back to pending, re-armed at the CURRENT
// generation, rather than finishing on a stale reading.
func TestMaintenanceMutationSupersedesARunningBatch(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(2*time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}

	// Somebody mutates maintenance while the range is claimed.
	if _, err := st.pool.Exec(ctx,
		`INSERT INTO project_maintenance_generation (project_id, generation) VALUES ($1, 1)
		 ON CONFLICT (project_id) DO UPDATE SET generation = project_maintenance_generation.generation + 1`,
		f.projectID); err != nil {
		t.Fatalf("bump generation: %v", err)
	}

	if err := runWithinBudget(t, st, ctx, st.pool, r, time.Now().Add(30*time.Second), standaloneLifecycle); err != nil {
		t.Fatalf("run: %v", err)
	}
	state, _ := rangeState(t, st, ctx, r.ID)
	if state != "pending" {
		t.Fatalf("state = %q, want pending — a stale batch must not complete", state)
	}
	var generation int64
	var lastError string
	if err := st.pool.QueryRow(ctx,
		`SELECT maintenance_generation, last_error FROM service_repair_ranges WHERE id=$1`,
		r.ID).Scan(&generation, &lastError); err != nil {
		t.Fatalf("reread: %v", err)
	}
	if generation != 1 {
		t.Errorf("the released range carries generation %d, want the current 1", generation)
	}
	if lastError == "" {
		t.Error("the release recorded no reason; a range that stopped for a reason should say so")
	}
}

// Two claimants take different rows rather than fighting over one, so a leader handover
// does not stall the queue.
func TestConcurrentClaimsTakeDifferentRanges(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Minute)

	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("a: %v", err)
	}
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base.Add(2*time.Hour), base.Add(3*time.Hour), ReasonMaintenance); err != nil {
		t.Fatalf("b: %v", err)
	}
	first, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("first claim: %v ok=%v", err, ok)
	}
	second, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("second claim: %v ok=%v", err, ok)
	}
	if first.ID == second.ID {
		t.Error("two claims returned the same range")
	}
	third, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil {
		t.Fatalf("third claim: %v", err)
	}
	if ok {
		t.Errorf("a third claim returned %s with nothing pending", third.ID)
	}
}

// The batch size shrinks when a slice is tight and grows when it is not. A fixed large batch
// under a tight deadline times out every slice and commits nothing — every bound respected,
// progress zero.
func TestBatchSizeAdapts(t *testing.T) {
	tight := adaptRepairBatch(60, 900*time.Millisecond, time.Second)
	if tight >= 60 {
		t.Errorf("a batch that overran its target did not shrink: %d", tight)
	}
	roomy := adaptRepairBatch(60, 10*time.Millisecond, time.Second)
	if roomy <= 60 {
		t.Errorf("a batch that finished comfortably did not grow: %d", roomy)
	}
	if floor := adaptRepairBatch(1, time.Second, time.Millisecond); floor < 1 {
		t.Errorf("the batch size fell below one bucket: %d", floor)
	}
	if ceiling := adaptRepairBatch(maxRepairBatch, time.Nanosecond, time.Hour); ceiling > maxRepairBatch {
		t.Errorf("the batch size exceeded its cap: %d", ceiling)
	}
}

// Backoff has a floor and a cap, so a persistent fault is neither a hot loop nor a range
// that waits forever.
func TestRepairBackoffIsBounded(t *testing.T) {
	if got := repairBackoff(1); got != 5*time.Second {
		t.Errorf("first backoff = %s, want the 5s floor", got)
	}
	if got := repairBackoff(20); got > 5*time.Minute {
		t.Errorf("backoff = %s, want the 5m cap", got)
	}
	if repairBackoff(3) <= repairBackoff(1) {
		t.Error("backoff does not grow with attempts")
	}
}

// A leader that dies holding a claim must not take the work with it.
//
// This is the failure the shipped code could not recover from: the claim committed
// `state='running'`, the claim query looked only at `pending`, and nothing ever reset it. The
// range — and the watermark hole it existed to fill — stayed there forever, silently, because
// nothing counts or alerts on running work.
func TestACrashedLeadersClaimIsReclaimedAfterItsLease(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Hour), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Claim on a dedicated connection, then destroy that backend — a leader losing its node. The
	// claim runs under lifecycleWriteBound; a refusal for it is run again, on a fresh connection
	// (the client net closes the one it refused on), with the queue re-armed.
	var conn *pgxpool.Conn
	defer func() {
		if conn != nil {
			conn.Release() // a test that fails holding it would hang the store's Close
		}
	}()
	var pid int32
	var claimed RepairRange
	var ok bool
	err := repairStepWithinBudget(t, st, ctx, func(error) bool { return true }, func(ctx context.Context, _ bool) error {
		if conn != nil {
			conn.Release()
		}
		var err error
		if conn, err = st.pool.Acquire(ctx); err != nil {
			t.Fatalf("acquire: %v", err)
		}
		if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("pid: %v", err)
		}
		claimed, ok, err = st.claimRepairRangeOn(ctx, conn)
		return err
	})
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}
	if _, err := st.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	// Make the dead connection notice before handing it back, so the pool destroys it
	// instead of lending the corpse to the next caller.
	_, _ = conn.Exec(ctx, `SELECT 1`)
	conn.Release()
	conn = nil

	if state, _ := rangeState(t, st, ctx, claimed.ID); state != "running" {
		t.Fatalf("state = %q after the leader died, want running (the claim was committed)", state)
	}

	// Nobody may steal it while the lease is live — otherwise a slow but healthy leader has
	// its own range worked concurrently by a second one.
	if _, ok, err := claimWithinBudget(t, st, ctx, st.pool); err != nil {
		t.Fatalf("claim during lease: %v", err)
	} else if ok {
		t.Fatal("a live lease was stolen; two leaders would work the same range at once")
	}

	// Let the lease lapse. Moving the expiry into the past stands in for the clock — the
	// assertion is about what the claim query does with an expired lease, not about waiting.
	if _, err := st.pool.Exec(ctx,
		`UPDATE service_repair_ranges SET lease_expires_at = now() - interval '1 second' WHERE id=$1`,
		claimed.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	reclaimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !ok {
		t.Fatal("an expired claim was never reclaimed; the range is stranded forever")
	}
	if reclaimed.ID != claimed.ID {
		t.Errorf("reclaimed %s, want the stranded %s", reclaimed.ID, claimed.ID)
	}
	// It resumes from the durable cursor rather than restarting.
	if !reclaimed.Cursor.Equal(claimed.Cursor) {
		t.Errorf("resumed at %s, want the durable cursor %s", reclaimed.Cursor, claimed.Cursor)
	}
}

// A same-boundary declaration race must displace only ITS OWN work.
//
// The first implementation cancelled every pending range starting at or after the boundary,
// which meant an operator's admin recompute, a confirmed maintenance repair or an adoption
// backfill was silently discarded by an unrelated declaration write — and left no complaint,
// because a superseded range says nothing to anyone.
func TestASameBoundaryDeclarationDoesNotDiscardUnrelatedWork(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)

	// Work owned by nobody in the declaration axis, starting in the future so any boundary
	// this test writes lands at or before it.
	from := domain.CeilToBucket(time.Now().UTC().Add(2 * time.Minute))
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, from, from.Add(time.Hour), ReasonAdmin); err != nil {
		t.Fatalf("enqueue admin range: %v", err)
	}
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, from.Add(2*time.Hour), from.Add(3*time.Hour), ReasonMaintenance); err != nil {
		t.Fatalf("enqueue maintenance range: %v", err)
	}

	// Two declarations in quick succession: the second claims the same boundary and
	// supersedes the first.
	for rev := int64(1); rev <= 2; rev++ {
		if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
			Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
		}, rev, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
			t.Fatalf("declaration %d: %v", rev, err)
		}
	}

	var alive int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_repair_ranges
		  WHERE service_id=$1 AND reason IN ('admin','maintenance') AND state='pending'`,
		f.serviceID).Scan(&alive); err != nil {
		t.Fatalf("count: %v", err)
	}
	if alive != 2 {
		t.Fatalf("%d of 2 unrelated ranges survived a declaration write; the rest were discarded with no record", alive)
	}
}

// A long repair under PRODUCTION-sized slices must make progress (iter-0198 re-review, Important 1).
// A late heartbeat for a monitor that then went silent repairs up to the watermark; if the first
// batch of every slice is a fixed hour of buckets (the former initial size) and that one atomic
// batch does not fit, the
// slice rolls back, the cursor never moves, and the next slice starts with the same batch again —
// every bound respected, progress zero (§10.10's livelock). A 5 ms trigger on every bucket write
// models a database where small batches fit and a 60-bucket one does not. drainRepair's generous
// deadline hides this, so the slices here are the scheduler's own 250 ms.
func TestLongRepairProgressesUnderProductionSlices(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := adoptedService(t, st, ctx)
	leaderSliceFor(t, st, ctx, 80)

	base := domain.FloorToBucket(time.Now().UTC().Add(-90 * time.Minute))
	if n, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: base.Add(30 * time.Second), Up: true},
	}); err != nil || n != 1 {
		t.Fatalf("late backfill: n=%d err=%v", n, err)
	}
	var rid string
	var from, to time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT id, range_start, range_end FROM service_repair_ranges
		  WHERE service_id=$1 AND reason='late_data' AND state='pending'`,
		f.serviceID).Scan(&rid, &from, &to); err != nil {
		t.Fatalf("read range: %v", err)
	}
	if to.Sub(from) < time.Hour {
		t.Fatalf("test setup: range %s is shorter than the hour-sized batch that cannot fit", to.Sub(from))
	}

	// Every bucket write of the service bumps a counter first (nextval is not rolled back with the
	// batch): a slice that wrote buckets and moved no cursor is the livelock's signature
	// (progressingRepairSlice). The counter and the trigger are this test's own (testtrigger_internal_test.go).
	seq, writes := slowReachCounter(t, st, ctx)
	bucketWriteTrigger(t, st, ctx, f.serviceID, fmt.Sprintf(`PERFORM nextval(%s); PERFORM pg_sleep(0.005)`, sqlLiteral(seq)))

	// The slices' own 250 ms is this test's subject; the claim and the closing lifecycle write each
	// slice runs under lifecycleWriteBound are not. A refusal of either is run again on a fresh
	// session from the durable cursor (budgetLeader). A slice that moves no cursor is run again too
	// when it is a host miss — the host did not fit even its first batch of one bucket — and only
	// then (progressingRepairSlice). Every slice must move the cursor, so the range completes in at
	// most one slice per bucket; the former bound of twelve slices was a throughput figure of an
	// idle host (batch growth has its own test, TestBatchSizeAdapts), not the livelock.
	ctx = sliceLoopContext(t)
	leader := electBudgetLeader(t, st, ctx)
	maxSlices := int(to.Sub(from) / domain.CanonicalBucket)
	prev := from
	state := ""
	for i := 0; state != "complete"; i++ {
		if i >= maxSlices {
			t.Fatalf("range not complete after %d slices that each moved the cursor (cursor %s of [%s, %s))", i, prev, from, to)
		}
		var cursor time.Time
		cursor, state = progressingRepairSlice(t, st, ctx, leader, rid, i, 250*time.Millisecond, writes,
			"running out of slice is a stop, not an error")
		prev = cursor
	}
	if fact, ok := readFact(t, st, ctx, f.serviceID, base.Add(time.Minute)); !ok || fact.good != domain.CanonicalBucket.Microseconds() {
		t.Errorf("first held minute after repair: %+v exists=%v, want GOOD", fact, ok)
	}
}

// sliceLoopContext is the context a loop of production slices runs on: the store's 60 s test
// context bounds a whole test, and a loaded host that needs one slice per bucket, some of them run
// twice, can spend that on the loop alone. It only stops a hang; no assertion reads it.
func sliceLoopContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// slowReachCounter creates a SEQUENCE of this test's own, which a bucket-write trigger bumps before
// its slow or refusing statement, and returns its name and how often that statement was reached.
// nextval is not rolled back with the batch, so the count survives the refusal it precedes.
func slowReachCounter(t *testing.T, st *Store, ctx context.Context) (string, func() int64) {
	t.Helper()
	return testSequence(t, st, ctx, "test_slow_reached")
}

// sliceThatReaches runs slice i of the range rid under rule until an attempt reaches the statement
// the test is about — reached() grows — at most maxRepairSliceTries times (a miss is never read
// as a result, so the bound only stops the test), and returns that attempt's
// answer. An attempt that did not reach it ran out between statements on this host: it sent the
// statement nothing, so it is no result. Nor is one that reached it and answered what again
// accepts (when set): a closing write the host did not fit into the slice's reserve. The queue is put back as it was before the slice — its
// durable cursor included, which a batch committed before running out may have moved — and the
// slice runs again on a fresh session (iter-0232 item 28).
func sliceThatReaches(t *testing.T, st *Store, ctx context.Context, leader *budgetLeader, rid string, i int,
	rule sliceRule, reached func() int64, again func(error) bool) error {
	t.Helper()
	cursor, _ := repairRangeState(t, st, ctx, rid)
	var misses []string
	for try := 1; try <= maxRepairSliceTries; try++ {
		snap, err := snapshotRepairQueue(ctx, st)
		if err != nil {
			t.Fatalf("snapshot the repair queue: %v", err)
		}
		// Judged on the LAST attempt budgetLeader ran: an earlier one that reached the statement and
		// was run again for a refused closing write says nothing about the answer of the last.
		last, lastReached := reached(), false
		_, err = leader.repairSlice(ctx, 250*time.Millisecond, rule, func(bool, error) {
			now := reached()
			lastReached, last = now > last, now
		})
		if lastReached && (again == nil || !again(err)) {
			return err
		}
		misses = append(misses, fmt.Sprintf("attempt %d: %v", try, err))
		t.Logf("slice %d, attempt %d: never reached the statement under test, run again: %v", i, try, err)
		if err := rearmRepairQueue(ctx, st, snap); err != nil {
			t.Fatalf("re-arm the repair queue: %v", err)
		}
		if _, err := st.pool.Exec(ctx, `UPDATE service_repair_ranges SET cursor_at = $2 WHERE id = $1`, rid, cursor); err != nil {
			t.Fatalf("put the cursor back: %v", err)
		}
		if err := leader.elect(ctx); err != nil {
			t.Fatalf("re-elect: %v", err)
		}
	}
	t.Fatalf("slice %d never reached the statement under test in %d attempts:\n%s", i, maxRepairSliceTries, strings.Join(misses, "\n"))
	return nil
}

// isReleaseRefusal: the closing RELEASE of a slice refused for its budget. A slice whose answer
// it is chose release — the classification under test — and the host did not fit the write into
// the slice's reserve; a slice that chose to fail the range answers a fail write's refusal or the
// failure itself, never this.
func isReleaseRefusal(err error) bool {
	return isLifecycleWriteRefusal(err) && strings.HasPrefix(err.Error(), "store: release repair range:")
}

// repairSliceMissed reports whether a production repair slice that moved no cursor was a HOST
// miss (iter-0232 item 28): it committed nothing because the host did not fit the slice's first
// batch — one bucket — into what the slice had left, not because the code made no progress. Two
// answers are that: nil, from a slice whose remainder was spent before it sent the batch (by the
// claim, on a loaded host: errSliceBudget releases the range at its cursor), and the D-0267 fault
// of a first batch of one bucket refused in flight (the range failed with the budget's own error).
// The livelock this file guards opens with a batch that fits no slice — sixty 5 ms bucket writes
// against the 210 ms a 250 ms slice gives its batches — and moves no cursor on any attempt, so a
// bounded retry of a miss cannot hide it.
func repairSliceMissed(err error) bool {
	return err == nil || IsSliceBudgetRefusal(err) || (errors.Is(err, errRepairRangeFailed) && refusedInFlight(err))
}

// maxRepairSliceTries bounds every attempt of one slice (progressingRepairSlice) or of one reach
// (sliceThatReaches), the host misses included: a host that fits nothing into a slice two hundred
// times running is not one these tests can say anything on.
const maxRepairSliceTries = 200

// progressingRepairSlice runs slice i of the range rid — RunServiceRepairSlice with a deadline
// `within` from each attempt's start, claim and closing lifecycle refusals run again
// (budgetLeader) — until it moves the range's durable cursor or completes it, and returns the
// cursor and state it left. writes counts the bucket writes the test's trigger saw. It gives up, as
// the livelock, after hostAttempts attempts that wrote buckets and released them uncommitted, or
// after maxRepairSliceTries attempts in all.
//
// Every attempt, the ones budgetLeader runs again included, is judged against the cursor IT
// started from: one that moved the cursor must have counted no failure (fault names what a counted
// failure means for the test); one that moved nothing must be a host miss (repairSliceMissed), its
// counted D-0267 fault included. A counted fault of a miss is undone — the queue is put back as it
// was before the slice, the durable cursor kept — so it cannot back the range off for the next
// slice. A slice that moved nothing runs again on a fresh session. Anything else is fatal at once.
func progressingRepairSlice(t *testing.T, st *Store, ctx context.Context, leader *budgetLeader, rid string,
	i int, within time.Duration, writes func() int64, fault string) (time.Time, string) {
	t.Helper()
	readRange := func() (cursor time.Time, state string, attempts int) {
		t.Helper()
		if err := st.pool.QueryRow(ctx,
			`SELECT COALESCE(cursor_at, range_start), state, attempts FROM service_repair_ranges WHERE id=$1`,
			rid).Scan(&cursor, &state, &attempts); err != nil {
			t.Fatalf("read range: %v", err)
		}
		return cursor, state, attempts
	}
	before, _, _ := readRange()
	var misses []string
	evidence := 0
	for try := 1; evidence < hostAttempts && try <= maxRepairSliceTries; try++ {
		snap, err := snapshotRepairQueue(ctx, st)
		if err != nil {
			t.Fatalf("snapshot the repair queue: %v", err)
		}
		from := before // the cursor the next attempt starts from: a retried one resumes at the durable cursor
		lastWrites, lastWrote := writes(), false
		_, err = leader.repairSlice(ctx, within, claimOrLifecycleRefusals, func(_ bool, err error) {
			now := writes()
			lastWrote, lastWrites = now > lastWrites, now
			cursor, state, attempts := readRange()
			moved := state == "complete" || cursor.After(from)
			if attempts != 0 && (moved || !repairSliceMissed(err)) {
				t.Fatalf("slice %d counted a failure (attempts=%d, cursor %s from %s, answer %v): %s",
					i, attempts, cursor, from, err, fault)
			}
			from = cursor
		})
		cursor, state, attempts := readRange()
		if attempts != 0 {
			// The last attempt was a miss that counted its D-0267 fault (checked above).
			if err := rearmRepairQueue(ctx, st, snap); err != nil {
				t.Fatalf("re-arm the repair queue: %v", err)
			}
		}
		if state == "complete" || cursor.After(before) {
			if err != nil {
				t.Logf("slice %d: %v", i, err)
			}
			if state == "running" {
				// The slice moved the cursor and its closing release was refused (a loaded host's
				// write ran out of the slice: `release repair range: … i/o timeout`). By design the
				// range then stays running until its lease lapses (releaseRepairRange, repairLease
				// 60 s) and the next claim resumes it at the durable cursor; the next slice's
				// attempts, about 50 s in all, would each find nothing to claim and end the test as
				// the livelock (iter-0232, 1 in 153 under load). Moving the expiry into the past
				// stands in for the clock, as TestACrashedLeadersClaimIsReclaimedAfterItsLease does;
				// the progress is already judged, and the next slice is judged from this cursor.
				if _, xerr := st.pool.Exec(ctx,
					`UPDATE service_repair_ranges SET lease_expires_at = now() - interval '1 second'
					  WHERE id=$1 AND state='running'`, rid); xerr != nil {
					t.Fatalf("lapse the lease of the unreleased range: %v", xerr)
				}
			}
			return cursor, state
		}
		if !repairSliceMissed(err) {
			t.Fatalf("slice %d made no progress (cursor still %s) and answered %v", i, cursor, err)
		}
		// Only one kind of miss is evidence of the livelock: an attempt that WROTE buckets, moved no
		// cursor and answered nothing. A first batch of one bucket refused in flight is failed, not
		// released (D-0267), so correct code never answers nothing after a write it did not commit;
		// a large opening batch refused in flight is released and does. A miss that wrote nothing (the
		// claim spent the slice) or failed the range says nothing about the opening batch, and does
		// not count towards the hostAttempts that end the test.
		if err == nil && lastWrote {
			evidence++
		}
		misses = append(misses, fmt.Sprintf("attempt %d: %v (attempts=%d)", try, err, attempts))
		t.Logf("slice %d, attempt %d: the host fitted no bucket into the slice, run again: %v", i, try, err)
		if attempts == 0 {
			if err := rearmRepairQueue(ctx, st, snap); err != nil {
				t.Fatalf("re-arm the repair queue: %v", err)
			}
		}
		if err := leader.elect(ctx); err != nil {
			t.Fatalf("re-elect: %v", err)
		}
	}
	t.Fatalf("slice %d made no progress in %d attempts, %d of them writing buckets it then released uncommitted (cursor still %s) — the livelock:\n%s",
		i, len(misses), evidence, before, strings.Join(misses, "\n"))
	return time.Time{}, ""
}

// lateRepairRange plants a sealed UNKNOWN stretch and one late GOOD 90 minutes back with no later
// heartbeat, so the late_data range runs to the watermark — long enough for several slices.
func lateRepairRange(t *testing.T) (*Store, context.Context, string, time.Time) {
	t.Helper()
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	leaderSliceFor(t, st, ctx, 80)
	base := domain.FloorToBucket(time.Now().UTC().Add(-90 * time.Minute))
	if n, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: base.Add(30 * time.Second), Up: true},
	}); err != nil || n != 1 {
		t.Fatalf("late backfill: n=%d err=%v", n, err)
	}
	var rid string
	if err := st.pool.QueryRow(ctx,
		`SELECT id FROM service_repair_ranges WHERE service_id=$1 AND reason='late_data' AND state='pending'`,
		f.serviceID).Scan(&rid); err != nil {
		t.Fatalf("read range: %v", err)
	}
	return st, ctx, rid, base
}

// bucketWriteTrigger runs `body` (PL/pgSQL) before every bucket UPDATE of the service serviceID — of
// that service only, so no other writer of the bucket table is slowed or refused — under a trigger of
// this test's own (plantTrigger), dropped after the test.
func bucketWriteTrigger(t *testing.T, st *Store, ctx context.Context, serviceID, body string) {
	t.Helper()
	plantTrigger(t, st, ctx, "test_bucket_write", "BEFORE UPDATE", "service_reliability_buckets",
		"NEW.service_id = "+sqlLiteral(serviceID)+"::uuid", body)
}

// rangeServiceID is the service of the repair range rid.
func rangeServiceID(t *testing.T, st *Store, ctx context.Context, rid string) string {
	t.Helper()
	var id string
	if err := st.pool.QueryRow(ctx, `SELECT service_id FROM service_repair_ranges WHERE id = $1`, rid).Scan(&id); err != nil {
		t.Fatalf("read the range's service: %v", err)
	}
	return id
}

func repairRangeState(t *testing.T, st *Store, ctx context.Context, rid string) (cursor time.Time, attempts int) {
	t.Helper()
	if err := st.pool.QueryRow(ctx,
		`SELECT COALESCE(cursor_at, range_start), attempts FROM service_repair_ranges WHERE id=$1`,
		rid).Scan(&cursor, &attempts); err != nil {
		t.Fatalf("read range: %v", err)
	}
	return cursor, attempts
}

// A slice that moved the cursor and whose closing release then failed leaves the range running
// until its lease lapses (releaseRepairRange): by design, and the next claim resumes it. The
// slice loop of TestLongRepairProgressesUnderProductionSlices and
// TestRepairTailTimeoutOnOneBucketIsNotAFault (progressingRepairSlice) must give the next slice
// the range instead of judging a lease it cannot outwait as the livelock. Under load the -count=200
// gate met it as `release repair range: … write tcp …: i/o timeout`, an error no budget rule runs
// again (iter-0232); here a trigger refuses every release after committed progress while slice 0
// runs. A loaded host can end slice 0 without a release after progress (a later statement of the
// slice refused for its budget, say): that attempt proves nothing either way and is run again on a
// fresh store (untilTheHostKeepsUp).
func TestASliceWhoseReleaseFailedLeavesTheNextSliceTheRange(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx, rid, _ := lateRepairRange(t)
		seq, writes := slowReachCounter(t, st, ctx)
		// 90 buckets at 5 ms each do not fit one 250 ms slice, so slice 0 ends with a release.
		bucketWriteTrigger(t, st, ctx, rangeServiceID(t, st, ctx, rid), fmt.Sprintf(`PERFORM nextval(%s); PERFORM pg_sleep(0.005)`, sqlLiteral(seq)))
		var start time.Time
		if err := st.pool.QueryRow(ctx,
			`SELECT COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id=$1`, rid).Scan(&start); err != nil {
			t.Fatalf("read the starting cursor: %v", err)
		}
		// Only a release of this range after committed progress: a missed attempt moves no cursor.
		dropRefusal := plantTrigger(t, st, ctx, "test_refuse_release", "BEFORE UPDATE", "service_repair_ranges",
			"OLD.id = "+sqlLiteral(rid)+"::uuid", fmt.Sprintf(`
				IF OLD.state = 'running' AND NEW.state = 'pending' AND OLD.cursor_at > '%s'::timestamptz THEN
					RAISE EXCEPTION 'iter0232: a release after progress is refused';
				END IF`, start.UTC().Format(time.RFC3339Nano)))
		defer dropRefusal()

		ctx = sliceLoopContext(t)
		leader := electBudgetLeader(t, st, ctx)
		c0, _ := progressingRepairSlice(t, st, ctx, leader, rid, 0, 250*time.Millisecond, writes, "a refused release counted as a fault")
		var state string
		if err := st.pool.QueryRow(ctx, `SELECT state FROM service_repair_ranges WHERE id=$1`, rid).Scan(&state); err != nil {
			t.Fatalf("read the range: %v", err)
		}
		if state != "running" {
			return fmt.Sprintf("slice 0 left the range %q: it ended without a release after progress", state)
		}
		dropRefusal()
		c1, s1 := progressingRepairSlice(t, st, ctx, leader, rid, 1, 250*time.Millisecond, writes, "a refused release counted as a fault")
		if s1 != "complete" && !c1.After(c0) {
			t.Fatalf("slice 1 left the cursor at %s, not past slice 0's %s", c1, c0)
		}
		return ""
	})
}

// A healthy bucket that fits a FRESH slice is not a fault because it did not fit the slice's TAIL.
// The first bucket commits, the batch stays at one, and a later bucket meets what is left of the
// slice. That is the slice running out (iter-0198 re-review #2, Important): counting it would back
// the range off 5 s, 10 s, 20 s … after every slice that made progress. Scenario from the
// reviewer's reproducer.
//
// The reproducer's numbers were 75 ms per bucket in a 250 ms slice. What the scenario needs is
// their proportions, not their size: a bucket that fits a fresh slice's 210 ms of batches with room
// for the claim, more than the 30 % of what is left that would double the batch (adaptRepairBatch:
// the batch must stay at one, or the refusal is released for its size and not for the progress
// this test is about), and a tail that no bucket fits. 350 ms in a 1 s slice keeps them — 350 >
// 0.3 × 960, 3 × 350 > 960 — and leaves the claim and the statements around each bucket 600 ms
// instead of 135 ms: on a loaded host the claim alone took 300 ms, and with 75 ms no fresh slice
// fitted its first bucket in twenty attempts (iter-0232 item 28).
func TestRepairTailTimeoutOnOneBucketIsNotAFault(t *testing.T) {
	const slice, bucket = time.Second, 350 * time.Millisecond
	st, ctx, rid, _ := lateRepairRange(t)
	seq, writes := slowReachCounter(t, st, ctx)
	bucketWriteTrigger(t, st, ctx, rangeServiceID(t, st, ctx, rid), fmt.Sprintf(`PERFORM nextval(%s); PERFORM pg_sleep(%g)`, sqlLiteral(seq), bucket.Seconds()))
	// A refused claim or closing lifecycle write (lifecycleWriteBound, not this test's subject) is
	// run again from the durable cursor (budgetLeader); "no failure counted" is checked after every
	// attempt that moved the cursor. A slice in which the host did not fit even its first bucket is
	// not the tail this test is about, and is run again (progressingRepairSlice).
	ctx = sliceLoopContext(t)
	leader := electBudgetLeader(t, st, ctx)
	for i := 0; i < 3; i++ {
		progressingRepairSlice(t, st, ctx, leader, rid, i, slice, writes, "running out at the slice's tail counted as a fault")
	}
}

// Deterministic guard for the classification itself, with no timing lottery about whether the
// budget runs out between statements or inside one: every bucket after the first sleeps 1 s, far
// past any slice. Slice 0 commits bucket 0, grows to a multi-bucket batch and times out → release,
// no failure. Slice 1 opens fresh at one bucket on that same bucket and still times out → that is
// the §10.10 fault, counted once.
//
// The slow statement bumps a SEQUENCE before sleeping, and nextval is not rolled back with the
// batch: the test proves slice 0 reached it — i.e. that its release came from a 57014 being
// remapped — instead of trusting that it did. On a database slow enough that slice 0 runs out
// BETWEEN statements (errSliceBudget, which releases on its own), the remap would go unexercised and
// the old version of this guard passed with the remap disabled (iter-0198 re-review #3); such a
// slice is never a green result. It is run again from the same queue until one reaches the slow
// statement (sliceThatReaches, iter-0232 item 28: under load most slices 0 ran out first, and the
// test failed as a setup error on every run).
func TestRepairTimeoutIsAReleaseAfterProgressAndAFaultOnAFreshBucket(t *testing.T) {
	st, ctx, rid, base := lateRepairRange(t)
	seq, reached := slowReachCounter(t, st, ctx)
	// Registered after the sequence, so cleanup drops the trigger before the sequence it calls.
	bucketWriteTrigger(t, st, ctx, rangeServiceID(t, st, ctx, rid), fmt.Sprintf(
		`IF NEW.bucket_start >= '%s'::timestamptz THEN PERFORM nextval(%s); PERFORM pg_sleep(1); END IF`,
		base.Add(time.Minute).Format(time.RFC3339), sqlLiteral(seq)))
	// A refused CLAIM (lifecycleWriteBound) is run again on a fresh session (budgetLeader). Slice 0's
	// closing release is not run again by budgetLeader: that would open a fresh slice on the slow
	// bucket and count the fault that slice 1 exists to show. A refused RELEASE proves the slice
	// chose release, so sliceThatReaches runs the whole slice 0 again from the range's start
	// instead (isReleaseRefusal). Slice 1's closing fail write is run again from the same cursor,
	// which meets the same slow bucket again.
	ctx = sliceLoopContext(t)
	leader := electBudgetLeader(t, st, ctx)

	// A slice that never reaches the slow statement (it ran out between statements) leaves the
	// remap unexercised: it is run again from the same queue (sliceThatReaches), never read as a
	// result — on a loaded host that is most slices 0 (iter-0232 item 28).
	first := base.Add(time.Minute)
	if err := sliceThatReaches(t, st, ctx, leader, rid, 0, claimRefusals, reached, isReleaseRefusal); err != nil {
		t.Errorf("slice 0: a timeout after progress must release, got %v", err)
	}
	if cursor, attempts := repairRangeState(t, st, ctx, rid); !cursor.Equal(first) || attempts != 0 {
		t.Fatalf("slice 0: cursor=%s attempts=%d, want %s and 0", cursor, attempts, first)
	}

	err := sliceThatReaches(t, st, ctx, leader, rid, 1, claimOrLifecycleRefusals, reached, nil)
	if !isStatementTimeout(err) {
		t.Errorf("slice 1: a bucket that does not fit a fresh slice must fail with 57014, got %v", err)
	}
	if cursor, attempts := repairRangeState(t, st, ctx, rid); !cursor.Equal(first) || attempts != 1 {
		t.Fatalf("slice 1: cursor=%s attempts=%d, want %s and 1", cursor, attempts, first)
	}
}

// FR-049 D4: inside a slice the lock bound is the slice's remainder, so a lock wait that ends
// (55P03) is the slice ending — the same rule as 57014. After progress the range is released at its
// cursor with no attempt and no backoff, and the slice answers no error; on the first batch of one
// bucket it is failed, as D-0267 records, and the answer still carries the server's error.
// (The former TestRepairLockTimeoutKeepsTheFailurePath stated the opposite.)
func TestRepairLockTimeoutIsAReleaseAfterProgressAndAFaultOnAFreshBucket(t *testing.T) {
	st, ctx, rid, base := lateRepairRange(t)
	// The refusing statement bumps a SEQUENCE first (nextval is not rolled back with the batch), so
	// the test knows a slice reached it — a slice that ran out between statements before it releases
	// at the same cursor with no error and proves nothing about the 55P03 (iter-0232 item 28).
	seq, reached := slowReachCounter(t, st, ctx)
	bucketWriteTrigger(t, st, ctx, rangeServiceID(t, st, ctx, rid), fmt.Sprintf(
		`IF NEW.bucket_start >= '%s'::timestamptz THEN PERFORM nextval(%s); RAISE EXCEPTION 'iter0198 forced lock timeout' USING ERRCODE = '55P03'; END IF`,
		base.Add(time.Minute).Format(time.RFC3339), sqlLiteral(seq)))
	// A refused claim (lifecycleWriteBound) is run again on a fresh session (budgetLeader). Slice 0's
	// closing release is not run again by budgetLeader: that would open a fresh slice on the refusing
	// bucket and count the fault that slice 1 exists to show. A refused RELEASE proves the slice
	// chose release, so sliceThatReaches runs the whole slice 0 again from the range's start
	// instead (isReleaseRefusal). Slice 1's closing fail write is run again from the same cursor,
	// which meets the same refusing bucket again.
	ctx = sliceLoopContext(t)
	leader := electBudgetLeader(t, st, ctx)

	first := base.Add(time.Minute)
	if err := sliceThatReaches(t, st, ctx, leader, rid, 0, claimRefusals, reached, isReleaseRefusal); err != nil {
		t.Errorf("slice 0: a lock timeout after progress must release, got %v", err)
	}
	if cursor, attempts := repairRangeState(t, st, ctx, rid); !cursor.Equal(first) || attempts != 0 {
		t.Fatalf("slice 0: cursor=%s attempts=%d, want %s and 0 — a lock timeout after progress is the slice ending", cursor, attempts, first)
	}

	err := sliceThatReaches(t, st, ctx, leader, rid, 1, claimOrLifecycleRefusals, reached, nil)
	if pgErrCode(err) != "55P03" {
		t.Errorf("slice 1: a fresh bucket refused by its lock bound must fail with the 55P03, got %v", err)
	}
	if IsSliceBudgetRefusal(err) {
		t.Errorf("slice 1: a slice in which the store failed the range reads as a budget refusal: %v", err)
	}
	if cursor, attempts := repairRangeState(t, st, ctx, rid); !cursor.Equal(first) || attempts != 1 {
		t.Fatalf("slice 1: cursor=%s attempts=%d, want %s and 1", cursor, attempts, first)
	}
}
