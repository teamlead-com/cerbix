package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// TestLeaderSessionFencing proves FR-017 §17 fencing as FR-049 builds it: the advisory lock is held
// on one connection and the work runs on another, fenced by the epoch written at acquisition. When
// the lock's connection dies, (a) another candidate wins the lock, with the next epoch, and (b) the
// former leader can no longer commit: its next fenced transaction is refused as a lost leadership,
// and its Check fails. The session's fields are not read — the lock's backend is found in pg_locks.
// DB-gated.
func TestLeaderSessionFencing(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the fencing test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	key := testdb.LockKey()

	// The store closes with a defer here, so every release below is a defer too: a t.Cleanup would
	// run after the Close it has to unblock.
	s1, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderFileProvider)
	if err != nil || !ok {
		t.Fatalf("s1 must acquire: ok=%v err=%v", ok, err)
	}
	defer s1.Release()
	// Second candidate is excluded while s1 holds the lock.
	if s, ok2, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderFileProvider); err != nil {
		t.Fatalf("TryBecomeLongLivedLeader: %v", err)
	} else if ok2 {
		s.Release()
		t.Fatal("two leaders held the lock simultaneously")
	}
	// A fenced write of the leader commits while it leads.
	if err := s1.RecordBundleAttemptByPath(ctx, "fencing", "none.yaml", "error", "x"); err != nil {
		t.Fatalf("a fenced write of the leader: %v", err)
	}

	// Kill the lock's backend from a pool connection: the advisory lock is released, the work
	// connection is untouched.
	pid, err := lockHolderPID(ctx, st.pool, key)
	if err != nil || pid == 0 {
		t.Fatalf("the lock's backend: pid=%d err=%v", pid, err)
	}
	if _, err := st.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatalf("terminate backend: %v", err)
	}

	// (a) Failover: a new candidate acquires the freed lock and its epoch.
	var s2 *LeaderSession
	for i := 0; i < 100 && s2 == nil; i++ {
		if s, ok2, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderFileProvider); err != nil {
			t.Fatalf("TryBecomeLongLivedLeader: %v", err)
		} else if ok2 {
			s2 = s
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s2 == nil {
		t.Fatal("failover did not occur after the leader's lock connection died")
	}
	defer s2.Release()

	// (b) Fencing: the former leader's next transaction is refused — it cannot commit after losing
	// leadership — and its liveness check fails.
	if err := s1.RecordBundleAttemptByPath(ctx, "fencing", "none.yaml", "error", "x"); !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("the former leader's fenced write answered %v, want ErrLeadershipLost", err)
	}
	if held, _ := s1.Check(ctx); held {
		t.Fatal("former leader still reports holding the lock after its lock connection died")
	}
	if _, lost := s1.Lost(); !lost {
		t.Fatal("the former leader's session does not report itself lost")
	}
	// The successor's fenced write commits.
	if err := s2.RecordBundleAttemptByPath(ctx, "fencing", "none.yaml", "error", "x"); err != nil {
		t.Fatalf("the successor's fenced write: %v", err)
	}
}

// iter-0232 item 30: a test's advisory-lock key can never be a product key. The product's fixed
// keys are the cerbix slots, all under 0x6365726269780000 (top byte 0x63); testdb.LockKey hands out
// keys under testdb.LockKeyNamespace (top byte 0x54), so no key a test draws — nor key+i for the
// families the tests use — is one of them. The file providers' range is proven disjoint from the
// tests' in internal/fileprovider/runtime (TestTheTestLockKeysAreOutsideTheProviderRange).
func TestTheTestLockKeysAreOutsideEveryCerbixSlot(t *testing.T) {
	slots := map[string]int64{
		"scheduler leadership": SchedulerLeaderLockKey, "migrations": MigrateLockKey,
		"gate maintenance": GateMaintenanceLockKey, "audit retention": AuditRetentionMaintenanceLockKey,
		"outbox replay": outboxReplayLockKey,
	}
	for name, k := range slots {
		if k>>16 != SchedulerLeaderLockKey>>16 {
			t.Errorf("%s key %#x is not under the cerbix namespace %#x", name, k, SchedulerLeaderLockKey>>16<<16)
		}
		if testdb.IsLockKey(k) {
			t.Errorf("%s key %#x lies in the tests' namespace %#x", name, k, testdb.LockKeyNamespace)
		}
	}
	if SchedulerLeaderLockKey>>56 == testdb.LockKeyNamespace>>56 {
		t.Fatalf("the cerbix namespace and the tests' share their top byte %#x", SchedulerLeaderLockKey>>56)
	}
	seen := map[int64]bool{}
	for i := 0; i < 1000; i++ {
		k := testdb.LockKey()
		for _, family := range []int64{k, k + 1, k + 0xFFFF} {
			if !testdb.IsLockKey(family) || family>>16 == SchedulerLeaderLockKey>>16 {
				t.Fatalf("test key %#x (from %#x) is outside the tests' namespace or inside the cerbix one", family, k)
			}
		}
		if seen[k] {
			t.Fatalf("testdb.LockKey handed out %#x twice in %d calls", k, i+1)
		}
		seen[k] = true
	}
}
