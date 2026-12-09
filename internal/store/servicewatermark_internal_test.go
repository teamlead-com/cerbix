package store

import (
	"context"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0201 — the forward pass must keep advancing a service with a LONG era.
//
// Observed on a deployed instance: every service's watermark stopped on 2026-09-24 and every slice
// since then failed with "store: compute sealed_through: canceling statement due to statement
// timeout". The forward pass materializes buckets until only the commit reserve (60 ms) is left,
// then recomputes the watermark — and the recompute walked EVERY bucket of the era with a window
// function (74 ms for a 52 000-bucket era there). Past that size the recompute never fits, the whole
// transaction rolls back, nothing is ever committed, and the era never shrinks: a permanent stall.
// The forward driver always claims the most-behind service, so one stalled service starved the rest.
//
// The fixture plants a 200-day era of sealed facts (288 000 buckets) behind the watermark — far past
// anything the old recompute could do inside the reserve on any machine. It proves three things: the
// recompute reads its scan window and never the era (counted in tuples, which no host moves); the
// forward pass then moves the watermark past the era; and the scheduler's slice claims a pending
// repair range beside the long era first and drains it.
func TestForwardAdvanceKeepsUpWithALongEra(t *testing.T) {
	// The store's 60 s test context bounded the whole test, and planting 288 000 buckets plus the
	// slices is work that scales with the host: at the gate's density (about seventeen race binaries
	// and ten `yes` on ten cores) it ran out in the plant, the reads and the slices alike
	// (`plant range: timeout: context deadline exceeded`, `sealed_through: context deadline
	// exceeded`, iter-0232 round 6 gates). The test runs on a context that only stops a hang; no
	// assertion reads it.
	st, _ := declStore(t)
	ctx := sliceLoopContext(t)
	// Adopted three days back so every bucket the forward pass walks has an epoch, and the
	// cursor below sits two days behind: like the deployed instance, the work loop always runs
	// until only the commit reserve is left, which is the budget the recompute then gets.
	f := seedDeclaration(t, st, ctx)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-72 * time.Hour)}, fixtureActor); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	var epochID string
	if err := st.pool.QueryRow(ctx,
		`SELECT id FROM service_evaluation_epochs WHERE service_id = $1 ORDER BY epoch_seq DESC LIMIT 1`,
		f.serviceID).Scan(&epochID); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	rf := reportFixture{declFixture: f, epochID: epochID}

	through := domain.FloorToBucket(time.Now().UTC().Add(-48 * time.Hour))
	era := through.Add(-200 * 24 * time.Hour)
	plantRange(t, st, ctx, rf, epochID, era, through, minute, 0, 0, 0, "sealed")
	setWatermark(t, st, ctx, rf, era, through)

	// The defect, measured where no host can move it: the recompute reads a bounded window from the
	// watermark, never the era. The tuples this transaction's recompute reads (pg_stat_xact_*, the
	// counts of the current transaction) stay within its scan window of watermarkScanBuckets, against
	// 288 000 for the recompute that walked the era. Time is no measure on a loaded host — there a
	// production slice is refused for its budget whatever the era (iter-0232 round 6 gates) — so this
	// is the half of the test that tells the regression from the host.
	read := recomputeTuplesRead(t, st, ctx, f.serviceID)
	t.Logf("the watermark recompute read %d tuples over a 200-day era", read)
	if read > watermarkScanBuckets+64 {
		t.Fatalf("the watermark recompute read %d tuples over a 200-day era, want at most its window of %d: it depends on the era's length",
			read, watermarkScanBuckets)
	}

	// The forward pass then advances the long era. It runs through the store's own entry on the pool
	// with a caller's deadline of five minutes (above a second per bucket of its 240), not through the
	// scheduler's 250 ms slice. A production
	// slice opens with a repair claim capped at 100 ms and persists inside the forward pass's 60 ms
	// commit reserve, and on a loaded host both are refused for their budget whatever the era — at the
	// gate's density on most slices: four of ten five-slice runs failed under ten `yes` (round 6),
	// eighty-five in a hundred at the gate (`sealed_through: context deadline exceeded`, the test's
	// 60 s spent), and with no wall budget no production slice moved the watermark in ten minutes on a
	// host shared with another track's density run (iter-0232 round 6 gates). What the host decides
	// is no verdict on the era; the measurement above is. Here the walk ends at its 240-bucket bound
	// long before the deadline, so the persistence — the cursor, the recompute, the COMMIT — runs with
	// the rest of it. A refusal for the budget is counted and the next pass runs; any other error is
	// fatal; the verdict is that the watermark moves past the era. sliceLimit only stops a code that
	// never advances.
	const sliceLimit = 400
	refused := 0
	var got *time.Time
	for i := 0; ; i++ {
		if got = sealedThrough(t, st, ctx, f.serviceID); got != nil && got.After(through) {
			t.Logf("the watermark moved after %d forward passes, %d of them refused for their budget", i, refused)
			break
		}
		if i == sliceLimit {
			t.Fatalf("sealed_through = %v after %d forward passes (%d refused for their budget), want past %s",
				got, sliceLimit, refused, through)
		}
		if _, err := st.AdvanceServiceMaterializationOn(ctx, st.pool, time.Now().Add(5*time.Minute)); err != nil {
			if !IsSliceBudgetRefusal(err) {
				t.Fatalf("forward pass %d failed: %v", i, err)
			}
			refused++
			t.Logf("forward pass %d was refused for its budget on this host, the next one runs: %v", i, err)
		}
	}

	// A repair range pending beside the long era: the same production slice claims it first and
	// works it to completion (repair before forward). A claim that answered "no work" on a pending
	// queue left this test green (iter-0227 item 19); the queue must drain here (iter-0229 F).
	//
	// Every budget refusal of a repair slice is run again on a re-armed queue (anyRefusal): a first
	// batch of one bucket refused in flight fails its range with a backoff (D-0267, BUG-0198-R), a
	// host's refusal that left the range unclaimable for minutes and failed this half at the gate's
	// density (`repair slice 2 failed: store: lock ingest row: … (SQLSTATE 57014)`). The slices are the
	// scheduler's own, with a caller's deadline of 5 s: in a 250 ms slice the claim's 100 ms, one
	// bucket and a closing write left no room on that host, and four hundred retries in ten minutes did
	// not drain five buckets (iter-0232 round 6 gates). What it proves stands: the scheduler's slice
	// claims the pending queue before the forward pass and drains it.
	leader := electBudgetLeader(t, st, ctx)
	repairAt := domain.FloorToBucket(time.Now().UTC().Add(-2 * time.Hour))
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, repairAt, repairAt.Add(5*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	for i := 0; i < sliceLimit && openRepairRanges(t, st, ctx, f.serviceID) > 0; i++ {
		if _, err := leader.serviceSlice(ctx, 5*time.Second, anyRefusal, nil); err != nil {
			t.Fatalf("repair slice %d failed: %v", i, err)
		}
	}
	if n := openRepairRanges(t, st, ctx, f.serviceID); n != 0 {
		t.Fatalf("%d repair ranges still open after %d production slices — the slice never claimed the pending queue", n, sliceLimit)
	}
	if after := sealedThrough(t, st, ctx, f.serviceID); after == nil || after.Before(*got) {
		t.Fatalf("sealed_through = %v after the repair, want at least %s", after, *got)
	}
}

// The incremental recompute starts at the current watermark, so it must still STOP at the first
// hole or unsealed bucket it meets ahead of it — the contiguity definition (§10.5) is unchanged.
func TestIncrementalWatermarkStillStopsAtAHoleAhead(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	var epochID string
	if err := st.pool.QueryRow(ctx,
		`SELECT id FROM service_evaluation_epochs WHERE service_id = $1 ORDER BY epoch_seq DESC LIMIT 1`,
		f.serviceID).Scan(&epochID); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	rf := reportFixture{declFixture: f, epochID: epochID}

	base := domain.FloorToBucket(time.Now().UTC().Add(-3 * time.Hour))
	plantRange(t, st, ctx, rf, epochID, base, base.Add(60*time.Minute), minute, 0, 0, 0, "sealed")
	setWatermark(t, st, ctx, rf, base, base.Add(30*time.Minute))
	// A hole at +40m.
	if _, err := st.pool.Exec(ctx, `DELETE FROM service_reliability_buckets WHERE service_id=$1 AND bucket_start=$2`,
		f.serviceID, base.Add(40*time.Minute)); err != nil {
		t.Fatalf("make hole: %v", err)
	}

	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if err := advanceSealedThrough(ctx, tx, f.serviceID); err != nil {
		t.Fatalf("advance: %v", err)
	}
	var got time.Time
	if err := tx.QueryRow(ctx, `SELECT sealed_through FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := base.Add(40 * time.Minute); !got.Equal(want) {
		t.Fatalf("sealed_through = %s, want %s — the start of the hole", got, want)
	}
}

// The unsealed stop rule, with no hole in front of it: a provisional bucket ahead of the watermark
// stops the walk at its own start (iter-0201 review, Minor — the hole test above cannot reach this
// rule because its hole stops the walk first).
func TestIncrementalWatermarkStopsAtAnUnsealedBucket(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	var epochID string
	if err := st.pool.QueryRow(ctx,
		`SELECT id FROM service_evaluation_epochs WHERE service_id = $1 ORDER BY epoch_seq DESC LIMIT 1`,
		f.serviceID).Scan(&epochID); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	rf := reportFixture{declFixture: f, epochID: epochID}

	base := domain.FloorToBucket(time.Now().UTC().Add(-3 * time.Hour))
	plantRange(t, st, ctx, rf, epochID, base, base.Add(60*time.Minute), minute, 0, 0, 0, "sealed")
	plantRange(t, st, ctx, rf, epochID, base.Add(45*time.Minute), base.Add(46*time.Minute), minute, 0, 0, 0, "provisional")
	setWatermark(t, st, ctx, rf, base, base.Add(30*time.Minute))

	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if err := advanceSealedThrough(ctx, tx, f.serviceID); err != nil {
		t.Fatalf("advance: %v", err)
	}
	var got time.Time
	if err := tx.QueryRow(ctx, `SELECT sealed_through FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := base.Add(45 * time.Minute); !got.Equal(want) {
		t.Fatalf("sealed_through = %s, want %s — the start of the unsealed bucket", got, want)
	}
}

// iter-0201 review, Important (the reviewer's reproducer, made permanent). The bounded walk lets the
// watermark trail SEALED facts while it catches up after a retraction. A late heartbeat for such a
// fact — sealed, but ahead of the lagging watermark — must still queue its late_data repair: the fact
// is the authority on "sealed" (§10.4), not the watermark. Otherwise the watermark later catches up
// over a fact the late DOWN contradicts, and nothing ever corrects it.
func TestLateArrivalDuringWatermarkCatchUpIsRepaired(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := seedDeclaration(t, st, ctx)
	era := domain.FloorToBucket(time.Now().UTC().Add(-4 * 24 * time.Hour))
	_, epoch, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: era}, fixtureActor)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	rf := reportFixture{declFixture: f, epochID: epoch.ID}
	through := domain.FloorToBucket(time.Now().UTC().Add(-10 * time.Minute))
	bucket := through.Add(-10 * time.Minute)
	// The target minute really is GOOD throughout before the late DOWN arrives.
	beat(t, st, ctx, f.http, era.Add(-30*time.Second), true)
	beat(t, st, ctx, f.http, bucket.Add(-30*time.Second), true)
	beat(t, st, ctx, f.http, bucket.Add(time.Minute), true)
	plantRange(t, st, ctx, rf, epoch.ID, era, through, minute, 0, 0, 0, "sealed")
	setWatermark(t, st, ctx, rf, era, through)

	// A one-minute retroactive exclusion, four days back, through the real preview/confirm path.
	p, err := st.PreviewMaintenanceMutation(ctx, f.projectID, f.http, era, era.Add(time.Minute), 30*24*time.Hour, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if _, err := st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{
		ProjectID: f.projectID, MonitorID: f.http, StartsAt: era, EndsAt: era.Add(time.Minute), Reason: "retroactive exclusion",
	}, p.ID, 30*24*time.Hour, fixtureActor); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if got := sealedThrough(t, st, ctx, f.serviceID); got == nil || !got.Equal(era) {
		t.Fatalf("retraction not reached: got %v want %v", got, era)
	}
	drainRepair(t, st, ctx)
	var unfinished int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM service_repair_ranges WHERE service_id=$1 AND state <> 'complete'`, f.serviceID).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if unfinished != 0 {
		t.Fatalf("maintenance did not complete: %d unfinished", unfinished)
	}
	t.Logf("completed maintenance: watermark=%v; late bucket=%v; old watermark=%v", sealedThrough(t, st, ctx, f.serviceID), bucket, through)

	inserted, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{{MonitorID: f.http, Ts: bucket.Add(30 * time.Second), Up: false}})
	if err != nil || inserted != 1 {
		t.Fatalf("historical insert: inserted=%d err=%v", inserted, err)
	}
	var repairs, arrivals int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM service_repair_ranges WHERE service_id=$1 AND reason='late_data' AND state='pending'`, f.serviceID).Scan(&repairs); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `SELECT arrivals FROM service_late_arrivals WHERE service_id=$1 AND bucket_start=$2 AND monitor_id=$3`, f.serviceID, bucket, f.http).Scan(&arrivals); err != nil {
		t.Fatal(err)
	}
	t.Logf("late arrivals=%d pending late_data repairs=%d", arrivals, repairs)
	drainRepair(t, st, ctx)
	// Simulate the subsequent sealing transactions catching the watermark back up. They
	// must not be mistaken for a recompute of the already-sealed, now contradicted fact.
	for i := 0; i < 5; i++ {
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // a no-op once the test ended it
		if err := advanceSealedThrough(ctx, tx, f.serviceID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := sealedThrough(t, st, ctx, f.serviceID); got == nil || !got.Equal(through) {
		t.Fatalf("catch-up: got %v want %v", got, through)
	}
	after, ok := readFact(t, st, ctx, f.serviceID, bucket)
	if !ok || after.bad != 30_000_000 {
		t.Fatalf("late DOWN was not repaired after watermark caught up: fact=%+v exists=%v; want bad_us=30000000", after, ok)
	}
}

// recomputeTuplesRead runs advanceSealedThrough for serviceID in a transaction of its own, rolled
// back, and answers how many tuples that transaction read from user tables: by sequential scans, and
// fetched by index scans.
func recomputeTuplesRead(t *testing.T, st *Store, ctx context.Context, serviceID string) int64 {
	t.Helper()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	read := func() int64 {
		var n int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables`).Scan(&n); err != nil {
			t.Fatalf("read the transaction's tuple counts: %v", err)
		}
		return n
	}
	before := read()
	if err := advanceSealedThrough(ctx, tx, serviceID); err != nil {
		t.Fatalf("recompute: %v", err)
	}
	return read() - before
}
