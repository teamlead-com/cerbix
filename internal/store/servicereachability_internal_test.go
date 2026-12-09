package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/reliability"
)

// PRODUCT-PATH reachability (func-service-reliability §10.5).
//
// Every other test in this subsystem calls MaterializeServiceRange, or inserts the
// service_materialization row itself, and they all passed while the feature produced nothing
// in production: no code path outside a test ever created that row or asked for a bucket to
// be computed. The whole subsystem was correct and unreachable.
//
// These tests are therefore forbidden from calling any materialization entry point directly.
// They may use ONLY what the product uses: the declaration write the HTTP handler calls, the
// result-recording the ingest pipeline calls, and the leader slice the scheduler calls.

// leaderSliceWithin is the caller's deadline of one leaderSliceFor slice.
const leaderSliceWithin = 2 * time.Minute

// leaderSliceFor drives the service queue exactly as the scheduler's sub-tick does — on a
// real lock-owning session, not through the pool. Every slice opens with a repair claim under
// lifecycleWriteBound (100 ms of host clock), on an empty queue too; a slice refused for its budget
// on a host too slow is run again on a fresh session with the queue re-armed (budgetLeader).
//
// A slice is given leaderSliceWithin, the caller's deadline the scheduler would pass. The forward pass
// walks buckets until only its 60 ms commit reserve is left and persists inside it, so a slice whose
// walk the deadline ends persists in 60 ms; at the gate's density a bucket took over 100 ms and the
// persistence more than the reserve, so a 2 s slice was refused on almost every attempt and lost its
// walk (iter-0232 round 6 gates); at the worst moments of that density 30 s did not cover a walk of
// 120 buckets either (`service slice 0: store: write bucket …: timeout: context deadline exceeded`,
// one run in twenty spent its ten minutes so). With two minutes — a second per bucket — the walk ends
// at its own bound first and the persistence runs with the rest: the same product path, on a host
// that is slow.
//
// The slices run on a context that only stops a hang, not on the caller's: the store's 60 s test
// context bounded a loop whose wall time is the host's, and at the gate's density its siblings ran
// out there (`repair slice: re-elect: store: leader keepalive tcp_keepalives_interval: timeout:
// context deadline exceeded`, iter-0232 round 6 gates).
func leaderSliceFor(t *testing.T, st *Store, _ context.Context, rounds int) {
	t.Helper()
	ctx := sliceLoopContext(t)
	leader := electBudgetLeader(t, st, ctx)
	defer func() {
		if leader.ls != nil {
			leader.ls.Release()
			leader.ls = nil
		}
	}()
	for i := 0; i < rounds; i++ {
		worked, err := leader.serviceSlice(ctx, leaderSliceWithin, anyRefusal, nil)
		if err != nil {
			t.Fatalf("service slice %d: %v", i, err)
		}
		if !worked {
			return
		}
	}
}

// The one that would have caught the whole defect: declare a service through the ordinary
// write path, record ordinary heartbeats, run the ordinary leader slice, and require FACTS
// and a MOVING WATERMARK. Nothing here touches materialization by name.
func TestDeclaringAServiceMakesItMaterializeWithoutAnyoneAskingTwice(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := seedDeclaration(t, st, ctx)

	// Adopt a short stretch of history so the buckets under test are already past their
	// accounting grace when the driver reaches them.
	from := time.Now().UTC().Add(-30 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}

	// A declaration ALONE must put the service on the driver's list. If this row is missing,
	// nothing downstream can ever run.
	var start time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT materialization_start FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&start); err != nil {
		t.Fatalf("the declaration did not start materialization: %v", err)
	}

	// Ordinary heartbeats over the adopted stretch, through the ingest path a prober uses.
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	for i := 0; i < 10; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+15*time.Second), true)
	}

	leaderSliceFor(t, st, ctx, 40)

	// Facts exist for the observed buckets…
	for i := 0; i < 10; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		fact, ok := readFact(t, st, ctx, f.serviceID, at)
		if !ok {
			t.Fatalf("no fact for bucket %s — the scheduler slice produced nothing", at)
		}
		if fact.state != "sealed" {
			t.Errorf("bucket %s is %q, want sealed (it is well past the grace)", at, fact.state)
		}
		if fact.good == 0 {
			t.Errorf("bucket %s recorded no good time from an UP observation", at)
		}
	}

	// …and the watermark moved past them. This is the assertion the shipped E2E inverted:
	// it accepted "not materialized yet" as a legitimate resting state when it was in fact
	// the only state the system could reach.
	through := sealedThrough(t, st, ctx, f.serviceID)
	if through == nil {
		t.Fatal("sealed_through is still NULL after the leader ran; the watermark never advances in production")
	}
	if !through.After(base.Add(9 * time.Minute)) {
		t.Errorf("sealed_through = %s, want past the last observed bucket %s", *through, base.Add(9*time.Minute))
	}

	// A late observation behind the watermark. Ingest queues its correction (a late-data repair
	// range) in the same write, and only the leader's repair claim can apply it: the forward pass
	// never rewrites a sealed bucket. The same ordinary slices must claim and work it — a claim that
	// answered "no work" on a pending queue (iter-0227 item 19) left this test green, and the sealed
	// number wrong for ever (iter-0229 F).
	late := base.Add(5 * time.Minute)
	beat(t, st, ctx, f.http, late.Add(40*time.Second), false)
	if n := openRepairRanges(t, st, ctx, f.serviceID); n == 0 {
		t.Fatal("the late observation queued no repair range — the fixture no longer reaches the repair queue")
	}
	leaderSliceFor(t, st, ctx, 40)
	if n := openRepairRanges(t, st, ctx, f.serviceID); n != 0 {
		t.Fatalf("%d repair ranges still open after the leader ran — the slice never claimed the pending queue", n)
	}
	if fact, ok := readFact(t, st, ctx, f.serviceID, late); !ok || fact.bad == 0 {
		t.Fatalf("bucket %s after the repair: %+v (found %v) — the late DOWN observation never reached the sealed fact", late, fact, ok)
	}
}

// The driver's cursor is PROGRESS and the watermark is EVIDENCE. A service that declared no
// reliability inputs for a stretch produces no facts there, and the two must disagree: the
// watermark stops at the gap, the cursor walks on. Conflating them either invents a sealed
// window over unmeasured time or wedges the driver on the same bucket forever.
func TestProgressWalksPastAGapTheWatermarkRefusesToCross(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := seedDeclaration(t, st, ctx)

	from := time.Now().UTC().Add(-30 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}

	// Observations only in a LATER window, so the earlier adopted stretch has no evidence.
	base := domain.FloorToBucket(time.Now().UTC().Add(-10 * time.Minute))
	for i := 0; i < 5; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}

	leaderSliceFor(t, st, ctx, 60)

	var cursor time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT materialized_through FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&cursor); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if !cursor.After(base) {
		t.Errorf("materialized_through = %s, want past %s — the driver wedged on the empty stretch", cursor, base)
	}
}

// A service with no reliability inputs is never put on the driver's list at all. It produces
// no facts by design, so queuing it would mean a driver walking forever over nothing.
func TestAServiceWithNoInputsIsNotOnTheDriversList(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: nil,
	}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	var rows int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_materialization WHERE service_id=$1`, f.serviceID).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 0 {
		t.Error("a service with an empty SLI was queued for materialization")
	}

	// …and declaring inputs later DOES put it on the list.
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 1, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("second declaration: %v", err)
	}
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_materialization WHERE service_id=$1`, f.serviceID).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Error("declaring reliability inputs did not start materialization")
	}
}

// materialization_start never moves. A later revision cannot make history begin somewhere
// else, and letting it would silently redefine what a complete window covers.
func TestMaterializationStartIsFixedByTheFirstDeclarationThatHasInputs(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	from := time.Now().UTC().Add(-2 * time.Hour)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	var first time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT materialization_start FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&first); err != nil {
		t.Fatalf("read start: %v", err)
	}

	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http, f.redis},
	}, 1, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("second declaration: %v", err)
	}
	var second time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT materialization_start FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&second); err != nil {
		t.Fatalf("reread start: %v", err)
	}
	if !second.Equal(first) {
		t.Errorf("materialization_start moved %s -> %s on a later revision", first, second)
	}
}

// §10.4 covers agent historical backfill by name, and the shipped code went straight to the
// pool with raw inserts — so a backfilled result was invisible to the seal handshake: no
// dirty mark, no repair, and a sealed window that silently disagreed with the raw table it
// was computed from.
func TestHistoricalBackfillGoesThroughTheSealHandshake(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)

	ts := time.Now().UTC().Add(-25 * time.Minute)
	bucket := bucketOf(t, st, ctx, ts)
	if got := ingestGeneration(t, st, ctx, f.serviceID, bucket); got != 0 {
		t.Fatalf("bucket already marked: %d", got)
	}

	inserted, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: ts, Up: true},
	})
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if inserted != 1 {
		t.Fatalf("inserted %d, want 1", inserted)
	}
	if got := ingestGeneration(t, st, ctx, f.serviceID, bucket); got != 1 {
		t.Fatalf("ingest generation = %d after a historical insert, want 1", got)
	}

	// …and a row absorbed by ON CONFLICT DO NOTHING changed nothing, so it must NOT mark the
	// bucket again. The handshake is gated on actual insertion, not on having been asked.
	if _, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: ts, Up: true},
	}); err != nil {
		t.Fatalf("re-backfill: %v", err)
	}
	if got := ingestGeneration(t, st, ctx, f.serviceID, bucket); got != 1 {
		t.Errorf("ingest generation = %d after a duplicate that inserted nothing, want 1", got)
	}
}

// Evidence arriving BEHIND the watermark makes a sealed number wrong. The mark alone cannot
// fix it — ordinary materialization refuses to touch a sealed bucket and the driver has
// already walked past — so the correction has to be queued with the heartbeat that caused it.
func TestLateDataBehindTheWatermarkQueuesItsOwnRepair(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := adoptedService(t, st, ctx)

	// Seal a stretch through the product path.
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	for i := 0; i < 5; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}
	leaderSliceFor(t, st, ctx, 60)
	through := sealedThrough(t, st, ctx, f.serviceID)
	if through == nil {
		t.Fatal("nothing sealed; the rest of this test would prove nothing")
	}

	// A result for a bucket well inside the sealed window arrives now.
	late := base.Add(2*time.Minute + 30*time.Second)
	if !late.Before(*through) {
		t.Fatalf("test setup: %s is not behind the watermark %s", late, *through)
	}
	if _, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: late, Up: false},
	}); err != nil {
		t.Fatalf("late backfill: %v", err)
	}

	var queued int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_repair_ranges
		  WHERE service_id=$1 AND reason='late_data' AND state='pending'`,
		f.serviceID).Scan(&queued); err != nil {
		t.Fatalf("count: %v", err)
	}
	if queued == 0 {
		t.Fatal("late data behind the watermark queued no repair; the sealed number stays wrong forever")
	}

	// And running the queue actually changes it.
	before, _ := readFact(t, st, ctx, f.serviceID, domain.FloorToBucket(late))
	drainRepair(t, st, ctx)
	after, _ := readFact(t, st, ctx, f.serviceID, domain.FloorToBucket(late))
	if after.bad == before.bad {
		t.Errorf("the sealed bucket still reports bad_us=%d after a DOWN result arrived late", after.bad)
	}
}

// A late observation is not evidence about its own minute only: sample-and-hold keeps it in
// force until the member's StaleAfter, so it changes every sealed bucket it holds into. A repair
// scoped to the arrival's own bucket leaves the later ones stating UNKNOWN for time the product
// now knows was GOOD (iter-0198, finding 5).
func TestLateDataRepairCoversEveryBucketTheObservationHoldsInto(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := adoptedService(t, st, ctx)

	// No observation at all: the adopted stretch seals UNKNOWN.
	leaderSliceFor(t, st, ctx, 60)
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	next := base.Add(domain.CanonicalBucket)
	through := sealedThrough(t, st, ctx, f.serviceID)
	if through == nil || !next.Add(domain.CanonicalBucket).Before(*through) {
		t.Fatalf("test setup: %s..%s is not sealed (sealed_through=%v)", base, next, through)
	}
	if fact, ok := readFact(t, st, ctx, f.serviceID, next); !ok || fact.unknown != domain.CanonicalBucket.Microseconds() {
		t.Fatalf("test setup: %s is not a wholly UNKNOWN sealed fact: %+v ok=%v", next, fact, ok)
	}

	// The fixture's members run every 30 s, so StaleAfter is the 90 s floor: a GOOD at
	// base+30s is in force until base+2m and covers the whole of `next`.
	late := base.Add(30 * time.Second)
	if _, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: late, Up: true},
	}); err != nil {
		t.Fatalf("late backfill: %v", err)
	}

	var covered int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_repair_ranges
		  WHERE service_id=$1 AND reason='late_data' AND state='pending'
		    AND range_start <= $2 AND range_end > $2`,
		f.serviceID, next).Scan(&covered); err != nil {
		t.Fatalf("count: %v", err)
	}
	if covered == 0 {
		t.Errorf("no pending late_data repair covers %s, which the late observation holds into", next)
	}

	drainRepair(t, st, ctx)
	after, _ := readFact(t, st, ctx, f.serviceID, next)
	if after.good != domain.CanonicalBucket.Microseconds() {
		t.Errorf("%s after repair: good_us=%d unknown_us=%d, want the whole bucket GOOD",
			next, after.good, after.unknown)
	}
}

// An observation's reach is not its own StaleAfter: it stays the member's carry-in until the NEXT
// observation, and a LATER epoch with a longer StaleAfter makes it fresh again there — even when that
// epoch begins after the old deadline (iter-0198 review, Important 1). The second epoch is opened by
// the product path (an interval change); its effective instant is moved into the past by SQL only to
// model time having passed since that change.
func TestLateDataRepairReachesALaterEpochThatRefreshesTheObservation(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := adoptedService(t, st, ctx)

	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	m, err := st.GetMonitor(ctx, f.http)
	if err != nil {
		t.Fatalf("get monitor: %v", err)
	}
	m.IntervalSeconds = 120 // StaleAfter 3 × 120 s = 360 s, against 90 s before
	if _, err := st.UpdateMonitor(ctx, m); err != nil {
		t.Fatalf("update monitor: %v", err)
	}
	later := base.Add(3 * time.Minute) // after the first epoch's 12:02 deadline, not at it
	tag, err := st.pool.Exec(ctx, `
		UPDATE service_evaluation_epochs SET effective_at = $2
		 WHERE id = (SELECT id FROM service_evaluation_epochs
		              WHERE service_id = $1 AND state = 'effective'
		              ORDER BY epoch_seq DESC LIMIT 1)`, f.serviceID, later)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("model the second epoch's age: %v rows=%d", err, tag.RowsAffected())
	}

	leaderSliceFor(t, st, ctx, 60)
	probe := base.Add(4 * time.Minute)
	through := sealedThrough(t, st, ctx, f.serviceID)
	if through == nil || !probe.Add(domain.CanonicalBucket).Before(*through) {
		t.Fatalf("test setup: %s is not sealed (sealed_through=%v)", probe, through)
	}
	if fact, _ := readFact(t, st, ctx, f.serviceID, probe); fact.unknown != domain.CanonicalBucket.Microseconds() {
		t.Fatalf("test setup: %s is not wholly UNKNOWN before the late arrival: %+v", probe, fact)
	}

	if _, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: base.Add(30 * time.Second), Up: true},
	}); err != nil {
		t.Fatalf("late backfill: %v", err)
	}
	drainRepair(t, st, ctx)

	// Under the second epoch the GOOD at base+30s is fresh until base+6m30s.
	if after, _ := readFact(t, st, ctx, f.serviceID, probe); after.good != domain.CanonicalBucket.Microseconds() {
		t.Errorf("%s after repair: good_us=%d unknown_us=%d, want GOOD — the later epoch refreshes the observation",
			probe, after.good, after.unknown)
	}
}

// Past its deadline the late observation still changes the bucket: the member is no longer
// `no_observation` but `stale`, and that reason is what survives raw retention (§10.3). Durations do
// not move, so a duration-only range misses it (iter-0198 review, Important 2).
func TestLateDataRepairRewritesTheUnknownReasonPastTheDeadline(t *testing.T) {
	// On a context that only stops a hang: the store's 60 s test context bounded sixty slices of
	// materialization and a repair drain, work that scales with the host, and at the gate's density
	// it ran out in the slices (`service slice 0: timeout: context deadline exceeded`, `re-elect:
	// store: acquire leader conn: context deadline exceeded`, iter-0232 round 6 gates).
	st, _ := declStore(t)
	ctx := sliceLoopContext(t)
	f := adoptedService(t, st, ctx)

	leaderSliceFor(t, st, ctx, 60)
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	probe := base.Add(5 * time.Minute) // far past the 90 s deadline of a GOOD at base+30s
	through := sealedThrough(t, st, ctx, f.serviceID)
	if through == nil || !probe.Add(domain.CanonicalBucket).Before(*through) {
		t.Fatalf("test setup: %s is not sealed (sealed_through=%v)", probe, through)
	}
	reason := func() string {
		t.Helper()
		var r string
		if err := st.pool.QueryRow(ctx,
			`SELECT COALESCE(provenance->'Unknown'->0->>'Reason', '')
			   FROM service_reliability_buckets WHERE service_id=$1 AND bucket_start=$2`,
			f.serviceID, probe).Scan(&r); err != nil {
			t.Fatalf("read provenance: %v", err)
		}
		return r
	}
	if got := reason(); got != string(reliability.ReasonNoObservation) {
		t.Fatalf("test setup: %s reason = %q, want no_observation before the late arrival", probe, got)
	}

	if _, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{
		{MonitorID: f.http, Ts: base.Add(30 * time.Second), Up: true},
	}); err != nil {
		t.Fatalf("late backfill: %v", err)
	}
	drainRepair(t, st, ctx)

	if got := reason(); got != string(reliability.ReasonStale) {
		t.Errorf("%s reason = %q after repair, want stale: the member HAS reported, it went quiet", probe, got)
	}
}

// The fan-out cap must be refused where it is EXCEEDED, not enforced later by a kill switch.
//
// It lived only inside noteHeartbeatForServices, which runs in the HEARTBEAT's transaction.
// So the 26th declaration of a monitor was accepted happily and then broke ingest for that
// monitor: a service-configuration change took down core monitoring, and the error surfaced
// nowhere near the write that caused it.
func TestExceedingTheFanOutCapIsRefusedAtTheDeclarationNotAtIngest(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	// Fill the cap with services that all declare the same monitor as their SLI.
	for i := 0; i < DefaultMaxServicesPerMonitor; i++ {
		svc, err := st.CreateService(ctx, domain.Service{
			ProjectID: f.projectID, Slug: fmt.Sprintf("fanout-%d", i), Name: "Fan-out",
		})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, svc.ID, domain.ServiceDeclaration{
			Monitors: []string{f.http}, SLI: []string{f.http},
		}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
			t.Fatalf("declare %d: %v", i, err)
		}
	}

	// One more must be REFUSED…
	over, err := st.CreateService(ctx, domain.Service{ProjectID: f.projectID, Slug: "fanout-over", Name: "Over"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, _, err = st.PutServiceDeclaration(ctx, f.projectID, over.ID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor)
	if !errors.Is(err, ErrMonitorInTooManyServices) {
		t.Fatalf("got %v, want ErrMonitorInTooManyServices", err)
	}

	// …and, the part that actually mattered: the monitor still ingests.
	out := beat(t, st, ctx, f.http, time.Now().UTC().Add(-30*time.Second), true)
	if !out.Inserted {
		t.Fatal("a heartbeat was lost after the cap was reached; a service edit must never break core monitoring")
	}
}

// A declaration cannot name an unbounded evaluation context: the epoch snapshots every member
// and the reducer's breakpoint set grows with them.
func TestAnOversizedDeclarationIsRefused(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	huge := make([]string, DefaultMaxMembersPerRevision+1)
	for i := range huge {
		huge[i] = f.http
	}
	// Distinct ids are what the cap counts, so build them from real monitors where possible
	// and fall back to the same one — dedup happens before the check, so use unique strings.
	for i := range huge {
		huge[i] = fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
	}
	_, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: huge, SLI: nil,
	}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor)
	if !errors.Is(err, ErrTooManyMembers) {
		t.Fatalf("got %v, want ErrTooManyMembers", err)
	}
}

// Deleting a monitor a service declares must REMOVE ITS REACH, as a declaration in its own
// right — not fail, and not silently drop the reference.
//
// The deferred FK on service_member_refs fired at COMMIT and rejected the delete outright,
// including the ordinary case of an operator removing a UI monitor from a UI service. §19.30
// requires the §15.1 matrix, and none of it existed.
func TestDeletingADeclaredMonitorRetiresItAsASystemRevision(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)

	before, _, _, revBefore, err := currentDeclarationTx2(t, st, ctx, f.serviceID)
	if err != nil {
		t.Fatalf("read declaration: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("fixture declares %d monitors, want 2", len(before))
	}

	// The redis monitor is in the CONTEXT but not the SLI; deleting it must still work and
	// must still be recorded.
	if err := st.DeleteMonitor(ctx, f.redis); err != nil {
		t.Fatalf("deleting a declared monitor was refused: %v", err)
	}

	monitors, sli, _, revAfter, err := currentDeclarationTx2(t, st, ctx, f.serviceID)
	if err != nil {
		t.Fatalf("reread declaration: %v", err)
	}
	if revAfter != revBefore+1 {
		t.Errorf("revision %d -> %d; the change to what the service measures was not declared", revBefore, revAfter)
	}
	for _, id := range append(append([]string{}, monitors...), sli...) {
		if id == f.redis {
			t.Fatal("the deleted monitor is still declared")
		}
	}
	if len(monitors) != 1 || len(sli) != 1 {
		t.Errorf("monitors=%v sli=%v — the rewrite changed more than the one member it had to", monitors, sli)
	}

	// The consequence is on the record, and says it was a consequence.
	var author string
	if err := st.pool.QueryRow(ctx,
		`SELECT created_by FROM service_definition_revisions
		  WHERE service_id=$1 ORDER BY revision DESC LIMIT 1`, f.serviceID).Scan(&author); err != nil {
		t.Fatalf("read author: %v", err)
	}
	if author != "system:monitor-deleted" {
		t.Errorf("author = %q, want the system attribution", author)
	}
	var audits int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_logs WHERE action='service.member_retired' AND target LIKE '%'||$1||'%'`,
		f.redis).Scan(&audits); err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if audits == 0 {
		t.Error("a service's declared inputs shrank with no audit row")
	}
}

// A monitor no service declares deletes exactly as before: zero services costs nothing.
func TestDeletingAnUndeclaredMonitorIsUnaffected(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	if err := st.DeleteMonitor(ctx, f.synthetic); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var revisions int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_definition_revisions WHERE service_id=$1`, f.serviceID).Scan(&revisions); err != nil {
		t.Fatalf("count: %v", err)
	}
	if revisions != 1 {
		t.Errorf("%d revisions after deleting a monitor no service declares, want 1", revisions)
	}
}

// currentDeclarationTx2 reads the declaration in force through the pool, for assertions.
func currentDeclarationTx2(t *testing.T, st *Store, ctx context.Context, serviceID string) (
	monitors, sli []string, policies domain.ServicePolicies, revision int64, err error,
) {
	t.Helper()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		return nil, nil, policies, 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	return currentDeclarationTx(ctx, tx, serviceID)
}

// The forward pass must honour its deadline THROUGH a blocking statement, not only between
// buckets.
//
// The scheduler gives it a slice precisely so dispatch is serviced in between; a slice that
// can block indefinitely inside one bucket defeats the bound entirely. And the repair path's
// session timeouts do not cover this: the forward pass runs only when the repair queue was
// empty, so the connection may still carry `statement_timeout = 0`.
func TestForwardMaterializationHonoursItsDeadlineWhileBlocked(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)
	from := time.Now().UTC().Add(-30 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}

	// Hold the ingest row for the very first bucket the driver will reach, so its upsert
	// blocks on a live lock rather than merely being slow.
	var cursor time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT COALESCE(materialized_through, materialization_start) FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&cursor); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	blocker, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck // released below
	if _, err := blocker.Exec(ctx,
		`INSERT INTO service_bucket_ingest (service_id, project_id, bucket_start, ingest_generation)
		 VALUES ($1,$2,$3,0)`, f.serviceID, f.projectID, cursor); err != nil {
		t.Fatalf("hold the bucket: %v", err)
	}

	started := time.Now()
	deadline := started.Add(250 * time.Millisecond)
	if _, err := st.AdvanceServiceMaterializationOn(ctx, st.pool, deadline); err == nil {
		t.Log("the slice returned without error; only its duration is under test here")
	}
	spent := time.Since(started)
	_ = blocker.Rollback(ctx)

	// Generous margin over the 250ms budget: what is being asserted is that the slice is
	// BOUNDED, not that it is precise.
	if spent > 3*time.Second {
		t.Fatalf("the slice blocked for %s against a 250ms deadline; the scheduler's dispatch tick waits behind it", spent)
	}
}

// A service that declared silence and came back must be able to report again.
//
// Contiguity says a hole holds the watermark, and that is right for a stall — the system owes
// those buckets. It is wrong for a period the service DECLARED it was measuring nothing: there
// are no facts because a human said there should be none. iter-0125 made no distinction, so
// `sealed_through` stopped in front of the empty period forever and every phase-2 window would
// anchor at a timestamp from before it. Invariant 34 covers an always-empty service; this is
// the nonempty → empty → nonempty transition.
func TestAServiceThatDeclaredSilenceCanReportAgain(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := seedDeclaration(t, st, ctx)

	from := time.Now().UTC().Add(-40 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("first declaration: %v", err)
	}
	early := domain.FloorToBucket(time.Now().UTC().Add(-35 * time.Minute))
	for i := 0; i < 3; i++ {
		beat(t, st, ctx, f.http, early.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}
	leaderSliceFor(t, st, ctx, 80)
	if sealedThrough(t, st, ctx, f.serviceID) == nil {
		t.Fatal("nothing sealed in the first era; the rest of this test would prove nothing")
	}

	// Declare silence…
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: nil,
	}, 1, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("empty declaration: %v", err)
	}
	leaderSliceFor(t, st, ctx, 80)

	// …and come back.
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 2, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("third declaration: %v", err)
	}

	// The era moved forward and the watermark restarts inside it rather than being pinned
	// behind the silence.
	var era time.Time
	var through *time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT era_start, sealed_through FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&era, &through); err != nil {
		t.Fatalf("read era: %v", err)
	}
	if !era.After(early) {
		t.Fatalf("era_start = %s, still inside the first era (%s) — the silence was treated as a stall", era, early)
	}
	if through != nil && through.Before(era) {
		t.Errorf("sealed_through = %s is behind the current era start %s", *through, era)
	}

	// Now the state the transition actually produces, made explicit.
	//
	// An era boundary is PROSPECTIVE by construction — the third declaration takes effect at
	// the next bucket — so on the product path alone the factless period only appears after a
	// bucket plus the late-arrival grace of wall-clock time, and the test would be a sleep.
	// The two things that period leaves behind are constructed instead: a real HOLE in the
	// facts where the service declared it was measuring nothing, and an era that begins after
	// it. What is under test is what the watermark does with those, not how long they took to
	// arrive.
	late := domain.FloorToBucket(time.Now().UTC().Add(-8 * time.Minute))
	if _, err := st.pool.Exec(ctx,
		`DELETE FROM service_reliability_buckets
		  WHERE service_id = $1 AND bucket_start >= $2 AND bucket_start < $3`,
		f.serviceID, early.Add(3*time.Minute), late); err != nil {
		t.Fatalf("carve the declared-silence hole: %v", err)
	}
	if _, err := st.pool.Exec(ctx,
		`UPDATE service_materialization SET era_start = $2, sealed_through = NULL, materialized_through = $2
		  WHERE service_id = $1`, f.serviceID, late); err != nil {
		t.Fatalf("rewind the era boundary: %v", err)
	}
	era = late
	for i := 0; i < 3; i++ {
		beat(t, st, ctx, f.http, late.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}
	leaderSliceFor(t, st, ctx, 120)
	after := sealedThrough(t, st, ctx, f.serviceID)
	if after == nil {
		t.Fatal("the revived service seals nothing; it can never report again")
	}
	// STRICTLY inside the new era. Walking from `materialization_start` instead would stop at
	// the very first missing bucket of the ORIGINAL era and report a watermark from before
	// the silence — a number that looks like an answer and describes the wrong period.
	if after.Before(era) || after.Equal(era) {
		t.Fatalf("sealed_through = %s is at or behind the era start %s; the watermark is answering for the era before the silence",
			*after, era)
	}
	if !after.After(late.Add(2 * time.Minute)) {
		t.Errorf("sealed_through = %s did not cover the three buckets sealed in the new era from %s", *after, late)
	}

	// materialization_start still records the earliest instant this service ever had facts
	// for — the two columns answer different questions.
	var origin time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT materialization_start FROM service_materialization WHERE service_id=$1`,
		f.serviceID).Scan(&origin); err != nil {
		t.Fatalf("read origin: %v", err)
	}
	if !origin.Before(late) {
		t.Errorf("materialization_start = %s moved with the era", origin)
	}
}
