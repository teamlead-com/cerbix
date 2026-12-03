package store

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// FR-049 D5, D6 / I9, I10, I15: Check, Release and Close are bounded; Release is idempotent and
// leaves leader_epochs alone; nothing a session used comes back to the pool carrying its lock, a
// setting of this feature or an open transaction.

func TestCheckAndReleaseAreBoundedAndLeaveThePoolClean(t *testing.T) {
	t.Run("Check against a server that does not answer", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		proxy, pdsn := startProxy(t, dsn)
		slow := tracedStore(t, ctx, pdsn, nil, 0)
		key := fenceKey()
		ls := mustLead(t, slow, ctx, key, LeaderHolderScheduler)
		proxy.freezeAll()
		start := time.Now()
		done := make(chan struct{})
		var held bool
		var err error
		go func() {
			held, err = ls.Check(ctx)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			proxy.thawAll()
			<-done
			t.Fatalf("Check against a silent server did not return in 5 s (it answered %v %v once thawed)", held, err)
		}
		elapsed := time.Since(start)
		proxy.thawAll()
		if held && err == nil {
			t.Fatal("Check against a silent server answered held")
		}
		if elapsed > 2*time.Second+500*time.Millisecond {
			t.Fatalf("Check took %v, want at most its 2 s bound", elapsed)
		}
		if reason, lost := ls.Lost(); !lost || reason != LeadershipLostCheckFailed {
			t.Fatalf("Lost() = %q %v, want %q", reason, lost, LeadershipLostCheckFailed)
		}
		ls.Release()
		waitLockFree(t, ctx, st, key, 15*time.Second)
		assertPoolClean(t, ctx, slow, pdsn, "after a Check that could not answer")
	})
	t.Run("Check after the epoch moved", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		ls := mustLead(t, st, ctx, key, LeaderHolderFileProvider)
		moveEpoch(t, ctx, st, key)
		held, err := ls.Check(ctx)
		if held || err != nil {
			t.Fatalf("Check after the epoch moved answered %v %v, want false", held, err)
		}
		if reason, lost := ls.Lost(); !lost || reason != LeadershipLostCheckFailed {
			t.Fatalf("Lost() = %q %v, want %q", reason, lost, LeadershipLostCheckFailed)
		}
		epoch := epochOf(t, ctx, st, key)
		ls.Release()
		if got := epochOf(t, ctx, st, key); got != epoch {
			t.Fatalf("Release changed the epoch row from %d to %d", epoch, got)
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after a Check that found its epoch moved")
	})
	t.Run("Release twice", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("lead: %v %v", ok, err)
		}
		t.Cleanup(ls.Release)
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("a second Release panicked: %v", r)
			}
		}()
		if _, err := ls.RunServiceSlice(ctx, time.Now().Add(time.Second)); err != nil && !IsSliceBudgetRefusal(err) {
			t.Fatalf("slice: %v", err)
		}
		epoch := epochOf(t, ctx, st, key)
		ls.Release()
		start := time.Now()
		ls.Release()
		if d := time.Since(start); d > 50*time.Millisecond {
			t.Fatalf("the second Release took %v, want nothing", d)
		}
		if got := epochOf(t, ctx, st, key); got != epoch {
			t.Fatalf("Release changed the epoch row from %d to %d", epoch, got)
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after two Releases")
	})
	t.Run("Release with an unlock that does not answer", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		proxy, pdsn := startProxy(t, dsn)
		slow := tracedStore(t, ctx, pdsn, nil, 0)
		key := fenceKey()
		ls := mustLead(t, slow, ctx, key, LeaderHolderScheduler)
		if _, err := ls.RunServiceSlice(ctx, time.Now().Add(time.Second)); err != nil && !IsSliceBudgetRefusal(err) {
			t.Fatalf("slice: %v", err)
		}
		epoch := epochOf(t, ctx, st, key)
		proxy.freezeAll()
		start := time.Now()
		done := make(chan struct{})
		go func() {
			ls.Release()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			proxy.thawAll()
			<-done
			t.Fatal("Release against a silent server did not return in 6 s")
		}
		elapsed := time.Since(start)
		proxy.thawAll()
		if elapsed > 3*time.Second+500*time.Millisecond {
			t.Fatalf("Release took %v, want at most its 3 s bound", elapsed)
		}
		if got := epochOf(t, ctx, st, key); got != epoch {
			t.Fatalf("Release changed the epoch row from %d to %d", epoch, got)
		}
		waitLockFree(t, ctx, st, key, 15*time.Second)
		assertPoolClean(t, ctx, slow, pdsn, "after a Release whose unlock did not answer")
	})
	t.Run("Release with the work connection mid-transaction", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		ls := mustLead(t, st, ctx, key, LeaderHolderScheduler)
		tx, err := ls.beginFencedForTest(ctx)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		epoch := epochOf(t, ctx, st, key)
		start := time.Now()
		ls.Release()
		if elapsed := time.Since(start); elapsed > 3*time.Second+500*time.Millisecond {
			t.Fatalf("Release took %v, want at most its 3 s bound", elapsed)
		}
		_ = tx.Rollback(ctx)
		if got := epochOf(t, ctx, st, key); got != epoch {
			t.Fatalf("Release changed the epoch row from %d to %d", epoch, got)
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after a Release with the work connection mid-transaction")
	})
	t.Run("a fenced opening that fails after the Begin", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		ls := mustLead(t, st, ctx, key, LeaderHolderScheduler)
		st.setLeaderHooks(&leaderTestHooks{openingSQL: func(step, sql string) string {
			if step == "bounds" {
				return `SET LOCAL statement_timeout = 'not a duration'`
			}
			return sql
		}})
		if _, err := ls.beginFencedForTest(ctx); err == nil {
			t.Fatal("an opening whose bounds failed answered no error")
		}
		st.setLeaderHooks(nil)
		if _, lost := ls.Lost(); lost {
			t.Fatal("an opening that failed for another reason than the epoch lost the leadership")
		}
		assertPoolClean(t, ctx, st, dsn, "after a fenced opening that failed after the Begin")
		// The session still works: the next opening takes another work connection.
		tx, err := ls.beginFencedForTest(ctx)
		if err != nil {
			t.Fatalf("the next opening: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
	})
}

// I10: Close with a session never released returns within its 10 s bound, logs store_close_timeout
// at WARN with the pool's counts, and a second Close does nothing; the session is then released by
// its holder. On 1840985f Close waited for the session for ever.
func TestStoreCloseIsBoundedAndOnce(t *testing.T) {
	_, ctx, dsn := fenceStore(t)
	other, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(other.Close)
	logger, logs := capturedLogger()
	other.WithLogger(logger)
	ls := mustLead(t, other, ctx, fenceKey(), LeaderHolderScheduler)

	start := time.Now()
	done := make(chan struct{})
	go func() {
		other.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		ls.Release()
		<-done
		t.Fatal("Close with an unreleased session did not return in 15 s")
	}
	elapsed := time.Since(start)
	if elapsed > 11*time.Second {
		t.Fatalf("Close took %v, want at most its 10 s bound", elapsed)
	}
	ev := logs.events("store_close_timeout")
	if len(ev) != 1 || ev[0].level != slog.LevelWarn {
		t.Fatalf("store_close_timeout events: %+v, want one WARN", ev)
	}
	for _, k := range []string{"acquired", "constructing", "total"} {
		if _, ok := ev[0].attrs[k]; !ok {
			t.Fatalf("store_close_timeout carries %v, want %q", ev[0].attrs, k)
		}
	}
	start = time.Now()
	other.Close()
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("a second Close took %v, want nothing", d)
	}
	ls.Release()
}

// D-0296 round 2, P1-1: Release runs while fenced transactions of both holders end — by Commit and by
// Rollback — and while Check runs. Release may close the socket of a work connection that is inside a
// transaction, and nothing more: it never touches a *pgxpool.Conn another goroutine owns (no data
// race under -race, no panic), and no connection of the released session goes back to the pool. On
// 3fb80f7b Release called c.Conn().PgConn().Conn().Close() on the pooled connection itself while its
// owner's endWork released it (c.res = nil), and endWork returned a connection whose socket Release
// had just closed to the pool.
func TestReleaseConcurrentWithEndingTransactionsAndCheckIsRaceFree(t *testing.T) {
	st, ctx, dsn := fenceStore(t)
	const reps, perRep = 40, 6
	for _, holder := range []LeaderHolder{LeaderHolderScheduler, LeaderHolderFileProvider} {
		for rep := 0; rep < reps; rep++ {
			key := fenceKey()
			ls := mustLead(t, st, ctx, key, holder)
			txs := make([]pgx.Tx, 0, perRep)
			for i := 0; i < perRep; i++ {
				tx, err := ls.beginFencedForTest(ctx)
				if err != nil {
					t.Fatalf("holder %d rep %d: open fenced transaction %d: %v", holder, rep, i, err)
				}
				txs = append(txs, tx)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, tx := range txs {
				wg.Add(1)
				go func(i int, tx pgx.Tx) {
					defer wg.Done()
					<-start
					time.Sleep(time.Duration(rand.IntN(1500)) * time.Microsecond)
					if i%2 == 0 {
						_ = tx.Commit(ctx)
					} else {
						_ = tx.Rollback(ctx)
					}
				}(i, tx)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond)
				_, _ = ls.Check(ctx)
			}()
			close(start)
			time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond)
			if r := releaseRecovering(ls); r != nil {
				wg.Wait()
				t.Fatalf("holder %d rep %d: Release panicked: %v", holder, rep, r)
			}
			wg.Wait()
			waitLockFree(t, ctx, st, key, 5*time.Second)
		}
	}
	assertPoolClean(t, ctx, st, dsn, "after Releases concurrent with ending transactions and Check")
	// Every idle connection answers: none is a socket a Release closed behind pgconn's back.
	conns := st.pool.AcquireAllIdle(ctx)
	defer func() {
		for _, c := range conns {
			c.Release()
		}
	}()
	for i, c := range conns {
		var one int
		if err := c.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
			t.Errorf("idle pooled connection %d (pid %d) does not answer: %v", i, c.Conn().PgConn().PID(), err)
		}
	}
}

// releaseRecovering runs ls.Release and answers what it panicked with, nil when it did not.
func releaseRecovering(ls *heldSession) (r any) {
	defer func() { r = recover() }()
	ls.Release()
	return nil
}

// D-0296 round 2, P1-1: a fenced transaction's Commit or Rollback has read the server's answer, then
// Release closes the work connection's socket, then the transaction hands its connection back. pgconn
// does not know yet that its socket is closed — it still reports the connection open, idle and
// outside a transaction — so only the session's own state can tell: a connection of a released
// session never goes back to the pool. Placed exactly by the afterTxEnd seam. On 3fb80f7b endWork
// asked the connection alone and released the dead socket into the pool, where the next query met it.
func TestAWorkConnectionReleaseClosedAfterItsAnswerNeverReturnsToThePool(t *testing.T) {
	for _, tc := range []struct {
		name   string
		holder LeaderHolder
		commit bool
		kept   bool // the scheduler holds a kept work connection when Release runs
	}{
		{"scheduler, Commit", LeaderHolderScheduler, true, false},
		{"scheduler, Rollback", LeaderHolderScheduler, false, false},
		{"file provider, Commit", LeaderHolderFileProvider, true, false},
		{"file provider, Rollback", LeaderHolderFileProvider, false, false},
		{"scheduler with a kept work connection, Commit", LeaderHolderScheduler, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx, dsn := fenceStore(t)
			key := fenceKey()
			ls := mustLead(t, st, ctx, key, tc.holder)
			if tc.kept {
				// A slice before: the scheduler keeps its work connection, and the transaction below
				// runs on it.
				tx, err := ls.beginFencedForTest(ctx)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatalf("commit: %v", err)
				}
			}
			tx, err := ls.beginFencedForTest(ctx)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			pid := backendOf(t, ctx, tx)
			var keptPID uint32
			if tc.kept {
				// A second transaction ends first: its connection is the kept one when Release runs.
				other, err := ls.beginFencedForTest(ctx)
				if err != nil {
					t.Fatalf("open the second: %v", err)
				}
				keptPID = backendOf(t, ctx, other)
				if err := other.Commit(ctx); err != nil {
					t.Fatalf("commit the second: %v", err)
				}
				ls.mu.Lock()
				kept := ls.work
				ls.mu.Unlock()
				if kept == nil || kept.Conn().PgConn().PID() != keptPID {
					t.Fatalf("the scheduler kept no work connection of backend %d", keptPID)
				}
			}

			var fired sync.Once
			st.setLeaderHooks(&leaderTestHooks{afterTxEnd: func() { fired.Do(ls.Release) }})
			var endErr error
			if tc.commit {
				endErr = tx.Commit(ctx)
			} else {
				endErr = tx.Rollback(ctx)
			}
			st.setLeaderHooks(nil)
			if endErr != nil {
				t.Fatalf("the transaction's end answered %v; Release runs only after its answer", endErr)
			}

			// The next query from the pool: the pool hands out the connection returned last.
			var one int
			if err := st.pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Errorf("the next query from the pool after the release: %v", err)
			}
			idle := st.pool.AcquireAllIdle(ctx)
			for _, c := range idle {
				if got := c.Conn().PgConn().PID(); got == pid {
					t.Errorf("the work connection of backend %d, whose socket Release closed, is back in the pool", pid)
				}
				c.Release()
			}
			waitLockFree(t, ctx, st, key, 5*time.Second)
			assertPoolClean(t, ctx, st, dsn, "after a Release between a transaction's answer and its end")
		})
	}
}

// D-0296 round 2, P1-1, the same on the third path that hands a work connection back: an opening whose
// fence statement found the epoch moved rolls back and keeps the connection. When Release runs after
// that rollback answered, the connection is the released session's and never goes back to the pool.
func TestAMovedEpochOpeningOfAReleasedSessionReturnsNoConnectionToThePool(t *testing.T) {
	for _, holder := range []LeaderHolder{LeaderHolderScheduler, LeaderHolderFileProvider} {
		t.Run(map[LeaderHolder]string{LeaderHolderScheduler: "scheduler", LeaderHolderFileProvider: "file provider"}[holder], func(t *testing.T) {
			st, ctx, dsn := fenceStore(t)
			key := fenceKey()
			ls := mustLead(t, st, ctx, key, holder)
			moveEpoch(t, ctx, st, key)
			var pid uint32
			var fired sync.Once
			st.setLeaderHooks(&leaderTestHooks{
				afterTxEnd: func() {
					fired.Do(func() {
						ls.mu.Lock()
						for c := range ls.inUse {
							pid = c.Conn().PgConn().PID() // the hook runs on the owning goroutine
						}
						ls.mu.Unlock()
						ls.Release()
					})
				},
			})
			_, err := ls.beginFencedForTest(ctx)
			st.setLeaderHooks(nil)
			if !errors.Is(err, ErrLeadershipLost) {
				t.Fatalf("an opening after the epoch moved answered %v, want ErrLeadershipLost", err)
			}
			if pid == 0 {
				t.Fatal("the moved-epoch rollback never reached the afterTxEnd seam")
			}
			var one int
			if err := st.pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Errorf("the next query from the pool after the release: %v", err)
			}
			idle := st.pool.AcquireAllIdle(ctx)
			for _, c := range idle {
				if c.Conn().PgConn().PID() == pid {
					t.Errorf("the work connection of backend %d, whose socket Release closed, is back in the pool", pid)
				}
				c.Release()
			}
			waitLockFree(t, ctx, st, key, 5*time.Second)
			assertPoolClean(t, ctx, st, dsn, "after a Release between a moved-epoch rollback and its end")
		})
	}
}

// backendOf is the backend a transaction runs on.
func backendOf(t *testing.T, ctx context.Context, tx pgx.Tx) uint32 {
	t.Helper()
	var pid uint32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("read the transaction's backend: %v", err)
	}
	return pid
}
