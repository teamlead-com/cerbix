package testdb

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// This package's own tests run in a database of their own too: TestEndingLeftoversReachesOnlyATestDatabase
// ends the stale lock holders of the database it runs in, and on the shared one those were another
// binary's live transactions.
func TestMain(m *testing.M) {
	os.Exit(RunInOwnDatabase(m, "testdb", nil))
}

// iter-0232 round 3 item 31: TruncateAll refuses the database every test binary started with
// CERBIX_TEST_DATABASE_DSN shares, before it ends anyone or empties anything — it would empty the
// tables under another binary's running tests. The binary's own database, which RunInOwnDatabase
// pointed the variable at, is truncated as before.
func TestTruncateAllRefusesTheSharedDatabase(t *testing.T) {
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	shared := SharedDatabase()
	if shared == "" || shared == databaseOf(dsn) {
		t.Fatalf("this binary runs in %q, the shared database %q: RunInOwnDatabase did not give it one of its own",
			databaseOf(dsn), shared)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + shared
	by := staleBystander(t, ctx, u.String(), "cerbix_test_testdb_shared_bystander")
	err = TruncateAllDSN(ctx, u.String())
	if err == nil || !strings.HasPrefix(err.Error(), `testdb: refusing TruncateAll on "`+shared+`", the database CERBIX_TEST_DATABASE_DSN names`) {
		t.Fatalf("TruncateAllDSN on the shared database %q: %v, want the shared-database refusal", shared, err)
	}
	if _, err := by.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("a refused TruncateAllDSN ended a backend of the shared database: %v", err)
	}
	if _, err := by.Exec(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}

// The binary's own database is named for its label, its process and its creation, lives on the
// shared database's server, and is the one CERBIX_TEST_DATABASE_DSN names while the tests run.
func TestThisBinaryRunsInADatabaseOfItsOwn(t *testing.T) {
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	var current string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&current); err != nil {
		t.Fatal(err)
	}
	m := ownDatabaseRe.FindStringSubmatch(current)
	if m == nil || m[1] != "testdb" || m[2] != strconv.Itoa(os.Getpid()) || current == SharedDatabase() {
		t.Fatalf("the tests run in %q (shared: %q), want cerbix_test_testdb_%d_<nanoseconds>", current, SharedDatabase(), os.Getpid())
	}
}

// A leftover is dropped once it is old by the time in its name and nobody is connected to it; a young
// one, an old one somebody is connected to, and a database of another naming are kept.
func TestOnlyOldUnusedOwnDatabasesAreDroppedAsLeftovers(t *testing.T) {
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	stamp := func(age time.Duration) string { return strconv.FormatInt(time.Now().Add(-age).UnixNano(), 10) }
	pid := strconv.Itoa(os.Getpid())
	old := "cerbix_test_leftover_" + pid + "_" + stamp(leftoverAge+time.Hour)
	young := "cerbix_test_leftover_" + pid + "_" + stamp(time.Hour)
	busy := "cerbix_test_busy_" + pid + "_" + stamp(leftoverAge+time.Hour)
	other := "cerbix_test_other_" + pid
	for _, n := range []string{old, young, busy, other} {
		// busy is created a template, which DROP DATABASE refuses, until its holder is connected: a
		// sweep of another binary's start in between would otherwise drop it as the old, unused
		// database its name says it is.
		create := `CREATE DATABASE ` + pgx.Identifier{n}.Sanitize()
		if n == busy {
			create += ` IS_TEMPLATE true`
		}
		if _, err := admin.Exec(ctx, create); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
		t.Cleanup(func() { dropOnFreshConnections(t, dsn, n, n == busy) })
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + busy
	// Another binary's start may sweep between the CREATE above and the holder's connect below: it
	// sweeps here, so the window is not left to chance (iter-0232 round 4).
	dropLeftovers(ctx, admin)
	holder, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := admin.Exec(ctx, `ALTER DATABASE `+pgx.Identifier{busy}.Sanitize()+` IS_TEMPLATE false`); err != nil {
		t.Fatalf("make %s an ordinary database: %v", busy, err)
	}

	dropLeftovers(ctx, admin)
	for n, want := range map[string]bool{old: false, young: true, busy: true, other: true} {
		var exists bool
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, n).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != want {
			t.Errorf("%s: exists=%v after the leftover sweep, want %v", n, exists, want)
		}
	}
}

// A database somebody is connected to is skipped by the sweep, not dropped: DROP DATABASE without FORCE
// waits up to five seconds (the server's own wait) for its sessions to leave before it refuses, so
// every sweep that met it was five seconds slower — every binary's start, while one such database
// existed (iter-0232 round 5, open defect 12). The oracle is the server: the sweep's own backend never
// runs a DROP DATABASE of it.
func TestTheLeftoverSweepSkipsADatabaseSomebodyIsConnectedTo(t *testing.T) {
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	busy := "cerbix_test_busy_" + strconv.Itoa(os.Getpid()) + "_" +
		strconv.FormatInt(time.Now().Add(-leftoverAge-time.Hour).UnixNano(), 10)
	// A template until its holder is connected, as in TestOnlyOldUnusedOwnDatabasesAreDroppedAsLeftovers:
	// another binary's sweep in between would otherwise drop it.
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{busy}.Sanitize()+` IS_TEMPLATE true`); err != nil {
		t.Fatalf("create %s: %v", busy, err)
	}
	t.Cleanup(func() { dropOnFreshConnections(t, dsn, busy, true) })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + busy
	holder, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := admin.Exec(ctx, `ALTER DATABASE `+pgx.Identifier{busy}.Sanitize()+` IS_TEMPLATE false`); err != nil {
		t.Fatalf("make %s an ordinary database: %v", busy, err)
	}

	// The watcher reads, from a connection of its own, what the sweep's backend is running.
	watcher, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Close(context.Background()) })
	sweeper := admin.PgConn().PID()
	done := make(chan struct{})
	seen := make(chan string, 1)
	go func() {
		defer close(seen)
		for {
			select {
			case <-done:
				return
			default:
			}
			var q string
			err := watcher.QueryRow(ctx, `SELECT query FROM pg_stat_activity
				WHERE pid = $1 AND state = 'active' AND query LIKE 'DROP DATABASE%' AND strpos(query, $2) > 0`,
				sweeper, busy).Scan(&q)
			if err == nil {
				seen <- q
				return
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				seen <- "the watcher failed: " + err.Error()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	began := time.Now()
	dropLeftovers(ctx, admin)
	took := time.Since(began)
	close(done)
	if q, ok := <-seen; ok {
		t.Fatalf("the leftover sweep ran %q on %s, a database somebody is connected to, and took %s: it waits for the "+
			"database's sessions to leave instead of skipping it", q, busy, took.Round(time.Millisecond))
	}
	var exists bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, busy).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatalf("the leftover sweep dropped %s, a database somebody is connected to", busy)
	}
}

// A run of this binary drops the leftovers of killed runs: RequireLeftoverSweep, which the packages
// that run in a database of their own call, holds on the package whose TestMain is RunInOwnDatabase's
// own reference (iter-0232 round 4 item 27).
func TestARunOfThisBinaryDropsTheLeftoversOfKilledRuns(t *testing.T) {
	RequireLeftoverSweep(t)
}

// dropOnFreshConnections drops a database a test created, each statement on a connection of its own.
// Once the test's holder is gone, its old databases are any running binary's leftovers to sweep: an
// ALTER that meets such a sweep's DROP half done is answered FATAL ("cannot alter invalid database")
// and the server closes the connection — on a shared one, every later drop of the cleanup then failed
// with "conn closed" and the young database stayed for a day (six runs at once on one server left two).
// A database still there afterwards is an error.
func dropOnFreshConnections(t *testing.T, dsn, name string, template bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exec := func(sql string) error {
		c, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer c.Close(context.Background()) //nolint:errcheck // test teardown
		_, err = c.Exec(ctx, sql)
		return err
	}
	if template {
		_ = exec(`ALTER DATABASE ` + pgx.Identifier{name}.Sanitize() + ` IS_TEMPLATE false`)
	}
	_ = exec(`DROP DATABASE IF EXISTS ` + pgx.Identifier{name}.Sanitize() + ` WITH (FORCE)`)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Errorf("drop %s: connect: %v", name, err)
		return
	}
	defer c.Close(context.Background()) //nolint:errcheck // test teardown
	var exists bool
	if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
		t.Errorf("drop %s: %v", name, err)
	} else if exists {
		t.Errorf("the test's database %s is still there after its cleanup", name)
	}
}
