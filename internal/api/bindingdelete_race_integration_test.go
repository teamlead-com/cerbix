package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 round 6, item 9 (P1-3), over the REAL store and handlers: a component's create and a
// composite's successor racing the deletion of the monitor or the service they bind. A holder
// transaction locks a status page the deletion must lock (one that shows the monitor, or keeps a
// dormant binding to the service); the DELETE queues behind it, holding the binding, and the writer
// behind the DELETE; the holder lets go. Before, the writer's foreign key met the binding gone after
// its check had seen it: 23503, answered 500. Now the DELETE answers 204 and the writer the route's
// refusal for a binding that does not exist.

type bindingRaceWorld struct {
	d                  *boundsDB
	orgPage, projPage  string
	monitor, composite string
	service            string
}

func newBindingRaceWorld(t *testing.T) bindingRaceWorld {
	t.Helper()
	d := newBoundsDB(t)
	w := bindingRaceWorld{d: d}
	orgPage, err := d.st.CreateStatusPage(d.ctx, domain.StatusPage{OrgID: d.orgID, Slug: "acme-status", Title: "Acme",
		Visibility: domain.VisibilityPublic}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	projPage, err := d.st.CreateStatusPage(d.ctx, domain.StatusPage{OrgID: d.orgID, ProjectID: d.projID, Slug: "prod-status",
		Title: "Prod", Visibility: domain.VisibilityPublic}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	w.orgPage, w.projPage = orgPage.ID, projPage.ID
	w.monitor = d.newMonitor()
	w.composite = d.createdID("create the composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"edge","type":"composite","interval_seconds":60,"config":{"children":`+js(w.monitor)+`,"mode":"all"}}`))
	svc, err := d.st.CreateService(d.ctx, domain.Service{ProjectID: d.projID, Slug: "checkout", Name: "Checkout"})
	if err != nil {
		t.Fatal(err)
	}
	w.service = svc.ID
	return w
}

// showMonitor puts a component of the monitor on pageID: the monitor's deletion locks that page.
func (w bindingRaceWorld) showMonitor(t *testing.T, pageID string) {
	t.Helper()
	if _, err := w.d.st.CreateComponent(w.d.ctx, domain.Component{StatusPageID: pageID, Name: "Shown", MonitorID: w.monitor}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
}

// dormantService leaves a dormant binding to the service on pageID: the service's deletion locks it.
func (w bindingRaceWorld) dormantService(t *testing.T, pageID string) {
	t.Helper()
	c, err := w.d.st.CreateComponent(w.d.ctx, domain.Component{StatusPageID: pageID, Name: "Dormant", ServiceID: w.service}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	target := store.ComponentConversionTarget{Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational}
	plan, err := w.d.st.PreviewComponentConversion(w.d.ctx, w.d.orgID, c.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.st.ConfirmComponentConversion(w.d.ctx, w.d.orgID, c.ID, target, plan.Revision, plan.PageGeneration,
		store.GraphActor{Label: "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
}

// race holds pageID, sends the deletion, then the write, lets go, and returns both answers.
func (w bindingRaceWorld) race(t *testing.T, pageID string, deletion, write func() *httptest.ResponseRecorder) (del, wr *httptest.ResponseRecorder) {
	t.Helper()
	d := w.d
	holder, err := pgx.Connect(d.ctx, d.conn.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close(context.Background()) }()
	tx, err := holder.Begin(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var pid, one int
	if err := tx.QueryRow(d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(d.ctx, `SELECT 1 FROM status_pages WHERE id = $1 FOR UPDATE`, pageID).Scan(&one); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { deleted <- deletion() }()
	waitQueuedBehind(t, d, pid, 1, deleted)
	wrote := make(chan *httptest.ResponseRecorder, 1)
	go func() { wrote <- write() }()
	waitQueuedBehind(t, d, pid, 2, wrote)
	if err := tx.Rollback(d.ctx); err != nil {
		t.Fatal(err)
	}
	return <-deleted, <-wrote
}

func wantRefusal(t *testing.T, label string, rec *httptest.ResponseRecorder, status int, sentence string) {
	t.Helper()
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != status || body["error"] != sentence || len(body) != 1 {
		t.Fatalf("%s = %d %s, want %d {\"error\":%q}", label, rec.Code, rec.Body.String(), status, sentence)
	}
}

func TestComponentCreateAndSuccessorRacingTheBindingsDeleteAreNever500(t *testing.T) {
	t.Run("component of the monitor", func(t *testing.T) {
		w := newBindingRaceWorld(t)
		w.showMonitor(t, w.orgPage)
		del, cr := w.race(t, w.orgPage,
			func() *httptest.ResponseRecorder { return w.d.do(http.MethodDelete, "/api/v1/monitors/"+w.monitor, "") },
			func() *httptest.ResponseRecorder {
				return w.d.do(http.MethodPost, "/api/v1/status-pages/"+w.projPage+"/components",
					`{"name":"API","monitor_id":`+js(w.monitor)+`}`)
			})
		if del.Code != http.StatusNoContent {
			t.Fatalf("DELETE of the monitor = %d %s, want 204", del.Code, del.Body.String())
		}
		wantRefusal(t, "component create after the monitor's DELETE", cr, http.StatusBadRequest, "binding not found")
	})
	t.Run("component of the service", func(t *testing.T) {
		w := newBindingRaceWorld(t)
		w.dormantService(t, w.projPage)
		del, cr := w.race(t, w.projPage,
			func() *httptest.ResponseRecorder {
				return w.d.do(http.MethodDelete, "/api/v1/projects/"+w.d.projID+"/services/"+w.service, "")
			},
			func() *httptest.ResponseRecorder {
				return w.d.do(http.MethodPost, "/api/v1/status-pages/"+w.orgPage+"/components",
					`{"name":"Checkout","service_id":`+js(w.service)+`}`)
			})
		if del.Code != http.StatusNoContent {
			t.Fatalf("DELETE of the service = %d %s, want 204", del.Code, del.Body.String())
		}
		wantRefusal(t, "component create after the service's DELETE", cr, http.StatusBadRequest, "binding not found")
	})
	t.Run("successor", func(t *testing.T) {
		w := newBindingRaceWorld(t)
		w.dormantService(t, w.projPage)
		del, su := w.race(t, w.projPage,
			func() *httptest.ResponseRecorder {
				return w.d.do(http.MethodDelete, "/api/v1/projects/"+w.d.projID+"/services/"+w.service, "")
			},
			func() *httptest.ResponseRecorder {
				return w.d.do(http.MethodPut, "/api/v1/monitors/"+w.composite+"/successor", `{"service_id":`+js(w.service)+`}`)
			})
		if del.Code != http.StatusNoContent {
			t.Fatalf("DELETE of the service = %d %s, want 204", del.Code, del.Body.String())
		}
		wantRefusal(t, "successor after the service's DELETE", su, http.StatusBadRequest,
			"successor must be a service in the same project")
	})
}
