package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0229 F (c), iter-0227 item 18: a test process killed mid-test leaves its backends behind —
// the server learns that the client is gone only when it next writes to it — and such a backend can
// sit in a transaction with locks on the tables TruncateAll empties. The next run's TruncateAll then
// waited on it until its context ran out, or, when the leftover was itself waiting on a table the
// TRUNCATE had already taken, answered 40P01. TruncateAll ends such backends of its own test
// database and leaves every other database alone.

// leftoverBackend is a raw connection to dbDSN standing in for a killed run's backend: its own
// application_name, outside every pool of this process. It is closed in t.Cleanup.
func leftoverBackend(t *testing.T, ctx context.Context, dbDSN, name string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dbDSN)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.RuntimeParams["application_name"] = name
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// backendsNamed counts the backends of the whole server running under application_name.
func backendsNamed(t *testing.T, st *Store, ctx context.Context, name string) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`, name).Scan(&n); err != nil {
		t.Fatalf("count backends %s: %v", name, err)
	}
	return n
}

// uniqueBackendName is base with this process's pid and the clock: backendsNamed counts the whole
// server, and another process running the same test names its leftover the same way.
func uniqueBackendName(base string) string {
	return fmt.Sprintf("%s_%d_%d", base, os.Getpid(), time.Now().UnixNano())
}

// staleEnough waits until a leftover has been in its state for longer than TruncateAll's threshold.
func staleEnough() { time.Sleep(testdb.StaleAfter + 300*time.Millisecond) }

// A leftover idle in a transaction that holds a lock on a truncated table: TruncateAll used to wait
// on it until its context ended.
func TestTruncateAllEndsAnIdleLeftoverHoldingALock(t *testing.T) {
	st, ctx := declStore(t)
	name := uniqueBackendName("cerbix_test_leftover_idle")
	leftover := leftoverBackend(t, ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"), name)
	if _, err := leftover.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := leftover.Exec(ctx, `LOCK TABLE monitors IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	staleEnough()

	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	started := time.Now()
	if err := testdb.TruncateAll(tctx, st.pool); err != nil {
		t.Fatalf("TruncateAll behind a leftover backend's lock: %v (after %v)", err, time.Since(started))
	}
	if _, err := leftover.Exec(ctx, `SELECT 1`); err == nil {
		t.Fatal("the leftover backend survived: TruncateAll succeeded without ending it")
	}
	if n := backendsNamed(t, st, ctx, name); n != 0 {
		t.Fatalf("%d leftover backends still connected", n)
	}
}

// A leftover WAITING on a table the TRUNCATE already took, while holding one the TRUNCATE still
// needs: a deadlock, and TruncateAll answered 40P01 (the shape iter-0227 saw).
func TestTruncateAllSurvivesADeadlockWithALeftover(t *testing.T) {
	st, ctx := declStore(t)
	name := uniqueBackendName("cerbix_test_leftover_deadlock")
	leftover := leftoverBackend(t, ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"), name)
	leftoverPID := backendPID(t, ctx, leftover) // before BEGIN: a statement in its transaction would make it fresh again
	if _, err := leftover.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	// users comes late in the TRUNCATE's list, instance_settings first.
	if _, err := leftover.Exec(ctx, `LOCK TABLE users IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- testdb.TruncateAll(tctx, st.pool) }()
	// Wait for the TRUNCATE to queue behind the leftover's lock on users, then make the leftover
	// queue behind the TRUNCATE's lock on instance_settings.
	waitFor(t, 10*time.Second, "the TRUNCATE to wait on the leftover", func() bool {
		n, err := lockWaitersBehind(ctx, st, leftoverPID, `a.query LIKE 'TRUNCATE%'`)
		if err != nil {
			t.Errorf("poll: %v", err)
			return true
		}
		return n > 0
	})
	leftoverDone := make(chan error, 1)
	go func() {
		_, err := leftover.Exec(ctx, `SELECT 1 FROM instance_settings LIMIT 1`)
		leftoverDone <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("TruncateAll in a deadlock with a leftover backend: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("TruncateAll did not return")
	}
	// The leftover either lost the deadlock or was ended afterwards; either way it holds nothing.
	select {
	case <-leftoverDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the leftover's statement never returned")
	}
}

// What TruncateAll must NOT end: a backend of another database (the dev database stands for every
// one of them; here the server's `postgres` database), even one idle in a transaction for long; an
// idle connection of this process's pools; and a transaction of this process that holds no table
// lock.
func TestTruncateAllLeavesOtherDatabasesAndItsOwnProcessAlone(t *testing.T) {
	st, ctx := declStore(t)
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	elsewhere := uniqueBackendName("cerbix_test_other_database")
	other := leftoverBackend(t, ctx, u.String(), elsewhere)
	if _, err := other.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `LOCK TABLE pg_catalog.pg_database IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	// A second store of this process on the same database: one idle pooled connection, and one
	// transaction holding only an advisory lock.
	st2, err := Open(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st2.Close)
	var idlePid int
	if err := st2.pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&idlePid); err != nil {
		t.Fatal(err)
	}
	tx := beginForTest(t, st2.pool, ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, testdb.LockKey()); err != nil {
		t.Fatal(err)
	}
	staleEnough()

	if err := testdb.TruncateAll(ctx, st.pool); err != nil {
		t.Fatalf("TruncateAll: %v", err)
	}
	if _, err := other.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("a backend of another database was ended: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("this process's transaction without a table lock was ended: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var alive bool
	if err := st.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, idlePid).Scan(&alive); err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Fatal("an idle pooled connection of this process was ended")
	}
	if _, err := st2.pool.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("the second store no longer works: %v", err)
	}
	if _, err := other.Exec(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}

// The gate is unchanged and comes first: a database whose name lacks "test" is refused before
// anything else runs — no TRUNCATE and no backend ended.
func TestTruncateAllRefusesANonTestDatabaseBeforeEndingAnyone(t *testing.T) {
	st, ctx := declStore(t)
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	const bystander = "cerbix_test_bystander"
	by := leftoverBackend(t, ctx, u.String(), bystander)
	if _, err := by.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := by.Exec(ctx, `LOCK TABLE pg_catalog.pg_database IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	staleEnough()
	pg, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	err = testdb.TruncateAll(ctx, pg.pool)
	if err == nil || !strings.Contains(err.Error(), "refusing TruncateAll on non-test database") {
		t.Fatalf("TruncateAll on database postgres: %v, want the non-test refusal", err)
	}
	if _, err := by.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("a refused TruncateAll ended a backend: %v", err)
	}
	if n := backendsNamed(t, st, ctx, bystander); n != 1 {
		t.Fatalf("%d bystander backends, want 1", n)
	}
}
