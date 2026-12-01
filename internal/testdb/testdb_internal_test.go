package testdb

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// iter-0230 B: the statement that ends leftover backends carries the "test database" condition
// itself, so it ends nobody on any other database even when it runs without TruncateAll's gate in
// front of it. The two halves run the same bystander — idle in a transaction, past StaleAfter,
// holding a granted lock on a relation of its own database — once on the test database, where it
// is ended (every other condition is met), and once on the server's `postgres` database, where the
// name alone keeps it alive.

func connectNamed(t *testing.T, ctx context.Context, dsn, name string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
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

// staleBystander opens a backend on dsn that meets every condition of endStaleLockHolders but the
// database's name: idle in a transaction for longer than StaleAfter with a granted lock on pg_class,
// a relation of its own database.
func staleBystander(t *testing.T, ctx context.Context, dsn, name string) *pgx.Conn {
	t.Helper()
	by := connectNamed(t, ctx, dsn, name)
	if _, err := by.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := by.Exec(ctx, `LOCK TABLE pg_catalog.pg_class IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(StaleAfter + 300*time.Millisecond)
	return by
}

func TestEndingLeftoversReachesOnlyATestDatabase(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	t.Run("the test database", func(t *testing.T) {
		by := staleBystander(t, ctx, dsn, "cerbix_test_testdb_bystander")
		caller := connectNamed(t, ctx, dsn, "cerbix_test_testdb_caller")
		endStaleLockHolders(ctx, caller)
		if _, err := by.Exec(ctx, `SELECT 1`); err == nil {
			t.Fatal("a stale lock holder of the test database survived: the other conditions do not select it, " +
				"so the half below proves nothing")
		}
	})

	t.Run("another database", func(t *testing.T) {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/postgres"
		by := staleBystander(t, ctx, u.String(), "cerbix_test_testdb_other_bystander")
		caller := connectNamed(t, ctx, u.String(), "cerbix_test_testdb_other_caller")
		endStaleLockHolders(ctx, caller)
		if _, err := by.Exec(ctx, `SELECT 1`); err != nil {
			t.Fatalf("a backend of the non-test database %q was ended: %v", "postgres", err)
		}
		if _, err := by.Exec(ctx, `ROLLBACK`); err != nil {
			t.Fatal(err)
		}
	})
}

// The gate comes first and refuses a non-test database before anything else: no TRUNCATE and, with
// it, no ending of anyone (the store's TestTruncateAllRefusesANonTestDatabaseBeforeEndingAnyone pins
// the same through a store's pool).
func TestTruncateAllDSNRefusesANonTestDatabase(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the test-database helper's tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	by := staleBystander(t, ctx, u.String(), "cerbix_test_testdb_dsn_bystander")
	err = TruncateAllDSN(ctx, u.String())
	if err == nil || err.Error() != `testdb: refusing TruncateAll on non-test database "postgres" (name must contain "test")` {
		t.Fatalf("TruncateAllDSN on database postgres: %v, want the non-test refusal", err)
	}
	if _, err := by.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("a refused TruncateAllDSN ended a backend: %v", err)
	}
}

// The gate-ledger bootstrap block is found in the source tree.
func TestTheGateLedgerMigrationIsFound(t *testing.T) {
	p, err := migrationFile(gateLedgerMigration)
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "-- gate-ledger-bootstrap:begin") ||
		!strings.Contains(string(src), "-- gate-ledger-bootstrap:end") {
		t.Fatalf("%s carries no gate-ledger bootstrap markers", p)
	}
}
