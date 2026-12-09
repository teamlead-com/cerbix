package scheduler

// FR-049 / NFR-042, DB-backed holder tests (docs/specs/func-leader-epoch-fence.md §6): the real
// scheduler on a slow database (I1) and a scheduler whose `leader_epochs` table is dropped under
// it (D7). Each runs in a database of its own (probeDatabase), never in the shared one: the D7 case
// drops a table, and the I1 case runs a real leader for 30 s.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// latencyProxy forwards TCP to a database and delays every chunk the server sends by a fixed
// amount, so every round trip of every statement — the claim's BEGIN, its bounds, its UPDATE and
// its COMMIT included — costs that much more on the client's clock.
//
// This is the delay iter-0227 § P measured ("a fixed server-side delay in front of the claim": 20 ms
// lost 14–18 connections of 20 slices, 30 ms all 20). A pg_sleep inside the claim statement would
// not reproduce it: the claim's own statement_timeout cuts the sleep on the server, which answers
// 57014 before the client deadline fires, and the socket survives. What closes the socket is a
// client deadline that fires while the server has not answered — a delay on the round trips, which
// the server's bounds do not see.
type latencyProxy struct {
	target string
	delay  time.Duration

	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

// startLatencyProxy listens on a free local port, forwards to target and returns its address. It
// is closed, with every connection it carried, at cleanup.
func startLatencyProxy(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &latencyProxy{target: target, delay: delay}
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.track(c)
			p.wg.Add(1)
			go func() { defer p.wg.Done(); p.serve(c) }()
		}
	}()
	return ln.Addr().String()
}

func (p *latencyProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
}

func (p *latencyProxy) serve(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer server.Close()
	p.track(server)

	// client → server, undelayed.
	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()
	// server → client, each chunk held until `delay` after it arrived: a fixed latency, not a
	// throughput limit, and the order of the bytes is kept.
	type chunk struct {
		b  []byte
		at time.Time
	}
	chunks := make(chan chunk, 4096)
	go func() {
		defer close(chunks)
		buf := make([]byte, 64<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 {
				chunks <- chunk{b: append([]byte(nil), buf[:n]...), at: time.Now()}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range chunks {
		time.Sleep(time.Until(c.at.Add(p.delay)))
		if _, err := client.Write(c.b); err != nil {
			_ = server.Close()
			for range chunks {
			}
			return
		}
	}
}

// fenceTestKey is a scheduler lock key no other test and no product holder uses: a fresh key per
// call in the tests' own namespace (testdb.LockKey). The former 0x4649_3439… lay inside the file
// providers' range (top byte 0x46) and drew its low bits from the clock (iter-0232 item 30).
func fenceTestKey() int64 {
	return testdb.LockKey()
}

// iter-0232 item 30: the key this package's leadership tests elect on is in the tests' namespace,
// so it is neither the scheduler's own key nor any file provider's: the providers' range (top byte
// 0x46) is proven disjoint from the tests' namespace in internal/fileprovider/runtime, the cerbix
// slots in internal/store. The former fenceTestKey drew 0x4649_3439_xxxx_xxxx, inside the providers'
// range. Pure: no database.
func TestTheFenceTestKeyIsOutsideEveryProductionRange(t *testing.T) {
	for i := 0; i < 100; i++ {
		k := fenceTestKey()
		if !testdb.IsLockKey(k) {
			t.Fatalf("fenceTestKey() = %#x is outside the tests' namespace %#x (top byte %#x)", k, testdb.LockKeyNamespace, k>>56)
		}
		if k == advisoryLockKey {
			t.Fatalf("fenceTestKey() = %#x is the scheduler's own key", k)
		}
	}
}

func dbEvents(t *testing.T, logs *lockedBuffer, name string) int {
	t.Helper()
	return len(eventsNamed(decodeLogs(t, logs.String()), name))
}

// advisoryHeld reports whether any backend of this database holds the advisory lock on key.
func advisoryHeld(ctx context.Context, conn *pgx.Conn, key int64) (bool, error) {
	var held bool
	err := conn.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM pg_locks
		    WHERE locktype = 'advisory' AND granted AND objsubid = 1
		      AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		      AND ((classid::bigint << 32) | objid::bigint) = $1)`, key).Scan(&held)
	return held, err
}

// waitLockFree polls until no backend holds key, for up to `within`: a released lock connection is
// closed without waiting for the server (D6), so the server frees the lock a moment later.
func waitLockFree(ctx context.Context, t *testing.T, conn *pgx.Conn, key int64, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		held, err := advisoryHeld(ctx, conn, key)
		if err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if !held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the advisory lock %#x is still held %s after the step-down", key, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// I1, the real scheduler: with a 30 ms delay on every round trip in front of the repair claim the
// scheduler runs 30 s with ONE scheduler_leader_acquired and no scheduler_leader_lost_recontending.
// On 1840985f the claim's client deadline closes the lock's own connection, and the leadership is
// lost within the first slices.
func TestTheRealSchedulerKeepsItsLeadershipBehindA30msDelay(t *testing.T) {
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the scheduler's slow-database test")
	}
	if testing.Short() {
		t.Skip("runs the real scheduler for 30 s")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dsn := probeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	target := u.Host
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "5432")
	}
	u.Host = startLatencyProxy(t, target, 30*time.Millisecond)
	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open through the delay: %v", err)
	}
	t.Cleanup(st.Close)

	logs := &lockedBuffer{}
	s := New(NewStoreAdapter(st), dispatch.NewInProc(64), slog.New(slog.NewJSONHandler(logs, nil)))
	s.leaderKey = fenceTestKey()
	s.retry = time.Second

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	time.Sleep(30 * time.Second)
	stop()
	<-done

	acquired := dbEvents(t, logs, "scheduler_leader_acquired")
	recontending := dbEvents(t, logs, "scheduler_leader_lost_recontending")
	budget := dbEvents(t, logs, "service_slice_budget")
	failed := dbEvents(t, logs, "service_slice_failed")
	t.Logf("30 s behind a 30 ms delay: acquired=%d recontending=%d service_slice_budget=%d service_slice_failed=%d",
		acquired, recontending, budget, failed)
	if acquired != 1 || recontending != 0 {
		var lost []string
		for _, e := range eventsNamed(decodeLogs(t, logs.String()), "scheduler_leadership_lost") {
			r, _ := e.str("reason")
			msg, _ := e.str("error")
			lost = append(lost, fmt.Sprintf("reason=%q error=%q", r, msg))
		}
		t.Errorf("the scheduler lost its leadership on a slow database: %d acquisitions, %d re-contentions; losses: %s",
			acquired, recontending, strings.Join(lost, "; "))
	}
	// The delay must have bitten, or the run proves nothing: the claim's 100 ms cannot hold five
	// round trips of 30 ms.
	if budget == 0 {
		t.Errorf("no slice was refused for its budget in 30 s: the delay never reached the claim")
	}
}

// D7, the scheduler: a leader whose leader_epochs table is dropped steps down within one check and
// leaves the lock free.
func TestASchedulerWhoseEpochTableIsDroppedStepsDownAndFreesTheLock(t *testing.T) {
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the scheduler's dropped-table test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dsn := probeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	logs := &lockedBuffer{}
	s := New(NewStoreAdapter(st), dispatch.NewInProc(64), slog.New(slog.NewJSONHandler(logs, nil)))
	key := fenceTestKey()
	s.leaderKey = key
	s.retry = time.Minute // after the step-down the lock must stay free for the read below

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	t.Cleanup(func() { stop(); <-done })

	waitEvent := func(name string, within time.Duration) time.Time {
		t.Helper()
		deadline := time.Now().Add(within)
		for dbEvents(t, logs, name) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s was not logged within %s; log: %v", name, within, eventNames(decodeLogs(t, logs.String())))
			}
			time.Sleep(10 * time.Millisecond)
		}
		return time.Now()
	}
	waitEvent("scheduler_leader_acquired", 15*time.Second)
	if held, err := advisoryHeld(ctx, admin, key); err != nil || !held {
		t.Fatalf("the leader does not hold its lock: held=%v err=%v", held, err)
	}

	dropped := time.Now()
	if _, err := admin.Exec(ctx, `DROP TABLE leader_epochs`); err != nil {
		t.Fatalf("drop leader_epochs: %v", err)
	}
	lostAt := waitEvent("scheduler_leadership_lost", leaderCheckEvery+5*time.Second)
	if took := lostAt.Sub(dropped); took > leaderCheckEvery+2*time.Second {
		t.Errorf("the step-down took %s, more than one check (%s)", took, leaderCheckEvery)
	}
	waitEvent("scheduler_leader_lost_recontending", 5*time.Second)
	waitLockFree(ctx, t, admin, key, 3*time.Second)
	for _, e := range eventsNamed(decodeLogs(t, logs.String()), "scheduler_leadership_lost") {
		if r, _ := e.str("reason"); r != store.LeadershipLostEpoch && r != store.LeadershipLostCheckFailed {
			t.Errorf("scheduler_leadership_lost reason=%q, want epoch (a fenced call) or check_failed (the Check)", r)
		}
	}
}
