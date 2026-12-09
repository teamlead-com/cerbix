package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

func TestPublicRenderEnriched(t *testing.T) {
	fs := seededStore()
	now := time.Now()
	resolved := now.Add(-24 * time.Hour)
	// A resolved incident (with timeline + postmortem) and an upcoming maintenance
	// in the component's project (p1).
	fs.incidents["incR"] = domain.Incident{ID: "incR", ProjectID: "p1", Title: "past blip", Status: domain.IncidentResolved, Impact: domain.ImpactMinor, Source: domain.SourceManual, ResolvedAt: &resolved}
	fs.incUpdates["incR"] = []domain.IncidentUpdate{
		{ID: "iuR1", IncidentID: "incR", Status: domain.IncidentInvestigating, Body: "looking into it", Author: "op-uuid"},
		{ID: "iuR2", IncidentID: "incR", Status: domain.IncidentResolved, Body: "fixed", Author: "op-uuid"},
	}
	fs.postmortems["incR"] = domain.Postmortem{ID: "pmR", IncidentID: "incR", Body: "## Summary\nroot cause was X", Author: "op"}
	fs.maintenance["mw1"] = domain.MaintenanceWindow{ID: "mw1", ProjectID: "p1", Reason: "db upgrade", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)}
	h := newPublicHandler(fs)

	rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/acme-status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200", rec.Code)
	}
	var render struct {
		Components []struct {
			Daily []struct {
				Day string `json:"day"`
			} `json:"daily"`
		} `json:"components"`
		ActiveIncidents []struct {
			ID      string `json:"id"`
			Updates []struct {
				ID string `json:"id"`
			} `json:"updates"`
		} `json:"active_incidents"`
		RecentIncidents []struct {
			ID      string `json:"id"`
			Updates []struct {
				ID         string `json:"id"`
				IncidentID string `json:"incident_id"`
				Author     string `json:"author"`
			} `json:"updates"`
			Postmortem *struct {
				ID         string `json:"id"`
				IncidentID string `json:"incident_id"`
				Body       string `json:"body"`
				Author     string `json:"author"`
			} `json:"postmortem"`
		} `json:"recent_incidents"`
		Maintenance []struct {
			ID string `json:"id"`
		} `json:"maintenance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &render); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Monitor-backed component carries a per-day strip.
	if len(render.Components) != 1 || len(render.Components[0].Daily) == 0 {
		t.Fatalf("component daily = %+v, want non-empty", render.Components)
	}
	// inc1 is active; incR is resolved history; mw1 is upcoming maintenance.
	if len(render.ActiveIncidents) != 1 {
		t.Fatalf("active incidents = %d, want 1", len(render.ActiveIncidents))
	}
	// The active incident carries its timeline (inc1 is seeded with one update).
	if len(render.ActiveIncidents[0].Updates) != 1 {
		t.Fatalf("active incident updates = %d, want 1", len(render.ActiveIncidents[0].Updates))
	}
	if len(render.RecentIncidents) != 1 || render.RecentIncidents[0].ID != "incR" {
		t.Fatalf("recent incidents = %+v, want [incR]", render.RecentIncidents)
	}
	// The past incident carries its timeline and published postmortem.
	if got := render.RecentIncidents[0]; len(got.Updates) != 2 {
		t.Fatalf("recent incident updates = %d, want 2", len(got.Updates))
	}
	if pm := render.RecentIncidents[0].Postmortem; pm == nil || pm.Body == "" {
		t.Fatalf("recent incident should carry its postmortem, got %+v", pm)
	}
	// Public redaction: timeline updates + postmortem must NOT leak internal ids or the
	// author (a user UUID) — only body/status/timestamps are public.
	for _, u := range render.RecentIncidents[0].Updates {
		if u.ID != "" || u.IncidentID != "" || u.Author != "" {
			t.Fatalf("public update leaked internal fields: %+v", u)
		}
	}
	if pm := render.RecentIncidents[0].Postmortem; pm.ID != "" || pm.IncidentID != "" || pm.Author != "" {
		t.Fatalf("public postmortem leaked internal fields: %+v", pm)
	}
	if len(render.Maintenance) != 1 || render.Maintenance[0].ID != "mw1" {
		t.Fatalf("maintenance = %+v, want [mw1]", render.Maintenance)
	}
}

// TestPublicRenderRedactsInternalIDs proves the public (unauthenticated) status-page
// render strips internal identifiers and the ack actor from incidents/maintenance,
// while the authenticated preview keeps them.
func TestPublicRenderRedactsInternalIDs(t *testing.T) {
	fs := seededStore()
	// Give the seeded active incident (inc1, p1) sensitive internal fields.
	inc := fs.incidents["inc1"]
	inc.MonitorID = "mon1"
	inc.ExternalKey = "am-fp-SENTINEL"
	inc.AcknowledgedBy = "u1"
	inc.AcknowledgedByName = "Operator Sentinel"
	inc.Source = domain.SourceAuto
	fs.incidents["inc1"] = inc
	fs.incUpdates["inc1"] = []domain.IncidentUpdate{{
		ID: "update-SENTINEL", IncidentID: "inc1", Status: domain.IncidentInvestigating,
		Body: "public update", Author: "author-SENTINEL",
	}}
	resolved := time.Now().Add(-time.Hour)
	fs.incidents["inc-resolved"] = domain.Incident{
		ID: "inc-resolved", ProjectID: "p1", MonitorID: "mon1", Title: "resolved",
		Status: domain.IncidentResolved, Impact: domain.ImpactMinor, Source: domain.SourceAuto,
		ResolvedAt: &resolved,
	}
	fs.postmortems["inc-resolved"] = domain.Postmortem{
		ID: "postmortem-SENTINEL", IncidentID: "inc-resolved", Body: "public analysis",
		Author: "postmortem-author-SENTINEL", PublishedAt: resolved,
	}

	// Public render: the external key must not appear anywhere, and the incident's
	// internal ids / ack actor must be blanked.
	pub := newPublicHandler(fs)
	rec := do(pub, outsider, http.MethodGet, "/api/v1/public/status-pages/acme-status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "am-fp-SENTINEL") {
		t.Fatalf("public render leaked external_key: %s", rec.Body.String())
	}
	var pubRender struct {
		ActiveIncidents []struct {
			ID                 string `json:"id"`
			ProjectID          string `json:"project_id"`
			MonitorID          string `json:"monitor_id"`
			ServiceID          string `json:"service_id"`
			ExternalKey        string `json:"external_key"`
			AcknowledgedBy     string `json:"acknowledged_by"`
			AcknowledgedByName string `json:"acknowledged_by_name"`
			Updates            []struct {
				ID         string `json:"id"`
				IncidentID string `json:"incident_id"`
				Author     string `json:"author"`
			} `json:"updates"`
		} `json:"active_incidents"`
		RecentIncidents []struct {
			Postmortem *struct {
				ID         string `json:"id"`
				IncidentID string `json:"incident_id"`
				Author     string `json:"author"`
			} `json:"postmortem"`
		} `json:"recent_incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pubRender); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(pubRender.ActiveIncidents) != 1 {
		t.Fatalf("active incidents = %d, want 1", len(pubRender.ActiveIncidents))
	}
	got := pubRender.ActiveIncidents[0]
	if got.ProjectID != "" || got.MonitorID != "" || got.ServiceID != "" || got.ExternalKey != "" ||
		got.AcknowledgedBy != "" || got.AcknowledgedByName != "" {
		t.Fatalf("public incident leaked internal fields: %+v", got)
	}
	if len(got.Updates) != 1 || got.Updates[0].ID != "" || got.Updates[0].IncidentID != "" || got.Updates[0].Author != "" {
		t.Fatalf("public update leaked internal fields: %+v", got.Updates)
	}
	if len(pubRender.RecentIncidents) != 1 || pubRender.RecentIncidents[0].Postmortem == nil {
		t.Fatalf("public resolved incident lost its postmortem: %+v", pubRender.RecentIncidents)
	}
	pm := pubRender.RecentIncidents[0].Postmortem
	if pm.ID != "" || pm.IncidentID != "" || pm.Author != "" {
		t.Fatalf("public postmortem leaked internal fields: %+v", pm)
	}
	for _, sentinel := range []string{
		"am-fp-SENTINEL", "Operator Sentinel", "update-SENTINEL", "author-SENTINEL",
		"postmortem-SENTINEL", "postmortem-author-SENTINEL",
	} {
		if strings.Contains(rec.Body.String(), sentinel) {
			t.Fatalf("public render leaked %q: %s", sentinel, rec.Body.String())
		}
	}

	// Authenticated preview keeps the detail (operators may need it).
	authed := newHandler(fs)
	arec := do(authed, o1Admin, http.MethodGet, "/api/v1/status-pages/sp1/render", "")
	if arec.Code != http.StatusOK {
		t.Fatalf("authed render = %d, want 200 (%s)", arec.Code, arec.Body.String())
	}
	if !strings.Contains(arec.Body.String(), "am-fp-SENTINEL") {
		t.Fatalf("authed render should retain external_key, got %s", arec.Body.String())
	}
}

func TestStatusPageRenderProjectsAffectedComponentsPageLocally(t *testing.T) {
	fs := seededStore()
	inc := fs.incidents["inc1"]
	inc.MonitorID = "mon1"
	inc.Source = domain.SourceAuto
	fs.incidents["inc1"] = inc
	fs.incidents["inc-project"] = domain.Incident{
		ID: "inc-project", ProjectID: "p1", Title: "project incident",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactNone, Source: domain.SourceManual,
	}
	fs.incidents["inc-service"] = domain.Incident{
		ID: "inc-service", ProjectID: "p1", ServiceID: "svc1", Title: "service incident",
		Status: domain.IncidentIdentified, Impact: domain.ImpactCritical, Source: domain.SourceManual,
	}
	resolved := time.Now().Add(-time.Hour)
	fs.incidents["inc-recent"] = domain.Incident{
		ID: "inc-recent", ProjectID: "p1", MonitorID: "mon1", Title: "recent monitor incident",
		Status: domain.IncidentResolved, Impact: domain.ImpactMinor, Source: domain.SourceAuto,
		ResolvedAt: &resolved,
	}
	fs.components["c1"] = domain.Component{
		ID: "c1", StatusPageID: "sp1", OrgID: "o1", Name: "API secondary", Position: 30,
		Source: domain.ComponentSourceMonitor, SourceProject: "p1", MonitorID: "mon1",
	}
	fs.components["c-monitor-first"] = domain.Component{
		ID: "c-monitor-first", StatusPageID: "sp1", OrgID: "o1", Name: "API primary", Position: 10,
		Source: domain.ComponentSourceMonitor, SourceProject: "p1", MonitorID: "mon1",
	}
	fs.components["c-service"] = domain.Component{
		ID: "c-service", StatusPageID: "sp1", OrgID: "o1", Name: "Checkout", Position: 20,
		Source: domain.ComponentSourceService, SourceProject: "p1", ServiceID: "svc1",
	}
	fs.components["c-dormant-monitor"] = domain.Component{
		ID: "c-dormant-monitor", StatusPageID: "sp1", OrgID: "o1", Name: "Converted", Position: 25,
		Source: domain.ComponentSourceService, SourceProject: "p1", MonitorID: "mon1", ServiceID: "svc2",
	}
	fs.components["c-foreign"] = domain.Component{
		ID: "c-foreign", StatusPageID: "sp2", OrgID: "o1", Name: "Foreign page", Position: 1,
		Source: domain.ComponentSourceMonitor, SourceProject: "p1", MonitorID: "mon1",
	}

	type detail struct {
		ID                   string   `json:"id"`
		ProjectID            string   `json:"project_id"`
		MonitorID            string   `json:"monitor_id"`
		ServiceID            string   `json:"service_id"`
		AffectedComponentIDs []string `json:"affected_component_ids"`
	}
	type render struct {
		Components []struct {
			ID string `json:"id"`
		} `json:"components"`
		ActiveIncidents []detail `json:"active_incidents"`
		RecentIncidents []detail `json:"recent_incidents"`
	}
	decode := func(t *testing.T, recBody []byte) render {
		t.Helper()
		var got render
		if err := json.Unmarshal(recBody, &got); err != nil {
			t.Fatalf("decode render: %v", err)
		}
		return got
	}
	byID := func(items []detail) map[string]detail {
		out := make(map[string]detail, len(items))
		for _, item := range items {
			out[item.ID] = item
		}
		return out
	}

	pubRec := do(newPublicHandler(fs), outsider, http.MethodGet, "/api/v1/public/status-pages/acme-status", "")
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200 (%s)", pubRec.Code, pubRec.Body.String())
	}
	authRec := do(newHandler(fs), o1Admin, http.MethodGet, "/api/v1/status-pages/sp1/render", "")
	if authRec.Code != http.StatusOK {
		t.Fatalf("authed render = %d, want 200 (%s)", authRec.Code, authRec.Body.String())
	}
	pub, authed := decode(t, pubRec.Body.Bytes()), decode(t, authRec.Body.Bytes())
	pubActive, authedActive := byID(pub.ActiveIncidents), byID(authed.ActiveIncidents)
	pubRecent, authedRecent := byID(pub.RecentIncidents), byID(authed.RecentIncidents)

	wantMonitor := []string{"c-monitor-first", "c1"}
	if got := pubActive["inc1"].AffectedComponentIDs; !reflect.DeepEqual(got, wantMonitor) {
		t.Fatalf("monitor relation = %#v, want %#v", got, wantMonitor)
	}
	if got := pubActive["inc-service"].AffectedComponentIDs; !reflect.DeepEqual(got, []string{"c-service"}) {
		t.Fatalf("service relation = %#v, want [c-service]", got)
	}
	if got := pubActive["inc-project"].AffectedComponentIDs; got == nil || len(got) != 0 {
		t.Fatalf("project relation = %#v, want present empty array", got)
	}
	if got := pubRecent["inc-recent"].AffectedComponentIDs; !reflect.DeepEqual(got, wantMonitor) {
		t.Fatalf("recent relation = %#v, want %#v", got, wantMonitor)
	}
	for _, item := range append(pub.ActiveIncidents, pub.RecentIncidents...) {
		if slices.Contains(item.AffectedComponentIDs, "c-foreign") || slices.Contains(item.AffectedComponentIDs, "c-dormant-monitor") {
			t.Fatalf("relation crossed page or dormant binding: %+v", item)
		}
	}
	for id, publicItem := range pubActive {
		if got := authedActive[id].AffectedComponentIDs; !reflect.DeepEqual(got, publicItem.AffectedComponentIDs) {
			t.Fatalf("active relation parity for %s: public %#v, authed %#v", id, publicItem.AffectedComponentIDs, got)
		}
	}
	for id, publicItem := range pubRecent {
		if got := authedRecent[id].AffectedComponentIDs; !reflect.DeepEqual(got, publicItem.AffectedComponentIDs) {
			t.Fatalf("recent relation parity for %s: public %#v, authed %#v", id, publicItem.AffectedComponentIDs, got)
		}
	}
	if pubActive["inc1"].ProjectID != "" || pubActive["inc1"].MonitorID != "" || pubActive["inc-service"].ServiceID != "" {
		t.Fatalf("public relation reintroduced anchors: monitor=%+v service=%+v", pubActive["inc1"], pubActive["inc-service"])
	}
	if authedActive["inc1"].MonitorID != "mon1" || authedActive["inc-service"].ServiceID != "svc1" {
		t.Fatalf("authenticated preview lost operator anchors: monitor=%+v service=%+v", authedActive["inc1"], authedActive["inc-service"])
	}
}

func TestListStatusPages(t *testing.T) {
	h := newHandler(seededStore())
	rec := do(h, o1Viewer, http.MethodGet, "/api/v1/organizations/o1/status-pages", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status pages = %d, want 200", rec.Code)
	}
	var pages []domain.StatusPage
	_ = json.Unmarshal(rec.Body.Bytes(), &pages)
	if len(pages) != 3 {
		t.Fatalf("o1 should have 3 status pages, got %d", len(pages))
	}
	// Outsider cannot list.
	if rec := do(h, outsider, http.MethodGet, "/api/v1/organizations/o1/status-pages", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider list = %d, want 404", rec.Code)
	}
}

func TestCreateStatusPageAuthz(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, outsider, http.MethodPost, "/api/v1/organizations/o1/status-pages", `{"slug":"s","title":"S"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider create = %d, want 404", rec.Code)
	}
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/organizations/o1/status-pages", `{"slug":"s","title":"S"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/status-pages", `{"slug":"s","title":"S"}`); rec.Code != http.StatusCreated {
		t.Fatalf("org admin create = %d, want 201", rec.Code)
	}
	// Unlisted page gets a generated token.
	rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/status-pages", `{"slug":"u","title":"U","visibility":"unlisted"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create unlisted = %d, want 201", rec.Code)
	}
	var sp domain.StatusPage
	_ = json.Unmarshal(rec.Body.Bytes(), &sp)
	if sp.UnlistedToken == "" {
		t.Fatal("unlisted page should have a generated token")
	}
	// Bad visibility → 400.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/status-pages", `{"slug":"x","title":"X","visibility":"secret"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad visibility = %d, want 400", rec.Code)
	}
}

func TestComponentAuthzAndMonitorOrgCheck(t *testing.T) {
	fs := seededStore()
	seedComponentContractBindings(fs)
	h := newHandler(fs)
	// Viewer cannot add a component.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"Web"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer add component = %d, want 403", rec.Code)
	}
	// Admin adds a manual component.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"Web","manual_status":"operational"}`); rec.Code != http.StatusCreated {
		t.Fatalf("admin add component = %d, want 201", rec.Code)
	}
	// Monitor in the same org → 201.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"API","monitor_id":"`+componentBindingID+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("component with in-org monitor = %d, want 201", rec.Code)
	}
	// The store owns both absent and cross-organization binding classification. The transport must
	// map its one non-oracular sentinel identically for either valid UUID.
	fs.createComponentErr = store.ErrComponentBindingNotFound
	crossOrg := do(h, o1Admin, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"X","monitor_id":"00000000-0000-4000-8000-000000000002"}`)
	if crossOrg.Code != http.StatusBadRequest {
		t.Fatalf("component with cross-org monitor = %d, want 400", crossOrg.Code)
	}
	missing := do(h, o1Admin, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"X","monitor_id":"00000000-0000-4000-8000-000000000003"}`)
	if missing.Code != http.StatusBadRequest {
		t.Fatalf("component with missing monitor = %d, want 400", missing.Code)
	}
	if crossOrg.Body.String() != missing.Body.String() {
		t.Fatalf("cross-org and missing responses must be identical (no existence oracle): %q vs %q",
			crossOrg.Body.String(), missing.Body.String())
	}
}

func TestDeleteComponentAuthz(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Viewer, http.MethodDelete, "/api/v1/components/c1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer delete = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/components/c1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete = %d, want 204", rec.Code)
	}
}

func TestUpdateStatusPageAuthz(t *testing.T) {
	h := newHandler(seededStore())
	// Outsider hidden, viewer forbidden.
	if rec := do(h, outsider, http.MethodPatch, "/api/v1/status-pages/sp1", `{"title":"X"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider update = %d, want 404", rec.Code)
	}
	if rec := do(h, o1Viewer, http.MethodPatch, "/api/v1/status-pages/sp1", `{"title":"X"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer update = %d, want 403", rec.Code)
	}
	// Admin renames.
	rec := do(h, o1Admin, http.MethodPatch, "/api/v1/status-pages/sp1", `{"title":"Renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin update = %d, want 200", rec.Code)
	}
	var sp domain.StatusPage
	_ = json.Unmarshal(rec.Body.Bytes(), &sp)
	if sp.Title != "Renamed" {
		t.Fatalf("title = %q, want Renamed", sp.Title)
	}
	// Switching to unlisted mints a token.
	rec = do(h, o1Admin, http.MethodPatch, "/api/v1/status-pages/sp1", `{"visibility":"unlisted"}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &sp)
	if sp.Visibility != domain.VisibilityUnlisted || sp.UnlistedToken == "" {
		t.Fatalf("switch to unlisted = %+v, want token minted", sp)
	}
}

func TestDeleteStatusPageAuthz(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, outsider, http.MethodDelete, "/api/v1/status-pages/sp1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider delete = %d, want 404", rec.Code)
	}
	if rec := do(h, o1Viewer, http.MethodDelete, "/api/v1/status-pages/sp1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer delete = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/status-pages/sp1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete = %d, want 204", rec.Code)
	}
	// Gone afterwards.
	if rec := do(h, o1Admin, http.MethodGet, "/api/v1/status-pages/sp1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", rec.Code)
	}
}

func TestAuthedRenderIsolation(t *testing.T) {
	h := newHandler(seededStore())
	// Member renders the internal page.
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/status-pages/sp2/render", ""); rec.Code != http.StatusOK {
		t.Fatalf("member render internal = %d, want 200", rec.Code)
	}
	// Outsider cannot.
	if rec := do(h, outsider, http.MethodGet, "/api/v1/status-pages/sp2/render", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider render = %d, want 404", rec.Code)
	}
}

func TestPublicRenderVisibilityGate(t *testing.T) {
	h := newPublicHandler(seededStore())
	// Public page: served, with the monitor-backed component and a summary.
	rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/acme-status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200", rec.Code)
	}
	var render struct {
		Summary    string `json:"summary"`
		Components []struct {
			Name   string  `json:"name"`
			Status string  `json:"status"`
			Uptime float64 `json:"uptime_90d"`
		} `json:"components"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &render)
	if len(render.Components) != 1 || render.Components[0].Name != "API" {
		t.Fatalf("expected 1 component 'API', got %+v", render.Components)
	}
	if render.Summary == "" {
		t.Fatal("summary should be set")
	}

	// Internal page: hidden from the public endpoint.
	if rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/internal-status", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("public render internal = %d, want 404", rec.Code)
	}

	// Unlisted: 404 without token, 200 with the matching token.
	if rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/secret-status", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unlisted without token = %d, want 404", rec.Code)
	}
	if rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/secret-status?token=wrong", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unlisted wrong token = %d, want 404", rec.Code)
	}
	if rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/secret-status?token=tok123", ""); rec.Code != http.StatusOK {
		t.Fatalf("unlisted correct token = %d, want 200", rec.Code)
	}
}

// FR-022 invariant 11, over the RAW unauthenticated bytes: a status page carries a
// SERVICE incident like any other, and carries no impact links at all.
//
// Two different promises are checked here because they fail differently. The anchor is
// an internal id of the same class as `monitor_id`: a page names its components by slug
// and an unauthenticated viewer has no use for the service's UUID, so the redaction list
// must have grown with the second anchor. The impact LINKS are absent for a different
// reason — §14.7 makes them a detail-only enrichment, so an unbounded public list never
// multiplies by them.
//
// The 🕸 note in the timeline is NOT a link: it is an ordinary system update, which
// §14.5 approved as rendering "through the existing system-update mechanism, unchanged".
// It has been public for monitor incidents since phase 3, and this test pins that a
// service incident inherits exactly that treatment rather than a new one.
func TestPublicRenderCarriesAServiceIncidentAndNoImpactLinks(t *testing.T) {
	fs := seededStore()
	inc := fs.incidents["inc1"]
	inc.MonitorID = ""
	inc.ServiceID = "svc-uuid-SENTINEL"
	inc.Source = domain.SourceAuto
	inc.Title = "checkout is degraded"
	fs.incidents["inc1"] = inc
	fs.incUpdates["inc1"] = append(fs.incUpdates["inc1"], domain.IncidentUpdate{
		ID: "iu-impact", IncidentID: "inc1", Status: domain.IncidentInvestigating,
		Body: domain.ImpactMarker + " probable root — db (via db → checkout).",
	})

	pub := newPublicHandler(fs)
	rec := do(pub, outsider, http.MethodGet, "/api/v1/public/status-pages/acme-status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "checkout is degraded") {
		t.Fatalf("the public page dropped the SERVICE incident entirely: %s", body)
	}
	if strings.Contains(body, "svc-uuid-SENTINEL") {
		t.Fatalf("the public render LEAKED the incident's service UUID — the second anchor is an "+
			"internal id of the same class as monitor_id and PublicRedacted must clear it "+
			"(FR-022 invariant 11): %s", body)
	}
	if strings.Contains(body, `"service_id"`) {
		t.Fatalf("the public render carries a service_id key at all: %s", body)
	}
	for _, k := range []string{`"probable_root"`, `"impacts"`, `"impact_links"`, `"path"`} {
		if strings.Contains(body, k) {
			t.Fatalf("the public render carries impact links (%s) — §14.7 makes them a detail-only "+
				"enrichment, never part of an unbounded public list: %s", k, body)
		}
	}
	if !strings.Contains(body, domain.ImpactMarker) {
		t.Errorf("the 🕸 timeline note vanished from the public page: §14.5 approved it rendering " +
			"through the unchanged system-update mechanism, and a service incident inherits that")
	}

	// The authenticated preview KEEPS the anchor, which is what makes the redaction targeted
	// rather than a blanket drop an operator would then have to work around.
	authed := newHandler(fs)
	arec := do(authed, o1Admin, http.MethodGet, "/api/v1/status-pages/sp1/render", "")
	if arec.Code != http.StatusOK {
		t.Fatalf("authed render = %d, want 200 (%s)", arec.Code, arec.Body.String())
	}
	if !strings.Contains(arec.Body.String(), "svc-uuid-SENTINEL") {
		t.Fatalf("the authenticated render lost the service anchor: %s", arec.Body.String())
	}
}

// D-0180 at the RENDER: the page's project set comes from the store's one owner, and a project-scoped
// page reports its OWN project's incidents even when no component points anywhere.
//
// The render used to rebuild the set from the resolved components, which is what let three surfaces
// disagree — and the review's point stands that rebuilding it "the same way" is not a single owner:
// removing the own-project arm from the handler's own loop left every API test green, because
// nothing here was asking the owner anything. This test fails if the handler stops asking.
func TestPublicRenderReportsThePagesOwnProject(t *testing.T) {
	fs := seededStore()
	// A project-scoped page whose only component is MANUAL — no monitor, no service, nothing that
	// contributes a project by itself.
	fs.pages["sp9"] = domain.StatusPage{
		ID: "sp9", OrgID: "o1", ProjectID: "p1", Slug: "own-status", Title: "Own",
		Visibility: domain.VisibilityPublic,
	}
	fs.components["c9"] = domain.Component{
		ID: "c9", StatusPageID: "sp9", OrgID: "o1", Name: "Typed by hand",
		Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational,
	}
	h := newPublicHandler(fs)

	rec := do(h, outsider, http.MethodGet, "/api/v1/public/status-pages/own-status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public render = %d, want 200", rec.Code)
	}
	var render struct {
		ActiveIncidents []struct {
			ID string `json:"id"`
		} `json:"active_incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &render); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var found bool
	for _, i := range render.ActiveIncidents {
		if i.ID == "inc1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the page reports no incident of its own project p1 (%d active): a reader looking at "+
			"a project's status page sees nothing about that project's outage",
			len(render.ActiveIncidents))
	}
}

// createPageErrStore is the fake store with CreateStatusPage failing with err, wrapped as the real
// store wraps it.
type createPageErrStore struct {
	*fakeStore
	err error
}

func (s createPageErrStore) CreateStatusPage(context.Context, domain.StatusPage, store.AuditActor) (domain.StatusPage, error) {
	return domain.StatusPage{}, fmt.Errorf("store: create status page: %w", s.err)
}

// createStatusPage answers 400 "could not create status page" only for what the request caused —
// a slug already taken (23505), a project that does not exist (23503), a project id that is not a
// UUID (22P02), an index entry too large (54000, FR-046 D6), a project that is not the organization's
// (store.ErrStatusPageProjectNotFound, defect K) — and 500 for every other store error.
func TestCreateStatusPageStoreErrors(t *testing.T) {
	const path = "/api/v1/organizations/o1/status-pages"
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
		wantErr  string
	}{
		{"generic", errors.New("connection reset by peer"), http.StatusInternalServerError, "internal error"},
		{"other pg error", &pgconn.PgError{Code: "57P01"}, http.StatusInternalServerError, "internal error"},
		{"slug taken", &pgconn.PgError{Code: "23505", ConstraintName: "status_pages_slug_key"}, http.StatusBadRequest, "could not create status page"},
		{"unknown project", &pgconn.PgError{Code: "23503", ConstraintName: "status_pages_project_id_fkey"}, http.StatusBadRequest, "could not create status page"},
		{"malformed project id", &pgconn.PgError{Code: "22P02"}, http.StatusBadRequest, "could not create status page"},
		{"project outside the organization", store.ErrStatusPageProjectNotFound, http.StatusBadRequest, "could not create status page"},
		{"index entry too large", &pgconn.PgError{Code: "54000", Routine: "_bt_check_third_page"}, http.StatusBadRequest, "could not create status page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := api.New(createPageErrStore{fakeStore: seededStore(), err: tc.err}, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).Router()
			rec := do(h, o1Admin, http.MethodPost, path, `{"slug":"s","title":"S"}`)
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != tc.wantCode || body["error"] != tc.wantErr || len(body) != 1 {
				t.Fatalf("create status page on %v = %d %s, want %d {\"error\":%q}", tc.err, rec.Code, strings.TrimSpace(rec.Body.String()), tc.wantCode, tc.wantErr)
			}
		})
	}
}

// The same over the real store: the errors it returns carry the codes the handler classifies.
func TestCreateStatusPageStoreErrorsRealStore(t *testing.T) {
	d := newBoundsDB(t)
	path := "/api/v1/organizations/" + d.orgID + "/status-pages"
	d.created("first page", d.do(http.MethodPost, path, `{"slug":"taken","title":"T"}`))
	for _, tc := range []struct{ name, body, want string }{
		{"slug taken", `{"slug":"taken","title":"T"}`, "could not create status page"},
		{"unknown project", `{"slug":"p1","title":"T","project_id":"00000000-0000-4000-8000-000000000001"}`, "could not create status page"},
		// The one rule for a malformed id (iter-0232 round 2), before the store is asked.
		{"malformed project id", `{"slug":"p2","title":"T","project_id":"not-a-uuid"}`, "an id in the request is not a UUID"},
	} {
		rec := d.do(http.MethodPost, path, tc.body)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusBadRequest || body["error"] != tc.want || len(body) != 1 {
			t.Errorf("%s = %d %s, want 400 {\"error\":%q}", tc.name, rec.Code, truncate(rec.Body.String()), tc.want)
		}
	}
	d.created("a page of the organization's project", d.do(http.MethodPost, path, `{"slug":"p3","title":"T","project_id":"`+d.projID+`"}`))
}
