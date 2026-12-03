package store

import "testing"

// TestRequiredMaxConns states FR-049 D1's formula: one lock connection per file provider, twice the
// reconciles that can run at once (the smaller of the provider count and the reconcile concurrency:
// a reconcile's pool queries and its per-call work connection are counted apart), a baseline of 5
// (the scheduler's lock and work connections, three listeners) and the headroom of 2 — never below
// the floor of 12.
func TestRequiredMaxConns(t *testing.T) {
	const reconcile = 4 // matches cli.maxConcurrentReconciles
	cases := []struct {
		name      string
		providers int
		want      int
	}{
		{"none", 0, 12},            // 0 + 0 + 5 + 2 = 7 → the floor
		{"one", 1, 12},             // 1 + 2 + 7 = 10 → the floor
		{"three", 3, 16},           // 3 + 6 + 7
		{"fifteen", 15, 30},        // 15 + 8 + 7
		{"max-configured", 64, 79}, // config.maxConfiguredFileProviders: 64 + 8 + 7
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := int(RequiredMaxConns(tc.providers, reconcile)); got != tc.want {
				t.Errorf("RequiredMaxConns(%d,%d)=%d, want %d", tc.providers, reconcile, got, tc.want)
			}
		})
	}
	if poolPinnedAppBaseline != 5 {
		t.Fatalf("poolPinnedAppBaseline=%d, want 5: the scheduler's lock and work connections and three listeners", poolPinnedAppBaseline)
	}
}

// TestRequiredMaxConnsFitsMaxProviders is the concrete regression for the deadlock, with 0, 1, 3
// and the configured maximum of 64 file providers: every leader pins its lock connection AND every
// concurrent reconcile has its work connection and its pool queries AND the app baseline and the
// query headroom still have connections left.
func TestRequiredMaxConnsFitsMaxProviders(t *testing.T) {
	const reconcile = 4 // cli.maxConcurrentReconciles
	for _, providers := range []int{0, 1, 3, 64} {
		got := int(RequiredMaxConns(providers, reconcile))
		concurrent := providers
		if concurrent > reconcile {
			concurrent = reconcile
		}
		if left := got - providers; left < 2*concurrent+poolPinnedAppBaseline+poolQueryHeadroom {
			t.Fatalf("RequiredMaxConns(%d,%d)=%d leaves only %d conns after the lock pins; need >= 2×reconciles(%d)+pinnedBaseline(%d)+queryHeadroom(%d)",
				providers, reconcile, got, left, concurrent, poolPinnedAppBaseline, poolQueryHeadroom)
		}
	}
}

// TestRequiredMaxConnsClampsNegatives guards the arithmetic against nonsense inputs.
func TestRequiredMaxConnsClampsNegatives(t *testing.T) {
	if got := RequiredMaxConns(-5, -5); int(got) != poolMaxConnsFloor {
		t.Fatalf("RequiredMaxConns(-5,-5)=%d, want floor %d", got, poolMaxConnsFloor)
	}
}

// TestDSNSetsMaxConns checks the STRUCTURAL operator-cap detection: an explicit
// pool_max_conns key (URL query or keyword form) must be found, but the same literal
// appearing inside a username, password, or dbname must NOT be mistaken for a cap — a
// substring scan would false-positive there and make Open falsely reject a valid DSN.
func TestDSNSetsMaxConns(t *testing.T) {
	positives := []struct {
		name, dsn string
	}{
		{"url query", "postgres://u:p@h:5432/db?pool_max_conns=8"},
		{"url query with other opts", "postgresql://u:p@h:5432/db?sslmode=require&pool_max_conns=20"},
		{"keyword form", "host=h user=u dbname=db pool_max_conns=8"},
		{"keyword form reordered", "pool_max_conns=8 host=h user=u dbname=db"},
		// libpq grammar a hand-rolled scan gets wrong — must still detect the cap:
		{"keyword spaces around equals", "host=h user=u dbname=db pool_max_conns = 8"},
		{"keyword scheme in quoted value", `host=h user=u password='p://q' dbname=db pool_max_conns=5`},
	}
	for _, tc := range positives {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			if !dsnSetsMaxConns(tc.dsn) {
				t.Errorf("dsnSetsMaxConns(%q)=false, want true", tc.dsn)
			}
		})
	}

	negatives := []struct {
		name, dsn string
	}{
		{"url no cap", "postgres://u:p@h:5432/db"},
		{"keyword no cap", "host=h user=u dbname=db sslmode=disable"},
		{"substring in username", "postgres://pool_max_conns:p@h:5432/db"},
		{"substring in password", "postgres://u:pool_max_conns@h:5432/db"},
		{"substring in dbname url", "postgres://u:p@h:5432/pool_max_conns"},
		{"substring in dbname keyword", "host=h user=u dbname=pool_max_conns"},
		{"substring in password keyword", "host=h user=u password=pool_max_conns dbname=db"},
		// literal inside a single-quoted value with spaces is a value, not a cap key:
		{"literal in quoted password value", `host=h user=u password='a b pool_max_conns=8' dbname=db`},
	}
	for _, tc := range negatives {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			if dsnSetsMaxConns(tc.dsn) {
				t.Errorf("dsnSetsMaxConns(%q)=true, want false", tc.dsn)
			}
		})
	}
}
