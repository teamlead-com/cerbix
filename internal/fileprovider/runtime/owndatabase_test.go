package runtime

import (
	"os"
	"testing"

	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 4 item 27: this package's tests run in a database of their own, made for the
// process by testdb.RunInOwnDatabase (TestMain), as internal/store's do — never in the database every
// test binary started with CERBIX_TEST_DATABASE_DSN shares — and a run drops the databases killed
// runs left behind.
//
// The leadership tests elect on the database CERBIX_TEST_DATABASE_DSN names, migrated here once for
// the run; the tests that drop a table or need an empty one make a probe database of their own beside it.
func TestMain(m *testing.M) {
	os.Exit(testdb.RunInOwnDatabase(m, "fileprovider", store.Migrate))
}

func TestThisPackageRunsInADatabaseOfItsOwn(t *testing.T) {
	testdb.RequireOwnDatabase(t, "fileprovider")
}

func TestARunOfThisPackageDropsTheLeftoversOfKilledRuns(t *testing.T) {
	testdb.RequireLeftoverSweep(t)
}
