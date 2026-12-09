package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 2 item 23 (defect 18): the gate maintenance session, the audit retention session
// and the outbox replay lock took the product's fixed keys in this package's tests too, so two test
// processes on one database took each other's lock (two processes, 100 runs each of the two gate
// session tests: 257 of 400 failed `acquire: ok=false`). Every store this package's tests open now
// takes keys of this process's own — one draw of testdb.LockKey for the whole process, so two stores
// of one test still contend as two replicas of a deployment do, and two processes never.

// testLockKeys are this test process's keys: three of one testdb.LockKey family.
var testLockKeys = func() lockKeySet {
	base := testdb.LockKey()
	return lockKeySet{gateMaintenance: base, auditRetention: base + 1, outboxReplay: base + 2}
}()

func init() {
	openLockKeys = func() lockKeySet { return testLockKeys }
}

// A store Open gives the product's slots takes them: openLockKeys is put back to the product's for
// the length of this test only.
func TestOpenTakesTheProductLockKeys(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run store tests")
	}
	if got := productLockKeys(); got != (lockKeySet{0x6365726269780003, 0x6365726269780004, 0x6365726269780005}) {
		t.Fatalf("productLockKeys() = %#v, want slots 3, 4 and 5 of the cerbix namespace", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	saved := openLockKeys
	openLockKeys = productLockKeys
	t.Cleanup(func() { openLockKeys = saved })
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	if st.lockKeys != productLockKeys() {
		t.Fatalf("a store Open gives the product's slots takes %#v, want %#v", st.lockKeys, productLockKeys())
	}
}

// Every store this package's tests open takes the process's own keys: in the tests' namespace,
// distinct, none a product key.
func TestThisPackagesStoresTakeKeysOfTheirOwn(t *testing.T) {
	st, _ := outboxTestStore(t)
	product := productLockKeys()
	keys := []int64{st.lockKeys.gateMaintenance, st.lockKeys.auditRetention, st.lockKeys.outboxReplay}
	for i, k := range keys {
		if !testdb.IsLockKey(k) {
			t.Errorf("key %d = %#x is outside the tests' namespace %#x", i, k, testdb.LockKeyNamespace)
		}
		for _, p := range []int64{product.gateMaintenance, product.auditRetention, product.outboxReplay, SchedulerLeaderLockKey, MigrateLockKey} {
			if k == p {
				t.Errorf("key %d = %#x is a product key", i, k)
			}
		}
		for j := i + 1; j < len(keys); j++ {
			if k == keys[j] {
				t.Errorf("keys %d and %d are both %#x", i, j, k)
			}
		}
	}
}

// The store's own work takes the store's keys: with every product key held by another session, a
// replay, an audit retention pass and a gate maintenance pass of a test store still run — and each
// of them waits for, or is refused by, its own key held by another session.
func TestTheStoresWorkTakesTheStoresLockKeys(t *testing.T) {
	st, ctx := outboxTestStore(t)
	resetGateLedger(t, st, ctx)
	t.Cleanup(func() { resetGateLedger(t, st, ctx) })
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	holder, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect the holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	hold := func(key int64) func() {
		t.Helper()
		if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
			t.Fatalf("hold %#x: %v", key, err)
		}
		return func() {
			if _, err := holder.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key); err != nil {
				t.Errorf("release %#x: %v", key, err)
			}
		}
	}

	product := productLockKeys()
	for _, k := range []int64{product.gateMaintenance, product.auditRetention, product.outboxReplay} {
		defer hold(k)()
	}
	if _, err := st.ReplayAllDeadOutbox(ctx, fixtureActor); err != nil {
		t.Fatalf("a replay with the product's replay key held elsewhere: %v", err)
	}
	if _, owned, result, err := st.RunAuditRetentionPass(ctx, AuditRetentionConfig{RetentionDays: 30, PurgeEvery: time.Hour, PurgeBatchRows: 100}); err != nil || !owned {
		t.Fatalf("an audit retention pass with the product's key held elsewhere: owned=%v result=%q err=%v", owned, result, err)
	}
	if _, acquired, err := runGatePass(t, st, ctx, gateMaintCfg, nil, &gateMetricsFake{}, nil); err != nil || !acquired {
		t.Fatalf("a gate maintenance pass with the product's key held elsewhere: acquired=%v err=%v", acquired, err)
	}

	release := hold(st.lockKeys.auditRetention)
	if _, owned, result, err := st.RunAuditRetentionPass(ctx, AuditRetentionConfig{RetentionDays: 30, PurgeEvery: time.Hour, PurgeBatchRows: 100}); err != nil || owned || result != "lock_busy" {
		t.Errorf("an audit retention pass with the store's key held elsewhere: owned=%v result=%q err=%v, want lock_busy", owned, result, err)
	}
	release()
	release = hold(st.lockKeys.gateMaintenance)
	if _, acquired, err := runGatePass(t, st, ctx, gateMaintCfg, nil, &gateMetricsFake{}, nil); err != nil || acquired {
		t.Errorf("a gate maintenance pass with the store's key held elsewhere: acquired=%v err=%v, want not acquired", acquired, err)
	}
	release()
	release = hold(st.lockKeys.outboxReplay)
	setReplayBounds(t, 300*time.Millisecond, 10*time.Second, 20*time.Second)
	if _, err := st.ReplayAllDeadOutbox(ctx, fixtureActor); !errors.Is(err, ErrOutboxReplayTimeout) {
		t.Errorf("a replay with the store's replay key held elsewhere: %v, want ErrOutboxReplayTimeout", err)
	}
	release()
}
