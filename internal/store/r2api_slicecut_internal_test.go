package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// iter-0232 round 2 (D-0297), item 16 (defect 23): a slice statement that the slice's own deadline
// cut at the SOCKET. pgx enforces a context deadline on a statement by setting a deadline on the
// connection; a read cut that way it answers as context.DeadlineExceeded, but a WRITE it answers as
// `write failed: write tcp …: i/o timeout`, which carries no context error at all. The tests produce
// exactly that answer from a real fenced slice: every connection of the slice's store passes through
// a stallConn, which can hold one write back — a peer that does not take the bytes — until the
// statement's context deadline makes pgx set the connection's deadline, and then hands it to the real
// socket, whose deadline has passed.

// stallMode is how a stalled write ends.
type stallMode int

const (
	// stallUntilTheDeadline holds the write until pgx, the statement's context having expired, sets
	// the connection's deadline; the real socket then refuses it: i/o timeout, the deadline passed.
	stallUntilTheDeadline stallMode = iota + 1
	// cutWhileAlive sets a deadline of now on the real socket at once, the statement's own deadline
	// still far: i/o timeout while the deadline lives — the socket cut by something else.
	cutWhileAlive
	// closeTheSocket closes the real socket: a connection broken under the statement.
	closeTheSocket
)

// stallDialer wraps every connection it dials. arm makes the next write on any of them stall.
type stallDialer struct {
	mode  atomic.Int32 // a stallMode for the next write, 0 = none
	fired atomic.Bool  // a write was stalled
	cutAt atomic.Int64 // UnixNano when the stalled write was handed to the socket
}

func (d *stallDialer) arm(m stallMode) { d.mode.Store(int32(m)) }

type stallConn struct {
	net.Conn
	d        *stallDialer
	mu       sync.Mutex
	deadline time.Time     // the last non-zero write deadline set on the connection
	set      chan struct{} // signalled when one is set
}

func (c *stallConn) setDeadline(t time.Time) {
	if t.IsZero() {
		return
	}
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	select {
	case c.set <- struct{}{}:
	default:
	}
}

func (c *stallConn) SetDeadline(t time.Time) error {
	c.setDeadline(t)
	return c.Conn.SetDeadline(t)
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.setDeadline(t)
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) Write(b []byte) (int, error) {
	m := stallMode(c.d.mode.Swap(0))
	if m == 0 {
		return c.Conn.Write(b)
	}
	c.d.fired.Store(true)
	switch m {
	case stallUntilTheDeadline:
		// No write deadline before the stall began counts: wait for the one pgx sets when the
		// statement's context ends, and until it has passed. Without one in 30 s the write goes
		// through, and the test says so.
		c.mu.Lock()
		c.deadline = time.Time{}
		c.mu.Unlock()
		safety := time.NewTimer(30 * time.Second)
		defer safety.Stop()
	wait:
		for {
			c.mu.Lock()
			dl := c.deadline
			c.mu.Unlock()
			if !dl.IsZero() {
				time.Sleep(time.Until(dl))
				break
			}
			select {
			case <-c.set:
			case <-safety.C:
				break wait
			}
		}
	case cutWhileAlive:
		_ = c.Conn.SetDeadline(time.Now())
	case closeTheSocket:
		_ = c.Conn.Close()
	}
	c.d.cutAt.Store(time.Now().UnixNano())
	return c.Conn.Write(b)
}

// stallingStore opens a store of its own on the test database whose every connection is a
// stallConn of the answered dialer. It truncates nothing: the caller's primary store has prepared
// the database. It is closed in t.Cleanup.
func stallingStore(t *testing.T, ctx context.Context, dsn string) (*Store, *stallDialer) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	d := &stallDialer{}
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &stallConn{Conn: c, d: d, set: make(chan struct{}, 1)}, nil
	}
	cfg.MaxConns = poolMaxConnsFloor
	// No health-check ping may take the stalled write: the pool's idle connections are not pinged
	// during a test.
	cfg.HealthCheckPeriod = time.Hour
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("stalling pool: %v", err)
	}
	t.Cleanup(pool.Close)
	st := &Store{pool: pool}
	if err := st.detectTimescale(ctx); err != nil {
		t.Fatalf("detect timescale: %v", err)
	}
	return st, d
}

// cutSlice runs one fenced service slice of a fresh leader whose write is stalled in mode m:
// at the fence statement of the slice's first opening (atFence), or at the first statement after it.
// It answers the slice's error and how long the slice took — or, as miss, why the host did not let
// the attempt reach the stalled write: an opening slow enough for the statement's deadline to have
// passed before the statement began never writes, because pgx refuses a context already done.
func cutSlice(t *testing.T, m stallMode, atFence bool) (err error, took time.Duration, miss string) {
	t.Helper()
	_, ctx, dsn := fenceStore(t)
	sst, d := stallingStore(t, ctx, dsn)
	ls := mustLead(t, sst, ctx, fenceKey(), LeaderHolderScheduler)
	var once sync.Once
	hooks := &leaderTestHooks{}
	if atFence {
		hooks.beforeFence = func(int) { once.Do(func() { d.arm(m) }) }
	} else {
		hooks.fenceClock = func(time.Time) { once.Do(func() { d.arm(m) }) }
	}
	sst.setLeaderHooks(hooks)
	started := time.Now()
	_, err = ls.RunServiceSlice(ctx, started.Add(time.Second))
	took = time.Since(started)
	sst.setLeaderHooks(nil)
	if !d.fired.Load() {
		if errors.Is(err, context.DeadlineExceeded) || IsSliceBudgetRefusal(err) {
			return err, took, fmt.Sprintf("the slice ran out of time before the stalled write (%s): %v", took, err)
		}
		t.Fatalf("no write was stalled; the slice answered %v", err)
	}
	if err == nil {
		t.Fatal("a slice whose write was cut answered no error")
	}
	// The stalled write may be another than the one the slice answers for: on a slow host the
	// statement after the fence can be refused for its budget before it is sent, and the stall then
	// takes the rollback's write. The answer is the budget's, the cut proves nothing: a miss.
	fromTheCut := isSocketDeadlineCut(err)
	if m == closeTheSocket {
		fromTheCut = strings.Contains(err.Error(), "closed")
	}
	if !fromTheCut && IsSliceBudgetRefusal(err) {
		return err, took, fmt.Sprintf("the slice ran out of time before the stalled write was its answer (%s): %v", took, err)
	}
	if reason, lost := ls.Lost(); lost || errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("a cut write lost the leadership (%q): %v", reason, err)
	}
	return err, took, ""
}

// TestASliceWriteCutByItsOwnDeadlineIsABudgetRefusal: the slice's statement is held at the socket
// until its own context deadline makes pgx cut it — the answer is pgx's `write failed: … i/o
// timeout` — at the fence statement of the slice's opening, and at the first statement inside the
// envelope after it. Either is the slice running out of its time, a budget refusal: the scheduler
// counts it as `budget` and logs service_slice_budget (WARN), not service_slice_failed (ERROR).
func TestASliceWriteCutByItsOwnDeadlineIsABudgetRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		atFence bool
	}{
		{"at the fence statement", true},
		{"at the first statement of the envelope", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			untilTheHostKeepsUp(t, func(int) string {
				err, _, miss := cutSlice(t, stallUntilTheDeadline, tc.atFence)
				if miss != "" {
					return miss
				}
				if !isSocketDeadlineCut(err) {
					t.Fatalf("the slice answered %v, want pgx's write i/o timeout", err)
				}
				if !IsSliceBudgetRefusal(err) {
					t.Fatalf("a write the slice's own deadline cut at the socket is not a budget refusal: %v", err)
				}
				return ""
			})
		})
	}
}

// TestASliceWriteCutWhileItsDeadlineLivesIsAFailure: the same write, cut at the socket while the
// statement's deadline is still alive — a socket deadline set by something else, the socket closed —
// is a broken connection, not the budget: a failure.
func TestASliceWriteCutWhileItsDeadlineLivesIsAFailure(t *testing.T) {
	t.Run("an i/o timeout before the deadline", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			err, took, miss := cutSlice(t, cutWhileAlive, false)
			if miss != "" {
				return miss
			}
			// The statement's deadline is at least lifecycleWriteBound after the slice began: a
			// slice answered later may have been classified past it, which proves nothing.
			if took >= lifecycleWriteBound {
				return overran("the slice cut while alive", took, lifecycleWriteBound)
			}
			if !isSocketDeadlineCut(err) {
				t.Fatalf("the slice answered %v, want the socket's write i/o timeout", err)
			}
			if IsSliceBudgetRefusal(err) {
				t.Fatalf("a write cut at the socket while its deadline lived was taken for the budget: %v", err)
			}
			return ""
		})
	})
	t.Run("the socket closed", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			err, _, miss := cutSlice(t, closeTheSocket, false)
			if miss != "" {
				return miss
			}
			if IsSliceBudgetRefusal(err) {
				t.Fatalf("a write on a closed socket was taken for the budget: %v", err)
			}
			if !strings.Contains(err.Error(), "closed") {
				t.Fatalf("the slice answered %v, want the closed socket's error", err)
			}
			return ""
		})
	})
}

// isSocketDeadlineCut: err carries a socket deadline's refusal (os.ErrDeadlineExceeded) — the shape
// pgx answers a write with, whatever its context.
func isSocketDeadlineCut(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) && strings.Contains(err.Error(), "i/o timeout")
}

// TestCutByOwnDeadlineNeedsTheDeadlinePassed: the classification itself. A socket deadline's
// refusal is the statement's deadline only once that deadline has passed; with the deadline alive,
// with no deadline, or for an error that is no socket deadline, the error is answered unchanged.
func TestCutByOwnDeadlineNeedsTheDeadlinePassed(t *testing.T) {
	sock := &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()
	alive, cancelAlive := context.WithTimeout(context.Background(), time.Hour)
	defer cancelAlive()
	closed := &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		err      error
		deadline bool
	}{
		{"the deadline passed", expired, sock, true},
		{"the deadline passed, wrapped", expired, errors.Join(errors.New("write failed"), sock), true},
		{"the deadline alive", alive, sock, false},
		{"no deadline", context.Background(), sock, false},
		{"a closed socket, the deadline passed", expired, closed, false},
		{"no error", expired, nil, false},
	} {
		got := cutByOwnDeadline(tc.ctx, tc.err)
		if errors.Is(got, context.DeadlineExceeded) != tc.deadline {
			t.Errorf("%s: cutByOwnDeadline(%v) = %v, deadline %v; want deadline %v", tc.name, tc.err, got, !tc.deadline, tc.deadline)
		}
		if tc.err != nil && !errors.Is(got, tc.err) {
			t.Errorf("%s: the answer %v lost the error %v", tc.name, got, tc.err)
		}
		if !tc.deadline && got != tc.err {
			t.Errorf("%s: the error was changed: %v", tc.name, got)
		}
		if tc.deadline && !IsSliceBudgetRefusal(got) {
			t.Errorf("%s: %v is not a budget refusal", tc.name, got)
		}
	}
}
