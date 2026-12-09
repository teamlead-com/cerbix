package store

// FR-048 D6, D-0293 (iter-0228, round-2 review P3-6): a replay of dead outbox events is bounded in
// time and leaves nothing behind. It waits at most outboxReplayLockTimeout for the replay lock or a
// row lock, its statements run at most outboxReplayStatementTimeout, and a client net of
// outboxReplayClientNet stands behind both; on any of them it answers ErrOutboxReplayTimeout having
// changed no row. A replay whose caller has gone answers the caller's error, and neither leaves an
// open transaction, a held lock or a queued wait on the replay lock that a held settling would have
// to wait behind.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// setReplayBounds shortens the replay's three bounds for one test and restores them after it.
func setReplayBounds(t *testing.T, lock, statement, net time.Duration) {
	t.Helper()
	l, s, n := outboxReplayLockTimeout, outboxReplayStatementTimeout, outboxReplayClientNet
	outboxReplayLockTimeout, outboxReplayStatementTimeout, outboxReplayClientNet = lock, statement, net
	t.Cleanup(func() {
		outboxReplayLockTimeout, outboxReplayStatementTimeout, outboxReplayClientNet = l, s, n
	})
}

// replayBlocker is a transaction of its own, open on another session, that stands in a replay's way:
// it holds the replay lock shared (as a held settling in flight does) or a row lock on a dead row.
type replayBlocker struct {
	tx  pgx.Tx
	pid int
}

func holdReplayBlocker(t *testing.T, st *Store, ctx context.Context, rowID string) *replayBlocker {
	t.Helper()
	tx := beginForTest(t, st.pool, ctx)
	b := &replayBlocker{tx: tx}
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&b.pid); err != nil {
		t.Fatalf("blocker: pid: %v", err)
	}
	var err error
	if rowID == "" {
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, st.lockKeys.outboxReplay)
	} else {
		_, err = tx.Exec(ctx, `SELECT 1 FROM outbox_events WHERE id = $1 FOR UPDATE`, rowID)
	}
	if err != nil {
		t.Fatalf("blocker: lock: %v", err)
	}
	return b
}

func (b *replayBlocker) release() { _ = b.tx.Rollback(context.Background()) }

// othersOnReplayKey lists the sessions of this database, other than `except` and the asking one, that
// hold the replay lock or wait for it.
func othersOnReplayKey(t *testing.T, st *Store, except int) []int {
	t.Helper()
	rows, err := st.pool.Query(context.Background(), `
		SELECT pid FROM pg_locks
		 WHERE locktype = 'advisory' AND objsubid = 1
		   AND classid::bigint = ($1::bigint >> 32) AND objid::bigint = ($1::bigint & 4294967295)
		   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		   AND pid <> $2 AND pid <> pg_backend_pid()`, st.lockKeys.outboxReplay, except)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return pids
}

// idleInTransaction lists the sessions of this database, other than `except` and the asking one, that
// sit in a transaction between statements.
func idleInTransaction(t *testing.T, st *Store, except int) []int {
	t.Helper()
	rows, err := st.pool.Query(context.Background(), `
		SELECT pid FROM pg_stat_activity
		 WHERE datname = current_database() AND state LIKE 'idle in transaction%'
		   AND pid <> $1 AND pid <> pg_backend_pid()`, except)
	if err != nil {
		t.Fatalf("read pg_stat_activity: %v", err)
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatalf("read pg_stat_activity: %v", err)
	}
	return pids
}

// waitNoOthersOnReplayKey polls until no session but `except` holds or awaits the replay lock and none
// but `except` is idle in a transaction, for at most `within`; it returns what it last saw.
func waitNoOthersOnReplayKey(t *testing.T, st *Store, except int, within time.Duration) (onKey, idle []int) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		onKey, idle = othersOnReplayKey(t, st, except), idleInTransaction(t, st, except)
		if (len(onKey) == 0 && len(idle) == 0) || time.Now().After(deadline) {
			return onKey, idle
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// replayFixture is an incident whose first event is dead and whose second is claimed and about to be
// settled held behind it, and a dead event of another incident.
type replayFixture struct {
	h, ev, other string
	tok          string
	dead         map[string]outboxRowState
}

func seedReplayFixture(t *testing.T, st *Store) replayFixture {
	t.Helper()
	f := replayFixture{
		h:     seedIncidentEventAt(t, st, "inc-a", 1, 3*time.Minute),
		ev:    seedIncidentEventAt(t, st, "inc-a", 2, 2*time.Minute),
		other: seedIncidentEventAt(t, st, "inc-b", 1, time.Minute),
	}
	setOutbox(t, st, f.h, `status = 'dead', attempts = 10, last_error = 'boom'`)
	setOutbox(t, st, f.other, `status = 'dead', attempts = 7, last_error = 'gone'`)
	f.tok = claimDirect(t, st, f.ev)
	f.dead = map[string]outboxRowState{f.h: readOutboxRow(t, st, f.h), f.other: readOutboxRow(t, st, f.other)}
	return f
}

func (f replayFixture) wantDeadUnchanged(t *testing.T, st *Store, label string) {
	t.Helper()
	for id, was := range f.dead {
		if now := readOutboxRow(t, st, id); now.Status != was.Status || now.Attempts != was.Attempts ||
			now.LastError != was.LastError || !now.UpdatedAt.Equal(was.UpdatedAt) {
			t.Fatalf("%s: dead row %s = %+v, want it unchanged: %+v", label, id, now, was)
		}
	}
}

// replayCall is one of the two replays, run on ctx.
type replayCall struct {
	name string
	run  func(ctx context.Context, st *Store, f replayFixture) error
}

var replayCalls = []replayCall{
	{"ReplayDeadOutbox", func(ctx context.Context, st *Store, f replayFixture) error {
		_, err := st.ReplayDeadOutbox(ctx, f.h, fixtureActor)
		return err
	}},
	{"ReplayAllDeadOutbox", func(ctx context.Context, st *Store, f replayFixture) error {
		_, err := st.ReplayAllDeadOutbox(ctx, fixtureActor)
		return err
	}},
}

// TestAReplayThatHitsItsLimitChangesNothingAndReleasesTheLock: a replay that cannot take the replay
// lock, or a row lock, within its lock bound, or whose statement runs past its statement bound,
// answers ErrOutboxReplayTimeout within that bound; every dead row is as it was, no session holds or
// awaits the replay lock but the one in its way, and none is left in a transaction. Once that session
// ends, a held settling passes at once and a replay succeeds.
func TestAReplayThatHitsItsLimitChangesNothingAndReleasesTheLock(t *testing.T) {
	cases := []struct {
		name            string
		lock, statement time.Duration
		rowLock         bool // the blocker holds a row lock on the dead holding event, not the replay lock
		bound           time.Duration
	}{
		{name: "waiting for the replay lock", lock: 300 * time.Millisecond, statement: 10 * time.Second, bound: 300 * time.Millisecond},
		{name: "waiting for a row lock", lock: 300 * time.Millisecond, statement: 10 * time.Second, rowLock: true, bound: 300 * time.Millisecond},
		{name: "a statement past its bound", lock: 10 * time.Second, statement: 300 * time.Millisecond, rowLock: true, bound: 300 * time.Millisecond},
	}
	for _, tc := range cases {
		for _, call := range replayCalls {
			t.Run(tc.name+"/"+call.name, func(t *testing.T) {
				st, ctx := outboxTestStore(t)
				setReplayBounds(t, tc.lock, tc.statement, 20*time.Second)
				f := seedReplayFixture(t, st)
				row := ""
				if tc.rowLock {
					row = f.h
				}
				b := holdReplayBlocker(t, st, ctx, row)

				// The call's own context outlives the bound by far; on code without the bound it is what
				// ends the wait, and the test fails cleanly instead of hanging.
				cctx, cancel := context.WithTimeout(ctx, tc.bound+4*time.Second)
				defer cancel()
				start := time.Now()
				err := call.run(cctx, st, f)
				took := time.Since(start)
				if !errors.Is(err, ErrOutboxReplayTimeout) {
					t.Fatalf("%s blocked %s = %v after %s, want ErrOutboxReplayTimeout within %s",
						call.name, tc.name, err, took.Round(time.Millisecond), tc.bound)
				}
				if took > tc.bound+2*time.Second {
					t.Fatalf("%s answered the timeout after %s, want within %s", call.name, took, tc.bound)
				}
				f.wantDeadUnchanged(t, st, "after the timed-out replay")
				if onKey, idle := waitNoOthersOnReplayKey(t, st, b.pid, 0); len(onKey) != 0 || len(idle) != 0 {
					t.Fatalf("after the timed-out replay, sessions %v hold or await the replay lock and %v are "+
						"idle in a transaction; want none but the blocker %d", onKey, idle, b.pid)
				}

				b.release()
				sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
				defer scancel()
				s, err := st.SettleHeldOutbox(sctx, f.ev, f.tok, 1, []string{f.h})
				if err != nil || s.Outcome != domain.HeldDead || s.HoldingEvent != f.h {
					t.Fatalf("settling after the timed-out replay = %+v, %v; want dead naming %s at once", s, err, f.h)
				}
				if err := call.run(sctx, st, f); err != nil {
					t.Fatalf("%s after the blocker ended: %v", call.name, err)
				}
				for _, id := range []string{f.h, f.ev} {
					if r := readOutboxRow(t, st, id); r.Status != "pending_fenced" || r.Attempts != 0 {
						t.Fatalf("%s after the replay = %+v, want pending, attempts 0", id, r)
					}
				}
			})
		}
	}
}

// TestAReplayPastItsClientNetIsATimeout: when the client net is what ends the replay — the server's
// bounds set longer than it — the answer is still ErrOutboxReplayTimeout, no row changed, and nothing
// is left on the replay lock. (In production the net is longer than both server bounds, so the server
// speaks first and the connection is kept; when the net wins, pgx closes the connection, sending a
// cancel request and a Terminate on its way out.)
func TestAReplayPastItsClientNetIsATimeout(t *testing.T) {
	for _, call := range replayCalls {
		t.Run(call.name, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			setReplayBounds(t, 2*time.Second, 10*time.Second, 300*time.Millisecond)
			f := seedReplayFixture(t, st)
			b := holdReplayBlocker(t, st, ctx, "")
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			start := time.Now()
			err := call.run(cctx, st, f)
			if !errors.Is(err, ErrOutboxReplayTimeout) || time.Since(start) > 2*time.Second {
				t.Fatalf("%s past its client net = %v after %s, want ErrOutboxReplayTimeout within 300ms",
					call.name, err, time.Since(start).Round(time.Millisecond))
			}
			f.wantDeadUnchanged(t, st, "after the client net")
			if onKey, idle := waitNoOthersOnReplayKey(t, st, b.pid, 3*time.Second); len(onKey) != 0 || len(idle) != 0 {
				t.Fatalf("3s after the client net, sessions %v hold or await the replay lock and %v are idle "+
					"in a transaction; want none but the blocker %d", onKey, idle, b.pid)
			}
			b.release()
			f.wantDeadUnchanged(t, st, "after the blocker ended")
		})
	}
}

// TestACancelledReplayLeavesNoTransactionAndNoLock: a replay whose caller goes away answers the
// caller's error, not ErrOutboxReplayTimeout, and leaves nothing behind.
//
//   - Cancelled while it waits for the replay lock: nothing stays queued for the exclusive lock — a
//     queued exclusive request would make a held settling (shared) wait behind it for as long as the
//     session in the way holds on — and a settling passes while the blocker still holds the lock
//     shared. This held before the bound too, and is kept as a guard: pgx closes the connection of a
//     cancelled statement and, on its way out, sends the server a cancel request and a Terminate
//     (pgconn's asyncClose), so the backend stops waiting and ends. Should that ever change, the
//     replay's server-side lock bound, set before the lock is asked for, still ends the wait.
//   - Cancelled between its statement and its commit: no commit is sent, the rollback is, and the
//     session goes back to the pool idle rather than being closed with its transaction open.
func TestACancelledReplayLeavesNoTransactionAndNoLock(t *testing.T) {
	for _, call := range replayCalls {
		t.Run("while it waits for the replay lock/"+call.name, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			setReplayBounds(t, 500*time.Millisecond, 10*time.Second, 20*time.Second)
			f := seedReplayFixture(t, st)
			b := holdReplayBlocker(t, st, ctx, "")

			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- call.run(cctx, st, f) }()
			if blocked, err := waitBlockedOrDone(t, st, b.pid, done); !blocked {
				t.Fatalf("%s did not wait for the replay lock: %v", call.name, err)
			}
			cancel()
			err := <-done
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrOutboxReplayTimeout) {
				t.Fatalf("cancelled %s = %v, want the caller's context.Canceled and not the timeout", call.name, err)
			}
			// The blocker still holds the lock shared.
			within := outboxReplayLockTimeout + 3*time.Second
			if onKey, idle := waitNoOthersOnReplayKey(t, st, b.pid, within); len(onKey) != 0 || len(idle) != 0 {
				t.Fatalf("%s after its caller left, while the blocker still holds the lock, sessions %v hold or "+
					"await the replay lock and %v are idle in a transaction; want none but the blocker %d",
					within, onKey, idle, b.pid)
			}
			sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
			defer scancel()
			s, err := st.SettleHeldOutbox(sctx, f.ev, f.tok, 1, []string{f.h})
			if err != nil || s.Outcome != domain.HeldDead {
				t.Fatalf("a held settling beside the blocker, after the cancelled replay = %+v, %v; want dead at once", s, err)
			}
			b.release()
			f.wantDeadUnchanged(t, st, "after the cancelled replay")
			if onKey, idle := waitNoOthersOnReplayKey(t, st, 0, 2*time.Second); len(onKey) != 0 || len(idle) != 0 {
				t.Fatalf("after the blocker ended, sessions %v hold or await the replay lock and %v are idle in a transaction", onKey, idle)
			}
		})

		t.Run("between its statement and its commit/"+call.name, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			f := seedReplayFixture(t, st)
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			pid := 0
			outboxReplayBeforeCommit = func(hctx context.Context, tx pgx.Tx) {
				if err := tx.QueryRow(hctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					t.Errorf("hook: pid: %v", err)
				}
				cancel()
			}
			t.Cleanup(func() { outboxReplayBeforeCommit = nil })

			err := call.run(cctx, st, f)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrOutboxReplayTimeout) {
				t.Fatalf("%s cancelled before its commit = %v, want the caller's context.Canceled", call.name, err)
			}
			f.wantDeadUnchanged(t, st, "after the replay cancelled before its commit")
			if onKey, idle := waitNoOthersOnReplayKey(t, st, 0, 2*time.Second); len(onKey) != 0 || len(idle) != 0 {
				t.Fatalf("after the cancelled replay, sessions %v hold or await the replay lock and %v are idle in a transaction", onKey, idle)
			}
			// The pool may hand this read the replay's own connection back: then the session is the
			// asking one, which proves it was returned to the pool out of its transaction.
			var state string
			if err := st.pool.QueryRow(context.Background(), `
				SELECT COALESCE((SELECT CASE WHEN pid = pg_backend_pid() THEN 'idle' ELSE state END
				                   FROM pg_stat_activity WHERE pid = $1), 'gone')`, pid).Scan(&state); err != nil {
				t.Fatalf("read the replay's session: %v", err)
			}
			if state != "idle" {
				t.Fatalf("the replay's session %d is %q after its caller left before the commit, want idle: the "+
					"rollback was not sent and the connection was closed with its transaction open", pid, state)
			}
			sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
			defer scancel()
			if s, err := st.SettleHeldOutbox(sctx, f.ev, f.tok, 1, []string{f.h}); err != nil || s.Outcome != domain.HeldDead {
				t.Fatalf("a held settling after the cancelled replay = %+v, %v; want dead at once", s, err)
			}
		})
	}
}
