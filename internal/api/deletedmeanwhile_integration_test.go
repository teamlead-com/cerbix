package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 round 6, item 10, over the REAL store: the row a request names is deleted after its
// handler checked it and before its store door wrote. The deletion is injected right before the door
// runs — the window the store's race tests force inside the door itself
// (internal/store, TestDoorsRacingTheirReferencesDeletionAnswerTheirRefusal). Each used to be a 500;
// each is now the answer the handler's own check gives a row it does not find.

// goneBeforeStore is the real store with a deletion injected before one door.
type goneBeforeStore struct {
	*store.Store
	before func()
}

func (s *goneBeforeStore) run() {
	if s.before != nil {
		f := s.before
		s.before = nil
		f()
	}
}

func (s *goneBeforeStore) UpsertMonitorSLATarget(ctx context.Context, monitorID, window string, objective float64, burnAlert bool,
	rules []domain.BurnRule) (domain.SLATarget, error) {
	s.run()
	return s.Store.UpsertMonitorSLATarget(ctx, monitorID, window, objective, burnAlert, rules)
}

func (s *goneBeforeStore) CreateIncidentByPrincipal(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource,
	openingBody, author string, actor store.AuditActor) (domain.Incident, error) {
	s.run()
	return s.Store.CreateIncidentByPrincipal(ctx, inc, basis, openingBody, author, actor)
}

func (s *goneBeforeStore) CreateMonitorWithLinksByPrincipal(ctx context.Context, m domain.Monitor, links store.MonitorLinks,
	actor store.AuditActor) (domain.Monitor, error) {
	s.run()
	return s.Store.CreateMonitorWithLinksByPrincipal(ctx, m, links, actor)
}

func (s *goneBeforeStore) UpdateMonitorByPrincipal(ctx context.Context, m domain.Monitor, actor store.AuditActor,
	configSubmitted bool, dependsOn *[]string) (domain.Monitor, error) {
	s.run()
	return s.Store.UpdateMonitorByPrincipal(ctx, m, actor, configSubmitted, dependsOn)
}

func TestARowDeletedBetweenTheCheckAndTheWriteIsNever500(t *testing.T) {
	d := newBoundsDB(t)
	gs := &goneBeforeStore{Store: d.st}
	h := quietHandler(gs).Router()
	deleteMonitor := func(id string) func() {
		return func() {
			if _, err := d.conn.Exec(d.ctx, `DELETE FROM monitors WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	policy := func(name string) string {
		ch, err := d.st.CreateNotificationChannel(d.ctx, domain.NotificationChannel{ProjectID: d.projID, Type: domain.ChannelSlack,
			Name: name, Config: map[string]string{"url": "https://hooks.example/" + name}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		p, err := d.st.CreateEscalationPolicy(d.ctx, domain.EscalationPolicy{ProjectID: d.projID, Name: name,
			Steps: []domain.EscalationStep{{Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	deletePolicy := func(id string) func() {
		return func() {
			if err := d.st.DeleteEscalationPolicy(d.ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("SLA target", func(t *testing.T) {
		mon := d.newMonitor()
		gs.before = deleteMonitor(mon)
		wantRefusal(t, "SLA target of a monitor deleted meanwhile",
			do(h, d.admin, http.MethodPut, "/api/v1/monitors/"+mon+"/sla-target", `{"objective":99.9,"window":"30d"}`),
			http.StatusNotFound, "not found")
	})
	t.Run("incident", func(t *testing.T) {
		mon := d.newMonitor()
		gs.before = deleteMonitor(mon)
		wantRefusal(t, "incident on a monitor deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/projects/"+d.projID+"/incidents", `{"title":"slow","monitor_id":`+js(mon)+`}`),
			http.StatusBadRequest, "monitor is not in this project")
	})
	t.Run("incident in a project deleted meanwhile", func(t *testing.T) {
		proj, err := d.st.CreateProject(d.ctx, d.orgID, "doomed", "Doomed")
		if err != nil {
			t.Fatal(err)
		}
		gs.before = func() {
			if _, err := d.conn.Exec(d.ctx, `DELETE FROM projects WHERE id = $1`, proj.ID); err != nil {
				t.Fatal(err)
			}
		}
		wantRefusal(t, "incident in a project deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/projects/"+proj.ID+"/incidents", `{"title":"slow"}`),
			http.StatusNotFound, "not found")
	})
	t.Run("monitor edit", func(t *testing.T) {
		mon := d.newMonitor()
		gs.before = deleteMonitor(mon)
		wantRefusal(t, "edit of a monitor deleted meanwhile",
			do(h, d.admin, http.MethodPatch, "/api/v1/monitors/"+mon, `{"name":"renamed"}`),
			http.StatusNotFound, "not found")
	})
	t.Run("monitor create on a policy", func(t *testing.T) {
		p := policy("duty-create")
		gs.before = deletePolicy(p)
		wantRefusal(t, "monitor created on a policy deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
				`{"name":"api","type":"http","target":"https://example.com/health","escalation_policy_id":`+js(p)+`}`),
			http.StatusBadRequest, "escalation policy "+p+" is not in this project")
	})
	t.Run("monitor edit onto a policy", func(t *testing.T) {
		mon := d.newMonitor()
		p := policy("duty-edit")
		gs.before = deletePolicy(p)
		wantRefusal(t, "monitor edited onto a policy deleted meanwhile",
			do(h, d.admin, http.MethodPatch, "/api/v1/monitors/"+mon, `{"escalation_policy_id":`+js(p)+`}`),
			http.StatusBadRequest, "escalation policy "+p+" is not in this project")
	})
}

// The sweep: a service declaration naming a monitor that is not one of the project's was refused only
// by the member references' deferred foreign key at its commit — a 500 with no race at all.
func TestADeclarationNamingAMonitorNotInTheProjectIs400(t *testing.T) {
	d := newBoundsDB(t)
	svc, err := d.st.CreateService(d.ctx, domain.Service{ProjectID: d.projID, Slug: "checkout", Name: "Checkout"})
	if err != nil {
		t.Fatal(err)
	}
	mon := d.newMonitor()
	const never = "6f1c1b8e-0d7a-4f7e-9c55-3c1f6a2b9d10"
	for _, body := range []string{
		`{"expected_revision":0,"monitors":[` + js(mon) + `,"` + never + `"]}`,
		`{"expected_revision":0,"monitors":[` + js(mon) + `,"` + never + `"],"sli":["` + never + `"]}`,
	} {
		wantRefusal(t, "declaration naming a monitor that does not exist",
			d.do(http.MethodPut, "/api/v1/projects/"+d.projID+"/services/"+svc.ID+"/declaration", body),
			http.StatusBadRequest, "monitor_not_in_project")
	}
}

func (s *goneBeforeStore) CreateMaintenanceWindowChecked(ctx context.Context, w domain.MaintenanceWindow, previewID string,
	rawRetention time.Duration, actor store.AuditActor) (domain.MaintenanceWindow, error) {
	s.run()
	return s.Store.CreateMaintenanceWindowChecked(ctx, w, previewID, rawRetention, actor)
}

func (s *goneBeforeStore) CreateApiToken(ctx context.Context, t domain.ApiToken, hash string, actor store.AuditActor) (domain.ApiToken, error) {
	s.run()
	return s.Store.CreateApiToken(ctx, t, hash, actor)
}

func (s *goneBeforeStore) CreateWebhook(ctx context.Context, hook domain.Webhook, actor store.AuditActor) (domain.Webhook, error) {
	s.run()
	return s.Store.CreateWebhook(ctx, hook, actor)
}

// iter-0232 round 7, step 9 (review finding P1-3): three creating doors whose handler checked the
// project or the monitor with a read of its own. The row is deleted right before the store door; each
// answers what its handler's own check answers a row it does not find, and writes nothing.
func TestACreationWhoseProjectOrMonitorIsDeletedMeanwhileIsNever500(t *testing.T) {
	d := newBoundsDB(t)
	gs := &goneBeforeStore{Store: d.st}
	h := quietHandler(gs).Router()
	doomed := func(t *testing.T, slug string) (string, func()) {
		t.Helper()
		proj, err := d.st.CreateProject(d.ctx, d.orgID, slug, "Doomed "+slug)
		if err != nil {
			t.Fatal(err)
		}
		return proj.ID, func() {
			if _, err := d.conn.Exec(d.ctx, `DELETE FROM projects WHERE id = $1`, proj.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	none := func(t *testing.T, label, query string, args ...any) {
		t.Helper()
		var n int
		if err := d.conn.QueryRow(d.ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s: %d rows written, want none", label, n)
		}
	}
	const window = `"starts_at":"2099-01-01T00:00:00Z","ends_at":"2099-01-01T01:00:00Z","reason":"upgrade"`

	t.Run("maintenance window of a monitor deleted meanwhile", func(t *testing.T) {
		mon := d.newMonitor()
		gs.before = func() {
			if _, err := d.conn.Exec(d.ctx, `DELETE FROM monitors WHERE id = $1`, mon); err != nil {
				t.Fatal(err)
			}
		}
		wantRefusal(t, "maintenance window of a monitor deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/projects/"+d.projID+"/maintenance", `{"monitor_id":`+js(mon)+`,`+window+`}`),
			http.StatusBadRequest, "monitor does not belong to this project")
		none(t, "maintenance window", `SELECT count(*) FROM maintenance_windows WHERE project_id = $1`, d.projID)
	})
	t.Run("maintenance window in a project deleted meanwhile", func(t *testing.T) {
		proj, del := doomed(t, "doomed-maint")
		gs.before = del
		wantRefusal(t, "maintenance window in a project deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/projects/"+proj+"/maintenance", `{`+window+`}`),
			http.StatusNotFound, "not found")
		none(t, "maintenance window", `SELECT count(*) FROM maintenance_windows WHERE project_id = $1`, proj)
	})
	t.Run("API token of a project deleted meanwhile", func(t *testing.T) {
		proj, del := doomed(t, "doomed-token")
		gs.before = del
		wantRefusal(t, "API token of a project deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/organizations/"+d.orgID+"/tokens",
				`{"name":"ci","role":"viewer","project_id":`+js(proj)+`}`),
			http.StatusBadRequest, "project is not in this organization")
		none(t, "API token", `SELECT count(*) FROM api_tokens WHERE org_id = $1`, d.orgID)
		none(t, "audit row", `SELECT count(*) FROM audit_logs WHERE action = 'token.create'`)
	})
	t.Run("webhook of a project deleted meanwhile", func(t *testing.T) {
		proj, del := doomed(t, "doomed-hook")
		gs.before = del
		wantRefusal(t, "webhook of a project deleted meanwhile",
			do(h, d.admin, http.MethodPost, "/api/v1/organizations/"+d.orgID+"/webhooks",
				`{"url":"https://hooks.example.com/in","project_id":`+js(proj)+`}`),
			http.StatusBadRequest, "project is not in this organization")
		none(t, "webhook", `SELECT count(*) FROM webhooks WHERE org_id = $1`, d.orgID)
		none(t, "audit row", `SELECT count(*) FROM audit_logs WHERE action = 'webhook.create'`)
	})
}
