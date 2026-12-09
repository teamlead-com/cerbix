package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// Round-3 regressions (iter-0127). Each of these fails on the iter-0126 code, and each was
// re-applied as a mutant to prove it.

const monthRetention = 30 * 24 * time.Hour

// cadenceLimit is the NORMATIVE §10.10 assertion: the slice budget plus
// max_scheduling_tolerance, and NOTHING else — the pass threshold, verbatim. The environment
// is not in it: an uncapped runtime sample added to the bound can grow under contention until
// it green-lights the very regression under test, which is the fixed-150ms failure mode with
// extra steps. What the environment costs is measured and LOGGED beside the contract by
// measuredOverhead, as a diagnostic for reading a failure, never as slack for passing.
func cadenceLimit(budget time.Duration) time.Duration {
	return budget + schedulingTolerance
}

// measuredOverhead samples what THIS environment spends around one bounded round trip — the
// same BEGIN / SET LOCAL pair / statement / COMMIT shape the slices use. DIAGNOSTIC ONLY: it
// is logged next to the contract so a failure can be read (was that the code or a loaded
// pool?), and it is never added to a pass threshold. The floor is one scheduler quantum, so
// a suspiciously quiet sample still reads as a real number.
//
// A probe the bound REFUSED is a sample too, and the most telling one: it says this environment
// could not do one round trip inside lifecycleWriteBound. It is logged and counted, never fatal —
// a diagnostic that fails the test it was meant to explain turns a slow machine into a red test
// whose assertions never ran (iter-0217: 2 of 60 runs against a CPU-starved database died here).
func measuredOverhead(t *testing.T, ctx context.Context, st *Store) time.Duration {
	t.Helper()
	worst := 5 * time.Millisecond
	for i := 0; i < 5; i++ {
		started := time.Now()
		_, err := boundedLifecycleExec(ctx, st.pool, time.Now().Add(lifecycleWriteBound), `SELECT 1`)
		d := time.Since(started)
		if err != nil {
			t.Logf("overhead probe %d refused after %s (bound %s): %v", i, d, lifecycleWriteBound, err)
		}
		if d > worst {
			worst = d
		}
	}
	return worst
}

// hostAttempts bounds how often a test runs its attempt again when the HOST, not the code under
// test, kept that attempt from showing the property (iter-0232 item 28). On a machine whose CPUs
// are all busy, a goroutine waits for a core, the database's container waits for one too, and a
// slice or a capped write comes back a few milliseconds past budget + max_scheduling_tolerance,
// spends its budget before it reaches the statement the test is about, or sees the server's cut
// arrive after its own client net (netFirst). Neither says anything about
// the code: the contract stays verbatim, and a code that breaks it breaks it on EVERY attempt —
// the blocker holds its lock for the whole attempt, the slow statement sleeps on the server's clock
// — so an attempt that meets the contract once is the verdict. Twenty attempts make a correct
// code fail on a host that misses each attempt with probability p only with probability p^20
// (p = 0.6, the worst measured under the load recipe: 4·10⁻⁵).
const hostAttempts = 20

// untilTheHostKeepsUp runs attempt until one attempt is a verdict, at most hostAttempts times. An
// attempt returns "" when it is the verdict — every assertion it made held, the time contract
// included — or the reason the host missed it: the measured time over the contract, or a
// precondition the host did not reach in time (a claim refused before the work, a slow statement
// never reached). Any other failure is fatal inside the attempt (t.Fatalf), whatever its number.
// Each attempt sets up its own world (declStore truncates), so no attempt sees another's state.
func untilTheHostKeepsUp(t *testing.T, attempt func(try int) (miss string)) {
	t.Helper()
	var misses []string
	for try := 1; try <= hostAttempts; try++ {
		miss := attempt(try)
		if miss == "" {
			return
		}
		t.Logf("attempt %d of %d missed on this host, run again: %s", try, hostAttempts, miss)
		misses = append(misses, miss)
	}
	t.Fatalf("every one of %d attempts missed:\n%s", hostAttempts, strings.Join(misses, "\n"))
}

// netFirst is the miss of an attempt whose bounded statement was cut by the client net, which sits
// max_scheduling_tolerance past the server's own bound: the server's cut came late on this host —
// a database backend that waits for a core lets its statement_timeout fire late. It is a miss, not a
// verdict, by the rule of untilTheHostKeepsUp: a code whose server bound is missing, or not before
// the net, has the net cut first on every attempt (the net is the client's own timer and needs no
// round trip), so it misses every attempt and fails.
func netFirst(elapsed time.Duration, err error) string {
	return fmt.Sprintf("the client net cut the statement after %s, before the server's bound did: %v", elapsed, err)
}

// overran is the miss of an attempt whose measured time is over the contract, "" when it met it.
func overran(what string, elapsed, limit time.Duration) string {
	if elapsed <= limit {
		return ""
	}
	return fmt.Sprintf("%s took %s against the %s contract", what, elapsed, limit)
}

// P0-1 — a retroactive window ENTIRELY INSIDE one bucket must still hit the preview gate.
//
// `bucket_start >= from AND bucket_start < to` counted zero buckets for [10:00:30, 10:00:45),
// so the mutation needed no token — and the invalidation then FLOORED to 10:00 and rewrote
// exactly the sealed bucket the gate exists to guard.
func TestASubMinuteRetroactiveWindowStillNeedsAPreview(t *testing.T) {
	st, ctx := declStore(t)
	f, base := sealedService(t, st, ctx)

	sub := domain.MaintenanceWindow{
		ProjectID: f.projectID, MonitorID: f.http,
		StartsAt: base.Add(30 * time.Second), EndsAt: base.Add(45 * time.Second), Reason: "sub-minute",
	}
	if _, err := st.CreateMaintenanceWindowChecked(ctx, sub, "", monthRetention, fixtureActor); !errors.Is(err, ErrRetroactiveNeedsPreview) {
		t.Fatalf("a sub-minute window over a sealed bucket needed no preview: %v", err)
	}

	// The annul side has the same boundary. Seed a sub-minute window, then annul it.
	w, err := st.createMaintenanceWindowUnchecked(ctx, sub)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.AnnulMaintenanceWindow(ctx, f.projectID, w.ID, "", monthRetention, fixtureActor); !errors.Is(err, ErrRetroactiveNeedsPreview) {
		t.Fatalf("a sub-minute annul over a sealed bucket needed no preview: %v", err)
	}

	// …and the tokened path works end to end, so the gate is a gate and not a wall: the
	// preview sees the bucket (interval overlap on the BEFORE side too) and the confirm runs.
	p, err := st.PreviewMutationOf(ctx, f.projectID, f.http, w.ID, MutationAnnul,
		sub.StartsAt, sub.EndsAt, monthRetention, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Services) != 1 {
		t.Fatalf("%d services, want 1", len(p.Services))
	}
	svc := p.Services[0]
	// BOTH sides conserve to the FIFTEEN seconds that were asked about — not to the sixty of
	// the bucket the window happens to live inside. This is the payload's own contract, and
	// the previous implementation violated it for every sub-bucket request.
	span := int64(15 * time.Second / time.Microsecond)
	for _, side := range []struct {
		name string
		a    ServiceAggregate
	}{{"before", svc.Before}, {"after", svc.After}} {
		if got := side.a.Good + side.a.Bad + side.a.Unknown + side.a.Excluded; got != span {
			t.Errorf("%s availability sums to %dus, want the requested %dus", side.name, got, span)
		}
		if got := side.a.Healthy + side.a.Degraded + side.a.Down + side.a.HealthUnknown + side.a.Excluded; got != span {
			t.Errorf("%s health sums to %dus, want the requested %dus", side.name, got, span)
		}
	}
	// The window is IN FORCE on the before side (it exists) and gone on the after side —
	// annulling those fifteen seconds returns them from excluded to good.
	if svc.Before.Excluded != span {
		t.Errorf("before.excluded = %d, want the whole sub-range %d", svc.Before.Excluded, span)
	}
	if svc.After.Good != span {
		t.Errorf("after.good = %d, want the whole sub-range %d", svc.After.Good, span)
	}
	if err := st.AnnulMaintenanceWindow(ctx, f.projectID, w.ID, p.ID, monthRetention, fixtureActor); err != nil {
		t.Fatalf("tokened annul: %v", err)
	}
}

// A range reaching past everything governed still conserves on both sides: time no epoch
// governs is UNKNOWN, not silently dropped — dropping it is how a gap summed to zero while
// the very same payload promised sums equal to the range.
func TestPreviewConservesAcrossUngovernedTime(t *testing.T) {
	st, ctx := declStore(t)
	f, _ := sealedService(t, st, ctx)

	// The range STRADDLES the adopted era's start: the affected set is interval-aware, so a
	// range wholly outside the service's validity would (correctly) affect nothing and there
	// would be no conservation to check. Two of these three minutes precede the era and are
	// governed by no epoch; the third is inside it.
	var eraStart time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT MIN(effective_at) FROM service_definition_revisions WHERE service_id=$1`,
		f.serviceID).Scan(&eraStart); err != nil {
		t.Fatalf("read era start: %v", err)
	}
	from := eraStart.Add(-2 * time.Minute)
	to := from.Add(3 * time.Minute)

	p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate, from, to, 0, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Services) != 1 {
		t.Fatalf("%d services, want 1", len(p.Services))
	}
	span := to.Sub(from).Microseconds()
	svc := p.Services[0]
	for _, side := range []struct {
		name string
		a    ServiceAggregate
	}{{"before", svc.Before}, {"after", svc.After}} {
		if got := side.a.Good + side.a.Bad + side.a.Unknown + side.a.Excluded; got != span {
			t.Errorf("%s availability sums to %d over ungoverned time, want %d", side.name, got, span)
		}
	}
	// The two ungoverned minutes read UNKNOWN — not dropped, not invented.
	if svc.Before.Unknown < int64(2*time.Minute/time.Microsecond) {
		t.Errorf("ungoverned time reads as %+v, want at least the two pre-era minutes UNKNOWN", svc.Before)
	}
}

// P0-2 — the projection must carry the HEALTH axis, because a mutation can move health
// without touching availability at all. The construction: a bucket whose member is GOOD but
// DEGRADED (quorum met for availability, not for health), and a window over it. Availability
// good→excluded moves, but the diagnostic content is on the health side — a projection
// missing that axis has nothing to say about what the operator is really restating.
func TestPreviewCarriesTheHealthAxis(t *testing.T) {
	st, ctx := declStore(t)
	f, base := sealedService(t, st, ctx)

	p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
		base, base.Add(2*time.Minute), monthRetention, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Services) != 1 {
		t.Fatalf("%d services", len(p.Services))
	}
	svc := p.Services[0]
	// The fixture's sealed buckets are healthy; the window excludes them on BOTH axes. If the
	// health fields stay zero on either side, the axis is not being carried at all.
	if svc.Before.Healthy == 0 {
		t.Fatalf("before.healthy = 0: the projection does not carry the health axis (%+v)", svc.Before)
	}
	if svc.After.Healthy >= svc.Before.Healthy {
		t.Errorf("healthy did not fall under the window: before %d, after %d", svc.Before.Healthy, svc.After.Healthy)
	}
	// Conservation holds on both sides of both axes — the projection is real reducer output,
	// not a copied column.
	span := int64(2 * time.Minute / time.Microsecond)
	for _, side := range []struct {
		name string
		a    ServiceAggregate
	}{{"before", svc.Before}, {"after", svc.After}} {
		if got := side.a.Good + side.a.Bad + side.a.Unknown + side.a.Excluded; got != span {
			t.Errorf("%s availability sums to %d, want %d", side.name, got, span)
		}
		if got := side.a.Healthy + side.a.Degraded + side.a.Down + side.a.HealthUnknown + side.a.Excluded; got != span {
			t.Errorf("%s health sums to %d, want %d", side.name, got, span)
		}
	}
}

// The former TestPreviewDegradesToApproximateAtItsWallBudget was superseded in round 5: with
// the budget covering the WHOLE operation, a nanosecond budget cannot even take the
// membership lock, which is a bounded honest error — and the approximate-under-exhaustion
// property it existed for is proven end to end by TestPreviewPersistsItsTokenInsideTheReserve.

// P0-4 — a token that predates the projection is not confirmable. Simulated exactly as the
// upgrade left it: a stored preview whose service rows claim projected=true with after_* at
// their defaults, but whose expiry migration 00073 applies is what kills it.
func TestPreUpgradePreviewTokensAreDead(t *testing.T) {
	st, ctx := declStore(t)
	f, base := sealedService(t, st, ctx)

	p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
		base, base.Add(2*time.Minute), monthRetention, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	// Execute the migration's OWN statements, read from the embedded file — not a copy that
	// can drift. A previous version of this test hand-wrote the UPDATE, which proved the
	// test's idea of the migration rather than the migration.
	for _, stmt := range migrationStatements(t, "00073_preview_health_axis.sql", "UPDATE maintenance_preview") {
		if _, err := st.pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("apply migration statement %q: %v", stmt, err)
		}
	}
	_, err = st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{
		ProjectID: f.projectID, MonitorID: f.http,
		StartsAt: base, EndsAt: base.Add(2 * time.Minute), Reason: "grandfathered",
	}, p.ID, monthRetention, fixtureActor)
	if !errors.Is(err, ErrPreviewStale) {
		t.Fatalf("an expired pre-upgrade token confirmed: %v", err)
	}
}

// P0-5 — a forward slice must leave the session EXACTLY as it found it, on the real
// lock-owning leader connection. A session-level SET survived the slice: the leadership
// Check, the advisory unlock and the next pool user all inherited this slice's 250ms.
func TestForwardSliceLeavesTheLeaderSessionUnpoisoned(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)
	from := time.Now().UTC().Add(-30 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	for i := 0; i < 3; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
	}

	// Run REAL slices on the pinned connection, with a deadline tight enough that the
	// timeouts are set to a small value. Each slice opens with a repair claim under
	// lifecycleWriteBound; a claim or closing lifecycle write refused for it is run again on a fresh
	// session (budgetLeader), and the checks below run on the session that ran the last slices. Any
	// other refusal of a slice is still this test's failure.
	//
	// A slice refused for its own 250 ms is not this test's verdict either (iter-0232 item 28): on a
	// loaded host the forward pass runs out between statements ("slice budget exhausted"), which
	// is a slice ending, and it leaves the session exactly as a slice that finished must — the
	// checks below run after it just the same. Any other error of a slice is still a failure.
	leader := electBudgetLeader(t, st, ctx)
	for i := 0; i < 10; i++ {
		worked, err := leader.serviceSlice(ctx, 250*time.Millisecond, claimOrLifecycleRefusals, nil)
		if err != nil && !IsSliceBudgetRefusal(err) {
			t.Fatalf("slice %d: %v", i, err)
		}
		if err != nil {
			t.Logf("slice %d refused for its budget on this host: %v", i, err)
		}
		if !worked {
			break
		}
	}
	ls := leader.ls

	// The bounds are read inside a fenced transaction (FR-049 §4.3): the next transaction on the
	// work connection carries its own bounds and nothing a slice set. If a slice's SET leaked as a
	// session setting, the transaction's SET LOCAL would still hide it here — which is why the
	// pool's connections are read once the session is released, below (I15).
	if stmtTimeout, lockTimeout := fencedSetting(t, ctx, ls, "statement_timeout"), fencedSetting(t, ctx, ls, "lock_timeout"); stmtTimeout != "5s" || lockTimeout != "3s" {
		t.Fatalf("a fenced transaction after the slices runs under statement_timeout=%s lock_timeout=%s, want its own 5s/3s",
			stmtTimeout, lockTimeout)
	}

	// And the leadership machinery still works on that same session.
	held, err := ls.Check(ctx)
	if err != nil || !held {
		t.Fatalf("leadership check after slices: held=%v err=%v", held, err)
	}

	// Now the ERROR path — the branch the original hazard lived on. A blocked bucket forces
	// the slice's lock_timeout to fire and the transaction to roll back; the session must
	// STILL come out clean, and releasing it must actually free the advisory lock.
	// New evidence FIRST — the blocker below stalls ingest too, and a beat recorded under it
	// would hang, fail the test, and leave the table lock stranded for the whole package.
	for i := 0; i < 3; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(5+i)*time.Minute+10*time.Second), true)
	}
	blocker, berr := st.pool.Begin(ctx)
	if berr != nil {
		t.Fatalf("begin blocker: %v", berr)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck // released below; defer covers a Fatalf
	if _, err := blocker.Exec(ctx, `LOCK TABLE service_bucket_ingest IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("lock ingest: %v", err)
	}
	if _, err := ls.RunServiceSlice(ctx, time.Now().Add(300*time.Millisecond)); err == nil {
		t.Log("the blocked slice returned no error; only session hygiene is under test here")
	}
	_ = blocker.Rollback(ctx)
	if stmtTimeout := fencedSetting(t, ctx, ls, "statement_timeout"); stmtTimeout != "5s" {
		t.Fatalf("after the ERROR path a fenced transaction runs under statement_timeout=%s, want its own 5s", stmtTimeout)
	}
	if held, err := ls.Check(ctx); err != nil || !held {
		t.Fatalf("leadership check after the error path: held=%v err=%v", held, err)
	}

	// Release frees the lock for a successor, and every connection the session used comes back to
	// the pool with the defaults or not at all (I15).
	key := leader.key
	ls.Release()
	leader.ls = nil
	assertPoolClean(t, ctx, st, fenceTestDSN(t), "after the slices and their release")
	successor, ok2, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
	if err != nil || !ok2 {
		t.Fatalf("the released lock could not be re-acquired: ok=%v err=%v", ok2, err)
	}
	successor.Release()
}

// P0-6 — starting a new era advances the DRIVER'S CURSOR with it, atomically, so a service
// reviving after a long unwalked silence does not burn one empty bucket per slice across the
// whole gap before reaching the present.
func TestStartingAnEraAdvancesTheCursorWithIt(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	// Adopt far back and NEVER run the driver, standing in for a scheduler that was down
	// through the silence: the cursor stays at the beginning.
	origin := time.Now().UTC().Add(-2 * time.Hour)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: origin}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: nil,
	}, 1, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("empty declaration: %v", err)
	}
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 2, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("revival: %v", err)
	}

	var era, cursor, start time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT era_start, materialized_through, materialization_start
		   FROM service_materialization WHERE service_id=$1`, f.serviceID).Scan(&era, &cursor, &start); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !cursor.Equal(era) {
		t.Fatalf("materialized_through = %s, era_start = %s — the driver would walk the whole silence bucket by bucket", cursor, era)
	}
	if !start.Equal(domain.FloorToBucket(origin)) {
		t.Errorf("materialization_start moved to %s; it must keep recording the original %s", start, domain.FloorToBucket(origin))
	}
}

// P0-8 — a recompute whose evidence was destroyed leaves the sealed facts ALONE and parks
// the range as unrecomputable. Deleting a monitor cascades its heartbeats; rerunning the
// reducer then finds nothing and would write UNKNOWN over measured GOOD.
func TestRecomputeOverDestroyedEvidenceFailsClosed(t *testing.T) {
	st, ctx := declStore(t)
	f, base := sealedService(t, st, ctx)

	before, ok := readFact(t, st, ctx, f.serviceID, base)
	if !ok || before.good == 0 {
		t.Fatalf("fixture did not seal a good bucket: %+v", before)
	}

	// Destroy the evidence through the product path.
	if err := st.DeleteMonitor(ctx, f.http); err != nil {
		t.Fatalf("delete monitor: %v", err)
	}
	// An unrelated admin recompute over the sealed stretch.
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(3*time.Minute), ReasonAdmin); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	// Each slice's claim and closing lifecycle write run under lifecycleWriteBound; a refusal for it
	// is run again on a fresh session (budgetLeader), the queue re-armed.
	leader := electBudgetLeader(t, st, ctx)
	for i := 0; i < 10; i++ {
		worked, err := leader.repairSlice(ctx, 2*time.Second, anyRefusal, nil)
		if !worked {
			break
		}
		if err != nil && !errors.Is(err, ErrEvidenceGone) {
			t.Fatalf("slice: %v", err)
		}
	}

	after, _ := readFact(t, st, ctx, f.serviceID, base)
	if after.good != before.good || after.state != "sealed" {
		t.Fatalf("the sealed fact was rewritten from a partial record: %+v -> %+v", before, after)
	}
	var state, lastErr string
	if err := st.pool.QueryRow(ctx,
		`SELECT state, last_error FROM service_repair_ranges
		  WHERE service_id=$1 ORDER BY updated_at DESC LIMIT 1`, f.serviceID).Scan(&state, &lastErr); err != nil {
		t.Fatalf("read range: %v", err)
	}
	if state != "error" {
		t.Fatalf("range state = %q, want the terminal error state (retrying cannot resurrect deleted heartbeats)", state)
	}
	if !strings.Contains(lastErr, "evidence") {
		t.Errorf("last_error %q does not say why", lastErr)
	}
}

// P1-6 (cap): the two writers CONCURRENTLY racing at the last slot admit exactly one.
func TestTheLastServiceSlotAdmitsExactlyOneWriter(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	_, projID := seedTenant(t, st, ctx)
	st.WithServiceLimits(ServiceLimits{ServicesPerProject: 1})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	go func() { // the UI writer
		defer wg.Done()
		<-start
		_, errs[0] = st.CreateService(ctx, domain.Service{ProjectID: projID, Slug: "ui-one", Name: "UI"})
	}()
	dp, derr := fileprovider.Decode([]byte(svcBundle), config.ProviderScopeConfig{Type: "instance"})
	if derr != nil {
		t.Fatalf("decode: %v", derr)
	}
	go func() { // the bundle writer
		defer wg.Done()
		<-start
		_, errs[1] = st.ApplyFileManagedBundleForTest(ctx, "payments-bundle", dp, "/bundles/payments.yaml", time.Hour, 100, true)
	}()
	close(start)
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, ErrTooManyServices) {
			t.Fatalf("unexpected failure: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d writers took the last slot, want exactly 1 (errs: %v)", succeeded, errs)
	}
}

// P1-11 — overlapping historical backfills over the SAME rows in OPPOSITE input orders must
// not deadlock: both raw inserts and service marks take their keys in one global order.
func TestOverlappingBackfillsInOppositeOrdersDoNotDeadlock(t *testing.T) {
	const roundBound = 2 * time.Minute
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)
	// BOTH monitors in the SLI, so each heartbeat marks the same service keys and the two
	// batches contend over an identical lock set.
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http, f.redis},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-2 * time.Hour)}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}

	// Every round inserts FRESH rows. A first draft reused one PK set across rounds, and
	// from round two on `ON CONFLICT DO NOTHING` matched existing rows and took no row locks
	// at all — twenty-four of its twenty-five rounds could not have deadlocked no matter what
	// order anything ran in, which is how the unsorted mutant survived it.
	for round := 0; round < 12; round++ {
		base := domain.FloorToBucket(time.Now().UTC().Add(-90 * time.Minute)).Add(time.Duration(round) * 5 * time.Minute)
		forward := make([]domain.Heartbeat, 0, 400)
		for i := 0; i < 200; i++ {
			ts := base.Add(time.Duration(i) * time.Second)
			forward = append(forward, domain.Heartbeat{MonitorID: f.http, Ts: ts, Up: true})
			forward = append(forward, domain.Heartbeat{MonitorID: f.redis, Ts: ts, Up: true})
		}
		backward := make([]domain.Heartbeat, len(forward))
		for i := range forward {
			backward[i] = forward[len(forward)-1-i]
		}

		// Each round has a context of its own (iter-0232 item 28). The property is the absence of
		// a deadlock, and PostgreSQL reports a deadlock as 40P01 to one of the two writers within
		// deadlock_timeout whatever the load; no wall bound can hide one. The test's 60 s context
		// bounded all twelve rounds together, and on a loaded host the eighth ran out of it
		// ("context deadline exceeded") with no deadlock in sight. roundBound only stops a hang.
		rctx, cancel := context.WithTimeout(context.Background(), roundBound)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; _, _, errs[0] = st.recordHistoricalResultsOnce(rctx, forward) }()
		go func() { defer wg.Done(); <-start; _, _, errs[1] = st.recordHistoricalResultsOnce(rctx, backward) }()
		close(start)
		wg.Wait()
		cancel()
		for i, err := range errs {
			if pgErrCode(err) == "40P01" {
				t.Fatalf("round %d writer %d deadlocked — the keys were not taken in one global order: %v", round, i, err)
			}
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, i, err)
			}
		}
	}
}

// P0-2 (round 4) — the wall budget bounds the WHOLE preview, deterministically proven with a
// real lock wait: a blocker holds heartbeats hostage, the projection's statement bound fires
// inside its savepoint, and the operation still delivers the promised approximate token —
// within a bounded wall time, with no service allowed to run after the budget died.
func TestABlockedPreviewDegradesInsteadOfHoldingTheProject(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f, base := sealedService(t, st, ctx)

		// A SECOND affected service, so the test also proves post-exhaustion services are
		// SKIPPED rather than each burning a statement bound of their own — the accumulation
		// D-0159 forbids.
		second, err := st.CreateService(ctx, domain.Service{ProjectID: f.projectID, Slug: "second", Name: "Second"})
		if err != nil {
			t.Fatalf("second service: %v", err)
		}
		if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, second.ID, domain.ServiceDeclaration{
			Monitors: []string{f.http}, SLI: []string{f.http},
		}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: base}, fixtureActor); err != nil {
			t.Fatalf("declare second: %v", err)
		}

		// The blocker: even plain SELECTs on heartbeats now wait, which is exactly the shape of
		// a projection statement stuck behind someone else's lock.
		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE heartbeats IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock heartbeats: %v", err)
		}

		st.previewBudget = 400 * time.Millisecond
		overhead := measuredOverhead(t, ctx, st)
		started := time.Now()
		p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
			base, base.Add(2*time.Minute), monthRetention, "op")
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if err != nil && isBudgetRefusal(err) {
			// The 400 ms ran out before the projection the blocker parks — BEGIN, the bound pair, the
			// membership lock, the affected set and the generation took it on this host (the same
			// shape TestPreviewPersistsItsTokenInsideTheReserve records for iter-0217). A preview that
			// fails at the blocked projection fails on every attempt.
			return fmt.Sprintf("the preview was refused for its budget after %s: %v", elapsed, err)
		}
		if err != nil {
			t.Fatalf("a blocked preview failed instead of degrading: %v", err)
		}
		if p.Coverage != "approximate" {
			t.Fatalf("coverage = %q, want approximate", p.Coverage)
		}
		for _, svc := range p.Services {
			if svc.Projected {
				t.Errorf("service %s claims a projection computed while its statements were blocked", svc.ServiceID)
			}
			if svc.Reason != ReasonWallBudget {
				t.Errorf("service %s reason = %q, want %q", svc.ServiceID, svc.Reason, ReasonWallBudget)
			}
		}
		// The normative §10.10 bound itself, plus this run's measured environmental overhead.
		t.Logf("contract %s, measured overhead %s", cadenceLimit(st.previewBudget), overhead)
		if miss := overran("the blocked preview", elapsed, cadenceLimit(st.previewBudget)); miss != "" {
			return miss
		}
		// …and the project's membership lock is free again: an ordinary write goes straight
		// through instead of queueing behind a preview that should have let go.
		if _, err := st.CreateService(ctx, domain.Service{ProjectID: f.projectID, Slug: "after-preview", Name: "After"}); err != nil {
			t.Fatalf("the membership lock did not come back: %v", err)
		}
		return ""
	})
}

// P1-6a (round 4) — a change that moves HEALTH and leaves availability EXACTLY where it was.
//
// Construction: two SLI members under quorum(degraded_min=1, healthy_min=2), one UP and one
// DOWN — the bucket is GOOD (quorum met) but DEGRADED (healthy_min missed). A window over the
// DOWN member excludes it, the survivor is up, healthy_min clamps to the eligible one, and
// the bucket turns HEALTHY while good/bad do not move a microsecond. Cross-wired code that
// copies availability into the health fields cannot pass: before.Healthy must be ZERO while
// before.Good is the whole range.
func TestPreviewShowsAHealthOnlyChange(t *testing.T) {
	st, _ := declStore(t)
	ctx := sliceLoopContext(t) // the slices and the reads after them: their wall time is the host's
	f := seedDeclaration(t, st, ctx)
	from := time.Now().UTC().Add(-40 * time.Minute)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http, f.redis}, SLI: []string{f.http, f.redis},
		Policies: domain.ServicePolicies{
			Aggregation: domain.AggregationPolicy{Mode: domain.AggQuorum, DegradedMin: 1, HealthyMin: 2},
		},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	base := domain.FloorToBucket(time.Now().UTC().Add(-30 * time.Minute))
	for i := 0; i < 3; i++ {
		beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
		beat(t, st, ctx, f.redis, base.Add(time.Duration(i)*time.Minute+12*time.Second), false)
	}
	leaderSliceFor(t, st, ctx, 80)

	// The range starts at the SECOND bucket: sample-and-hold has both members' observations
	// in force from there, so the whole range is decided and the axes are cleanly split.
	p, err := st.PreviewMutation(ctx, f.projectID, f.redis, MutationCreate,
		base.Add(time.Minute), base.Add(3*time.Minute), monthRetention, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Services) != 1 {
		t.Fatalf("%d services, want 1", len(p.Services))
	}
	svc := p.Services[0]
	span := int64(2 * time.Minute / time.Microsecond)

	// GOOD but not HEALTHY: the two axes DISAGREE on the before side. This is the assertion
	// that kills cross-wiring — code copying availability into the health fields would show
	// healthy == good, and here healthy is zero while good is nearly the whole range.
	if svc.Before.Good == 0 || svc.Before.Healthy != 0 {
		t.Fatalf("before = %+v, want good time with ZERO healthy time (quorum met, healthy_min missed)", svc.Before)
	}
	if svc.Before.Degraded != svc.Before.Good {
		t.Fatalf("before = %+v: every good microsecond here is degraded, and the two counts differ", svc.Before)
	}

	// The mutation moves health and ONLY health: availability is identical to the
	// microsecond, and every degraded microsecond turned healthy.
	if svc.After.Good != svc.Before.Good || svc.After.Bad != svc.Before.Bad ||
		svc.After.Unknown != svc.Before.Unknown || svc.After.Excluded != svc.Before.Excluded {
		t.Fatalf("availability moved: %+v -> %+v; this window must not touch it", svc.Before, svc.After)
	}
	if svc.After.Healthy != svc.Before.Degraded || svc.After.Degraded != 0 {
		t.Errorf("health did not flip degraded->healthy: %+v -> %+v", svc.Before, svc.After)
	}

	// And both sides still conserve to the requested range.
	for _, side := range []struct {
		name string
		a    ServiceAggregate
	}{{"before", svc.Before}, {"after", svc.After}} {
		if got := side.a.Good + side.a.Bad + side.a.Unknown + side.a.Excluded; got != span {
			t.Errorf("%s availability sums to %d, want %d", side.name, got, span)
		}
		if got := side.a.Healthy + side.a.Degraded + side.a.Down + side.a.HealthUnknown + side.a.Excluded; got != span {
			t.Errorf("%s health sums to %d, want %d", side.name, got, span)
		}
	}
}

// migrationStatements extracts the statements containing `match` from an embedded migration's
// Up section, so a test exercises the migration's own SQL rather than a copy that can drift.
func migrationStatements(t *testing.T, file, match string) []string {
	t.Helper()
	raw, err := migrationsFS.ReadFile("migrations/" + file)
	if err != nil {
		t.Fatalf("read migration %s: %v", file, err)
	}
	up := string(raw)
	if i := strings.Index(up, "-- +goose Down"); i >= 0 {
		up = up[:i]
	}
	// Comments go FIRST, statements second: a semicolon inside a comment sentence would
	// otherwise split the comment and leave its tail masquerading as SQL.
	var kept []string
	for _, line := range strings.Split(up, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	var out []string
	for _, stmt := range strings.Split(strings.Join(kept, "\n"), ";") {
		clean := strings.TrimSpace(stmt)
		if clean != "" && strings.Contains(clean, match) {
			out = append(out, clean)
		}
	}
	if len(out) == 0 {
		t.Fatalf("migration %s has no statement matching %q — the teeth this test relies on are gone", file, match)
	}
	return out
}

// P1-6d (round 4) — the opposite-order deadlock, DETERMINISTICALLY interleaved. A barrier
// transaction holds the middle heartbeat key; both backfills are launched and provably reach
// their lock waits (observed in pg_stat_activity) while each already holds its half of the
// key space; the barrier then releases. With one global insert order the two waits are on the
// SAME key and no cycle can exist; with input order the forward writer holds the early keys,
// the backward writer the late ones, and the release completes a cycle Postgres kills.
func TestBarrieredOppositeOrderBackfillsCannotDeadlock(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-2 * time.Hour)}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}

	base := domain.FloorToBucket(time.Now().UTC().Add(-60 * time.Minute))
	const n = 41
	forward := make([]domain.Heartbeat, 0, n)
	for i := 0; i < n; i++ {
		forward = append(forward, domain.Heartbeat{MonitorID: f.http, Ts: base.Add(time.Duration(i) * time.Second), Up: true})
	}
	backward := make([]domain.Heartbeat, n)
	for i := range forward {
		backward[i] = forward[n-1-i]
	}
	middle := forward[n/2]

	// The barrier: insert and HOLD the middle key, so both writers must stop exactly there.
	barrier, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin barrier: %v", err)
	}
	defer barrier.Rollback(ctx) //nolint:errcheck // released below
	if _, err := barrier.Exec(ctx,
		`INSERT INTO heartbeats (monitor_id, ts, up, latency_ms, code, msg, observed_at)
		 VALUES ($1,$2,true,0,0,'',$2)`, middle.MonitorID, middle.Ts); err != nil {
		t.Fatalf("hold the middle key: %v", err)
	}

	done := make(chan error, 2)
	go func() { _, _, err := st.recordHistoricalResultsOnce(ctx, forward); done <- err }()
	go func() { _, _, err := st.recordHistoricalResultsOnce(ctx, backward); done <- err }()

	// Both writers are provably AT their lock waits behind the barrier before it lifts — this is
	// what makes the interleaving deterministic rather than a race the scheduler may serialize.
	// The probe counts only backends waiting on this barrier, directly or queued behind the other
	// writer (both take their keys in one order, so the second usually waits on the first), not an
	// INSERT INTO heartbeats waiting on someone else's lock, in this database or another (iter-0232
	// item 29).
	barrierPID := backendPID(t, ctx, barrier)
	deadline := time.Now().Add(lockWaitWithin)
	for {
		var waiting int
		if err := st.pool.QueryRow(ctx, lockChainSQL+`
			SELECT count(*) FROM pg_stat_activity a JOIN chain c ON c.pid = a.pid
			 WHERE a.wait_event_type = 'Lock' AND a.query LIKE 'INSERT INTO heartbeats%'`,
			barrierPID).Scan(&waiting); err != nil {
			t.Fatalf("watch waiters: %v", err)
		}
		if waiting >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the two backfills never reached their lock waits; the barrier did not bite")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := barrier.Rollback(ctx); err != nil {
		t.Fatalf("release barrier: %v", err)
	}

	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("writer %d: %v (a deadlock here means the keys were taken in input order)", i, err)
		}
	}
}

// Round-5 (iter-0129) regressions.

// P1-4 — the affected set answers "declared the monitor INSIDE the range", not "ever". A
// service whose only SLI membership ended before the range, or began after it, is not
// affected; one whose membership begins inside it is.
func TestAffectedSetIsIntervalAware(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)

	// Revision 1: monitor in the SLI. Revision 2 (a minute later, backdated via direct
	// column update because effective_at is prospective by design): monitor REMOVED. The
	// service's membership therefore ENDED at rev2's boundary.
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-3 * time.Hour)}, fixtureActor); err != nil {
		t.Fatalf("rev1: %v", err)
	}
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.redis}, SLI: []string{f.redis},
	}, 1, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
		t.Fatalf("rev2: %v", err)
	}
	// Backdate rev2 so the membership visibly ended two hours ago.
	cut := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	if _, err := st.pool.Exec(ctx,
		`UPDATE service_definition_revisions SET effective_at=$2 WHERE service_id=$1 AND revision=2`,
		f.serviceID, cut); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only

	// A range wholly AFTER the membership ended: not affected.
	after, err := servicesAffectedByWindow(ctx, tx, f.projectID, f.http,
		cut.Add(30*time.Minute), cut.Add(40*time.Minute))
	if err != nil {
		t.Fatalf("after: %v", err)
	}
	if len(after) != 0 {
		t.Errorf("a range after the membership ended still affects the service; the set is not interval-aware")
	}

	// A range straddling the boundary: affected (the membership held for part of it).
	straddle, err := servicesAffectedByWindow(ctx, tx, f.projectID, f.http,
		cut.Add(-10*time.Minute), cut.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("straddle: %v", err)
	}
	if len(straddle) != 1 {
		t.Errorf("a range overlapping the membership does not affect the service (got %d)", len(straddle))
	}

	// The replacement monitor is affected only after ITS membership began.
	before, err := servicesAffectedByWindow(ctx, tx, f.projectID, f.redis,
		cut.Add(-40*time.Minute), cut.Add(-30*time.Minute))
	if err != nil {
		t.Fatalf("before: %v", err)
	}
	if len(before) != 0 {
		t.Errorf("a range before the new membership began still affects the service")
	}
}

// P0-1 (round 5) — the preview's budget covers the WHOLE operation. Blocked on the very first
// thing it needs — the project's membership advisory lock — it returns within the budget plus
// tolerance, not within some floor invented for the pre-phase.
func TestAPreviewBlockedOnTheMembershipLockIsBounded(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f, base := sealedService(t, st, ctx)
		st.previewBudget = 500 * time.Millisecond
		overhead := measuredOverhead(t, ctx, st)

		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if err := lockServiceMembership(ctx, blocker, f.projectID); err != nil {
			t.Fatalf("hold membership: %v", err)
		}

		started := time.Now()
		_, err = st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
			base, base.Add(2*time.Minute), monthRetention, "op")
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)

		// Without the lock there is no consistent affected set, so no token of any kind can be
		// minted: a bounded ERROR is the honest outcome. What is forbidden is the wait itself
		// exceeding the budget the caller was promised.
		if err == nil {
			t.Fatal("a preview minted a token without the membership lock")
		}
		// The SERVER must speak first. A refusal that arrives as context.DeadlineExceeded means
		// the client net fired before the server bound — the wait was "bounded" by killing the
		// connection, which is the exact mechanism the server-first rule exists to prevent.
		if errors.Is(err, context.DeadlineExceeded) {
			return netFirst(elapsed, err)
		}
		t.Logf("contract %s, measured overhead %s", cadenceLimit(st.previewBudget), overhead)
		if miss := overran("the wait on the membership lock", elapsed, cadenceLimit(st.previewBudget)); miss != "" {
			return miss
		}
		return ""
	})
}

// P0-1 (round 5) — the budget reserves time for PERSISTING the token, and the persistence
// bound is re-issued after the projection savepoints: SET LOCAL issued inside a savepoint
// SURVIVES its RELEASE, so without the re-issue a successfully degraded projection inherited
// a near-zero bound and died as a 500 at the token insert.
func TestPreviewPersistsItsTokenInsideTheReserve(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f, base := sealedService(t, st, ctx)
		// The PRODUCTION budget (previewWallBudget's default: 2 s, of which the work phases get
		// everything but the 300 ms reserve). The projection exhausts its work window whatever the
		// window's length: the heartbeats lock below blocks it until the window's own statement bound
		// fires, and that bound is derived from the work deadline — so ONLY the reserve is left for
		// the persistence, which is what this test is about.
		//
		// It used to be reserve + 50 ms. That also demanded that every statement BEFORE the
		// projection — BEGIN, the bound pair, the membership lock, the raw floor, the affected set,
		// the generation — finish inside 50 ms, or the product refuses the next one and returns the
		// bounded error it is designed to return when the budget runs out before the projection
		// (iter-0217: 58 of 60 runs against a CPU-starved database failed that way, at every one of
		// those statements). That requirement was the machine's speed, not the code under test.
		st.previewBudget = st.previewWallBudget()
		overhead := measuredOverhead(t, ctx, st)

		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE heartbeats IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock heartbeats: %v", err)
		}

		started := time.Now()
		p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
			base, base.Add(2*time.Minute), monthRetention, "op")
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if err != nil && isBudgetRefusal(err) {
			// Refused for its budget: on this host the phases before the blocked projection spent it,
			// or the persistence did not fit its reserve. The second is this test's failure and
			// happens on every attempt; the first is the host.
			return fmt.Sprintf("the preview was refused for its budget after %s: %v", elapsed, err)
		}
		if err != nil {
			t.Fatalf("an exhausted budget must still persist the approximate answer, got: %v", err)
		}
		if p.Coverage != "approximate" {
			t.Fatalf("coverage = %q, want approximate", p.Coverage)
		}
		// PRECONDITION: it is the PROJECTION that ran out of budget — the one service was cut by the
		// wall budget — so the token was written after the work deadline, inside the reserve alone.
		// An approximate token for any other reason would have had the work window left to persist in.
		if len(p.Services) != 1 || p.Services[0].Reason != ReasonWallBudget {
			t.Fatalf("services = %+v, want the one service cut by %s", p.Services, ReasonWallBudget)
		}
		// The whole operation — lock, resolve, blocked projection, persist, commit — inside the
		// normative contract.
		t.Logf("contract %s, measured overhead %s", cadenceLimit(st.previewBudget), overhead)
		if miss := overran("the preview", elapsed, cadenceLimit(st.previewBudget)); miss != "" {
			return miss
		}
		// The token is REAL: committed, readable, and honestly unconfirmable.
		var coverage string
		if qerr := st.pool.QueryRow(ctx,
			`SELECT coverage FROM maintenance_previews WHERE id=$1`, p.ID).Scan(&coverage); qerr != nil {
			t.Fatalf("the approximate token was not persisted: %v", qerr)
		}
		if _, cerr := st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{
			ProjectID: f.projectID, MonitorID: f.http,
			StartsAt: base, EndsAt: base.Add(2 * time.Minute), Reason: "unshown",
		}, p.ID, monthRetention, fixtureActor); !errors.Is(cerr, ErrPreviewApproximate) {
			t.Fatalf("an approximate token confirmed: %v", cerr)
		}
		return ""
	})
}

// P0-2 (round 5) — the forward slice's cadence: blocked or not, BEGIN→commit stays inside
// the slice deadline plus the scheduling tolerance, because the server bounds are derived
// from the remainder and always fire before the client's net.
func TestForwardSliceCadenceHoldsWhileBlocked(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := seedDeclaration(t, st, ctx)
		if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
			Monitors: []string{f.http}, SLI: []string{f.http},
		}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-30 * time.Minute)}, fixtureActor); err != nil {
			t.Fatalf("declare: %v", err)
		}
		base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
		for i := 0; i < 3; i++ {
			beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
		}

		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE service_bucket_ingest IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock ingest: %v", err)
		}

		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, testdb.LockKey(), LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("leader: %v ok=%v", err, ok)
		}
		defer ls.Release()

		overhead := measuredOverhead(t, ctx, st)
		started := time.Now()
		_, serr := ls.RunServiceSlice(ctx, started.Add(250*time.Millisecond))
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if serr == nil {
			t.Log("the blocked slice returned no error; the cadence is what is under test")
		}
		t.Logf("contract %s, measured overhead %s", cadenceLimit(250*time.Millisecond), overhead)
		if miss := overran("BEGIN→return of the blocked slice", elapsed, cadenceLimit(250*time.Millisecond)); miss != "" {
			return miss
		}
		// …and the leader's session survived the server-side refusal: a fenced transaction opens, under
		// its own bounds.
		if stmtTimeout := fencedSetting(t, ctx, ls, "statement_timeout"); stmtTimeout != "5s" {
			t.Fatalf("after the blocked slice a fenced transaction runs under statement_timeout=%s, want its own 5s", stmtTimeout)
		}
		if held, err := ls.Check(ctx); err != nil || !held {
			t.Fatalf("leadership lost to one blocked bucket: held=%v err=%v", held, err)
		}
		return ""
	})
}

// P1-6 (round 5) — the projection bound counts TOUCHED buckets. An unaligned range touches
// one more bucket than its duration suggests, and integer division admitted budget+1.
func TestProjectionBoundCountsTouchedBuckets(t *testing.T) {
	st, ctx := declStore(t)
	f, base := sealedService(t, st, ctx)
	span := time.Duration(previewProjectionBudget) * domain.CanonicalBucket

	// Unaligned: duration == budget buckets, but floor(from)..ceil(to) touches budget+1.
	// The bucket count refuses it before a single bucket is walked, so a generous wall
	// budget costs nothing here and keeps range_too_long the only reason in play. A budget
	// of 100 ms over the reserve was spent under load by the lock and the reads that run
	// before the first service, and the service came back wall_budget (iter-0232).
	st.previewBudget = previewPersistReserve + 30*time.Second
	unaligned := base.Add(30 * time.Second)
	p, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
		unaligned, unaligned.Add(span), monthRetention, "op")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Services) == 0 || p.Services[0].Reason != ReasonRangeTooLong {
		t.Fatalf("an unaligned range touching budget+1 buckets was admitted: %+v", p.Services)
	}

	// Aligned at exactly the budget: admitted (whatever reason it later degrades with, it
	// must NOT be range_too_long). A small wall budget makes it degrade fast instead of
	// walking four thousand buckets; any reason but range_too_long passes. A budget that the
	// lock and the reads before the first service spend is a bounded refusal with no answer
	// (TestAPreviewBlockedOnTheMembershipLockIsBounded): the host's miss, not a verdict, so the
	// call is made again with twice the work budget, six times at most (3.2 s).
	var p2 MaintenancePreview
	work := 100 * time.Millisecond
	for try := 1; ; try++ {
		st.previewBudget = previewPersistReserve + work
		p2, err = st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate,
			base, base.Add(span), monthRetention, "op")
		if err == nil {
			break
		}
		if !(errors.Is(err, errSliceBudget) || isStatementBudgetError(err)) || try == 6 {
			t.Fatalf("aligned preview (work budget %s): %v", work, err)
		}
		t.Logf("aligned preview: the work budget of %s ran out before the first service, run again: %v", work, err)
		work *= 2
	}
	if len(p2.Services) == 0 {
		t.Fatalf("the aligned preview affected no service: the check below would pass on nothing")
	}
	if p2.Services[0].Reason == ReasonRangeTooLong {
		t.Fatalf("a range of exactly the budget was refused as too long")
	}
}

// Round-6 (iter-0130) regressions — the lifecycle phases the previous round left outside the
// mechanism.

// P0-1 (round 6) — the PERSISTENCE of a forward slice is bounded too. A block on
// service_materialization lands exactly on the cursor write that runs in the reserve, after
// the work loop: previously that phase ran on the raw transaction with one fixed SET —
// restarted per statement — and the client net could win the race and take the leader's
// connection with it.
func TestForwardPersistenceIsBoundedAndTheSessionSurvives(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := seedDeclaration(t, st, ctx)
		if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
			Monitors: []string{f.http}, SLI: []string{f.http},
		}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-30 * time.Minute)}, fixtureActor); err != nil {
			t.Fatalf("declare: %v", err)
		}
		base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
		for i := 0; i < 3; i++ {
			beat(t, st, ctx, f.http, base.Add(time.Duration(i)*time.Minute+10*time.Second), true)
		}

		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE service_materialization IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock materialization: %v", err)
		}

		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, testdb.LockKey(), LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("leader: %v ok=%v", err, ok)
		}
		defer ls.Release()

		overhead := measuredOverhead(t, ctx, st)
		started := time.Now()
		_, serr := ls.RunServiceSlice(ctx, started.Add(250*time.Millisecond))
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if serr == nil {
			t.Log("the blocked slice returned no error; the cadence and the session are what matter")
		}
		if errors.Is(serr, context.DeadlineExceeded) {
			if strings.Contains(serr.Error(), "begin claim:") {
				// Cut in the claim, before the work: the slice never reached its persistence.
				return fmt.Sprintf("the claim was cut by its client net after %s, before the persistence: %v", elapsed, serr)
			}
			return netFirst(elapsed, serr)
		}
		t.Logf("contract %s, measured overhead %s", cadenceLimit(250*time.Millisecond), overhead)
		if miss := overran("the blocked persistence", elapsed, cadenceLimit(250*time.Millisecond)); miss != "" {
			return miss
		}
		if stmtTimeout := fencedSetting(t, ctx, ls, "statement_timeout"); stmtTimeout != "5s" {
			t.Fatalf("after the blocked persistence a fenced transaction runs under statement_timeout=%s, want its own 5s", stmtTimeout)
		}
		if held, err := ls.Check(ctx); err != nil || !held {
			t.Fatalf("leadership lost to blocked persistence: held=%v err=%v", held, err)
		}
		return ""
	})
}

// P0-2 (round 6) — a blocked CLAIM is bounded. SKIP LOCKED dodges row waits and nothing
// else: a table lock parked the claim on the leader connection, on the root context, before
// any envelope existed.
func TestABlockedClaimIsBoundedOnTheLeaderSession(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE service_repair_ranges IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock queue: %v", err)
		}

		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, testdb.LockKey(), LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("leader: %v ok=%v", err, ok)
		}
		defer ls.Release()

		overhead := measuredOverhead(t, ctx, st)
		started := time.Now()
		_, serr := ls.RunServiceSlice(ctx, started.Add(250*time.Millisecond))
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if serr == nil {
			t.Log("the blocked claim surfaced no error; bounded time and a live session are the contract")
		}
		t.Logf("contract %s, measured overhead %s", cadenceLimit(250*time.Millisecond), overhead)
		if miss := overran("the blocked claim", elapsed, cadenceLimit(250*time.Millisecond)); miss != "" {
			return miss
		}
		if held, err := ls.Check(ctx); err != nil || !held {
			t.Fatalf("leadership lost to a blocked claim: held=%v err=%v", held, err)
		}
		return ""
	})
}

// P0-2 (round 6) — a blocked POST-BUDGET RELEASE is bounded, and missing it is SAFE: the
// range stays `running` under its lease, the lease lapses, and any claimer resumes at the
// durable cursor. Unbounded, this exact write held the leader connection indefinitely —
// after the budget had already expired, when no slice clock was left to protect anything.
func TestABlockedReleaseFallsBackToTheLease(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(30*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		// Claim first — the queue must be free for that — THEN block the table, so the batch's
		// budget expires and the release write is what hits the lock. The claim is setup, not the
		// subject: a refusal for its own lifecycleWriteBound is run again (claimWithinBudget).
		claimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
		if err != nil || !ok {
			t.Fatalf("claim: %v ok=%v", err, ok)
		}
		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE service_repair_ranges IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock queue: %v", err)
		}

		// Run the claimed range with an already-tiny budget: the batch stops immediately and the
		// RELEASE is the next thing that touches the locked table. Under leaderLifecycle the
		// release takes its time FROM the slice — what little is left of these 10ms — and a
		// refused or server-refused write both land back here bounded, with the lease owning
		// recovery. This is the round-6 P0 shape: the old release minted a fresh 100ms here.
		overhead := measuredOverhead(t, ctx, st)
		started := time.Now()
		rerr := st.runRepairRangeOn(ctx, st.pool, claimed, time.Now().Add(10*time.Millisecond), leaderLifecycle)
		elapsed := time.Since(started)
		if rerr == nil {
			t.Fatal("the blocked release reported success; the write cannot have happened")
		}
		t.Logf("contract %s, measured overhead %s", cadenceLimit(10*time.Millisecond), overhead)
		if miss := overran("the blocked release", elapsed, cadenceLimit(10*time.Millisecond)); miss != "" {
			return miss
		}
		_ = blocker.Rollback(ctx)

		// The range is still RUNNING under its lease — nothing was lost, only postponed.
		state, cursor := rangeState(t, st, ctx, claimed.ID)
		if state != "running" {
			t.Fatalf("state = %q after a missed release, want running (the lease owns recovery)", state)
		}
		if !cursor.Equal(claimed.Cursor) {
			t.Fatalf("cursor moved to %s without a committed batch", cursor)
		}

		// Lapse the lease; the next claim resumes exactly where the durable cursor stood.
		if _, err := st.pool.Exec(ctx,
			`UPDATE service_repair_ranges SET lease_expires_at = now() - interval '1 second' WHERE id=$1`,
			claimed.ID); err != nil {
			t.Fatalf("lapse lease: %v", err)
		}
		reclaimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
		if err != nil || !ok {
			t.Fatalf("reclaim after the missed release: %v ok=%v", err, ok)
		}
		if reclaimed.ID != claimed.ID || !reclaimed.Cursor.Equal(claimed.Cursor) {
			t.Fatalf("resumed %s at %s, want %s at %s", reclaimed.ID, reclaimed.Cursor, claimed.ID, claimed.Cursor)
		}
		return ""
	})
}

// The lifecycle cap is a CEILING for a generous caller, never a grant: a COMPLETE under a
// ten-second caller deadline still cannot hold the queue table past the cap.
func TestALifecycleWriteIsCappedUnderAGenerousDeadline(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		// The claim is setup; a refusal for its own lifecycleWriteBound is run again (claimWithinBudget).
		claimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
		if err != nil || !ok {
			t.Fatalf("claim: %v ok=%v", err, ok)
		}
		// Nothing left to walk: the COMPLETE is the first statement to touch the locked queue.
		claimed.Cursor = claimed.To

		overhead := measuredOverhead(t, ctx, st)
		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := blocker.Exec(ctx, `LOCK TABLE service_repair_ranges IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock queue: %v", err)
		}

		started := time.Now()
		rerr := st.runRepairRangeOn(ctx, st.pool, claimed, time.Now().Add(10*time.Second), leaderLifecycle)
		elapsed := time.Since(started)
		_ = blocker.Rollback(ctx)
		if rerr == nil {
			t.Fatal("the blocked complete reported success; the write cannot have happened")
		}
		t.Logf("cap contract %s, measured overhead %s", cadenceLimit(lifecycleWriteBound), overhead)
		if miss := overran("the blocked complete", elapsed, cadenceLimit(lifecycleWriteBound)); miss != "" {
			return miss
		}
		return ""
	})
}

// backendPID is the server process of the connection q runs on (a transaction, a pinned
// connection): the blocker a lock-wait probe is bound to.
func backendPID(t testing.TB, ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) int {
	t.Helper()
	var pid int
	if err := q.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return pid
}

// lockWaiterBehind is the pid of a backend of this database that runs a statement beginning with
// prefix and waits on blockerPID — on a lock it holds, or queued behind a backend that does
// (lockChainSQL) — or 0 when there is none. It is bound to the
// blocker (iter-0232 item 29): a statement of the same text waiting on someone else's lock — a
// second connection of the same test, a test of another process on the same database, any
// backend of another database on the same server — is not the statement the test is driving.
func lockWaiterBehind(ctx context.Context, st *Store, blockerPID int, prefix string) (int, error) {
	var pid int
	err := st.pool.QueryRow(ctx, lockChainSQL+`
		SELECT COALESCE(min(a.pid), 0) FROM pg_stat_activity a JOIN chain c ON c.pid = a.pid
		 WHERE a.wait_event_type = 'Lock' AND a.query LIKE $2`, blockerPID, prefix+"%").Scan(&pid)
	return pid, err
}

// lockChainSQL is the backends of this database that wait on blockerPID ($1), directly or behind
// another backend that does: a writer queued behind a second writer that is itself parked on the
// blocker's lock waits for the blocker as surely as the second one, and pg_blocking_pids names only
// the backend it waits on.
const lockChainSQL = `
	WITH RECURSIVE chain(pid) AS (
	    SELECT pid FROM pg_stat_activity
	     WHERE datname = current_database() AND $1::int = ANY (pg_blocking_pids(pid))
	  UNION
	    SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY (pg_blocking_pids(a.pid))
	     WHERE a.datname = current_database())`

// lockWaitWithin bounds how long a test waits for the statement it drives to reach the lock wait
// it set up. It is a precondition's bound, not a time contract: a loaded host may take seconds
// to get a goroutine and its statement that far.
const lockWaitWithin = 30 * time.Second

// waitForQueryLockWait polls pg_stat_activity until a statement with the given prefix is
// provably parked at a lock wait behind blockerPID — the same determinism device the
// barriered-deadlock test uses: the interleaving is observed, not hoped for. It returns the
// waiter's pid.
func waitForQueryLockWait(t *testing.T, ctx context.Context, st *Store, blockerPID int, prefix string) int {
	t.Helper()
	deadline := time.Now().Add(lockWaitWithin)
	for {
		pid, err := lockWaiterBehind(ctx, st, blockerPID, prefix)
		if err != nil {
			t.Fatalf("watch waiters: %v", err)
		}
		if pid != 0 {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no statement %q ever reached a lock wait behind backend %d", prefix, blockerPID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// iter-0232 item 29: the probe answers for the blocker it is given, and for no other. A foreign
// connection waits, with the same statement text, behind a lock of its own; the test's own
// blocker holds nothing anyone waits on. The probe bound to the test's blocker sees no waiter;
// bound to the foreign holder, it sees exactly the foreign waiter.
func TestALockWaitProbeIsBoundToItsBlocker(t *testing.T) {
	st, ctx := declStore(t)
	key := testdb.LockKey()
	const prefix = "SELECT pg_advisory_xact_lock"

	foreignHolder := beginForTest(t, st.pool, ctx)
	if _, err := foreignHolder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		t.Fatalf("the foreign holder's lock: %v", err)
	}
	ours := beginForTest(t, st.pool, ctx)
	if _, err := ours.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key+1); err != nil {
		t.Fatalf("the test's own lock: %v", err)
	}

	waiter := beginForTest(t, st.pool, ctx)
	waiterPID := backendPID(t, ctx, waiter)
	waited := make(chan error, 1)
	go func() {
		_, err := waiter.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key)
		waited <- err
	}()
	if got := waitForQueryLockWait(t, ctx, st, backendPID(t, ctx, foreignHolder), prefix); got != waiterPID {
		t.Fatalf("bound to the foreign holder, the probe saw backend %d, want the foreign waiter %d", got, waiterPID)
	}

	if got, err := lockWaiterBehind(ctx, st, backendPID(t, ctx, ours), prefix); err != nil {
		t.Fatalf("probe: %v", err)
	} else if got != 0 {
		t.Fatalf("bound to the test's own blocker, the probe answered backend %d — a statement waiting behind another connection (the foreign waiter is %d)", got, waiterPID)
	}

	if err := foreignHolder.Rollback(ctx); err != nil {
		t.Fatalf("release the foreign holder: %v", err)
	}
	if err := <-waited; err != nil {
		t.Fatalf("the foreign waiter: %v", err)
	}
}

// The round-6 P0, asserted at the spec's own number on the WHOLE slice: work consumes the
// budget, the closing lifecycle write hits a table lock, and RunServiceSlice still returns
// inside max_dispatch_delay + max_scheduling_tolerance — because the lifecycle write takes
// its time FROM the slice. The iter-0130 shape minted a fresh 100ms after the budget was
// spent, and this exact construction measured it at ~350ms for a 250ms slice.
func TestAFullSliceBlockedAtTheLifecycleWriteHoldsCadence(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
		materializeFrom(t, st, ctx, f, base)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(30*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		overhead := measuredOverhead(t, ctx, st)

		// First blocker parks the WORK at its first bucket, creating the observable moment at
		// which the queue table can be locked while the range is already claimed and running.
		workBlocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin work blocker: %v", err)
		}
		defer workBlocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := workBlocker.Exec(ctx, `LOCK TABLE service_bucket_ingest IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock ingest: %v", err)
		}

		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, testdb.LockKey(), LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("leader: %v ok=%v", err, ok)
		}
		defer ls.Release()

		type run struct {
			elapsed time.Duration
			err     error
		}
		done := make(chan run, 1)
		go func() {
			started := time.Now()
			_, serr := ls.RunServiceSlice(ctx, started.Add(250*time.Millisecond))
			done <- run{time.Since(started), serr}
		}()

		// The slice is provably AT its work-phase lock wait behind workBlocker; the claim is long
		// committed, so the queue is free to lock — and the next statement to touch it is the
		// lifecycle write. A slice that ends before the probe sees it parked there never reached
		// what this test is about — on a loaded host its claim can spend the slice, or its parked
		// statement can meet its bound before the probe comes round — so the attempt is a miss,
		// whatever it answered; a code that never parks there misses every attempt.
		workPID := backendPID(t, ctx, workBlocker)
		for {
			pid, err := lockWaiterBehind(ctx, st, workPID, "INSERT INTO service_bucket_ingest")
			if err != nil {
				t.Fatalf("watch waiters: %v", err)
			}
			if pid != 0 {
				break
			}
			select {
			case res := <-done:
				return fmt.Sprintf("the slice ended after %s before the probe saw it parked at its work: %v", res.elapsed, res.err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		queueBlocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin queue blocker: %v", err)
		}
		defer queueBlocker.Rollback(ctx) //nolint:errcheck // released below
		if _, err := queueBlocker.Exec(ctx, `LOCK TABLE service_repair_ranges IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock queue: %v", err)
		}
		// Release the work: the batch finishes its buckets and slams into the blocked queue with
		// the budget nearly spent — persistence first, then the closing lifecycle write.
		if err := workBlocker.Rollback(ctx); err != nil {
			t.Fatalf("release work: %v", err)
		}

		res := <-done
		_ = queueBlocker.Rollback(ctx)
		if res.err == nil {
			t.Log("the blocked slice surfaced no error; the cadence and the session are the contract")
		}
		if errors.Is(res.err, context.DeadlineExceeded) && strings.Contains(res.err.Error(), "begin lifecycle write:") {
			// The net cut the write's OPENING — BEGIN and the bound pair — where no server bound
			// exists yet to speak first: the work left the write less than one round trip on this
			// host. Not the race this assertion is about, which is at the blocked statement.
			return fmt.Sprintf("the client net cut the opening of the lifecycle write after %s: %v", res.elapsed, res.err)
		}
		if errors.Is(res.err, context.DeadlineExceeded) {
			return netFirst(res.elapsed, res.err)
		}
		t.Logf("contract %s, measured overhead %s, elapsed %s", cadenceLimit(250*time.Millisecond), overhead, res.elapsed)
		if miss := overran("the slice", res.elapsed, cadenceLimit(250*time.Millisecond)); miss != "" {
			return miss
		}

		// The leader survived: a fenced transaction opens under its own bounds, leadership still held.
		if stmtTimeout := fencedSetting(t, ctx, ls, "statement_timeout"); stmtTimeout != "5s" {
			t.Fatalf("after the blocked slice a fenced transaction runs under statement_timeout=%s, want its own 5s", stmtTimeout)
		}
		if held, err := ls.Check(ctx); err != nil || !held {
			t.Fatalf("leadership lost: held=%v err=%v", held, err)
		}

		// Nothing was persisted, so the recovery contract is EXACT: still running under the
		// lease with the cursor at the range start, and a lapsed lease hands the range back at
		// that same cursor.
		var rangeID string
		if err := st.pool.QueryRow(ctx,
			`SELECT id FROM service_repair_ranges WHERE service_id=$1`, f.serviceID).Scan(&rangeID); err != nil {
			t.Fatalf("find the range: %v", err)
		}
		state, cursor := rangeState(t, st, ctx, rangeID)
		if state != "running" {
			t.Fatalf("state = %q after the refused lifecycle write, want running (the lease owns recovery)", state)
		}
		if !cursor.Equal(base) {
			t.Fatalf("cursor moved to %s without a committed batch, want %s", cursor, base)
		}
		if _, err := st.pool.Exec(ctx,
			`UPDATE service_repair_ranges SET lease_expires_at = now() - interval '1 second' WHERE id=$1`,
			rangeID); err != nil {
			t.Fatalf("lapse lease: %v", err)
		}
		reclaimed, ok, err := claimWithinBudget(t, st, ctx, st.pool)
		if err != nil || !ok {
			t.Fatalf("reclaim after the lapsed lease: %v ok=%v", err, ok)
		}
		if reclaimed.ID != rangeID || !reclaimed.Cursor.Equal(base) {
			t.Fatalf("resumed %s at %s, want %s at %s", reclaimed.ID, reclaimed.Cursor, rangeID, base)
		}
		return ""
	})
}

// delayedBeginConn stalls BEGIN — the one statement no server bound can speak for, because
// the SET LOCALs come after it. honorCtx models a stall the client net can interrupt (a dead
// peer); without it the stall resolves by itself and hands the code an already-expired
// context, which is exactly the shape that used to be granted a fresh 100ms.
type delayedBeginConn struct {
	dbConn
	delay    time.Duration
	honorCtx bool
}

func (d delayedBeginConn) Begin(ctx context.Context) (pgx.Tx, error) {
	if d.honorCtx {
		timer := time.NewTimer(d.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		time.Sleep(d.delay)
	}
	return d.dbConn.Begin(ctx)
}

// The iter-0130 P0 (final round): the claim measured `remaining`, ran BEGIN on the root
// context, and minted time.Now().Add(remaining) AFTER it returned — a stalled BEGIN was
// unbounded, and the time it consumed was granted a second time. Now one absolute claimBy is
// fixed before BEGIN: the net (claimBy + tolerance) bounds the stall itself, and a BEGIN
// that returns past claimBy finds every subsequent statement refused — no claim after expiry.
func TestAClaimCannotOutliveItsBound(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		var rangeID string
		if err := st.pool.QueryRow(ctx,
			`SELECT id FROM service_repair_ranges WHERE service_id=$1`, f.serviceID).Scan(&rangeID); err != nil {
			t.Fatalf("find range: %v", err)
		}
		assertUnclaimed := func(when string) {
			t.Helper()
			var state string
			var lease *time.Time
			if err := st.pool.QueryRow(ctx,
				`SELECT state, lease_expires_at FROM service_repair_ranges WHERE id=$1`, rangeID).
				Scan(&state, &lease); err != nil {
				t.Fatalf("reread range: %v", err)
			}
			if state != "pending" || lease != nil {
				t.Fatalf("%s: state=%q lease=%v — the range was claimed past its bound", when, state, lease)
			}
		}

		// (a) A stall the net can interrupt: BEGIN parks for 400ms against the 100ms cap. BEGIN's
		// net sits at claimBy ITSELF — no server bound exists there to speak first — so the cut
		// lands at the budget and the flat budget + tolerance assertion holds for this phase by
		// the same arithmetic as every server-bounded one.
		stalled := delayedBeginConn{dbConn: st.pool, delay: 400 * time.Millisecond, honorCtx: true}
		started := time.Now()
		_, ok, err := st.claimRepairRangeBounded(ctx, stalled, time.Now().Add(10*time.Second))
		elapsed := time.Since(started)
		if ok {
			t.Fatal("a claim came back from a BEGIN the net had to kill")
		}
		if err == nil {
			t.Fatal("a stalled BEGIN surfaced neither a claim nor an error")
		}
		if miss := overran("the stalled BEGIN", elapsed, cadenceLimit(lifecycleWriteBound)); miss != "" {
			return miss
		}
		assertUnclaimed("after the interrupted stall")

		// (b) A stall that resolves by itself, PAST the bound: BEGIN sleeps 150ms against the
		// 100ms cap and then proceeds. Expiry must mean refusal — the old shape granted the
		// statements after BEGIN a fresh 100ms and claimed the range at ~190ms on the leader
		// connection.
		slow := delayedBeginConn{dbConn: st.pool, delay: 150 * time.Millisecond, honorCtx: false}
		if _, ok, err := st.claimRepairRangeBounded(ctx, slow, time.Now().Add(10*time.Second)); ok {
			t.Fatalf("a claim succeeded AFTER its bound expired (err=%v)", err)
		}
		assertUnclaimed("after the self-resolving stall")
		return ""
	})
}

// The iter-0130 P1 (final round): the undersized-tail guard lived inside the repair slice
// and returned "nothing to do" — and false there means "the repair queue is empty", so a
// short tail ran the FORWARD pass with a repair backlog still pending. Repair-first means an
// undersized tail runs NEITHER phase: no claim to park under a lease, no forward advance
// jumping the queue.
func TestAnUndersizedTailRunsNeitherRepairNorForward(t *testing.T) {
	st, ctx := declStore(t)
	f := seedDeclaration(t, st, ctx)
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
		Monitors: []string{f.http}, SLI: []string{f.http},
	}, 0, DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().UTC().Add(-30 * time.Minute)}, fixtureActor); err != nil {
		t.Fatalf("declare: %v", err)
	}
	base := domain.FloorToBucket(time.Now().UTC().Add(-20 * time.Minute))
	beat(t, st, ctx, f.http, base.Add(10*time.Second), true)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	forwardCursor := func() *time.Time {
		var c *time.Time
		if err := st.pool.QueryRow(ctx,
			`SELECT materialized_through FROM service_materialization WHERE service_id=$1`,
			f.serviceID).Scan(&c); err != nil {
			t.Fatalf("read forward cursor: %v", err)
		}
		return c
	}
	before := forwardCursor()

	ls, ok, err := st.TryBecomeLongLivedLeader(ctx, testdb.LockKey(), LeaderHolderScheduler)
	if err != nil || !ok {
		t.Fatalf("leader: %v ok=%v", err, ok)
	}
	defer ls.Release()

	// 100ms: under the 140ms tail floor, but ABOVE forward's 60ms commit reserve — so the
	// iter-0130 guard placement does not merely error out of the forward pass, it ADVANCES
	// the cursor and commits.
	worked, serr := ls.RunServiceSlice(ctx, time.Now().Add(100*time.Millisecond))

	// The cursor is checked FIRST: the kill for the guard-inside-repair mutant is the
	// MOVEMENT itself — forward jumped a pending repair backlog — not a side effect of the
	// phase having been entered.
	after := forwardCursor()
	switch {
	case before == nil && after != nil:
		t.Fatalf("forward advanced to %s on an undersized tail with a repair backlog pending", *after)
	case before != nil && (after == nil || !after.Equal(*before)):
		t.Fatalf("forward cursor moved %v → %v on an undersized tail", before, after)
	}
	// The repair range was not touched: still pending, no lease minted.
	var state string
	var lease *time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT state, lease_expires_at FROM service_repair_ranges WHERE service_id=$1`,
		f.serviceID).Scan(&state, &lease); err != nil {
		t.Fatalf("reread range: %v", err)
	}
	if state != "pending" || lease != nil {
		t.Fatalf("the tail claimed the range: state=%q lease=%v", state, lease)
	}
	// And the tail reported exactly nothing to the scheduler.
	if serr != nil || worked {
		t.Fatalf("an undersized tail did work: worked=%v err=%v", worked, serr)
	}
}

// The §10.10 accumulation acceptance, verbatim: TWO consecutive statements, each finishing
// near its own sub-deadline, under ONE absolute slice — and the total, BEGIN through
// rollback, still inside budget + max_scheduling_tolerance. This is the case a set-once
// timeout cannot pass: statement_timeout is a duration RESTARTED per statement, so a bound
// issued once lets every following statement consume the original allowance again. The
// mechanism under test is deadlineTx re-deriving the bound from the REMAINDER: the first
// sleep fits its bound and spends most of the budget; the second is CUT by what is left —
// by the SERVER, before the client net says anything.
func TestConsecutiveStatementsCannotAccumulate(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := declStore(t)
		defer st.Close() // each attempt has a store of its own
		const budget = 250 * time.Millisecond

		// A pinned connection, so the session that ran the slice is the session inspected after.
		conn, err := st.pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer conn.Release()

		started := time.Now()
		deadline := started.Add(budget)
		// The production net shape: one scheduling tolerance BEHIND the server bounds.
		cctx, cancel := context.WithDeadline(ctx, deadline.Add(schedulingTolerance))
		defer cancel()

		rawTx, err := conn.Begin(cctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer rawTx.Rollback(ctx) //nolint:errcheck // rolled back below
		tx := newDeadlineTx(rawTx, deadline, 0)

		// Statement 1: sleeps 200ms under a ~250ms bound — inside its own sub-deadline, and the
		// budget is now nearly spent.
		if _, err := tx.Exec(cctx, `SELECT pg_sleep(0.2)`); err != nil {
			// Within its bound on a host that keeps up; refused for that bound when BEGIN and the
			// bound pair spent more than the 50 ms the sleep leaves — the host, not the mechanism.
			if isStatementBudgetError(err) || errors.Is(err, errSliceBudget) || errors.Is(err, context.DeadlineExceeded) {
				return fmt.Sprintf("the first statement, %s after BEGIN, was refused for its budget: %v", time.Since(started), err)
			}
			t.Fatalf("the first statement was within its bound and failed: %v", err)
		}
		// Statement 2: the same sleep again. A set-once bound would let it run its full 200ms —
		// per-statement restart — for a ~400ms total. The remainder-derived bound cuts it at
		// what is LEFT (~50ms), and the refusal must be the server's.
		_, serr := tx.Exec(cctx, `SELECT pg_sleep(0.2)`)
		if serr == nil {
			t.Fatal("the second statement ran to completion past the slice budget")
		}
		if errors.Is(serr, context.DeadlineExceeded) {
			return netFirst(time.Since(started), serr)
		}
		if !isStatementBudgetError(serr) && !errors.Is(serr, errSliceBudget) {
			t.Fatalf("the second statement died of something other than the budget: %v", serr)
		}
		if err := rawTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback after the budget refusal: %v", err)
		}
		elapsed := time.Since(started)
		if miss := overran("BEGIN→rollback", elapsed, cadenceLimit(budget)); miss != "" {
			return miss
		}

		// The SET LOCALs died with the transaction: the session carries defaults.
		var stmtTimeout string
		if err := conn.QueryRow(ctx, `SHOW statement_timeout`).Scan(&stmtTimeout); err != nil {
			t.Fatalf("the session did not survive: %v", err)
		}
		if stmtTimeout != "0" {
			t.Fatalf("the slice left statement_timeout=%s on the session", stmtTimeout)
		}

		// And the COMMIT side of the same acceptance: a transaction that stops INSIDE its budget
		// commits through the adapter, bounded, with time left. Its slice is ITS OWN — a fresh
		// deadline and a fresh net derived from it, the production envelope — because the first
		// slice is entitled to consume its whole contract, and a second transaction inheriting
		// the first's client net would start life with near-zero (or negative) time on a loaded
		// runner and fail without anything being wrong.
		deadline2 := time.Now().Add(budget)
		cctx2, cancel2 := context.WithDeadline(ctx, deadline2.Add(schedulingTolerance))
		defer cancel2()
		rawTx2, err := conn.Begin(cctx2)
		if err != nil {
			t.Fatalf("begin second tx: %v", err)
		}
		defer rawTx2.Rollback(ctx) //nolint:errcheck // no-op after commit
		tx2 := newDeadlineTx(rawTx2, deadline2, 0)
		if _, err := tx2.Exec(cctx2, `SELECT 1`); err != nil {
			t.Fatalf("bounded statement: %v", err)
		}
		if err := tx2.Commit(cctx2); err != nil {
			t.Fatalf("bounded commit: %v", err)
		}
		return ""
	})
}

// A STRUCTURAL tripwire, stated as exactly that. Two persistence hybrids — a raw-transaction
// persist with one fixed SET, and a commit outside the adapter — diverge from the mechanism
// only in a sub-50ms race between a fixed bound's tail and the client net, which no
// deterministic lock construction can pin without flaking. Their behavioural kills are
// therefore NOT claimed; what is enforced instead is the structure the mechanism depends on:
// every slice path persists through persistPhase() and commits through the adapter, never
// the raw transaction. A source scan is a weak proof and an excellent alarm.
func TestSlicePathsPersistThroughTheEnvelope(t *testing.T) {
	for _, file := range []string{"servicematerialize.go", "servicerepair.go", "servicemaintenance.go"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		src := string(raw)
		if strings.Contains(src, "rawTx.Commit(") {
			t.Errorf("%s commits the raw transaction directly; the commit has left the mechanism", file)
		}
		if !strings.Contains(src, ".persistPhase()") {
			t.Errorf("%s does not persist through the envelope", file)
		}
	}
}
