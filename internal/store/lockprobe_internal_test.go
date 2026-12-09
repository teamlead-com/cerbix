package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// Lock-wait probes bound to their blocker (iter-0232 item 29, round 2 item 20). A probe that looks
// for "some backend waiting on a lock" sees the whole server: a statement of the same text waiting
// behind another test's lock, another package's process on the same database, a backend of another
// database. Every lock-wait probe of this package therefore names the backend it is about:
//
//   - the test's own blocker, when the test holds the lock on a transaction or connection of its
//     own: lockWaitersBehind / waitForLockWaitersBehind over lockChainSQL (the blocker's pid in
//     pg_blocking_pids, transitively, this database only);
//   - the test's own store, when the lock is held by the code under test (a step hook stopped it
//     inside its transaction, so the test never sees its connection): lockWaitersInStore, over the
//     backends that carry the store's own application name (openOwnedStore / ownStoreDSN), the
//     waiter one of them and blocked, transitively, by another of them.
//
// internal/testdb's TestEveryLockWaitProbeIsBoundToItsBlocker reads every test of the module and
// refuses a probe that is neither.

// lockWaitersBehind counts the backends of this database that wait, directly or behind another
// waiter, on blockerPID (lockChainSQL) and pass cond — an SQL condition over pg_stat_activity `a`
// and the waiter's ungranted lock `l` (pg_locks); cond's arguments are numbered from $2.
func lockWaitersBehind(ctx context.Context, st *Store, blockerPID int, cond string, args ...any) (int, error) {
	var n int
	err := st.pool.QueryRow(ctx, lockChainSQL+`
		SELECT count(DISTINCT a.pid) FROM pg_stat_activity a JOIN chain c ON c.pid = a.pid
		  JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
		 WHERE `+cond, append([]any{blockerPID}, args...)...).Scan(&n)
	return n, err
}

// waitForLockWaitersBehind polls until at least want backends wait on blockerPID and pass cond
// (lockWaitersBehind), failing after lockWaitWithin — a precondition's bound, not a time contract.
func waitForLockWaitersBehind(t testing.TB, ctx context.Context, st *Store, blockerPID, want int, cond string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(lockWaitWithin)
	for {
		n, err := lockWaitersBehind(ctx, st, blockerPID, cond, args...)
		if err != nil {
			t.Fatalf("watch the waiters behind backend %d: %v", blockerPID, err)
		}
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d backend(s) waited behind backend %d with %s, want %d", n, blockerPID, cond, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ownChainSQL is lockChainSQL for a store instead of one blocker: the backends of this database that
// wait, directly or behind another waiter, on a backend whose application name is $1 — the store's
// own (openOwnedStore).
const ownChainSQL = `
	WITH RECURSIVE own AS (
	    SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1),
	  chain(pid) AS (
	    SELECT a.pid FROM pg_stat_activity a
	     WHERE a.datname = current_database() AND pg_blocking_pids(a.pid) && ARRAY(SELECT pid FROM own)
	  UNION
	    SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY (pg_blocking_pids(a.pid))
	     WHERE a.datname = current_database())`

// lockWaitersInStore counts the backends of st's own pool (its application name) that wait,
// directly or behind another waiter, on another backend of st's own pool, and pass cond (as in
// lockWaitersBehind; its arguments are numbered from $2). st must come from openOwnedStore or carry
// a name registered by ownStoreDSN.
func lockWaitersInStore(ctx context.Context, st *Store, cond string, args ...any) (int, error) {
	app, ok := storeApps.Load(st)
	if !ok {
		return 0, fmt.Errorf("the store has no application name of its own: open it with openOwnedStore")
	}
	var n int
	err := st.pool.QueryRow(ctx, ownChainSQL+`
		SELECT count(DISTINCT a.pid) FROM pg_stat_activity a JOIN chain c ON c.pid = a.pid
		  JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
		 WHERE a.application_name = $1 AND `+cond, append([]any{app}, args...)...).Scan(&n)
	return n, err
}

// storeApps maps a test's *Store to the application name its connections carry.
var storeApps sync.Map

var ownStoreSeq atomic.Int64

// ownStoreDSN returns dsn with an application name no other store carries — this process's pid, a
// sequence and the clock — and the name. registerOwnStore ties it to the store opened on it.
func ownStoreDSN(t testing.TB, dsn string) (string, string) {
	t.Helper()
	app := fmt.Sprintf("cerbix-test-%d-%d-%d", os.Getpid(), ownStoreSeq.Add(1), time.Now().UnixNano())
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("application_name", app)
		u.RawQuery = q.Encode()
		return u.String(), app
	}
	return dsn + " application_name=" + app, app
}

// registerOwnStore records st's application name for lockWaitersInStore, until the test ends.
func registerOwnStore(t testing.TB, st *Store, app string) {
	storeApps.Store(st, app)
	t.Cleanup(func() { storeApps.Delete(st) })
}

// openOwnedStore opens a store on dsn whose connections carry an application name of their own.
func openOwnedStore(t testing.TB, ctx context.Context, dsn string) *Store {
	t.Helper()
	withApp, app := ownStoreDSN(t, dsn)
	st, err := Open(ctx, withApp)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	registerOwnStore(t, st, app)
	return st
}

// iter-0232 round 2 item 20: the two probes answer for the waiters they are bound to and for no
// other. A foreign holder and a foreign waiter — connections of no test store, on the same database —
// wait on one key with the same statement as the test's own pair; each probe counts the test's own
// waiter alone, and the transitive chain counts a second waiter queued behind the first.
func TestTheLockWaitProbesCountOnlyTheirOwnWaiters(t *testing.T) {
	st, ctx := outboxTestStore(t)
	key := testdb.LockKey()
	const lockSQL = `SELECT pg_advisory_xact_lock($1)`
	waitOn := func(q interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	}, k int64) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := q.Exec(ctx, lockSQL, k)
			done <- err
		}()
		return done
	}
	foreign := func() pgx.Tx {
		conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return beginForTest(t, conn, ctx)
	}

	foreignHolder, foreignWaiter := foreign(), foreign()
	if _, err := foreignHolder.Exec(ctx, lockSQL, key); err != nil {
		t.Fatalf("the foreign holder's lock: %v", err)
	}
	foreignDone := waitOn(foreignWaiter, key)
	waitForLockWaitersBehind(t, ctx, st, backendPID(t, ctx, foreignHolder), 1, `a.query LIKE 'SELECT pg_advisory_xact_lock%'`)

	ownHolder := beginForTest(t, st.pool, ctx)
	ownPID := backendPID(t, ctx, ownHolder)
	if _, err := ownHolder.Exec(ctx, lockSQL, key+1); err != nil {
		t.Fatalf("the test's own lock: %v", err)
	}
	count := func(what string, n int, err error, want int) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n != want {
			t.Fatalf("%s counted %d waiter(s), want %d", what, n, want)
		}
	}
	n, err := lockWaitersBehind(ctx, st, ownPID, "true")
	count("bound to the test's holder, before its waiter", n, err, 0)
	n, err = lockWaitersInStore(ctx, st, "true")
	count("bound to the test's store, before its waiter", n, err, 0)

	first := beginForTest(t, st.pool, ctx)
	firstDone := waitOn(first, key+1)
	waitForLockWaitersBehind(t, ctx, st, ownPID, 1, "true")
	n, err = lockWaitersInStore(ctx, st, `a.query LIKE 'SELECT pg_advisory_xact_lock%'`)
	count("bound to the test's store, with its waiter", n, err, 1)
	second := beginForTest(t, st.pool, ctx)
	secondDone := waitOn(second, key+1)
	waitForLockWaitersBehind(t, ctx, st, ownPID, 2, "true")
	n, err = lockWaitersInStore(ctx, st, "true")
	count("bound to the test's store, with two waiters", n, err, 2)
	n, err = lockWaitersBehind(ctx, st, ownPID, `l.locktype = 'advisory'`)
	count("bound to the test's holder, with two waiters", n, err, 2)

	for _, tx := range []pgx.Tx{ownHolder, foreignHolder} {
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("release a holder: %v", err)
		}
	}
	for _, done := range []<-chan error{firstDone, foreignDone} {
		if err := <-done; err != nil {
			t.Fatalf("a waiter: %v", err)
		}
	}
	if err := first.Rollback(ctx); err != nil {
		t.Fatalf("release the first waiter: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("the second waiter: %v", err)
	}
}
