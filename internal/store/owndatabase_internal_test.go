package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 3 item 31: this package's tests run in a database of their own. Their fixtures
// empty every table (testdb.TruncateAll), drop and rebuild the gate-decision ledger's partitions
// (resetGateLedger) and plant triggers on shared tables — on the database CERBIX_TEST_DATABASE_DSN
// names, a second binary of this package on the same DSN (another worktree, another terminal) had
// the ledger rebuilt under its gate-maintenance tests: two processes of the gate-maintenance tests on
// one database failed 52 of them, among them
// `gatemaintenance_internal_test.go:54: reset ledger: ERROR: table "service_gate_decisions_p20261204"
// does not exist (SQLSTATE 42P01)` and
// `gatemaintenance_internal_test.go:54: re-run bootstrap: testdb: run gate-ledger bootstrap: ERROR:
// duplicate key value violates unique constraint "pg_type_typname_nsp_index" (SQLSTATE 23505)`.
func TestMain(m *testing.M) {
	os.Exit(testdb.RunInOwnDatabase(m, "store", Migrate))
}

// The tests run in the database RunInOwnDatabase made for this process, not in the shared one.
func TestThisPackageRunsInADatabaseOfItsOwn(t *testing.T) {
	dsn := os.Getenv(testdb.DSNEnv)
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run store tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	if want := fmt.Sprintf("cerbix_test_store_%d_", os.Getpid()); !strings.HasPrefix(current, want) || current == testdb.SharedDatabase() {
		t.Fatalf("the store's tests run in %q, the database every test binary started with %s shares; want %s<nanoseconds>",
			current, testdb.DSNEnv, want)
	}
}
