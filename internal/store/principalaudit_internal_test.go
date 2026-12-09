package store

import (
	"context"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 6, items 13 and 14 (round 5's open defects 2 and 3): a principal's act on a
// service names the principal in every audit row it writes — the row of the act itself, and the
// incident.status row of the service's auto-incident the act resolves (FR-026 §2: an unaudited
// principal write is a defect).

// auditLine is one audit row as these tests compare it.
type auditLine struct {
	actor    string
	viaToken bool
	target   string
}

// auditLinesOf reads every audit row of one action, oldest first.
func auditLinesOf(t *testing.T, st *Store, ctx context.Context, action string) []auditLine {
	t.Helper()
	rows, err := st.pool.Query(ctx, `
		SELECT coalesce(actor_user_id::text, ''), via_token, target
		  FROM audit_logs WHERE action = $1 ORDER BY created_at, id`, action)
	if err != nil {
		t.Fatalf("read %s audit rows: %v", action, err)
	}
	defer rows.Close()
	var out []auditLine
	for rows.Next() {
		var l auditLine
		if err := rows.Scan(&l.actor, &l.viaToken, &l.target); err != nil {
			t.Fatalf("scan %s audit row: %v", action, err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %s audit rows: %v", action, err)
	}
	return out
}

// sessionActor is a session user of the store under test, as the API builds one.
func sessionActor(t *testing.T, st *Store, ctx context.Context) AuditActor {
	t.Helper()
	u, err := st.CreateLocalUser(ctx, "operator-r6@example.com", "Operator", "x", false)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return AuditActor{ActorUserID: u.ID, Label: u.Email}
}

// wantOneAuditLine asserts that exactly one row of the action was written, and that it is want.
func wantOneAuditLine(t *testing.T, st *Store, ctx context.Context, action string, want auditLine) {
	t.Helper()
	got := auditLinesOf(t, st, ctx, action)
	if len(got) != 1 || got[0] != want {
		t.Fatalf("%s audit rows = %+v, want exactly [%+v]", action, got, want)
	}
}

// Item 13: disowning a service, a policy that no longer pages the announced state, and deleting the
// service each resolve the service's open auto-incident; the resolve is the principal's act and its
// incident.status row names the principal — a session user by id, a token by via_token and its label.
func TestAPrincipalsServiceEditAuditsTheIncidentItResolves(t *testing.T) {
	token := AuditActor{ViaToken: true, Label: "token:r6-deployer"}
	cases := []struct {
		name  string
		token bool
		act   func(st *Store, ctx context.Context, f armFixture, actor AuditActor) error
	}{
		{"paging ownership off", false, func(st *Store, ctx context.Context, f armFixture, actor AuditActor) error {
			off := false
			_, err := st.UpdateServiceAlertPolicy(ctx, f.projectID, f.serviceID,
				ServiceAlertPolicyPatch{OwnsPaging: &off}, actor)
			return err
		}},
		{"a policy that no longer pages the state", false, func(st *Store, ctx context.Context, f armFixture, actor AuditActor) error {
			_, err := st.UpdateServiceAlertPolicy(ctx, f.projectID, f.serviceID,
				FullServiceAlertPolicyPatch(pagingPolicy(domain.ServiceAlertDegraded)), actor)
			return err
		}},
		{"the service deleted", false, func(st *Store, ctx context.Context, f armFixture, actor AuditActor) error {
			return st.DeleteService(ctx, f.projectID, f.serviceID, actor)
		}},
		{"the service deleted by a token", true, func(st *Store, ctx context.Context, f armFixture, actor AuditActor) error {
			return st.DeleteService(ctx, f.projectID, f.serviceID, actor)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx := serviceSchemaStore(t)
			f := armedService(t, st, ctx)
			actor := sessionActor(t, st, ctx)
			if tc.token {
				actor = token
			}
			inc := openLiveOccurrence(t, st, ctx, f)
			if err := tc.act(st, ctx, f, actor); err != nil {
				t.Fatalf("act: %v", err)
			}
			var status string
			if err := st.pool.QueryRow(ctx, `SELECT status FROM incidents WHERE id = $1`, inc.ID).Scan(&status); err != nil {
				t.Fatalf("reread incident: %v", err)
			}
			if status != string(domain.IncidentResolved) {
				t.Fatalf("incident is %q after the act; the fixture did not reach the resolve", status)
			}
			wantOneAuditLine(t, st, ctx, string(IncidentAuditStatus), auditLine{
				actor: actor.ActorUserID, viaToken: actor.ViaToken,
				target: IncidentStatusTarget(actor, inc.ID, inc.Status, domain.IncidentResolved),
			})
		})
	}
}

// Item 13, the other side: the evaluator's own resolve is a machine's and writes no audit row, and a
// burn close resolves nothing and audits no incident.
func TestTheMachinesResolveAndABurnCloseWriteNoIncidentAudit(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := armedService(t, st, ctx)
	openLiveOccurrence(t, st, ctx, f)
	openBurnOccurrence(t, st, ctx, f)
	if err := st.SetServiceBurnAlerting(ctx, f.projectID, f.serviceID, "30d", false, nil, AlertActor{}); err != nil {
		t.Fatalf("disable burn: %v", err)
	}
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if resolved, err := st.ResolveServiceIncidentTx(ctx, tx, f.serviceID, "recovered"); err != nil || !resolved {
		t.Fatalf("machine resolve: %v (resolved=%v)", err, resolved)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := auditLinesOf(t, st, ctx, string(IncidentAuditStatus)); len(got) != 0 {
		t.Fatalf("incident.status rows = %+v, want none: neither a burn close nor the evaluator is a principal", got)
	}
}

// Item 14: every audit row a principal's service act writes names the principal. Each act runs on a
// store of its own, so each action's rows are that act's alone.
func TestEveryPrincipalServiceActNamesItsActor(t *testing.T) {
	const rawRetention = 30 * 24 * time.Hour
	t.Run("service.deleted", func(t *testing.T) {
		st, ctx := declStore(t)
		f := adoptedService(t, st, ctx)
		actor := sessionActor(t, st, ctx)
		if err := st.DeleteService(ctx, f.projectID, f.serviceID, actor); err != nil {
			t.Fatalf("delete service: %v", err)
		}
		wantOneAuditLine(t, st, ctx, "service.deleted", auditLine{actor: actor.ActorUserID, target: "service=" + f.serviceID})
	})
	t.Run("service.deleted by a token", func(t *testing.T) {
		st, ctx := declStore(t)
		f := adoptedService(t, st, ctx)
		actor := AuditActor{ViaToken: true, Label: "token:r6-deployer"}
		if err := st.DeleteService(ctx, f.projectID, f.serviceID, actor); err != nil {
			t.Fatalf("delete service: %v", err)
		}
		wantOneAuditLine(t, st, ctx, "service.deleted", auditLine{viaToken: true, target: "service=" + f.serviceID})
	})
	t.Run("service.declaration_put", func(t *testing.T) {
		st, ctx := declStore(t)
		f := adoptedService(t, st, ctx)
		actor := sessionActor(t, st, ctx)
		before := len(auditLinesOf(t, st, ctx, "service.declaration_put"))
		rev, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
			Monitors: []string{f.http}, SLI: []string{f.http},
		}, 1, DeclarationOptions{CreatedBy: actor.Label}, actor)
		if err != nil {
			t.Fatalf("declare: %v", err)
		}
		got := auditLinesOf(t, st, ctx, "service.declaration_put")
		want := auditLine{actor: actor.ActorUserID,
			target: "service=" + f.serviceID + " revision=2 by=" + actor.Label}
		if rev.Revision != 2 || len(got) != before+1 || got[len(got)-1] != want {
			t.Fatalf("revision %d, declaration rows %+v, want one more ending in %+v", rev.Revision, got, want)
		}
	})
	t.Run("maintenance.window_archived", func(t *testing.T) {
		st, ctx := declStore(t)
		f := adoptedService(t, st, ctx)
		actor := sessionActor(t, st, ctx)
		starts := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Minute)
		w, err := st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{
			ProjectID: f.projectID, MonitorID: f.http,
			StartsAt: starts, EndsAt: starts.Add(time.Hour), Reason: "archived by a person",
		}, "", rawRetention, actor)
		if err != nil {
			t.Fatalf("create window: %v", err)
		}
		if err := st.ArchiveMaintenanceWindow(ctx, f.projectID, w.ID, actor); err != nil {
			t.Fatalf("archive: %v", err)
		}
		wantOneAuditLine(t, st, ctx, "maintenance.window_archived", auditLine{actor: actor.ActorUserID, target: "window=" + w.ID})
	})
	t.Run("service.maintenance_mutated by a create", func(t *testing.T) {
		st, ctx := declStore(t)
		f, base := sealedService(t, st, ctx)
		actor := sessionActor(t, st, ctx)
		p, err := st.PreviewMaintenanceMutation(ctx, f.projectID, f.http, base, base.Add(5*time.Minute), rawRetention, "op")
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if _, err := st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{
			ProjectID: f.projectID, MonitorID: f.http,
			StartsAt: base, EndsAt: base.Add(5 * time.Minute), Reason: "retroactive",
		}, p.ID, rawRetention, actor); err != nil {
			t.Fatalf("confirm: %v", err)
		}
		got := auditLinesOf(t, st, ctx, "service.maintenance_mutated")
		if len(got) != 1 || got[0].actor != actor.ActorUserID || got[0].viaToken {
			t.Fatalf("maintenance mutation rows = %+v, want one naming %s", got, actor.ActorUserID)
		}
	})
	t.Run("service.maintenance_mutated by an annul", func(t *testing.T) {
		st, ctx := declStore(t)
		f, base := sealedService(t, st, ctx)
		actor := AuditActor{ViaToken: true, Label: "token:r6-deployer"}
		w, err := st.createMaintenanceWindowUnchecked(ctx, domain.MaintenanceWindow{
			ProjectID: f.projectID, MonitorID: f.http,
			StartsAt: base, EndsAt: base.Add(2 * time.Minute), Reason: "mistake",
		})
		if err != nil {
			t.Fatalf("seed window: %v", err)
		}
		p, err := st.PreviewMutationOf(ctx, f.projectID, f.http, w.ID, MutationAnnul, base, base.Add(2*time.Minute), rawRetention, "op")
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if err := st.AnnulMaintenanceWindow(ctx, f.projectID, w.ID, p.ID, rawRetention, actor); err != nil {
			t.Fatalf("annul: %v", err)
		}
		got := auditLinesOf(t, st, ctx, "service.maintenance_mutated")
		if len(got) != 1 || got[0].actor != "" || !got[0].viaToken {
			t.Fatalf("maintenance mutation rows = %+v, want one by the token (no user, via_token)", got)
		}
	})
	t.Run("service.member_retired", func(t *testing.T) {
		st, ctx := declStore(t)
		f := adoptedService(t, st, ctx)
		actor := sessionActor(t, st, ctx)
		if err := st.DeleteMonitorByPrincipal(ctx, f.redis, actor); err != nil {
			t.Fatalf("delete monitor: %v", err)
		}
		wantOneAuditLine(t, st, ctx, "service.member_retired", auditLine{actor: actor.ActorUserID,
			target: "service=" + f.serviceID + " monitor=" + f.redis})
	})
}
