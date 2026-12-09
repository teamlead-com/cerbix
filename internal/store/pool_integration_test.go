package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// TestPoolSizingFitsFileProviderLeaders proves FR-049 I16 end to end against a real Postgres
// (gated on CERBIX_TEST_DATABASE_DSN): with the pool opened via WithFileProviderPool(N, R) and N
// above the old floor, N long-lived provider leaders each pin their lock connection, and with the
// reconcile concurrency in use — R reconciles at once, each running fenced applies on a work
// connection of its own and pool queries beside them — everything completes. Bounded by context
// timeouts so it fails fast instead of hanging.
func TestPoolSizingFitsFileProviderLeaders(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run pool sizing integration test")
	}
	const (
		providers = 15 // clearly above poolMaxConnsFloor (12)
		reconcile = 4  // matches cli.maxConcurrentReconciles
	)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn, store.WithFileProviderPool(providers, reconcile))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	// The pool is sized to the formula of D1: 15 + 2×4 + 5 + 2.
	if want := store.RequiredMaxConns(providers, reconcile); want != 30 {
		t.Fatalf("RequiredMaxConns(%d,%d)=%d, want 30", providers, reconcile, want)
	}
	if got := st.PoolMaxConns(); got != 30 {
		t.Fatalf("pool MaxConns=%d, want 30", got)
	}

	// Every provider leads, each pinning its lock connection for life.
	sessions := make([]*store.LeaderSession, 0, providers)
	defer func() {
		for _, s := range sessions {
			s.Release()
		}
	}()
	base := testdb.LockKey()
	for i := 0; i < providers; i++ {
		ls, ok, err := st.TryBecomeLongLivedLeader(ctx, base+int64(i), store.LeaderHolderFileProvider)
		if err != nil {
			t.Fatalf("leader %d acquire error: %v", i, err)
		}
		if !ok {
			t.Fatalf("leader %d not acquired (distinct key should always win)", i)
		}
		sessions = append(sessions, ls)
	}

	// The reconcile concurrency in use: four reconciles at once, each a fenced attempt record on a
	// work connection and, beside it, the reconcile's pool queries; then a fifth reconcile. Pre-fix
	// the work connections had no place in the pool.
	qctx, qcancel := context.WithTimeout(ctx, 20*time.Second)
	defer qcancel()
	for round := 0; round < 3; round++ {
		errs := make(chan error, 2*reconcile)
		for i := 0; i < reconcile; i++ {
			ls := sessions[(round*reconcile+i)%providers]
			go func() {
				errs <- ls.RecordBundleAttemptByPath(qctx, "sizing-probe", "none.yaml", "error", "x")
			}()
			go func() {
				_, err := st.FileProviderProjects(qctx, "sizing-probe")
				errs <- err
			}()
		}
		for i := 0; i < 2*reconcile; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: with %d leaders and %d reconciles in use: %v", round, providers, reconcile, err)
			}
		}
	}
}

// FR-049 I16: without a file provider RequiredMaxConns is the floor, so a process that starts today
// with an explicit pool_max_conns=12 still starts.
func TestOpenWithTheFloorAndNoFileProviderStarts(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run pool sizing integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, withMaxConns(dsn, 12), store.WithFileProviderPool(0, 4))
	if err != nil {
		t.Fatalf("a store with pool_max_conns=12 and no file provider did not open: %v", err)
	}
	defer st.Close()
	if got := st.PoolMaxConns(); got != 12 {
		t.Fatalf("pool MaxConns=%d, want 12", got)
	}
}

// TestOpenRejectsTooSmallOperatorCap proves the fail-fast: an EXPLICIT pool_max_conns below
// the requirement makes Open error at startup rather than silently deadlocking.
func TestOpenRejectsTooSmallOperatorCap(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run pool sizing integration test")
	}
	const (
		providers = 15
		reconcile = 4
	)
	capped := withMaxConns(dsn, 8) // 8 is far below RequiredMaxConns(15,4)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, capped, store.WithFileProviderPool(providers, reconcile))
	if err == nil {
		st.Close()
		t.Fatalf("Open must reject pool_max_conns=8 for %d providers, got nil error", providers)
	}
	if !strings.Contains(err.Error(), "pool_max_conns") {
		t.Fatalf("error should mention the too-small cap, got: %v", err)
	}
}

// withMaxConns appends an explicit pool_max_conns cap to either a URL or a keyword DSN.
func withMaxConns(dsn string, n int) string {
	if strings.Contains(dsn, "://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return fmt.Sprintf("%s%spool_max_conns=%d", dsn, sep, n)
	}
	return fmt.Sprintf("%s pool_max_conns=%d", dsn, n)
}
