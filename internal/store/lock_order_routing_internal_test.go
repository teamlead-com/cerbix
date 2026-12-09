package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 8, step 3 (P2-3): a deletion of an escalation policy or an on-call rotation takes the
// monitors and the services its SET NULL writes before the policy or the rotation (lock_order.go, "Rows
// of escalation policies and on-call rotations"). A row that comes to name the policy after those
// passes and before the policy's lock — its writer commits in between — is not in them. The deletion
// takes such a row again under the policy's lock, NOWAIT: a transaction that holds it may be about to
// key-share the policy (a push result's second write of its monitor does), and a deletion that waited
// for the row while holding the policy closed a cycle with it. Held, the attempt rolls back and the
// deletion runs again, now waiting for the row before the policy.
//
// The interleaving is forced. H1 holds the policy FOR NO KEY UPDATE, which the deletion's FOR UPDATE
// waits for and a foreign key's FOR KEY SHARE does not: the deletion has passed over the rows and waits
// at the policy. A writer then commits a row that names the policy — a monitor's policy attached, a
// service created with the rotation as its owner — and H2 takes that row FOR UPDATE. H1 lets go. Once
// the deletion waits for H2, H2 key-shares the policy, as a push result's second write would, and
// commits. Waiting in the cascade with the policy held, the deletion closed a cycle here (40P01).
func TestARoutingDeletionTakesARowNamingItMeanwhileWithoutWaiting(t *testing.T) {
	type routing struct {
		table  string // the policy's or the rotation's table
		column string // the referencing row's column
		row    string // the referencing row's table
	}
	for _, c := range []struct {
		name string
		routing
		// refer makes a row of the project name the policy or the rotation, committed; it returns its id.
		refer  func(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant, routingID string) string
		delete func(st *Store, ctx context.Context, id string) error
	}{
		{"escalation policy", routing{"escalation_policies", "escalation_policy_id", "monitors"},
			func(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant, policyID string) string {
				t.Helper()
				m := newLockOrderMonitor(t, st, ctx, lt.project, "attached")
				m.EscalationPolicyID = policyID
				if _, err := st.UpdateMonitorByPrincipal(ctx, m, lt.actor, false, nil); err != nil {
					t.Fatalf("attach the policy: %v", err)
				}
				return m.ID
			},
			func(st *Store, ctx context.Context, id string) error { return st.DeleteEscalationPolicy(ctx, id) }},
		{"on-call rotation", routing{"oncall_schedules", "oncall_schedule_id", "services"},
			func(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant, rotationID string) string {
				t.Helper()
				svc, err := st.CreateService(ctx, domain.Service{ProjectID: lt.project, Slug: "owned", Name: "owned",
					OncallScheduleID: rotationID})
				if err != nil {
					t.Fatalf("create the service: %v", err)
				}
				return svc.ID
			},
			func(st *Store, ctx context.Context, id string) error { return st.DeleteOnCallSchedule(ctx, id) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: lt.project, Type: domain.ChannelWebhook,
				Name: "ops", Config: map[string]string{"url": "https://hook.example/ops"}, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			var routingID string
			if c.table == "escalation_policies" {
				p, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: lt.project, Name: "ladder",
					Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
				if err != nil {
					t.Fatal(err)
				}
				routingID = p.ID
			} else {
				r, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{ProjectID: lt.project, Name: "rota", ShiftSeconds: 3600,
					AnchorAt: time.Now().UTC().Truncate(time.Hour), Participants: []string{ch.ID}})
				if err != nil {
					t.Fatal(err)
				}
				routingID = r.ID
			}
			begin := func() (pgxTxHolder, int, func(sql string, args ...any) error) {
				h, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = h.Rollback(context.Background()) })
				var pid int
				if err := h.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					t.Fatal(err)
				}
				return h, pid, func(sql string, args ...any) error { _, err := h.Exec(ctx, sql, args...); return err }
			}
			h1, pid1, exec1 := begin()
			if err := exec1(fmt.Sprintf(`SELECT 1 FROM %s WHERE id = $1 FOR NO KEY UPDATE`, c.table), routingID); err != nil {
				t.Fatal(err)
			}
			attempts := countAttempts(t, st)
			deleted := make(chan error, 1)
			go func() { deleted <- c.delete(st, ctx, routingID) }()
			if ok, err := waitForBlockedBy(st, ctx, pid1, 1, deleted); err != nil || !ok {
				t.Fatalf("the deletion never waited at the %s row (%v): the interleaving was not forced", c.table, err)
			}
			referrer := c.refer(t, st, ctx, lt, routingID)
			h2, pid2, exec2 := begin()
			if err := exec2(fmt.Sprintf(`SELECT 1 FROM %s WHERE id = $1 FOR UPDATE`, c.row), referrer); err != nil {
				t.Fatal(err)
			}
			if err := h1.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := waitForBlockedBy(st, ctx, pid2, 1, deleted); err != nil || !ok {
				t.Fatalf("the deletion never waited for the row that names the %s (%v; it answered %v)", c.table, err, <-deleted)
			}
			// H2 key-shares the policy or the rotation, as a second write of its row would.
			keyShareErr := exec2(fmt.Sprintf(`SELECT 1 FROM %s WHERE id = $1 FOR KEY SHARE`, c.table), routingID)
			if keyShareErr == nil {
				keyShareErr = h2.Rollback(ctx)
			} else {
				_ = h2.Rollback(ctx)
			}
			derr := <-deleted
			assertNoDeadlockRetry(t, attempts)
			if isDeadlock(keyShareErr) || isDeadlock(derr) {
				t.Fatalf("40P01: the row's holder %v; the deletion %v", keyShareErr, derr)
			}
			if keyShareErr != nil || derr != nil {
				t.Fatalf("the row's holder answered %v and the deletion %v, want nil and nil", keyShareErr, derr)
			}
			if n := countRows(t, st, ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE id = $1`, c.table), routingID); n != 0 {
				t.Fatalf("the %s row is still there", c.table)
			}
			if n := countRows(t, st, ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE id = $1 AND %s IS NULL`, c.row, c.column), referrer); n != 1 {
				t.Fatalf("the %s row that named it still does", c.row)
			}
		})
	}
}
