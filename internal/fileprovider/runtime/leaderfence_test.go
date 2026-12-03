package runtime

// FR-049 / NFR-042 at the holder level (docs/specs/func-leader-epoch-fence.md D5, I5, §6): a file
// provider stops at the first fenced call refused for a moved epoch — an apply, the apply that
// removes a project whose bundle is gone, or an attempt record — and its loop leaves at once on a
// lost session. Fake-based; nothing here needs a database.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/store"
)

// lockedLog is a log destination safe to write from the loop's goroutine.
type lockedLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) events(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	raw := l.buf.String()
	l.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("a log line is not JSON: %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func named(evs []map[string]any, name string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["msg"] == name {
			out = append(out, e)
		}
	}
	return out
}

func msgs(evs []map[string]any) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e["level"].(string)+" "+e["msg"].(string))
	}
	return out
}

// countingMetrics counts the reconcile counter and the status pushes, safe across goroutines.
type countingMetrics struct {
	reconciles atomic.Int32
	statuses   atomic.Int32
	// onReconcile, when set, runs on the loop's goroutine each time a reconcile publishes its
	// counter — the moment that reconcile's fenced calls are all made.
	onReconcile func()
}

func (m *countingMetrics) SetFileProviderLeader(string, bool) {}
func (m *countingMetrics) RecordFileProviderReconcile(string, string) {
	m.reconciles.Add(1)
	if m.onReconcile != nil {
		m.onReconcile()
	}
}
func (m *countingMetrics) SetFileProviderStatus(string, float64, int64, int, int, int) {
	m.statuses.Add(1)
}
func (m *countingMetrics) SetFileProviderReconcileStats(string, float64, int64, int) {
	m.statuses.Add(1)
}

// fenceProvider is a provider on fa with a captured JSON log, a counting sink and a fast watch.
func fenceProvider(dir string, fa *fakeApplier) (*Provider, *lockedLog, *countingMetrics) {
	logs := &lockedLog{}
	cm := &countingMetrics{}
	p := testProvider(dir, fa).WithMetrics(cm)
	p.logger = slog.New(slog.NewJSONHandler(logs, nil)).With("provider", p.name)
	p.pollEvery = 5 * time.Millisecond
	p.debounce = time.Millisecond
	p.resync = time.Hour
	p.leaderCheckEvery = time.Hour
	return p, logs, cm
}

// runLoop runs leaderLoop until it returns or `wait` passes; then it cancels and joins, so every
// recording can be read race-free. It reports whether the loop left on its own.
func runLoop(p *Provider, sess LeaderSession, wait time.Duration, during func()) (left bool, after time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan time.Duration, 1)
	started := time.Now()
	go func() { p.leaderLoop(ctx, sess); done <- time.Since(started) }()
	if during != nil {
		during()
	}
	select {
	case d := <-done:
		return true, d
	case <-time.After(wait):
		cancel()
		return false, <-done
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func assertProviderLeft(t *testing.T, evs []map[string]any, reason, wantErr string) {
	t.Helper()
	lost := named(evs, "file_provider_leadership_lost")
	if len(lost) != 1 {
		t.Errorf("file_provider_leadership_lost logged %d times, want once; log: %v", len(lost), msgs(evs))
		return
	}
	e := lost[0]
	if e["level"] != "WARN" {
		t.Errorf("file_provider_leadership_lost at %v, want WARN", e["level"])
	}
	if e["reason"] != reason {
		t.Errorf("file_provider_leadership_lost reason=%v, want %q", e["reason"], reason)
	}
	got, has := e["error"].(string)
	switch {
	case wantErr == "" && has:
		t.Errorf("file_provider_leadership_lost carries error=%q; only a Check that answered an error carries one", got)
	case wantErr != "" && !strings.Contains(got, wantErr):
		t.Errorf("file_provider_leadership_lost error=%q, want it to carry %q", got, wantErr)
	}
}

func bundleN(org, project string, monitors int) string {
	b := "format: 1\norganization: " + org + "\nproject: " + project + "\nmonitors:\n"
	for i := 0; i < monitors; i++ {
		b += "  m" + string(rune('a'+i)) + ":\n    name: M\n    type: http\n    target: https://x\n"
	}
	return b
}

func fencedKinds(calls []fencedCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		k := c.kind
		if c.project != "" {
			k += ":" + c.project
		}
		if c.kind == "apply" && c.monitors == 0 {
			k += "(orphan)"
		}
		out = append(out, k)
	}
	return out
}

// I5, the provider: a reconcile stops at the first fenced call refused for a moved epoch — each of
// the four attempt records that precede an apply (a scan error, an invalid bundle, a frozen
// project, an oversized bundle), the one after a failed apply, an apply, and the apply that removes
// a project whose bundle is gone — on the first reconcile and on a later one. After it: no further
// fenced call, no failure event for it, no pool query, no metrics and no reconcile counter; and the
// loop leaves with file_provider_leadership_lost, reason=epoch.
func TestReconcileStopsAtTheFirstFencedCallRefusedForAMovedEpoch(t *testing.T) {
	big := "format: 1\norganization: acme\nproject: big\n# " + strings.Repeat("x", 600) + "\n"
	for _, tc := range []struct {
		name string
		// files of the case; "" deletes
		files map[string]string
		// owned projects the provider sees
		owned []store.TenantRef
		// refuse picks the refused call
		refuse func(fencedCall) bool
		// want is the refused reconcile's fenced calls, the refused one last
		want []string
		// the orphan phase ran its owned-set lookup before the refusal
		ownedLookup  bool
		applyErrProj string
		// the apply that failed for its own reason before the refused record logs its failure
		applyFailedEvents int
		maxPerBundle      int
		// initial files and deletions for the LATER variant; nil = the base bundle only
		laterInitial map[string]string
		laterDelete  []string
	}{
		{name: "the attempt record of a scan error",
			files:  map[string]string{"big.yaml": big, "broken.yaml": "format: 1\n  bad: [unclosed\n", "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(fencedCall) bool { return true },
			want:   []string{"attempt_by_path"}},
		{name: "the attempt record of an invalid bundle",
			files: map[string]string{"broken.yaml": "format: 1\n  bad: [unclosed\n",
				"d1.yaml": bundle("acme", "dup"), "d2.yaml": bundle("acme", "dup"), "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(fencedCall) bool { return true },
			want:   []string{"attempt_by_path"}},
		{name: "the attempt record of a frozen project",
			files:  map[string]string{"d1.yaml": bundle("acme", "dup"), "d2.yaml": bundle("acme", "dup"), "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(c fencedCall) bool { return c.kind == "attempt" },
			want:   []string{"attempt_by_path", "attempt_by_path", "attempt:dup"}},
		{name: "the attempt record of an oversized bundle", maxPerBundle: 1,
			files:  map[string]string{"aaa.yaml": bundleN("acme", "aaa", 2), "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(c fencedCall) bool { return c.kind == "attempt" },
			want:   []string{"attempt:aaa"}},
		{name: "the attempt record after a failed apply", applyErrProj: "aaa", applyFailedEvents: 1,
			files:  map[string]string{"aaa.yaml": bundle("acme", "aaa"), "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(c fencedCall) bool { return c.kind == "attempt" },
			want:   []string{"apply:aaa", "attempt:aaa"}},
		{name: "an apply",
			files:  map[string]string{"aaa.yaml": bundle("acme", "aaa"), "zzz.yaml": bundle("acme", "zzz")},
			refuse: func(c fencedCall) bool { return c.kind == "apply" && c.project == "aaa" },
			want:   []string{"apply:aaa"}},
		{name: "the apply that removes a project whose bundle is gone",
			files: map[string]string{},
			owned: []store.TenantRef{{Organization: "acme", Project: "base"},
				{Organization: "acme", Project: "billing"}, {Organization: "acme", Project: "zeta"}},
			refuse:      func(c fencedCall) bool { return c.kind == "apply" && c.monitors == 0 },
			want:        []string{"apply:base", "apply:billing(orphan)"},
			ownedLookup: true,
			laterInitial: map[string]string{"billing.yaml": bundle("acme", "billing"),
				"zeta.yaml": bundle("acme", "zeta")},
			laterDelete: []string{"billing.yaml", "zeta.yaml"}},
	} {
		for _, later := range []bool{false, true} {
			variant := "first reconcile"
			if later {
				variant = "later reconcile"
			}
			t.Run(tc.name+"/"+variant, func(t *testing.T) {
				dir := t.TempDir()
				// Every case keeps a valid "base" bundle; it sorts after "aaa" and before "zzz", so it is
				// never reached before a refusal of the cases that refuse ahead of the applies.
				write(t, dir, "base.yaml", bundle("acme", "base"))
				var armed atomic.Bool
				fs := &fakeSession{applyErrProj: tc.applyErrProj}
				fs.refuse = func(c fencedCall) bool { return armed.Load() && tc.refuse(c) }
				fa := &fakeApplier{session: fs, owned: tc.owned}
				p, logs, cm := fenceProvider(dir, fa)
				p.limits.MaxFileBytes = 512
				if tc.maxPerBundle > 0 {
					p.limits.MaxMonitorsPerBundle = tc.maxPerBundle
				}
				// The only reconcile slot. A reconcile reads the directory only once it holds a slot,
				// so while the test holds it no reconcile can scan the directory half-changed.
				sem := make(chan struct{}, 1)
				p.WithReconcileLimiter(sem)
				put := func(files map[string]string) {
					for name, body := range files {
						write(t, dir, name, body)
					}
				}
				// prepare brings the directory to the refused reconcile's state while it holds the
				// slot: the deletions, then every file written whole (write renames a dot-file into
				// place), and only after the last change the refusal armed; the slot is freed last.
				// The poll may fingerprint a state in between, but the reconcile it starts waits for
				// the slot and scans the final state, armed.
				prepare := func(remove []string, files map[string]string, touchBase bool) {
					sem <- struct{}{}
					defer func() { <-sem }()
					for _, name := range remove {
						if err := os.Remove(filepath.Join(dir, name)); err != nil {
							t.Error(err)
						}
					}
					put(files)
					if touchBase {
						// A changed size and a newer mtime, so the poll sees the change.
						time.Sleep(10 * time.Millisecond)
						write(t, dir, "base.yaml", bundle("acme", "base")+"# touched\n")
					}
					armed.Store(true)
				}

				// The fenced calls made before the refused reconcile: their count at the last
				// published reconcile, taken on the loop's goroutine. A reconcile the refusal stopped
				// publishes nothing, so what ran before it — the later variant's first reconcile —
				// is excluded.
				var before int
				cm.onReconcile = func() { before = len(fs.fenced) }
				during := func() {}
				if !later {
					// The loop has not started yet; the slot is taken all the same.
					prepare(nil, tc.files, false)
				} else {
					put(tc.laterInitial)
					during = func() {
						waitFor(t, "the first reconcile", func() bool { return cm.reconciles.Load() == 1 })
						prepare(tc.laterDelete, tc.files, true)
					}
				}
				left, _ := runLoop(p, fs, 3*time.Second, during)
				evs := logs.events(t)

				got := fencedKinds(fs.fenced[before:])
				if strings.Join(got, ",") != strings.Join(tc.want, ",") {
					t.Errorf("the refused reconcile made the fenced calls %v, want %v", got, tc.want)
				}
				if !left {
					t.Errorf("the loop did not leave after the refusal")
				}
				for _, ev := range []string{"file_provider_orphan_failed",
					"file_provider_attempt_persist_failed", "file_provider_counts_failed"} {
					if n := len(named(evs, ev)); n != 0 {
						t.Errorf("%s logged %d times for a lost leadership", ev, n)
					}
				}
				// An apply that failed for its own reason is still logged; the lost leadership is not.
				if n := len(named(evs, "file_provider_apply_failed")); n != tc.applyFailedEvents {
					t.Errorf("file_provider_apply_failed logged %d times, want %d", n, tc.applyFailedEvents)
				}
				assertProviderLeft(t, evs, store.LeadershipLostEpoch, "")
				// The earlier reconcile — the later variant's first, on a clean directory — published
				// once, queried the counts once and listed the managed projects once; no other
				// reconcile runs before the refused one, since the directory changes only under the
				// slot. The refused one adds no counter, no status, no counts query, and a project
				// list only when its refusal came after it.
				published := cm.reconciles.Load()
				if later && published != 1 {
					t.Errorf("%d reconcile counters published, want the first reconcile's only", published)
				}
				if !later && published != 0 {
					t.Errorf("%d reconcile counters published, want none for the refused reconcile", published)
				}
				if n := cm.statuses.Load(); n != published {
					t.Errorf("%d status pushes for %d published reconciles", n, published)
				}
				if n := fa.countsCalls.Load(); n != published {
					t.Errorf("the metrics counts were queried %d times for %d published reconciles", n, published)
				}
				wantProjects := published
				if tc.ownedLookup {
					wantProjects++
				}
				if n := fa.projectsCalls.Load(); n != wantProjects {
					t.Errorf("the managed projects were listed %d times, want %d", n, wantProjects)
				}
			})
		}
	}
}

// I5 / D5: a reconcile that got its concurrency slot after the session was lost sends nothing —
// no fenced call, no pool query, no metrics.
func TestReconcileThatGotItsSlotAfterTheSessionWasLostSendsNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	var closed atomic.Bool
	fs := &fakeSession{lockClosed: closed.Load}
	fa := &fakeApplier{session: fs}
	sem := make(chan struct{}, 1)
	sem <- struct{}{} // the only slot is taken
	p, logs, cm := fenceProvider(dir, fa)
	p.WithReconcileLimiter(sem)

	done := make(chan ReconcileReport, 1)
	go func() { done <- p.reconcile(context.Background(), fs) }()
	time.Sleep(30 * time.Millisecond) // the reconcile waits for its slot
	closed.Store(true)
	<-sem // the slot is free
	rep := <-done

	if len(fs.fenced) != 0 {
		t.Errorf("a reconcile on a lost session made the fenced calls %v", fencedKinds(fs.fenced))
	}
	if n := fa.projectsCalls.Load() + fa.countsCalls.Load(); n != 0 {
		t.Errorf("a reconcile on a lost session made %d pool queries", n)
	}
	if n := cm.reconciles.Load() + cm.statuses.Load(); n != 0 {
		t.Errorf("a reconcile on a lost session published %d metrics", n)
	}
	if rep.Degraded {
		t.Errorf("a reconcile that did nothing for a lost session was marked degraded: %+v", rep)
	}
	if evs := logs.events(t); len(named(evs, "file_provider_apply_failed")) != 0 {
		t.Errorf("a lost session logged an apply failure: %v", msgs(evs))
	}
}

// I5 / D5: the loop leaves on a lock connection that reports itself closed at its next poll tick,
// without waiting for Check.
func TestProviderLoopLeavesOnALocallyClosedLockConnectionWithoutWaitingForCheck(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", bundle("acme", "payments"))
	var closed atomic.Bool
	fs := &fakeSession{lockClosed: closed.Load}
	fa := &fakeApplier{session: fs}
	p, logs, cm := fenceProvider(dir, fa)

	left, _ := runLoop(p, fs, time.Second, func() {
		waitFor(t, "the first reconcile", func() bool { return cm.reconciles.Load() == 1 })
		closed.Store(true)
	})
	if !left {
		t.Errorf("the loop did not leave on a closed lock connection within 1 s (its Check runs every %s)", p.leaderCheckEvery)
	}
	if n := fs.checkCalls.Load(); n != 0 {
		t.Errorf("Check ran %d times; leaving must not wait for it", n)
	}
	assertProviderLeft(t, logs.events(t), store.LeadershipLostLockConnectionClosed, "")
}

// I5 / D5: the loop leaves on a failed Check with reason=check_failed, and with the error when
// Check answered one.
func TestProviderLoopLeavesOnAFailedCheckWithItsReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		wantErr string
	}{
		{name: "check answered an error", err: errors.New("store: leadership check: timeout"), wantErr: "store: leadership check: timeout"},
		{name: "check answered not held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fs := &fakeSession{checkHeld: func() (bool, error) { return false, tc.err }}
			fa := &fakeApplier{session: fs}
			p, logs, _ := fenceProvider(dir, fa)
			p.leaderCheckEvery = 20 * time.Millisecond

			left, _ := runLoop(p, fs, 2*time.Second, nil)
			if !left {
				t.Errorf("the loop did not leave on a failed Check")
			}
			assertProviderLeft(t, logs.events(t), store.LeadershipLostCheckFailed, tc.wantErr)
		})
	}
}

// D5 through Run: the provider elects as the long-lived FILE PROVIDER holder.
func TestProviderRunElectsAsTheFileProviderHolder(t *testing.T) {
	dir := t.TempDir()
	fs := &fakeSession{checkHeld: func() (bool, error) { return false, nil }}
	fa := &fakeApplier{session: fs}
	p, _, _ := fenceProvider(dir, fa)
	p.leaderCheckEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	fa.holdersMu.Lock()
	defer fa.holdersMu.Unlock()
	if len(fa.holders) == 0 {
		t.Fatal("the provider never elected through TryBecomeLongLivedLeader")
	}
	for _, h := range fa.holders {
		if h != store.LeaderHolderFileProvider {
			t.Errorf("the provider elected as holder %d, want LeaderHolderFileProvider", h)
		}
	}
}
