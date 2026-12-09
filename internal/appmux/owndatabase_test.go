package appmux

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 4 item 27: this package's tests run in a database of their own, made for the
// process by testdb.RunInOwnDatabase (TestMain), as internal/store's do — never in the database every
// test binary started with CERBIX_TEST_DATABASE_DSN shares — and a run drops the databases killed
// runs left behind.
func TestThisPackageRunsInADatabaseOfItsOwn(t *testing.T) {
	testdb.RequireOwnDatabase(t, "appmux")
}

func TestARunOfThisPackageDropsTheLeftoversOfKilledRuns(t *testing.T) {
	testdb.RequireLeftoverSweep(t)
}
