package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-029 D9 / D9a. The two rules the in-flight table exists for, and the recovery that keeps a
// crashed executor from parking a monitor forever.
func TestCanaryInflightHoldsOneRunPerMonitorAndBoundsTheRegion(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	mk := func(name string) string {
		m, err := st.CreateMonitor(ctx, domain.Monitor{
			RecoveryThreshold: 1,
			ProjectID:         proj.ID, Name: name, Type: domain.MonitorHTTP, Target: "https://x",
			IntervalSeconds: 300, TimeoutSeconds: 60, Enabled: true, Region: "eu",
		})
		if err != nil {
			t.Fatalf("create monitor %s: %v", name, err)
		}
		return m.ID
	}

	first := mk("canary-1")
	if err := st.ClaimCanaryInflight(ctx, first, "eu", "run-1", time.Minute); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	// The same monitor again is the case that would submit a SECOND external transaction.
	if err := st.ClaimCanaryInflight(ctx, first, "eu", "run-2", time.Minute); !errors.Is(err, ErrCanaryMonitorInFlight) {
		t.Fatalf("second claim of the same monitor = %v, want ErrCanaryMonitorInFlight", err)
	}

	// Fill the region to its cap with other monitors, then the next one is refused as saturated —
	// not queued, because a queue of long journeys is how a region stops answering.
	ids := []string{first}
	for i := 1; i < CanaryRegionLimit; i++ {
		id := mk("canary-fill-" + string(rune('a'+i)))
		ids = append(ids, id)
		if err := st.ClaimCanaryInflight(ctx, id, "eu", "run", time.Minute); err != nil {
			t.Fatalf("fill claim %d: %v", i, err)
		}
	}
	overflow := mk("canary-overflow")
	if err := st.ClaimCanaryInflight(ctx, overflow, "eu", "run", time.Minute); !errors.Is(err, ErrCanaryRegionSaturated) {
		t.Fatalf("claim past the cap = %v, want ErrCanaryRegionSaturated", err)
	}
	// A DIFFERENT region is unaffected: the cap is per region and not global. It needs its own
	// monitor, because the per-monitor lease is global — one monitor is one running journey no
	// matter which region it belongs to, which is what the first version of this test got wrong.
	elsewhere := mk("canary-us")
	if err := st.ClaimCanaryInflight(ctx, elsewhere, "us", "run", time.Minute); err != nil {
		t.Fatalf("another region must have its own capacity: %v", err)
	}

	byRegion, err := st.CanaryInflightRegions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if byRegion["eu"] != CanaryRegionLimit || byRegion["us"] != 1 {
		t.Fatalf("in-flight by region = %v", byRegion)
	}

	// Releasing returns the slot, and releasing again is a no-op rather than an error: the row may
	// have expired while a slow executor was finishing, and failing there would turn a slow probe
	// into an alert about cerbix.
	// A release keyed by the WRONG run frees nothing — which is the whole of P0-3 in one line.
	if err := st.ReleaseCanaryInflight(ctx, first, "run-2"); err != nil {
		t.Fatalf("a mismatched release must not error: %v", err)
	}
	if byRegion, err := st.CanaryInflightRegions(ctx); err != nil {
		t.Fatalf("CanaryInflightRegions: %v", err)
	} else if byRegion["eu"] != CanaryRegionLimit {
		t.Fatalf("a release for a run that does not hold the row freed it anyway: %v", byRegion)
	}
	if err := st.ReleaseCanaryInflight(ctx, first, "run-1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := st.ReleaseCanaryInflight(ctx, first, "run-1"); err != nil {
		t.Fatalf("second release must be a no-op: %v", err)
	}
	if err := st.ClaimCanaryInflight(ctx, overflow, "eu", "run", time.Minute); err != nil {
		t.Fatalf("the freed slot must be claimable: %v", err)
	}
}

func TestCanaryInflightExpiresSoACrashedExecutorDoesNotParkAMonitor(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	m, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "canary", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 300, TimeoutSeconds: 60, Enabled: true, Region: "eu",
	})
	if err != nil {
		t.Fatal(err)
	}

	// The lease lives on the DATABASE's clock: the claim writes claimed_at = now() and
	// expires_at = now() + ttl in one transaction, and its sweep drops a row once
	// expires_at <= now(). So every instant below is read from the database and the host clock
	// times nothing. The first version claimed a 50 ms lease, asserted a refusal "while it holds"
	// and slept 120 ms on the host: on a loaded machine the refusal ran after the 50 ms were gone
	// (iter-0220), and the sleep assumed the database clock kept pace with the host's.
	type lease struct {
		runKey               string
		claimedAt, expiresAt time.Time
	}
	read := func(step string) lease {
		t.Helper()
		row, ok, err := st.canaryInflightByMonitor(ctx, m.ID)
		if err != nil || !ok {
			t.Fatalf("%s: row = %v, %v", step, ok, err)
		}
		l := lease{runKey: row.RunKey, expiresAt: row.ExpiresAt}
		if err := st.pool.QueryRow(ctx,
			`SELECT claimed_at FROM canary_inflight WHERE monitor_id = $1`, m.ID).Scan(&l.claimedAt); err != nil {
			t.Fatalf("%s: read claimed_at: %v", step, err)
		}
		return l
	}
	dbNow := func() time.Time {
		t.Helper()
		var now time.Time
		if err := st.pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&now); err != nil {
			t.Fatalf("read the database clock: %v", err)
		}
		return now
	}
	// age moves the lease back in time by d, keeping its length: the row then reads as claimed d
	// earlier, which is what d of waiting would have made of it, without the waiting.
	age := func(d time.Duration) {
		t.Helper()
		if _, err := st.pool.Exec(ctx,
			`UPDATE canary_inflight SET claimed_at = claimed_at - $2::interval, expires_at = expires_at - $2::interval
			 WHERE monitor_id = $1`, m.ID, fmt.Sprintf("%d microseconds", d.Microseconds())); err != nil {
			t.Fatalf("age the lease: %v", err)
		}
	}

	// A claim whose executor never came back: the TTL is what makes the slot recoverable without
	// an operator, and the runbook states the number rather than leaving it to arithmetic.
	const ttl = time.Hour
	before := dbNow()
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-1", ttl); err != nil {
		t.Fatal(err)
	}
	after := dbNow()
	first := read("claim")
	if first.runKey != "run-1" {
		t.Fatalf("run key = %q, want run-1", first.runKey)
	}
	if first.claimedAt.Before(before) || first.claimedAt.After(after) {
		t.Fatalf("claimed_at %s is not the database's now() at the claim [%s, %s]", first.claimedAt, before, after)
	}
	if got := first.expiresAt.Sub(first.claimedAt); got != ttl {
		t.Fatalf("stored lease = %s, want exactly the ttl %s", got, ttl)
	}

	// While the lease holds a second claim is refused, and the refusal leaves the lease as it was.
	// "Holds" is certain, not likely: an hour is left, and the store's context ends after 30 s.
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-1", time.Minute); !errors.Is(err, ErrCanaryMonitorInFlight) {
		t.Fatalf("while the lease holds, a second claim must be refused: %v", err)
	}
	if got := read("refused claim"); got.runKey != first.runKey || !got.claimedAt.Equal(first.claimedAt) || !got.expiresAt.Equal(first.expiresAt) {
		t.Fatalf("a refused claim changed the lease: %+v, was %+v", got, first)
	}
	// Ten minutes short of its end it still holds: the sweep must not take a lease before its time.
	const margin = 10 * time.Minute
	age(ttl - margin)
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-2", time.Minute); !errors.Is(err, ErrCanaryMonitorInFlight) {
		t.Fatalf("%s before its end the lease still holds, a claim must be refused: %v", margin, err)
	}
	if got := read("aged lease"); got.runKey != "run-1" || got.expiresAt.Sub(got.claimedAt) != ttl {
		t.Fatalf("the aged lease = %+v, want run-1 with a lease of %s", got, ttl)
	}

	// Aged by the whole TTL the lease has run out on the product's own comparison: its expiry is
	// the instant of the original claim, which the database clock has passed.
	age(margin)
	expired := read("expired lease")
	if !expired.expiresAt.Equal(first.claimedAt) {
		t.Fatalf("aged by the ttl, the lease must end at the original claim %s, got %s", first.claimedAt, expired.expiresAt)
	}
	if now := dbNow(); expired.expiresAt.After(now) {
		t.Fatalf("precondition: the lease must have expired on the database clock: expires %s, now %s", expired.expiresAt, now)
	}
	// The executor came back on the crashed run's slot with a short lease of its own.
	const shortTTL = 50 * time.Millisecond
	beforeRetake := dbNow()
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-2", shortTTL); err != nil {
		t.Fatalf("after the lease expires the monitor must run again: %v", err)
	}
	second := read("claim after expiry")
	if second.runKey != "run-2" {
		t.Fatalf("run key = %q, want the new run", second.runKey)
	}
	if second.claimedAt.Before(beforeRetake) {
		t.Fatalf("the new run kept the old row: claimed_at %s precedes the claim at %s", second.claimedAt, beforeRetake)
	}
	if got := second.expiresAt.Sub(second.claimedAt); got != shortTTL {
		t.Fatalf("stored lease = %s, want exactly the ttl %s", got, shortTTL)
	}

	// And the lease lapses with time alone, nothing moved: once the database clock has passed its
	// expiry — waited for on that clock — the next run takes the slot.
	for dbNow().Before(second.expiresAt) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-3", time.Minute); err != nil {
		t.Fatalf("after the short lease lapsed on the database clock the monitor must run again: %v", err)
	}
	if got := read("claim after lapse"); got.runKey != "run-3" {
		t.Fatalf("run key = %q, want run-3", got.runKey)
	}
}

// P0-3, end to end against the real table: a LATE result from a run whose lease already expired
// must not release the slot a NEWER run is holding. Keyed by monitor alone — which is what the first
// version did — the stale release deletes run 2's row and the next tick starts run 3 beside it,
// which is exactly the concurrency the lease exists to forbid.
func TestAStaleCanaryResultCannotReleaseANewerRunsSlot(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	m, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "canary", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 300, TimeoutSeconds: 60, Enabled: true, Region: "eu",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run 1 claims, then its lease expires the way a crashed executor's would.
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx,
		`UPDATE canary_inflight SET expires_at = now() - interval '1 second' WHERE monitor_id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	// Run 2 claims the freed slot.
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-2", time.Minute); err != nil {
		t.Fatalf("run 2 must be able to claim after run 1's lease lapsed: %v", err)
	}

	// Run 1 finally answers. It must release NOTHING.
	if err := st.ReleaseCanaryInflight(ctx, m.ID, "run-1"); err != nil {
		t.Fatal(err)
	}
	var runKey string
	if err := st.pool.QueryRow(ctx,
		`SELECT run_key FROM canary_inflight WHERE monitor_id = $1`, m.ID).Scan(&runKey); err != nil {
		t.Fatalf("run 2's slot was deleted by run 1's late result: %v", err)
	}
	if runKey != "run-2" {
		t.Fatalf("slot holds run %q, want run-2", runKey)
	}
	// And run 3 is still refused, because run 2 is genuinely in flight.
	if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", "run-3", time.Minute); !errors.Is(err, ErrCanaryMonitorInFlight) {
		t.Fatalf("run 3 = %v, want ErrCanaryMonitorInFlight", err)
	}
}

// A slot keyed by nothing could never be released by key, so it would park its monitor for the whole
// TTL on every run. The claim refuses it loudly instead.
func TestACanaryClaimWithoutARunKeyIsRefused(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	m, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "canary", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 300, TimeoutSeconds: 60, Enabled: true, Region: "eu",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "   "} {
		if err := st.ClaimCanaryInflight(ctx, m.ID, "eu", key, time.Minute); err == nil {
			t.Fatalf("a claim with run key %q was accepted", key)
		}
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM canary_inflight WHERE monitor_id = $1`, m.ID); n != 0 {
		t.Fatalf("a refused claim left %d rows", n)
	}
}
