package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
)

// FR-041c PLAN L15, owner answer O2: the leader's fallback sweep runs off the tick in a loop of its own —
// first at once, then once per tick, single flight, a failing pass not stopping the next — is cancelled
// and joined on step-down, and is not run at all when nothing is wired.

type sweeperFunc func(context.Context) (int, error)

func (f sweeperFunc) SweepPhoneFallbacks(ctx context.Context) (int, error) { return f(ctx) }

func TestPhoneFallbackSweepLoopCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls, inflight, maxInflight int32
		entered := make(chan struct{})
		gate := make(chan struct{})
		f := sweeperFunc(func(context.Context) (int, error) {
			n := atomic.AddInt32(&inflight, 1)
			if n > atomic.LoadInt32(&maxInflight) {
				atomic.StoreInt32(&maxInflight, n)
			}
			atomic.AddInt32(&calls, 1)
			entered <- struct{}{}
			<-gate
			atomic.AddInt32(&inflight, -1)
			return 1, errors.New("planted")
		})
		ticks := make(chan time.Time)
		s := New(&fakeStore{}, nil, testLogger()).WithPhoneFallbackSweep(f)
		s.phoneFallbackTicks = ticks
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); s.phoneFallbackLoop(ctx) }()
		wait := func(ch <-chan struct{}, what string) {
			t.Helper()
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for %s", what)
			}
		}
		wait(entered, "the first pass, which runs at once")
		for want := int32(2); want <= 3; want++ {
			sent := make(chan struct{})
			go func() { ticks <- time.Time{}; close(sent) }()
			synctest.Wait()
			select {
			case <-sent:
				t.Fatalf("a tick was taken while pass %d was running", want-1)
			default:
			}
			gate <- struct{}{}
			wait(sent, "the loop to take the tick")
			wait(entered, "the pass the tick starts")
			if c := atomic.LoadInt32(&calls); c != want {
				t.Fatalf("after %d ticks the sweep ran %d times, want %d", want-1, c, want)
			}
		}
		cancel()
		gate <- struct{}{}
		wait(done, "the loop to stop on cancellation")
		if m := atomic.LoadInt32(&maxInflight); m != 1 {
			t.Fatalf("%d passes ran at once; want one", m)
		}
	})
}

// The leader starts the sweep with its leadership and joins it on step-down; a sweep that never
// returns does not hold the tick; without one wired nothing runs.
func TestPhoneFallbackSweepStartsWithLeadership(t *testing.T) {
	var started, exits int32
	f := sweeperFunc(func(ctx context.Context) (int, error) {
		atomic.AddInt32(&started, 1)
		<-ctx.Done()
		atomic.AddInt32(&exits, 1)
		return 0, ctx.Err()
	})
	fs := &fakeStore{leader: true}
	fs.checkHeld = func() (bool, error) { return atomic.LoadInt32(&started) == 0, nil }
	s := New(fs, dispatch.NewInProc(1), testLogger()).WithPhoneFallbackSweep(f)
	s.tick = 15 * time.Millisecond
	s.retry = 15 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	deadline := time.After(3 * time.Second)
	for atomic.LoadInt32(&exits) == 0 || atomic.LoadInt32(&fs.elections) < 2 {
		select {
		case <-deadline:
			t.Fatalf("started %d, exited %d, elections %d: the sweep was not started, or not cancelled on step-down",
				atomic.LoadInt32(&started), atomic.LoadInt32(&exits), atomic.LoadInt32(&fs.elections))
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// T8 review (major, c): a pass of the sweep has the time of its slowest message and then some — an
// email fallback takes up to 40 s — not the 30 s sub-cadence of a database pass.
func TestPhoneFallbackSweepPassBudget(t *testing.T) {
	left := make(chan time.Duration, 1)
	f := sweeperFunc(func(ctx context.Context) (int, error) {
		d, ok := ctx.Deadline()
		if !ok {
			left <- -1
		} else {
			left <- time.Until(d)
		}
		return 0, nil
	})
	s := New(&fakeStore{}, nil, testLogger()).WithPhoneFallbackSweep(f)
	s.phoneFallbackTicks = make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.phoneFallbackLoop(ctx)
	select {
	case got := <-left:
		if got < 45*time.Second {
			t.Fatalf("a sweep pass has %s; want at least an email's 40 s and a margin", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not run")
	}
}
