package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Test objects in the database: triggers, their functions, sequences (iter-0232 round 3 item 31).
//
// A trigger a test plants on a shared table — audit_logs, incident_updates, services, the repair
// tables — is seen by every writer of that table on the same database, and its name by every other
// test that plants one. Under a fixed name, a second process running the same test dropped the
// first one's live trigger (`DROP TRIGGER IF EXISTS` before its own CREATE, and again at its
// cleanup), and a trigger that refused every row refused the writes of whatever else ran meanwhile.
// So every test object is named for its process and a random draw (testObjectName), a trigger
// fires only on the rows its WHEN selects — the test's own: its organization, its service, its
// range — and a test drops exactly the objects it created. internal/testdb's
// TestNoTestCreatesAnObjectUnderAFixedName refuses a fixed name in any test of the module.

// testObjectName is prefix, this process's id and a random draw: no other test, run or process meets
// it. It is an identifier as it stands (prefix is lower-case letters, digits and underscores).
func testObjectName(t testing.TB, prefix string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("draw a test object name: %v", err)
	}
	return fmt.Sprintf("%s_%d_%s", prefix, os.Getpid(), hex.EncodeToString(b))
}

// sqlLiteral quotes s as an SQL string literal, for the WHEN of a trigger, which cannot bind.
func sqlLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// plantTrigger creates a row trigger of this test's own on table: a function and a trigger under one
// testObjectName, `timing` (BEFORE INSERT, BEFORE UPDATE, BEFORE DELETE) FOR EACH ROW WHEN (when),
// running body (PL/pgSQL statements) and then returning the row. when selects the test's own rows,
// so the trigger leaves every other writer of the table alone; it is required. The returned drop
// removes the trigger and its function — those, by name, and nothing else — and runs in t.Cleanup
// too, on a context of its own; a second call is a no-op.
func plantTrigger(t testing.TB, st *Store, ctx context.Context, prefix, timing, table, when, body string) (drop func()) {
	t.Helper()
	if strings.TrimSpace(when) == "" {
		t.Fatalf("plantTrigger on %s: a test trigger fires only on the test's own rows — give it a WHEN", table)
	}
	name := testObjectName(t, prefix)
	ret := "NEW"
	if strings.Contains(strings.ToUpper(timing), "DELETE") {
		ret = "OLD"
	}
	fn := pgx.Identifier{name}.Sanitize()
	var once sync.Once
	drop = func() {
		once.Do(func() {
			clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := st.pool.Exec(clean, `DROP TRIGGER IF EXISTS `+fn+` ON `+table+`; DROP FUNCTION IF EXISTS `+fn+`()`); err != nil {
				t.Errorf("drop the test trigger %s: %v", name, err)
			}
		})
	}
	t.Cleanup(drop)
	if _, err := st.pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN `+body+`; RETURN `+ret+`; END $$;
		CREATE TRIGGER `+fn+` `+timing+` ON `+table+` FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatalf("plant the test trigger %s on %s: %v", name, table, err)
	}
	return drop
}

// testSequence creates a sequence of this test's own and returns its name — for a trigger's body,
// which bumps it with nextval — and how often it was bumped: nextval is not rolled back with the
// transaction it ran in, so the count survives a refusal it preceded. Dropped in t.Cleanup.
func testSequence(t testing.TB, st *Store, ctx context.Context, prefix string) (string, func() int64) {
	t.Helper()
	name := testObjectName(t, prefix)
	seq := pgx.Identifier{name}.Sanitize()
	t.Cleanup(func() {
		clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := st.pool.Exec(clean, `DROP SEQUENCE IF EXISTS `+seq); err != nil {
			t.Errorf("drop the test sequence %s: %v", name, err)
		}
	})
	if _, err := st.pool.Exec(ctx, `CREATE SEQUENCE `+seq); err != nil {
		t.Fatalf("create the test sequence %s: %v", name, err)
	}
	// A read is bounded by itself, not by ctx: the loops that read the counter run on
	// sliceLoopContext, past the store's 60 s test context the sequence was made on, and on a loaded
	// host a read on that context ended the test as "context deadline exceeded" although nothing it
	// tests had failed (iter-0232 round 3, the count=200 run under load).
	return name, func() int64 {
		t.Helper()
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var n int64
		if err := st.pool.QueryRow(rctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM `+seq).Scan(&n); err != nil {
			t.Fatalf("read the test sequence %s: %v", name, err)
		}
		return n
	}
}

// iter-0232 round 3 item 31: a planted trigger refuses the test's own rows and no others, and a
// second plant of the same test — what a second process running it does — neither replaces nor
// drops the first one. With the former fixed-name helper both failed: `a writer of another
// organization was refused: ERROR: planted audit failure (SQLSTATE P0001)`, and `after a second
// plant of the same test ended, the first one's trigger is gone: an audit row of its own
// organization was written`.
func TestAPlantedTriggerRefusesOnlyItsOwnRows(t *testing.T) {
	st, ctx := outboxTestStore(t)
	own, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("create organization: %v", err)
	}
	other, err := st.CreateOrganization(ctx, "other", "Other")
	if err != nil {
		t.Fatalf("create organization: %v", err)
	}
	const insert = `INSERT INTO audit_logs (org_id, action, target) VALUES ($1, 'test.write', 'x')`
	refuseFor := func(t testing.TB, orgID string) func() {
		return plantTrigger(t, st, ctx, "test_refuse_audit", "BEFORE INSERT", "audit_logs",
			"NEW.org_id = "+sqlLiteral(orgID)+"::uuid", "RAISE EXCEPTION 'planted audit failure'")
	}
	refuseFor(t, own.ID)

	if _, err := st.pool.Exec(ctx, insert, other.ID); err != nil {
		t.Errorf("a writer of another organization was refused: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO audit_logs (action, target) VALUES ('test.instance', 'x')`); err != nil {
		t.Errorf("a writer of an instance-wide row was refused: %v", err)
	}
	t.Run("a second plant of the same test", func(t *testing.T) {
		refuseFor(t, own.ID)
	})
	if _, err := st.pool.Exec(ctx, insert, own.ID); err == nil || !strings.Contains(err.Error(), "planted audit failure") {
		t.Errorf("after a second plant of the same test ended, an audit row of the test's own organization answered %v, want the planted refusal", err)
	}
	var left int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgrelid = 'audit_logs'::regclass AND tgname LIKE 'test_refuse_audit_%'`).Scan(&left); err != nil {
		t.Fatalf("read pg_trigger: %v", err)
	}
	if left != 1 {
		t.Errorf("%d planted triggers are on audit_logs, want the first plant's alone", left)
	}
}
