package scheduler

// FR-049 / NFR-042 at the holder level (docs/specs/func-leader-epoch-fence.md §6): how `lead`
// steps down when its session is lost (D5, I5), and how it classifies a slice that failed (D4, I8).
// Every case runs the real leader loop against the fakes of scheduler_test.go; nothing here needs a
// database.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/store"
)

// fenceMonitor is due on the first tick, so a tick that runs to its end publishes it: a tick that
// stepped down before its dispatch leaves the dispatcher empty.
func fenceMonitor() domain.Monitor {
	return domain.Monitor{ID: "fence-m1", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true}
}

// logEvent is one JSON log line, decoded.
type logEvent map[string]any

func (e logEvent) name() string  { s, _ := e["msg"].(string); return s }
func (e logEvent) level() string { s, _ := e["level"].(string); return s }
func (e logEvent) str(key string) (string, bool) {
	v, ok := e[key]
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, true
}

func decodeLogs(t *testing.T, raw string) []logEvent {
	t.Helper()
	var out []logEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var e logEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("a log line is not JSON: %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func eventsNamed(evs []logEvent, name string) []logEvent {
	var out []logEvent
	for _, e := range evs {
		if e.name() == name {
			out = append(out, e)
		}
	}
	return out
}

func eventNames(evs []logEvent) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.level()+" "+e.name())
	}
	return out
}

// fenceScheduler builds a scheduler on fs whose log is captured as JSON.
func fenceScheduler(fs *fakeStore, sink ServiceStatsSink) (*Scheduler, *lockedBuffer, *dispatch.InProc) {
	logs := &lockedBuffer{}
	disp := dispatch.NewInProc(16)
	s := New(fs, disp, slog.New(slog.NewJSONHandler(logs, nil)))
	if sink != nil {
		s.WithServiceMetrics(sink)
	}
	s.tick = 10 * time.Millisecond
	s.retry = 10 * time.Millisecond
	return s, logs, disp
}

// leadOutcome is what one run of lead did.
type leadOutcome struct {
	returned bool // lead returned on its own within the wait
	lost     bool // what it returned
	elapsed  time.Duration
}

// runLead runs lead on a session of fs's until it returns or `wait` passes. In the second case it
// cancels the leader context and joins lead, so the caller can read every recording race-free; the
// outcome then says lead did not return on its own.
//
// ctx is lead's own context; the test may hand one a fake cancels, or one with a deadline.
func runLead(t *testing.T, ctx context.Context, cancel context.CancelFunc, s *Scheduler, fs *fakeStore, wait time.Duration, until func() bool) leadOutcome {
	t.Helper()
	sess, ok, err := fs.TryBecomeLongLivedLeader(ctx, s.leaderKey, store.LeaderHolderScheduler)
	if err != nil || !ok {
		t.Fatalf("the fake did not elect: ok=%v err=%v", ok, err)
	}
	t.Cleanup(sess.Release)
	type result struct {
		lost bool
		at   time.Duration
	}
	started := time.Now()
	done := make(chan result, 1)
	go func() {
		lost := s.lead(ctx, sess)
		done <- result{lost: lost, at: time.Since(started)}
	}()
	deadline := time.After(wait)
	poll := time.NewTicker(2 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case r := <-done:
			return leadOutcome{returned: true, lost: r.lost, elapsed: r.at}
		case <-poll.C:
			if until != nil && until() {
				cancel()
				r := <-done
				return leadOutcome{returned: false, lost: r.lost, elapsed: r.at}
			}
		case <-deadline:
			cancel()
			r := <-done
			return leadOutcome{returned: false, lost: r.lost, elapsed: r.at}
		}
	}
}

func renderMetrics(reg *metrics.Registry) string {
	var b bytes.Buffer
	reg.WritePrometheus(&b)
	return b.String()
}

// assertLeadershipLostOnce asserts the ONE leadership-lost event of D5: WARN, `scheduler_leadership_lost`,
// the reason, the error only when wantErr, and no `scheduler_leadership_check_failed` anywhere.
func assertLeadershipLostOnce(t *testing.T, evs []logEvent, reason string, wantErr string) {
	t.Helper()
	if n := len(eventsNamed(evs, "scheduler_leadership_check_failed")); n != 0 {
		t.Errorf("scheduler_leadership_check_failed was logged %d times; D5 replaces it with scheduler_leadership_lost", n)
	}
	lost := eventsNamed(evs, "scheduler_leadership_lost")
	if len(lost) != 1 {
		t.Errorf("scheduler_leadership_lost logged %d times, want once; log: %v", len(lost), eventNames(evs))
		return
	}
	e := lost[0]
	if e.level() != "WARN" {
		t.Errorf("scheduler_leadership_lost at %s, want WARN", e.level())
	}
	if got, _ := e.str("reason"); got != reason {
		t.Errorf("scheduler_leadership_lost reason=%q, want %q", got, reason)
	}
	got, has := e.str("error")
	switch {
	case wantErr == "" && has:
		t.Errorf("scheduler_leadership_lost carries error=%q; only a Check that answered an error carries one", got)
	case wantErr != "" && !has:
		t.Errorf("scheduler_leadership_lost carries no error; the Check answered %q", wantErr)
	case wantErr != "" && !strings.Contains(got, wantErr):
		t.Errorf("scheduler_leadership_lost error=%q, want it to carry %q", got, wantErr)
	}
}

func assertNoEvent(t *testing.T, evs []logEvent, names ...string) {
	t.Helper()
	for _, n := range names {
		if got := eventsNamed(evs, n); len(got) != 0 {
			t.Errorf("%s was logged %d times, want none; log: %v", n, len(got), eventNames(evs))
		}
	}
}

// I5 (holder level): lead leaves in the tick a fenced call is refused for a moved epoch — before
// any further store call, dispatch included, with no error event, no readiness error and no error
// counter for the refused call, and with the one leadership-lost event, reason=epoch.
func TestLeadStepsDownInTheTickAFencedCallIsRefusedForAMovedEpoch(t *testing.T) {
	refused := func(what string) error {
		return fmt.Errorf("store: %s: %w", what, store.ErrLeadershipLost)
	}
	for _, tc := range []struct {
		name string
		arm  func(fs *fakeStore)
		// what must not have run after the refusal, beside dispatch
		check func(t *testing.T, fs *fakeStore)
		quiet []string
	}{
		{
			name: "service slice",
			arm: func(fs *fakeStore) {
				fs.sliceFn = func(context.Context, time.Time) (bool, error) { return false, refused("claim repair range") }
			},
			check: func(t *testing.T, fs *fakeStore) {
				if n := atomic.LoadInt32(&fs.serviceSlices); n != 1 {
					t.Errorf("%d slices ran, want the refused one only", n)
				}
				// The slice is the tick's first store call after Check: nothing after it may run.
				if n := atomic.LoadInt32(&fs.ensured); n != 0 {
					t.Errorf("partition maintenance ran %d times after the refused slice", n)
				}
				if n := atomic.LoadInt32(&fs.listCalls); n != 0 {
					t.Errorf("the snapshot was reloaded %d times after the refused slice", n)
				}
				if n := atomic.LoadInt32(&fs.alertCalls) + atomic.LoadInt32(&fs.burnCalls); n != 0 {
					t.Errorf("%d evaluations ran after the refused slice", n)
				}
			},
			quiet: []string{"service_slice_failed", "service_slice_budget"},
		},
		{
			name: "alert evaluation",
			arm:  func(fs *fakeStore) { fs.alertErr = refused("evaluate service alerts") },
			check: func(t *testing.T, fs *fakeStore) {
				if n := atomic.LoadInt32(&fs.alertCalls); n != 1 {
					t.Errorf("%d alert evaluations ran, want the refused one only", n)
				}
				if n := atomic.LoadInt32(&fs.burnCalls); n != 0 {
					t.Errorf("the burn evaluation ran %d times after the refused alert evaluation", n)
				}
			},
			quiet: []string{"service_alert_eval_failed", "service_alert_evaluator_failing"},
		},
		{
			name: "burn evaluation",
			arm:  func(fs *fakeStore) { fs.burnErr = refused("evaluate service burn alerts") },
			check: func(t *testing.T, fs *fakeStore) {
				if n := atomic.LoadInt32(&fs.burnCalls); n != 1 {
					t.Errorf("%d burn evaluations ran, want the refused one only", n)
				}
			},
			quiet: []string{"service_burn_eval_failed", "service_alert_evaluator_failing"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{leader: true, monitors: []domain.Monitor{fenceMonitor()}}
			tc.arm(fs)
			reg := metrics.New(buildinfo.Info{}, "scheduler")
			reg.SetReady(true, "")
			s, logs, disp := fenceScheduler(fs, reg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			out := runLead(t, ctx, cancel, s, fs, 2*time.Second, nil)
			evs := decodeLogs(t, logs.String())

			if !out.returned || !out.lost {
				t.Errorf("lead did not step down in the refused tick (returned=%v lost=%v)", out.returned, out.lost)
			}
			if n := len(disp.Jobs()); n != 0 {
				t.Errorf("%d jobs were dispatched; a tick whose fenced call was refused dispatches nothing", n)
			}
			tc.check(t, fs)
			assertNoEvent(t, evs, tc.quiet...)
			assertLeadershipLostOnce(t, evs, store.LeadershipLostEpoch, "")
			if !reg.Ready() {
				t.Errorf("a lost leadership marked the scheduler not ready: %q", reg.LastError())
			}
			for _, line := range strings.Split(renderMetrics(reg), "\n") {
				counted := strings.Contains(line, `outcome="error"`) && !strings.HasSuffix(line, " 0")
				// A refused slice has no outcome at all, not even `empty`.
				if tc.name == "service slice" && strings.HasPrefix(line, "cerbix_service_slices_total{") {
					counted = true
				}
				if counted {
					t.Errorf("the refused call was counted: %s", line)
				}
			}
		})
	}
}

// I5 / D5: a lock connection that reports itself closed ends the leadership at the next tick —
// without waiting for Check, whose cadence is 5 s.
func TestLeadStepsDownOnALocallyClosedLockConnectionWithoutWaitingForCheck(t *testing.T) {
	var closed atomic.Bool
	fs := &fakeStore{leader: true, lockClosed: closed.Load}
	s, logs, _ := fenceScheduler(fs, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Let the leader settle past its first Check, then close the lock connection.
	go func() {
		for atomic.LoadInt32(&fs.checkCalls) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		closed.Store(true)
	}()
	out := runLead(t, ctx, cancel, s, fs, time.Second, nil)
	evs := decodeLogs(t, logs.String())

	if !out.returned || !out.lost {
		t.Errorf("lead did not step down on a closed lock connection within 1 s (returned=%v lost=%v); Check runs every %s",
			out.returned, out.lost, leaderCheckEvery)
	}
	if n := atomic.LoadInt32(&fs.checkCalls); n != 1 {
		t.Errorf("Check ran %d times; the step-down must not wait for it", n)
	}
	assertLeadershipLostOnce(t, evs, store.LeadershipLostLockConnectionClosed, "")
}

// I5 / D5: a failed Check is `check_failed`, logged as the one leadership-lost event at WARN — with
// the error when Check answered one — and never as scheduler_leadership_check_failed.
func TestLeadStepsDownOnAFailedCheckWithItsReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		held    bool
		err     error
		wantErr string
	}{
		{name: "check answered an error", err: errors.New("store: leadership check: timeout: context deadline exceeded"),
			wantErr: "store: leadership check: timeout"},
		{name: "check answered not held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{leader: true, checkHeld: func() (bool, error) { return tc.held, tc.err }}
			s, logs, disp := fenceScheduler(fs, nil)
			fs.monitors = []domain.Monitor{fenceMonitor()}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			out := runLead(t, ctx, cancel, s, fs, 2*time.Second, nil)
			evs := decodeLogs(t, logs.String())
			if !out.returned || !out.lost {
				t.Errorf("lead did not step down on a failed Check (returned=%v lost=%v)", out.returned, out.lost)
			}
			if n := len(disp.Jobs()); n != 0 {
				t.Errorf("%d jobs dispatched after a failed Check", n)
			}
			assertLeadershipLostOnce(t, evs, store.LeadershipLostCheckFailed, tc.wantErr)
		})
	}
}

// D5 through Run: the scheduler elects as the long-lived SCHEDULER holder, and after the one
// leadership-lost event Run logs scheduler_leader_lost_recontending and contends again.
func TestRunElectsAsTheSchedulerHolderAndRecontendsAfterALoss(t *testing.T) {
	fs := &fakeStore{leader: true, checkHeld: func() (bool, error) { return false, errors.New("conn closed") }}
	s, logs, _ := fenceScheduler(fs, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	deadline := time.After(3 * time.Second)
	for atomic.LoadInt32(&fs.elections) < 3 {
		select {
		case <-deadline:
			t.Errorf("Run did not contend again after a lost leadership (elections=%d)", atomic.LoadInt32(&fs.elections))
			cancel()
			<-done
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done

	fs.mu.Lock()
	holders := append([]store.LeaderHolder(nil), fs.holders...)
	fs.mu.Unlock()
	if len(holders) < 3 {
		t.Errorf("%d of %d elections went through TryBecomeLongLivedLeader", len(holders), atomic.LoadInt32(&fs.elections))
	}
	for _, h := range holders {
		if h != store.LeaderHolderScheduler {
			t.Errorf("the scheduler elected as holder %d, want LeaderHolderScheduler", h)
		}
	}
	if got, want := atomic.LoadInt32(&fs.releases), atomic.LoadInt32(&fs.elections); got < want-1 {
		t.Errorf("%d sessions released for %d elections", got, want)
	}
	evs := decodeLogs(t, logs.String())
	// The first leadership's events, in order.
	var seq []string
	for _, e := range evs {
		switch e.name() {
		case "scheduler_leader_acquired", "scheduler_leadership_lost", "scheduler_leader_lost_recontending",
			"scheduler_leadership_check_failed":
			seq = append(seq, e.name())
		}
	}
	want := []string{"scheduler_leader_acquired", "scheduler_leadership_lost", "scheduler_leader_lost_recontending"}
	if len(seq) < len(want) || strings.Join(seq[:len(want)], ",") != strings.Join(want, ",") {
		t.Errorf("the leadership's events are %v, want them to begin with %v", seq, want)
	}
	if n := len(eventsNamed(evs, "scheduler_leadership_check_failed")); n != 0 {
		t.Errorf("scheduler_leadership_check_failed logged %d times; the event is retired", n)
	}
	for _, e := range eventsNamed(evs, "scheduler_leadership_lost") {
		if r, _ := e.str("reason"); r != store.LeadershipLostCheckFailed {
			t.Errorf("scheduler_leadership_lost reason=%q, want check_failed", r)
		}
		if msg, _ := e.str("error"); msg != "conn closed" {
			t.Errorf("scheduler_leadership_lost error=%q, want the Check's error", msg)
		}
	}
}

// I8 at the lead level: the log level, the event and the slice counter for every kind of slice
// failure D4 names. The budget refusals are built from what the real store.IsSliceBudgetRefusal
// recognises (a server error code, a client deadline); errSliceBudget itself is unexported and is
// covered by the store's predicate tests.
func TestLeadClassifiesASliceFailure(t *testing.T) {
	pgErr := func(code string) error {
		return fmt.Errorf("store: claim repair range: %w", &pgconn.PgError{Severity: "ERROR", Code: code, Message: "canceling statement"})
	}
	type want struct {
		level, event, outcome string // event "" = no service_slice_* event; outcome "" = no counter
		stepsDown             bool   // lead returns, lost
		silentStop            bool   // lead returns, not lost, and no later step of the tick ran
	}
	for _, tc := range []struct {
		name     string
		deadline bool // lead's own context has a deadline the slice waits out
		slice    func(ctx context.Context, cancel context.CancelFunc) (bool, error)
		want     want
	}{
		{name: "statement timeout 57014",
			slice: func(context.Context, context.CancelFunc) (bool, error) { return true, pgErr("57014") },
			want:  want{level: "WARN", event: "service_slice_budget", outcome: "budget"}},
		{name: "lock timeout 55P03",
			slice: func(context.Context, context.CancelFunc) (bool, error) { return true, pgErr("55P03") },
			want:  want{level: "WARN", event: "service_slice_budget", outcome: "budget"}},
		{name: "the slice's client deadline",
			slice: func(context.Context, context.CancelFunc) (bool, error) {
				return true, fmt.Errorf("store: claim repair range: timeout: %w", context.DeadlineExceeded)
			},
			want: want{level: "WARN", event: "service_slice_budget", outcome: "budget"}},
		{name: "another failure",
			slice: func(context.Context, context.CancelFunc) (bool, error) {
				return true, errors.New("store: claim repair range: relation is broken")
			},
			want: want{level: "ERROR", event: "service_slice_failed", outcome: "error"}},
		// iter-0232 round 2, defect 23: a write cut at the socket. The store answers one its own
		// deadline cut with context.DeadlineExceeded beside the socket's error (cutByOwnDeadline,
		// held on a real slice by the store's TestASliceWriteCutByItsOwnDeadlineIsABudgetRefusal);
		// one cut while that deadline lived comes up as the socket's error alone.
		{name: "a write its own deadline cut at the socket",
			slice: func(context.Context, context.CancelFunc) (bool, error) {
				return true, fmt.Errorf("store: claim repair range: write failed: %w (the statement's deadline had passed): %w",
					&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}, context.DeadlineExceeded)
			},
			want: want{level: "WARN", event: "service_slice_budget", outcome: "budget"}},
		{name: "a write cut at the socket while its deadline lived",
			slice: func(context.Context, context.CancelFunc) (bool, error) {
				return true, fmt.Errorf("store: claim repair range: write failed: %w",
					&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded})
			},
			want: want{level: "ERROR", event: "service_slice_failed", outcome: "error"}},
		{name: "a lost leadership",
			slice: func(context.Context, context.CancelFunc) (bool, error) {
				return false, fmt.Errorf("store: claim repair range: %w", store.ErrLeadershipLost)
			},
			want: want{stepsDown: true}},
		{name: "the leader's context cancelled",
			slice: func(ctx context.Context, cancel context.CancelFunc) (bool, error) {
				cancel()
				return false, fmt.Errorf("store: claim repair range: %w", ctx.Err())
			},
			want: want{silentStop: true}},
		{name: "the leader's context expired", deadline: true,
			slice: func(ctx context.Context, _ context.CancelFunc) (bool, error) {
				<-ctx.Done()
				return false, fmt.Errorf("store: claim repair range: timeout: %w", ctx.Err())
			},
			want: want{silentStop: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{leader: true}
			sink := &recordingServiceSink{}
			s, logs, _ := fenceScheduler(fs, sink)
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.deadline {
				ctx, cancel = context.WithTimeout(context.Background(), 150*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			fs.sliceFn = func(c context.Context, _ time.Time) (bool, error) { return tc.slice(c, cancel) }

			// What the first sub-tick did, taken on the leader's goroutine at its snapshot reload —
			// the step after its slice cycle. A tick that goes on runs another slice cycle
			// serviceSliceEvery later, and that one may come before the test sees the reload and
			// stops the leader; it is not the first sub-tick's and must not be counted.
			var first struct {
				taken    bool
				slices   int32
				outcomes []string
				log      string
			}
			var firstOnce sync.Once
			fs.onList = func() {
				firstOnce.Do(func() {
					first.taken = true
					first.slices = atomic.LoadInt32(&fs.serviceSlices)
					first.outcomes = sink.slices()
					first.log = logs.String()
				})
			}

			// A slice that is not the end of the tick lets the tick go on to its snapshot reload.
			continues := func() bool { return atomic.LoadInt32(&fs.listCalls) > 0 }
			if tc.want.stepsDown || tc.want.silentStop {
				continues = nil
			}
			out := runLead(t, ctx, cancel, s, fs, 2*time.Second, continues)
			evs := decodeLogs(t, logs.String())

			// A tick that ended at its slice is all there is; one that went on is read at its reload.
			sliceLog, outcomes, slices := evs, sink.slices(), atomic.LoadInt32(&fs.serviceSlices)
			if continues != nil {
				if !first.taken {
					t.Fatalf("the tick never reached its snapshot reload after the failed slice")
				}
				sliceLog, outcomes, slices = decodeLogs(t, first.log), first.outcomes, first.slices
			}
			var sliceEvents []logEvent
			for _, e := range sliceLog {
				if strings.HasPrefix(e.name(), "service_slice_") {
					sliceEvents = append(sliceEvents, e)
				}
			}
			switch {
			case tc.want.event == "":
				if len(sliceEvents) != 0 {
					t.Errorf("slice events %v, want none", eventNames(sliceEvents))
				}
				if len(outcomes) != 0 {
					t.Errorf("slice outcomes %v, want none", outcomes)
				}
			default:
				if len(sliceEvents) != 1 || sliceEvents[0].name() != tc.want.event || sliceEvents[0].level() != tc.want.level {
					t.Errorf("slice events %v, want one %s %s", eventNames(sliceEvents), tc.want.level, tc.want.event)
				}
				// A failed slice ends the cycle for this sub-tick (one slice, one outcome), whatever kind
				// of failure it was.
				if len(outcomes) != 1 || outcomes[0] != tc.want.outcome {
					t.Errorf("slice outcomes %v, want [%s]", outcomes, tc.want.outcome)
				}
				if slices != 1 {
					t.Errorf("%d slices ran in the first sub-tick, want the failed one only", slices)
				}
			}
			switch {
			case tc.want.stepsDown:
				if !out.returned || !out.lost {
					t.Errorf("lead did not step down (returned=%v lost=%v)", out.returned, out.lost)
				}
				assertLeadershipLostOnce(t, evs, store.LeadershipLostEpoch, "")
			case tc.want.silentStop:
				if !out.returned || out.lost {
					t.Errorf("lead did not return as on a stop (returned=%v lost=%v)", out.returned, out.lost)
				}
				if out.returned && out.elapsed > time.Second {
					t.Errorf("lead took %s to return after its context ended", out.elapsed)
				}
				// No later step of the tick runs on the ended context.
				if n := atomic.LoadInt32(&fs.ensured) + atomic.LoadInt32(&fs.listCalls) +
					atomic.LoadInt32(&fs.alertCalls) + atomic.LoadInt32(&fs.burnCalls); n != 0 {
					t.Errorf("%d later steps of the tick ran after the stop (ensured=%d list=%d alert=%d burn=%d)", n,
						atomic.LoadInt32(&fs.ensured), atomic.LoadInt32(&fs.listCalls),
						atomic.LoadInt32(&fs.alertCalls), atomic.LoadInt32(&fs.burnCalls))
				}
				for _, e := range evs {
					if e.level() == "ERROR" || e.level() == "WARN" {
						t.Errorf("a stop logged %s %s", e.level(), e.name())
					}
				}
			default:
				if out.returned {
					t.Errorf("lead returned (lost=%v) on a slice failure that is not a lost leadership", out.lost)
				}
				assertNoEvent(t, evs, "scheduler_leadership_lost")
			}
		})
	}
}
