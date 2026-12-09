package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// RequireOwnDatabase fails t unless DSNEnv names the database RunInOwnDatabase made for this process
// under label — cerbix_test_<label>_<pid>_<nanoseconds> — and not the database every test binary
// started with DSNEnv shares. It skips without DSNEnv. A package whose TestMain runs its tests through
// RunInOwnDatabase calls it from one test of its own (iter-0232 round 4 item 27).
func RequireOwnDatabase(t testing.TB, label string) {
	t.Helper()
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the PostgreSQL-backed tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(context.Background()) //nolint:errcheck // test teardown
	var current string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&current); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	m := ownDatabaseRe.FindStringSubmatch(current)
	if m == nil || m[1] != label || m[2] != strconv.Itoa(os.Getpid()) || current == SharedDatabase() {
		t.Fatalf("this package's tests run in %q (the database every test binary started with %s shares: %q); "+
			"want cerbix_test_%s_%d_<nanoseconds>, made by testdb.RunInOwnDatabase", current, DSNEnv, SharedDatabase(),
			label, os.Getpid())
	}
}

// RequireLeftoverSweep fails t unless a run of this test binary drops the leftovers of killed runs, as
// RunInOwnDatabase does at its start. It plants a database of RunInOwnDatabase's naming that is older
// than leftoverAge and that nobody is connected to, runs this test binary again with no test selected
// and DSNEnv naming the shared database — as the next `go test` of the package would start — and
// checks the planted database is gone. It skips without DSNEnv (iter-0232 round 4 item 27).
//
// Another binary's start may drop the planted database first; the check holds either way, since it
// asks only that the database is gone after a run of this binary.
func RequireLeftoverSweep(t testing.TB) {
	t.Helper()
	dsn := os.Getenv(DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the PostgreSQL-backed tests")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("%s is not a URL: %v", DSNEnv, err)
	}
	u.Path = "/" + SharedDatabase()
	shared := u.String()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	leftover := fmt.Sprintf("cerbix_test_leftover_%d_%d", os.Getpid(), time.Now().Add(-leftoverAge-time.Hour).UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{leftover}.Sanitize()); err != nil {
		t.Fatalf("plant the leftover %s (requires CREATEDB): %v", leftover, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		_, _ = admin.Exec(dctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{leftover}.Sanitize()+` WITH (FORCE)`)
	})

	run := exec.CommandContext(ctx, os.Args[0], "-test.run=^$", "-test.count=1")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, DSNEnv+"=") {
			run.Env = append(run.Env, kv)
		}
	}
	run.Env = append(run.Env, DSNEnv+"="+shared)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("a run of this test binary with no test selected failed: %v\n%s", err, out)
	}
	var exists bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, leftover).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatalf("a run of this package's tests left %s — a database of a killed run, %s old, nobody connected — "+
			"in place: its TestMain does not drop the leftovers (testdb.RunInOwnDatabase)", leftover, leftoverAge+time.Hour)
	}
}
