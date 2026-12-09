package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

type applyCall struct {
	org, project string
	monitors     int
	sourcePath   string
	allowAbsence bool
}

type fakeApplier struct {
	owned      []store.TenantRef
	session    *fakeSession
	ownedErr   error // injected: FileProviderProjects failure
	countsErr  error // injected: FileProviderCounts failure
	countsMgd  int
	countsOrph int
	// FR-049: the pool queries a reconcile makes, counted, and the holder kind of every long-lived
	// election — a reconcile that stopped for a lost leadership makes no further pool query.
	projectsCalls atomic.Int32
	countsCalls   atomic.Int32
	holdersMu     sync.Mutex
	holders       []store.LeaderHolder
}

func (f *fakeApplier) sess() *fakeSession {
	if f.session == nil {
		f.session = &fakeSession{}
	}
	return f.session
}

// TryBecomeLongLivedLeader is the provider's election since FR-049.
func (f *fakeApplier) TryBecomeLongLivedLeader(_ context.Context, _ int64, holder store.LeaderHolder) (LeaderSession, bool, error) {
	f.holdersMu.Lock()
	f.holders = append(f.holders, holder)
	f.holdersMu.Unlock()
	return f.sess(), true, nil
}

func (f *fakeApplier) FileProviderProjects(_ context.Context, _ string) ([]store.TenantRef, error) {
	f.projectsCalls.Add(1)
	if f.ownedErr != nil {
		return nil, f.ownedErr
	}
	return f.owned, nil
}
func (f *fakeApplier) FileProviderCounts(_ context.Context, _ string) (int, int, error) {
	f.countsCalls.Add(1)
	if f.countsErr != nil {
		return 0, 0, f.countsErr
	}
	return f.countsMgd, f.countsOrph, nil
}

// fencedCall is one call a reconcile made on its session: an apply (with the project and how many
// monitors it carried — 0 for the apply that removes a project whose bundle is gone), an attempt
// record or an attempt record by path.
type fencedCall struct {
	kind     string // "apply", "attempt", "attempt_by_path"
	project  string
	monitors int
}

// fakeSession is a fenced-apply stand-in that records the mutating calls + attempts.
//
// FR-049: it keeps the real session's Lost() rule — sticky, first cause kept. A call `refuse` picks
// answers store.ErrLeadershipLost and marks the session lost for `epoch`, a Check that answers false
// or an error marks it `check_failed`, and lockClosed stands in for the local test of the lock
// connection. A lost session refuses every later fenced call without doing it, as the real one does.
type fakeSession struct {
	calls          []applyCall
	attempts       int
	attemptsByPath int
	noChange       bool   // when true, every apply reports NoChange (steady-state no-op)
	applyErrProj   string // when non-empty, ApplyFileManagedBundle fails for this project
	applyErr       error  // with applyErrProj: the error it fails with (nil: ErrBundleTenantNotFound)

	fenced     []fencedCall // every fenced call in order, refused ones included
	refuse     func(fencedCall) bool
	lockClosed func() bool
	checkHeld  func() (bool, error)
	checkCalls atomic.Int32

	lostMu     sync.Mutex
	lostReason string
}

func (s *fakeSession) markLost(reason string) {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()
	if s.lostReason == "" {
		s.lostReason = reason
	}
}

func (s *fakeSession) Lost() (string, bool) {
	if s.lockClosed != nil && s.lockClosed() {
		s.markLost(store.LeadershipLostLockConnectionClosed)
	}
	s.lostMu.Lock()
	defer s.lostMu.Unlock()
	return s.lostReason, s.lostReason != ""
}

// fence records the call and answers ErrLeadershipLost when the session is lost or `refuse` picks it.
func (s *fakeSession) fence(c fencedCall) error {
	s.fenced = append(s.fenced, c)
	if _, lost := s.Lost(); lost {
		return fmt.Errorf("store: fenced call: %w", store.ErrLeadershipLost)
	}
	if s.refuse != nil && s.refuse(c) {
		s.markLost(store.LeadershipLostEpoch)
		return fmt.Errorf("store: fenced call: %w", store.ErrLeadershipLost)
	}
	return nil
}

func (s *fakeSession) Check(context.Context) (bool, error) {
	s.checkCalls.Add(1)
	if s.checkHeld == nil {
		return true, nil
	}
	held, err := s.checkHeld()
	if err != nil || !held {
		s.markLost(store.LeadershipLostCheckFailed)
	}
	return held, err
}
func (s *fakeSession) Release() {}
func (s *fakeSession) ApplyFileManagedBundle(_ context.Context, _ string, dp *fileprovider.DesiredProject, path string, _ time.Duration, _ int, allowAbsence bool) (store.ApplyResult, error) {
	if err := s.fence(fencedCall{kind: "apply", project: dp.Project, monitors: len(dp.Monitors)}); err != nil {
		return store.ApplyResult{}, err
	}
	s.calls = append(s.calls, applyCall{dp.Organization, dp.Project, len(dp.Monitors), path, allowAbsence})
	if s.applyErrProj != "" && dp.Project == s.applyErrProj {
		if s.applyErr != nil {
			return store.ApplyResult{}, s.applyErr
		}
		return store.ApplyResult{}, store.ErrBundleTenantNotFound
	}
	return store.ApplyResult{Organization: dp.Organization, Project: dp.Project, NoChange: s.noChange}, nil
}
func (s *fakeSession) RecordBundleAttempt(_ context.Context, _, _, proj, _, _, _ string) error {
	if err := s.fence(fencedCall{kind: "attempt", project: proj}); err != nil {
		return err
	}
	s.attempts++
	return nil
}
func (s *fakeSession) RecordBundleAttemptByPath(_ context.Context, _, _, _, _ string) error {
	if err := s.fence(fencedCall{kind: "attempt_by_path"}); err != nil {
		return err
	}
	s.attemptsByPath++
	return nil
}

func testProvider(dir string, applier Applier) *Provider {
	resync := config.Duration(30 * time.Second)
	grace := config.Duration(0)
	cfg := config.FileProviderConfig{
		Directory:         dir,
		Debounce:          config.Duration(100 * time.Millisecond),
		ResyncInterval:    &resync,
		OrphanGracePeriod: &grace,
		Scope:             config.ProviderScopeConfig{Type: config.ProviderScopeInstance},
		Limits:            config.ProviderLimits{MaxFiles: 1000, MaxFileBytes: 1 << 20, MaxTotalBytes: 16 << 20, MaxMonitorsPerBundle: 1000, MaxManagedMonitors: 5000},
	}
	return New("platform", cfg, applier, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// write puts body at dir/name whole: it writes a temporary file whose name starts with a dot —
// which the scan and the fingerprint both skip — and renames it over name. A poll or a reconcile
// running beside the test sees the file as it was or as it is now, never empty or half-written,
// as os.WriteFile (which truncates first) would let it.
func write(t *testing.T, dir, name, body string) {
	t.Helper()
	dst := filepath.Join(dir, name)
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	tmp := f.Name()
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		t.Fatal(err)
	}
}

func bundle(org, project string) string {
	return "format: 1\norganization: " + org + "\nproject: " + project +
		"\nmonitors:\n  api:\n    name: M\n    type: http\n    target: https://x\n"
}

func TestReconcileAppliesValidBundles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	write(t, dir, "b.yaml", bundle("acme", "billing"))
	fa := &fakeApplier{}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Applied != 2 || rep.Rejected != 0 || rep.Orphaned != 0 {
		t.Fatalf("report = %+v, want 2 applied", rep)
	}
	for _, c := range fa.sess().calls {
		if c.monitors == 0 {
			t.Fatalf("valid apply must carry monitors: %+v", c)
		}
	}
}

func TestReconcileOrphansDisappearedProject(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	// The provider owns payments (present) and billing (file gone) → billing is orphaned.
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "payments"}, {Organization: "acme", Project: "billing"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Orphaned != 1 {
		t.Fatalf("report = %+v, want 1 orphaned", rep)
	}
	var orphanEmpty bool
	for _, c := range fa.sess().calls {
		if c.project == "billing" && c.monitors == 0 {
			orphanEmpty = true
		}
	}
	if !orphanEmpty {
		t.Fatalf("disappeared project must be orphaned with an empty desired: %+v", fa.sess().calls)
	}
}

func TestReconcileSuspendsOrphanOnUnbound(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	write(t, dir, "broken.yaml", "format: 1\n  bad: [unclosed\n") // unbound → suspend
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "payments"}, {Organization: "acme", Project: "billing"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Rejected == 0 {
		t.Fatal("broken file must be rejected")
	}
	if rep.Orphaned != 0 {
		t.Fatalf("unbound file must suspend orphaning, got %d orphaned", rep.Orphaned)
	}
	for _, c := range fa.sess().calls {
		if c.monitors == 0 {
			t.Fatalf("no empty-orphan apply must happen while suspended: %+v", c)
		}
	}
}

// TestReconcileBoundMonitorErrorDoesNotSuspendOrphaning covers the #4 fix end to end: a bundle
// with a resolved tenant but an invalid monitor is FROZEN per-project (not orphaned), and it
// must NOT suspend orphaning provider-wide — an independent absent, in-scope project is still
// orphaned. Pre-fix, the bad bundle set SuspendOrphan and legacy was NOT orphaned.
func TestReconcileBoundMonitorErrorDoesNotSuspendOrphaning(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "bad.yaml", "format: 1\norganization: acme\nproject: payments\nmonitors:\n  api:\n    name: A\n    type: bogus\n    target: t\n")
	write(t, dir, "billing.yaml", bundle("acme", "billing"))
	fa := &fakeApplier{owned: []store.TenantRef{
		{Organization: "acme", Project: "payments"}, // frozen (bad bundle) → must NOT be orphaned
		{Organization: "acme", Project: "billing"},  // present/valid → applied
		{Organization: "acme", Project: "legacy"},   // absent, in-scope → must STILL be orphaned
	}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())

	var legacyOrphaned, paymentsOrphaned bool
	for _, c := range fa.sess().calls {
		if c.monitors == 0 && c.project == "legacy" {
			legacyOrphaned = true
		}
		if c.monitors == 0 && c.project == "payments" {
			paymentsOrphaned = true
		}
	}
	if !legacyOrphaned {
		t.Fatalf("absent in-scope project must still be orphaned; a bound monitor-error bundle must not suspend orphaning: %+v", fa.sess().calls)
	}
	if paymentsOrphaned {
		t.Fatal("the frozen (invalid) project must NOT be orphaned")
	}
	if rep.Orphaned != 1 {
		t.Fatalf("exactly legacy should be orphaned, rep = %+v", rep)
	}
}

// TestReconcileSkipsOutOfScopeOwnedProjects covers the #2 fix: a previously-managed project
// OUTSIDE the provider's current scope (e.g. after a restart with the same name but a changed
// scope value) must NOT be orphaned, while an absent IN-scope project still is.
func TestReconcileSkipsOutOfScopeOwnedProjects(t *testing.T) {
	dir := t.TempDir()
	// Organization-scoped bundle: `project` only, no `organization` field.
	write(t, dir, "payments.yaml", "format: 1\nproject: payments\nmonitors:\n  api:\n    name: M\n    type: http\n    target: https://x\n")
	fa := &fakeApplier{owned: []store.TenantRef{
		{Organization: "acme", Project: "payments"}, // present → applied
		{Organization: "acme", Project: "billing"},  // absent, in-scope → orphaned
		{Organization: "beta", Project: "legacy"},   // absent, OUT of scope (prior scope) → skipped
	}}
	p := testProvider(dir, fa)
	p.scope = config.ProviderScopeConfig{Type: config.ProviderScopeOrganization, Organization: "acme"}
	rep := p.reconcile(context.Background(), fa.sess())

	var billingOrphaned, betaOrphaned bool
	for _, c := range fa.sess().calls {
		if c.monitors == 0 && c.project == "billing" {
			billingOrphaned = true
		}
		if c.monitors == 0 && c.project == "legacy" {
			betaOrphaned = true
		}
	}
	if !billingOrphaned {
		t.Fatal("an absent in-scope project must be orphaned")
	}
	if betaOrphaned {
		t.Fatal("an owned project OUTSIDE the current scope must NOT be orphaned (a scope change must not destroy prior-scope rows)")
	}
	if rep.Orphaned != 1 {
		t.Fatalf("only in-scope billing should be orphaned, rep = %+v", rep)
	}
}

// TestReconcileKnownPathTypoDoesNotOrphan is the P0 (§9.1): a file at a project's prior
// last-known-good source path is present this scan but its HEADER now has a typo (naming a
// different project) AND its body is invalid. The prior tenant at that path must NOT be
// orphaned — absence is not trusted while the path is present-but-rejected — regardless of the
// file's current header. Pre-fix, keying the freeze on the file's header froze the wrong key
// and let the real prior tenant get orphaned.
func TestReconcileKnownPathTypoDoesNotOrphan(t *testing.T) {
	dir := t.TempDir()
	// svc.yaml WAS bound to acme/payments; now header says paymnts (TYPO) with an invalid monitor.
	write(t, dir, "svc.yaml", "format: 1\norganization: acme\nproject: paymnts\nmonitors:\n  api:\n    name: A\n    type: bogus\n    target: t\n")
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "payments", SourcePath: "svc.yaml"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())

	for _, c := range fa.sess().calls {
		if c.project == "payments" && c.monitors == 0 {
			t.Fatalf("the real prior tenant at a rejected path must NOT be orphaned: %+v", fa.sess().calls)
		}
	}
	if rep.Orphaned != 0 {
		t.Fatalf("want 0 orphaned (prior tenant frozen by path), rep = %+v", rep)
	}
}

// TestReconcileKnownPathApplyFailureDoesNotOrphan covers §9.1 path-freeze on an APPLY failure:
// the file at a project's prior path is a VALID bundle that resolves to a DIFFERENT tenant
// whose apply FAILS. The path is therefore present-but-not-cleanly-applied, so the prior tenant
// (same path) must NOT be orphaned.
func TestReconcileKnownPathApplyFailureDoesNotOrphan(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "svc.yaml", bundle("acme", "ghost")) // valid, resolves to a DIFFERENT tenant
	fs := &fakeSession{applyErrProj: "ghost"}          // ...whose apply fails
	fa := &fakeApplier{session: fs, owned: []store.TenantRef{{Organization: "acme", Project: "payments", SourcePath: "svc.yaml"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())

	for _, c := range fs.calls {
		if c.project == "payments" && c.monitors == 0 {
			t.Fatalf("prior tenant at an apply-failed path must NOT be orphaned: %+v", fs.calls)
		}
	}
	if rep.Orphaned != 0 {
		t.Fatalf("want 0 orphaned (prior tenant frozen by rejected path), rep = %+v", rep)
	}
}

// TestReconcileCustomTagBodyDoesNotSuspend covers PART D: a bundle with a VALID instance header
// but a custom YAML tag in its body binds the policy rejection to its project (frozen), so it
// must NOT suspend orphaning provider-wide — an independent absent in-scope project is STILL
// orphaned, while the custom-tag file's own project is frozen (not orphaned).
func TestReconcileCustomTagBodyDoesNotSuspend(t *testing.T) {
	dir := t.TempDir()
	// Valid acme/payments header, but a custom (!custom) tag in the body → policy rejection BOUND.
	write(t, dir, "payments.yaml", "format: 1\norganization: acme\nproject: payments\nmonitors:\n  api:\n    name: A\n    type: http\n    target: !custom https://x\n")
	write(t, dir, "other.yaml", bundle("acme", "other")) // present valid
	fa := &fakeApplier{owned: []store.TenantRef{
		{Organization: "acme", Project: "payments", SourcePath: "payments.yaml"}, // frozen (custom tag) → NOT orphaned
		{Organization: "acme", Project: "other", SourcePath: "other.yaml"},       // present valid → applied
		{Organization: "acme", Project: "billing", SourcePath: ""},               // absent (path gone) → orphaned
	}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())

	var billingOrphaned, paymentsOrphaned bool
	for _, c := range fa.sess().calls {
		if c.monitors == 0 && c.project == "billing" {
			billingOrphaned = true
		}
		if c.monitors == 0 && c.project == "payments" {
			paymentsOrphaned = true
		}
	}
	if !billingOrphaned {
		t.Fatalf("a custom-tag file with a valid header must NOT suspend provider-wide: absent billing must still be orphaned: %+v", fa.sess().calls)
	}
	if paymentsOrphaned {
		t.Fatal("the custom-tag file's project must be frozen (not orphaned)")
	}
	if rep.Orphaned != 1 {
		t.Fatalf("only billing should be orphaned, rep = %+v", rep)
	}
}

// TestReconcileDuplicateAtCompetingPathPreservesPrior covers P0-A: an owned project's prior
// LKG path becomes one of several files that DUPLICATE-claim a different project. The prior
// project must NOT be orphaned even though only "one" duplicate diagnostic is emitted — every
// competing path is present-but-not-cleanly-applied.
func TestReconcileDuplicateAtCompetingPathPreservesPrior(t *testing.T) {
	dir := t.TempDir()
	// z.yaml (the prior LKG path of acme/payments) and a.yaml both now claim acme/billing →
	// billing is a duplicate (frozen, not applied); neither path applies cleanly.
	write(t, dir, "z.yaml", bundle("acme", "billing"))
	write(t, dir, "a.yaml", bundle("acme", "billing"))
	fa := &fakeApplier{owned: []store.TenantRef{
		{Organization: "acme", Project: "payments", SourcePath: "z.yaml"},
	}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	for _, c := range fa.sess().calls {
		if c.project == "payments" && c.monitors == 0 {
			t.Fatalf("prior tenant at a now-duplicated competing path must NOT be orphaned: %+v", fa.sess().calls)
		}
	}
	if rep.Orphaned != 0 {
		t.Fatalf("nothing should be orphaned, rep = %+v", rep)
	}
}

// TestReconcileOversizedBundleAtPriorPathPreservesPrior covers P0-B: an owned project's prior
// LKG path is edited to claim a different project with an over-limit bundle (rejected by the
// runtime, not the decoder). The prior project must be preserved — the path is present but did
// not cleanly apply.
func TestReconcileOversizedBundleAtPriorPathPreservesPrior(t *testing.T) {
	dir := t.TempDir()
	// svc.yaml (prior LKG of acme/payments) now declares acme/ghost with TWO monitors.
	twoMon := "format: 1\norganization: acme\nproject: ghost\nmonitors:\n" +
		"  a:\n    name: A\n    type: http\n    target: https://x\n" +
		"  b:\n    name: B\n    type: http\n    target: https://y\n"
	write(t, dir, "svc.yaml", twoMon)
	fa := &fakeApplier{owned: []store.TenantRef{
		{Organization: "acme", Project: "payments", SourcePath: "svc.yaml"},
	}}
	p := testProvider(dir, fa)
	p.limits.MaxMonitorsPerBundle = 1 // make the 2-monitor bundle over the limit
	rep := p.reconcile(context.Background(), fa.sess())
	for _, c := range fa.sess().calls {
		if c.project == "payments" && c.monitors == 0 {
			t.Fatalf("prior tenant at an over-limit-rejected path must NOT be orphaned: %+v", fa.sess().calls)
		}
	}
	if rep.Orphaned != 0 {
		t.Fatalf("nothing should be orphaned, rep = %+v", rep)
	}
}

func TestReconcileDegradedOnUnreadableDir(t *testing.T) {
	fa := &fakeApplier{}
	rep := testProvider(filepath.Join(t.TempDir(), "does-not-exist"), fa).reconcile(context.Background(), fa.sess())
	if !rep.Degraded || len(fa.sess().calls) != 0 {
		t.Fatalf("unreadable dir must degrade with no apply: %+v calls=%d", rep, len(fa.sess().calls))
	}
}

// iter-0232 item 30: no key a test draws (testdb.LockKey) lies in the file providers' range, so a
// test cannot take the lock of a provider running against the same database, nor a provider a
// test's. The range is fileProviderLeaderNamespace | 56 hashed bits — its top byte is 0x46 for
// every name — and the tests' namespace has top byte 0x54.
func TestTheTestLockKeysAreOutsideTheProviderRange(t *testing.T) {
	if fileProviderLeaderNamespace>>56 == testdb.LockKeyNamespace>>56 {
		t.Fatalf("the file providers' namespace and the tests' share their top byte %#x", fileProviderLeaderNamespace>>56)
	}
	for _, name := range []string{"platform", "acme", "failover-probe", "two-live-replica-probe", ""} {
		if k := leaderKeyFor(name); k>>56 != fileProviderLeaderNamespace>>56 || testdb.IsLockKey(k) {
			t.Fatalf("provider key %#x of %q is outside its namespace or inside the tests'", k, name)
		}
	}
	for i := 0; i < 1000; i++ {
		if k := testdb.LockKey(); k>>56 == fileProviderLeaderNamespace>>56 || (k+0xFFFF)>>56 == fileProviderLeaderNamespace>>56 {
			t.Fatalf("test key %#x lies in the file providers' range", k)
		}
	}
}

// TestLeaderKeyDerivation covers §12: each provider elects on its own advisory key, distinct
// per name, in the file-provider namespace and away from the scheduler and migrate keys.
func TestLeaderKeyDerivation(t *testing.T) {
	a := leaderKeyFor("platform")
	b := leaderKeyFor("acme")
	if a == b {
		t.Fatal("distinct provider names must derive distinct leader keys")
	}
	for _, k := range []int64{a, b} {
		if k == store.SchedulerLeaderLockKey || k == store.MigrateLockKey {
			t.Fatalf("provider leader key %#x collides with a reserved key", k)
		}
		if k>>56 != 0x46 {
			t.Fatalf("provider leader key %#x is not in the file-provider namespace (top byte != 0x46)", k)
		}
	}
	// Deterministic across calls.
	if leaderKeyFor("platform") != a {
		t.Fatal("leader key must be stable for a given name")
	}
}

// TestLeaderKeyNoFNV32Collision guards the #6 regression: two names whose FNV-1a-32 hashes
// collide (0x7d48fcb7) must NOT map to the same advisory key under the FNV-1a-64 derivation.
func TestLeaderKeyNoFNV32Collision(t *testing.T) {
	const n1, n2 = "p18s8xllr6dp", "p1lxyx1cpu7tz"
	if leaderKeyFor(n1) == leaderKeyFor(n2) {
		t.Fatalf("names %q and %q (equal FNV-32) must derive distinct leader keys", n1, n2)
	}
	if err := AssertDistinctLeaderKeys([]string{n1, n2, "platform", "acme"}); err != nil {
		t.Fatalf("distinct names should pass the collision guard: %v", err)
	}
}

// TestAssertDistinctKeysCollisionBranch exercises the fail-fast branch deterministically with
// a forced-collision key function, and confirms the message names both colliding providers.
func TestAssertDistinctKeysCollisionBranch(t *testing.T) {
	// A key function that maps two specific names to the same key.
	keyFn := func(name string) int64 {
		if name == "alpha" || name == "beta" {
			return 0x4600000000000042
		}
		return leaderKeyFor(name)
	}
	if err := assertDistinctKeys([]string{"gamma", "alpha"}, keyFn); err != nil {
		t.Fatalf("no collision yet, want nil: %v", err)
	}
	err := assertDistinctKeys([]string{"alpha", "gamma", "beta"}, keyFn)
	if err == nil {
		t.Fatal("expected a collision error for alpha/beta")
	}
	if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("collision error should name both providers, got: %v", err)
	}
}

// TestFingerprintDetectsChanges covers the watcher's change-detection (§11/§18.3): the
// directory fingerprint changes on create, content write, and rename, and is stable when
// nothing changed — so the poll loop coalesces to exactly the rescans it should.
func TestFingerprintDetectsChanges(t *testing.T) {
	dir := t.TempDir()
	p := testProvider(dir, &fakeApplier{})

	empty := p.fingerprint()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	created := p.fingerprint()
	if created == empty {
		t.Fatal("fingerprint must change when a file is created")
	}
	if p.fingerprint() != created {
		t.Fatal("fingerprint must be stable when nothing changed")
	}
	// Content write (different bytes) changes it.
	write(t, dir, "a.yaml", bundle("acme", "billing"))
	written := p.fingerprint()
	if written == created {
		t.Fatal("fingerprint must change on a content write")
	}
	// Atomic-rename style replacement (new name) changes it.
	if err := os.Rename(filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")); err != nil {
		t.Fatal(err)
	}
	if p.fingerprint() == written {
		t.Fatal("fingerprint must change on a rename")
	}
	// A vanished directory yields the sentinel (observed as a change → reconcile keeps LKG).
	if fp := testProvider(filepath.Join(dir, "gone"), &fakeApplier{}).fingerprint(); fp != "unreadable" {
		t.Fatalf("missing dir fingerprint = %q, want sentinel", fp)
	}
}

// TestReconcileDuplicateDoesNotOrphan is the §9.1 regression: a duplicate-target project the
// provider already owns must be FROZEN (kept alive), never orphaned by the disappearance path.
func TestReconcileDuplicateDoesNotOrphan(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "one.yaml", bundle("acme", "payments")) // both target acme/payments → duplicate
	write(t, dir, "two.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "payments"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Orphaned != 0 {
		t.Fatalf("a frozen duplicate project must NOT be orphaned, got %d", rep.Orphaned)
	}
	for _, c := range fa.sess().calls {
		if c.monitors == 0 {
			t.Fatalf("no empty-orphan apply must touch a frozen project: %+v", c)
		}
	}
}

// TestReconcileScanErrorSuspendsOrphan is the §9.1 regression: a scan-level rejected file
// (unbindable to a tenant) suspends orphaning provider-wide, so an owned project whose file is
// (temporarily) absent is NOT orphaned this scan.
func TestReconcileScanErrorSuspendsOrphan(t *testing.T) {
	dir := t.TempDir()
	// A symlink escaping the root is a scan-level rejection (unbindable).
	outside := t.TempDir()
	write(t, outside, "x.yaml", bundle("acme", "payments"))
	if err := os.Symlink(filepath.Join(outside, "x.yaml"), filepath.Join(dir, "link.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "billing"}}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Rejected == 0 {
		t.Fatal("scan-level rejection expected")
	}
	if rep.Orphaned != 0 {
		t.Fatalf("a scan-level (unbindable) rejection must suspend orphaning, got %d orphaned", rep.Orphaned)
	}
}

// TestReconcileRejectsOversizedBundle covers max_monitors_per_bundle enforcement: a bundle
// over the limit is rejected whole (no apply) and frozen (not orphaned).
func TestReconcileRejectsOversizedBundle(t *testing.T) {
	dir := t.TempDir()
	// Two monitors in one bundle; limit set to 1.
	write(t, dir, "p.yaml", "format: 1\norganization: acme\nproject: payments\nmonitors:\n"+
		"  a: {name: A, type: http, target: https://a}\n  b: {name: B, type: http, target: https://b}\n")
	fa := &fakeApplier{owned: []store.TenantRef{{Organization: "acme", Project: "payments"}}}
	p := testProvider(dir, fa)
	p.limits.MaxMonitorsPerBundle = 1
	rep := p.reconcile(context.Background(), fa.sess())
	if rep.Applied != 0 {
		t.Fatalf("oversized bundle must not apply, got Applied=%d", rep.Applied)
	}
	if rep.Rejected == 0 {
		t.Fatal("oversized bundle must be rejected")
	}
	if rep.Orphaned != 0 || len(fa.sess().calls) != 0 {
		t.Fatalf("a rejected (frozen) bundle must NOT be applied or orphaned: orphaned=%d calls=%d", rep.Orphaned, len(fa.sess().calls))
	}
}

// TestReconcileAbsenceGuardThreadedToApply is the P0 ordering guard (spec §9.1): suspendOrphan
// is computed BEFORE any apply, so when the scan is ambiguous the PER-BUNDLE apply of a present
// project runs with allowAbsence=false — a UID dropped from that project keeps its LKG. Without
// a scan error the same apply runs with allowAbsence=true.
func TestReconcileAbsenceGuardThreadedToApply(t *testing.T) {
	// Clean scan → allowAbsence=true on the present-project apply.
	dirOK := t.TempDir()
	write(t, dirOK, "a.yaml", bundle("acme", "payments"))
	faOK := &fakeApplier{}
	if rep := testProvider(dirOK, faOK).reconcile(context.Background(), faOK.sess()); rep.Rejected != 0 {
		t.Fatalf("clean scan unexpectedly rejected: %+v", rep)
	}
	if len(faOK.sess().calls) != 1 || !faOK.sess().calls[0].allowAbsence {
		t.Fatalf("clean scan must apply with allowAbsence=true, got %+v", faOK.sess().calls)
	}

	// Ambiguous scan (an unreadable/oversized sibling → scanErr) → allowAbsence=false, even
	// though the payments project itself is present and valid.
	dirBad := t.TempDir()
	write(t, dirBad, "a.yaml", bundle("acme", "payments"))
	// An oversized file trips a scan-level rejection (bounded reader), not a decode error.
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(dirBad, "big.yaml"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	faBad := &fakeApplier{}
	p := testProvider(dirBad, faBad)
	p.limits.MaxFileBytes = 1 << 20 // 1 MiB → big.yaml is rejected at scan
	rep := p.reconcile(context.Background(), faBad.sess())
	if rep.Rejected == 0 {
		t.Fatalf("oversized sibling must produce a scan rejection: %+v", rep)
	}
	var appliedPayments bool
	for _, c := range faBad.sess().calls {
		if c.project == "payments" {
			appliedPayments = true
			if c.allowAbsence {
				t.Fatalf("ambiguous scan must apply the present project with allowAbsence=false, got %+v", c)
			}
		}
	}
	if !appliedPayments {
		t.Fatalf("present valid project must still apply (non-destructively) under an ambiguous scan: %+v", faBad.sess().calls)
	}
}

// TestReconcileOwnedLookupErrorDegrades covers §16: a failed owned-set lookup is NOT a clean
// reconcile — it degrades so last_success does not advance (stale-success alert stays reliable).
func TestReconcileOwnedLookupErrorDegrades(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{ownedErr: errors.New("db down")}
	fm := &fakeMetrics{}
	rep := testProvider(dir, fa).WithMetrics(fm).reconcile(context.Background(), fa.sess())
	if !rep.Degraded || rep.LastError != "owned_lookup_failed" {
		t.Fatalf("owned-lookup error must degrade with a reason, got %+v", rep)
	}
	if fm.lastSuccess != 0 {
		t.Fatalf("a degraded reconcile must NOT advance last_success, got %d", fm.lastSuccess)
	}
}

// TestReconcileCountsErrorNoFalseSuccess covers §16: if the post-apply owned-count lookup
// fails, the reconcile must not publish a false success or misleading zero gauges.
func TestReconcileCountsErrorNoFalseSuccess(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{countsErr: errors.New("count failed")}
	fm := &fakeMetrics{}
	rep := testProvider(dir, fa).WithMetrics(fm).reconcile(context.Background(), fa.sess())
	if rep.Degraded {
		t.Fatalf("a clean apply with only a counts-lookup failure should not be marked degraded: %+v", rep)
	}
	if fm.lastSuccess != 0 {
		t.Fatalf("an unverifiable scan (counts lookup failed) must NOT advance last_success, got %d", fm.lastSuccess)
	}
	if fm.lastOutcome != "error" {
		t.Fatalf("a counts-lookup failure must record outcome=error, got %q", fm.lastOutcome)
	}
	// The duration/error gauges are still updated (via the counts-preserving path), not skipped.
	if fm.statsCalls != 1 || fm.statusCalls != 0 {
		t.Fatalf("counts-unknown must update gauges via SetFileProviderReconcileStats, got status=%d stats=%d", fm.statusCalls, fm.statsCalls)
	}
}

// TestReconcileNoopNotCountedApplied covers §16/§17: a bundle apply that reports NoChange must
// not increment rep.Applied, so reconcile_total{outcome="noop"} is reachable in steady state.
func TestReconcileNoopNotCountedApplied(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{session: &fakeSession{noChange: true}}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Applied != 0 || rep.Rejected != 0 {
		t.Fatalf("a no-op apply must not count as applied/rejected: %+v", rep)
	}
	if len(fa.sess().calls) != 1 {
		t.Fatalf("the bundle must still be applied (as a no-op), got %d calls", len(fa.sess().calls))
	}
}

// TestReconcilePersistsDuplicateRejection covers §15/P1#7: a duplicate-target (frozen) project
// is tenant-bound, so its rejection is persisted to diagnostics through the fenced session —
// not left only in the process log.
func TestReconcilePersistsDuplicateRejection(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	write(t, dir, "b.yaml", bundle("acme", "payments")) // same tenant → duplicate → frozen
	fa := &fakeApplier{}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Rejected == 0 {
		t.Fatalf("duplicate project must be rejected: %+v", rep)
	}
	if fa.sess().attempts == 0 {
		t.Fatal("a duplicate (tenant-bound) rejection must be persisted via the fenced session")
	}
}

// TestReconcilePersistsInvalidByPath covers P1#5 (§9.1): a decode error is persisted to the
// known bundle row through the fenced by-path path, not left only in the process log.
func TestReconcilePersistsInvalidByPath(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	write(t, dir, "broken.yaml", "format: 1\n  bad: [unclosed\n") // decode error → grp.Errors
	fa := &fakeApplier{}
	rep := testProvider(dir, fa).reconcile(context.Background(), fa.sess())
	if rep.Rejected == 0 {
		t.Fatalf("broken file must be rejected: %+v", rep)
	}
	if fa.sess().attemptsByPath == 0 {
		t.Fatal("a decode error must be persisted via the fenced by-path attempt")
	}
}

// TestReconcileConcurrencyGate covers the §17 process-wide bound: with a full semaphore,
// reconcile blocks on the gate and honors ctx cancellation (no apply while it can't get a slot).
func TestReconcileConcurrencyGate(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{}
	sem := make(chan struct{}, 1)
	sem <- struct{}{} // occupy the only slot
	p := testProvider(dir, fa).WithReconcileLimiter(sem)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	rep := p.reconcile(ctx, fa.sess())
	if rep.Applied != 0 || len(fa.sess().calls) != 0 {
		t.Fatalf("reconcile must not run while the concurrency gate is full: %+v calls=%d", rep, len(fa.sess().calls))
	}
	// Free the slot → reconcile proceeds.
	<-sem
	if rep := p.reconcile(context.Background(), fa.sess()); rep.Applied != 1 {
		t.Fatalf("reconcile must run once a slot is free, got Applied=%d", rep.Applied)
	}
}

// fakeMetrics captures the last status push + outcome for assertions.
type fakeMetrics struct {
	lastSuccess int64
	lastOutcome string
	statusCalls int // full SetFileProviderStatus calls (counts known)
	statsCalls  int // SetFileProviderReconcileStats calls (counts unknown)
}

func (m *fakeMetrics) SetFileProviderLeader(string, bool) {}
func (m *fakeMetrics) RecordFileProviderReconcile(_ string, outcome string) {
	m.lastOutcome = outcome
}
func (m *fakeMetrics) SetFileProviderStatus(_ string, _ float64, lastSuccessUnix int64, _, _, _ int) {
	m.lastSuccess = lastSuccessUnix
	m.statusCalls++
}
func (m *fakeMetrics) SetFileProviderReconcileStats(_ string, _ float64, lastSuccessUnix int64, _ int) {
	m.lastSuccess = lastSuccessUnix
	m.statsCalls++
}

// TestLastSuccessOnlyOnCleanScan covers §16: last_success advances on a clean scan but NOT on
// a scan with any rejection (so a stale-success alert still fires while bundles are broken).
func TestLastSuccessOnlyOnCleanScan(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{}
	fm := &fakeMetrics{}
	p := testProvider(dir, fa).WithMetrics(fm)
	if rep := p.reconcile(context.Background(), fa.sess()); rep.Rejected != 0 {
		t.Fatalf("clean scan unexpectedly rejected: %+v", rep)
	}
	if fm.lastSuccess == 0 {
		t.Fatal("clean scan must advance last_success")
	}
	// Add a broken file → the scan now has a rejection → last_success must NOT advance.
	fm.lastSuccess = 0
	write(t, dir, "broken.yaml", "format: 1\n  bad: [unclosed\n")
	if rep := p.reconcile(context.Background(), fa.sess()); rep.Rejected == 0 {
		t.Fatalf("expected a rejection, got %+v", rep)
	}
	if fm.lastSuccess != 0 {
		t.Fatalf("a scan with rejections must NOT advance last_success, got %d", fm.lastSuccess)
	}
}

// iter-0232 round 4 (review P2-6): a slug_taken refusal — a project's own monitor holds the bundle's
// slug — is named in last_error and counted, and holds last_success back like any other refusal of the
// scan (spec §16); the scan's other bundles still apply. Once the conflict is gone, a clean scan advances
// it again. Round 3 made it an exception and advanced last_success past it.
func TestASlugTakenRefusalHoldsLastSuccessBack(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	write(t, dir, "b.yaml", bundle("acme", "billing"))
	fa := &fakeApplier{}
	fa.sess().applyErrProj = "payments"
	fa.sess().applyErr = &fileprovider.BundleError{Reason: fileprovider.ReasonSlugTaken, UID: "api", Slug: "api",
		Msg: `the slug "api" is held by another monitor of the project`}
	fm := &fakeMetrics{}
	p := testProvider(dir, fa).WithMetrics(fm)
	rep := p.reconcile(context.Background(), fa.sess())
	if rep.Rejected != 1 || rep.Applied != 1 {
		t.Fatalf("report %+v; want billing applied and payments refused", rep)
	}
	if want := `slug_taken [api]: the slug "api" is held by another monitor of the project`; rep.LastError != want {
		t.Fatalf("last error %q; want %q", rep.LastError, want)
	}
	if fm.lastSuccess != 0 {
		t.Fatalf("a scan with a slug_taken refusal advanced last_success: %d", fm.lastSuccess)
	}
	// The conflict resolved: the next scan is clean and advances last_success.
	fa.sess().applyErrProj, fa.sess().applyErr = "", nil
	if rep := p.reconcile(context.Background(), fa.sess()); rep.Rejected != 0 {
		t.Fatalf("the scan after the conflict was resolved: %+v; want no rejection", rep)
	}
	if fm.lastSuccess == 0 {
		t.Fatal("a clean scan after the conflict was resolved did not advance last_success")
	}
}

// TestLeaderLoopEventStormBounded proves the §17 backpressure invariant: the watch is a SINGLE
// dirty bit + debounce, not an unbounded event queue. Under a sustained storm of directory
// changes (hundreds of rewrites, each changing the file's size so every poll observes a change),
// the number of reconciles stays tiny — bounded by debounce settling, NOT proportional to the
// number of changes. A naive per-event queue would apply once per change.
func TestLeaderLoopEventStormBounded(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	fa := &fakeApplier{}
	p := testProvider(dir, fa)
	// Tight watch cadence; resync/leader-check far out so only the poll+debounce path is exercised.
	p.debounce = 40 * time.Millisecond
	p.pollEvery = 3 * time.Millisecond
	p.resync = 30 * time.Second
	p.leaderCheckEvery = 30 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	var done sync.WaitGroup
	done.Add(1)
	go func() { defer done.Done(); p.leaderLoop(ctx, fa.sess()) }()

	// Storm: rewrite the same file until it has produced a MEANINGFUL number of changes, each write
	// a different size so the fingerprint changes on every poll and the debounce keeps re-arming
	// (never settles).
	//
	// The storm is bounded by a COUNT, not by a wall-clock window. It used to run for a fixed 300 ms
	// and then assert it had managed at least 100 writes — which is an assertion about the MACHINE
	// rather than about the product, and it is the assertion that failed: a saturated CI runner
	// produced 61 writes and reported "storm too weak to be meaningful" while the invariant under
	// test was never in doubt (v0.1.9, `Backend (declarative partitions)`). Counting leaves the
	// property being proven identical — hundreds of changes, a small constant number of applies —
	// and makes a slow machine take longer instead of going red.
	//
	// The deadline is not a fallback that lets the test pass anyway: if the storm cannot reach its
	// size in twenty seconds, the machine genuinely cannot produce one and the run proves nothing,
	// which is still a failure and still says so.
	const stormWrites = 150
	var writes atomic.Int64
	var storm sync.WaitGroup
	storm.Add(1)
	stormDeadline := time.Now().Add(20 * time.Second)
	go func() {
		defer storm.Done()
		i := 0
		for writes.Load() < stormWrites && time.Now().Before(stormDeadline) {
			i++
			body := bundle("acme", "payments") + "\n# " + strings.Repeat("x", i%400+1)
			if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte(body), 0o600); err == nil {
				writes.Add(1)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	storm.Wait()
	// Let the debounce settle and fire at most one coalesced reconcile.
	time.Sleep(150 * time.Millisecond)
	cancel()
	done.Wait()

	n := int64(writes.Load())
	if n < stormWrites {
		t.Fatalf("the machine could not produce a storm: %d writes in 20s, want %d — this run proves nothing",
			n, stormWrites)
	}
	applies := int64(len(fa.sess().calls))
	// 1 initial reconcile + ~1 post-settle. Anything near the write count means unbounded queuing.
	if applies > 10 {
		t.Fatalf("event storm was not coalesced: %d applies for %d writes (want a small constant)", applies, n)
	}
	if applies < 1 {
		t.Fatalf("expected at least the initial reconcile, got %d", applies)
	}
	t.Logf("coalesced %d directory changes into %d reconciles", n, applies)
}
