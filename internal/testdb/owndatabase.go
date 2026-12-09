package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DSNEnv names the variable that gates the PostgreSQL-backed tests and points them at a server.
const DSNEnv = "CERBIX_TEST_DATABASE_DSN"

// sharedDatabase is the database DSNEnv named when RunInOwnDatabase replaced it with this binary's own.
var sharedDatabase string

// SharedDatabase is the name of the database every test binary started with DSNEnv shares: the one
// DSNEnv named when this binary started. "" when DSNEnv is unset or not a postgres:// URL.
func SharedDatabase() string {
	if sharedDatabase != "" {
		return sharedDatabase
	}
	return databaseOf(os.Getenv(DSNEnv))
}

func databaseOf(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// ownDatabaseRe matches the databases RunInOwnDatabase creates: label, process id, creation time in
// Unix nanoseconds.
var ownDatabaseRe = regexp.MustCompile(`^cerbix_test_([a-z0-9]+)_([0-9]+)_([0-9]+)$`)

// leftoverAge is how old a database of RunInOwnDatabase's naming must be before a later run drops
// it as the leftover of a killed one. No test binary runs that long.
const leftoverAge = 24 * time.Hour

// RunInOwnDatabase runs a test binary's tests in a database of its own (iter-0232 round 3 item 31).
//
// The database DSNEnv names is shared by every binary started with it: `go test ./...` runs the
// packages as separate processes side by side, and a second worktree or terminal may point at the
// same server. A binary whose fixtures empty the database (TruncateAll), reset the gate-decision
// ledger's partitions or plant triggers on its tables does that under the other binaries' running
// tests — and they under its own. So the binary creates cerbix_test_<label>_<pid>_<nanoseconds> on
// the same server (from template1, so a TimescaleDB server keeps the hypertable mode), points
// DSNEnv at it for its whole run, migrates it when migrate is not nil, and drops it at the end;
// TruncateAll refuses the shared database itself. A database of this naming left by a killed run
// is dropped by a later one once it is leftoverAge old and nobody is connected to it.
//
// With DSNEnv unset it only runs the tests (every PostgreSQL-backed test skips). The test role needs
// CREATEDB, as the probe databases of the other packages already do.
func RunInOwnDatabase(m interface{ Run() int }, label string, migrate func(ctx context.Context, dsn string) error) int {
	gate := os.Getenv(DSNEnv)
	if gate == "" {
		return m.Run()
	}
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		fmt.Fprintf(os.Stderr, "testdb: %s is not a postgres:// URL: %v\n", DSNEnv, err)
		return 2
	}
	if !regexp.MustCompile(`^[a-z0-9]+$`).MatchString(label) {
		fmt.Fprintf(os.Stderr, "testdb: the label %q is not lower-case letters and digits\n", label)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, gate)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testdb: connect to %s: %v\n", DSNEnv, err)
		return 2
	}
	defer admin.Close(context.Background()) //nolint:errcheck // test teardown

	dropLeftovers(ctx, admin)
	name := fmt.Sprintf("cerbix_test_%s_%d_%d", label, os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
		fmt.Fprintf(os.Stderr, "testdb: create the binary's own database %s (requires CREATEDB): %v\n", name, err)
		return 2
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := admin.Exec(dctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`); err != nil {
			fmt.Fprintf(os.Stderr, "testdb: drop the binary's own database %s: %v\n", name, err)
		}
	}()
	shared := strings.TrimPrefix(u.Path, "/")
	u.Path = "/" + name
	own := u.String()
	if migrate != nil {
		if err := migrate(ctx, own); err != nil {
			fmt.Fprintf(os.Stderr, "testdb: migrate the binary's own database %s: %v\n", name, err)
			return 2
		}
	}
	sharedDatabase = shared
	if err := os.Setenv(DSNEnv, own); err != nil {
		fmt.Fprintf(os.Stderr, "testdb: point %s at %s: %v\n", DSNEnv, name, err)
		return 2
	}
	return m.Run()
}

// dropLeftovers drops the databases of RunInOwnDatabase's naming that are leftoverAge old by the
// time in their name and that nobody is connected to. A database with a client session in
// pg_stat_activity (or a template) is skipped, not dropped: DROP DATABASE without FORCE waits up to
// five seconds for the sessions to leave before it refuses, and every sweep that met such a database
// was that much slower (iter-0232 round 5, open defect 12). The server's own workers are not
// somebody: DROP DATABASE ends an autovacuum worker itself, and TimescaleDB stops the scheduler it
// runs in every database that has the extension — which, counted, would keep every leftover of a
// TimescaleDB server forever. The DROP stays without FORCE, so a session that connects between the
// read and the DROP still keeps its database, whatever its name says; a refusal is not an error.
func dropLeftovers(ctx context.Context, admin *pgx.Conn) {
	rows, err := admin.Query(ctx, `SELECT d.datname FROM pg_database d
		WHERE d.datname LIKE 'cerbix\_test\_%' AND NOT d.datistemplate
		  AND NOT EXISTS (SELECT 1 FROM pg_stat_activity a
		                   WHERE a.datid = d.oid AND a.backend_type = 'client backend')`)
	if err != nil {
		return
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, n := range names {
		m := ownDatabaseRe.FindStringSubmatch(n)
		if m == nil {
			continue
		}
		created, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil || time.Since(time.Unix(0, created)) < leftoverAge {
			continue
		}
		_, _ = admin.Exec(ctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{n}.Sanitize())
	}
}
