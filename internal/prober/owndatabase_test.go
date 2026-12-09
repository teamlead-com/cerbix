package prober

import (
	"os"
	"testing"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 4 item 27: this package's tests run in a database of their own, made for the
// process by testdb.RunInOwnDatabase (TestMain), as internal/store's do — never in the database every
// test binary started with CERBIX_TEST_DATABASE_DSN shares — and a run drops the databases killed
// runs left behind.
//
// TestPostgresProber only connects and runs SELECT 1 and a query on a missing relation, so the run's
// own database is not migrated.
func TestMain(m *testing.M) {
	os.Exit(testdb.RunInOwnDatabase(m, "prober", nil))
}

func TestThisPackageRunsInADatabaseOfItsOwn(t *testing.T) {
	testdb.RequireOwnDatabase(t, "prober")
}

func TestARunOfThisPackageDropsTheLeftoversOfKilledRuns(t *testing.T) {
	testdb.RequireLeftoverSweep(t)
}
