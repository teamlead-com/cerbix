package runtime

// FR-049 D7 at the holder level (docs/specs/func-leader-epoch-fence.md §6): a file provider with an
// empty directory — which makes no fenced call at all — whose `leader_epochs` table is dropped
// steps down within one check and leaves the lock free; its next acquisition fails and does not
// lead. It runs in a database of its own: dropping the table in the shared one would break every
// package that leads beside it in `make race-both`.

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// fenceProbeDatabase creates a database of this test's own beside the one the gate names and
// returns its DSN; it is dropped (with a fresh context) at cleanup.
func fenceProbeDatabase(ctx context.Context, t *testing.T, gate string) string {
	t.Helper()
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	admin, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_fileprovider_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create probe database %s (requires CREATEDB): %v", name, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := admin.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop probe database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

func providerLockHeld(ctx context.Context, conn *pgx.Conn, key int64) (bool, error) {
	var held bool
	err := conn.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM pg_locks
		    WHERE locktype = 'advisory' AND granted AND objsubid = 1
		      AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		      AND ((classid::bigint << 32) | objid::bigint) = $1)`, key).Scan(&held)
	return held, err
}

func TestAFileProviderWhoseEpochTableIsDroppedStepsDownAndFreesTheLock(t *testing.T) {
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the provider's dropped-table test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dsn := fenceProbeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	logs := &lockedLog{}
	p := testProvider(t.TempDir(), NewStoreApplier(st)) // empty: the provider makes no fenced call
	p.name = fmt.Sprintf("fence-d7-%d", time.Now().UnixNano())
	p.leaderKey = testdb.LockKey()
	p.logger = slog.New(slog.NewJSONHandler(logs, nil)).With("provider", p.name)
	p.leaderCheckEvery = 500 * time.Millisecond
	p.pollEvery = 50 * time.Millisecond

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); p.Run(runCtx) }()
	t.Cleanup(func() { stop(); <-done })

	waitEvent := func(name string, within time.Duration) {
		t.Helper()
		deadline := time.Now().Add(within)
		for len(named(logs.events(t), name)) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s was not logged within %s; log: %v", name, within, msgs(logs.events(t)))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitEvent("file_provider_leader_acquired", 10*time.Second)
	if held, err := providerLockHeld(ctx, admin, p.leaderKey); err != nil || !held {
		t.Fatalf("the provider does not hold its lock: held=%v err=%v", held, err)
	}

	dropped := time.Now()
	if _, err := admin.Exec(ctx, `DROP TABLE leader_epochs`); err != nil {
		t.Fatalf("drop leader_epochs: %v", err)
	}
	waitEvent("file_provider_leadership_lost", p.leaderCheckEvery+5*time.Second)
	if took := time.Since(dropped); took > p.leaderCheckEvery+2*time.Second {
		t.Errorf("the step-down took %s, more than one check (%s)", took, p.leaderCheckEvery)
	}
	for _, e := range named(logs.events(t), "file_provider_leadership_lost") {
		if e["reason"] != store.LeadershipLostCheckFailed {
			t.Errorf("file_provider_leadership_lost reason=%v; a provider with no bundle learns it from Check", e["reason"])
		}
	}
	// The next acquisition fails at the increment (the table is gone) and does not lead: the
	// provider logs the election error and waits its backoff, the lock free meanwhile.
	waitEvent("file_provider_leader_error", 5*time.Second)
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		held, err := providerLockHeld(ctx, admin, p.leaderKey)
		if err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lock %#x is still held after the step-down and a failed acquisition", p.leaderKey)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(named(logs.events(t), "file_provider_leader_acquired")); n != 1 {
		t.Errorf("the provider led %d times; without the table it must not lead again", n)
	}
}
