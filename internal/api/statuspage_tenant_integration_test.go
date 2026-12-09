package api_test

// Defect K (iter-0227): a status page could be bound to another organization's project. Over the
// REAL store, in a database of its own (newBoundsDB): organization A is the helper's organization
// and project; organization B and its administrator are made here.

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

type tenantB struct {
	orgID, projID string
	admin         authz.Principal
}

func newTenantB(t *testing.T, d *boundsDB) tenantB {
	t.Helper()
	org, err := d.st.CreateOrganization(d.ctx, "tenant-b", "Tenant B")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := d.st.CreateProject(d.ctx, org.ID, "b-prod", "B Prod")
	if err != nil {
		t.Fatal(err)
	}
	u, err := d.st.CreateLocalUser(d.ctx, "b-admin@example.com", "B Admin", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.st.CreateMembership(d.ctx, domain.Membership{UserID: u.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	return tenantB{orgID: org.ID, projID: proj.ID,
		admin: authz.Principal{UserID: u.ID, Memberships: []domain.Membership{m}}}
}

// sameAnswer asserts two responses are byte-equal: status, content type and body.
func sameAnswer(t *testing.T, label string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") ||
		!bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Errorf("%s = %d %q %s, want the nonexistent project's answer %d %q %s", label,
			got.Code, got.Header().Get("Content-Type"), truncate(got.Body.String()),
			want.Code, want.Header().Get("Content-Type"), truncate(want.Body.String()))
	}
}

const absentProject = "00000000-0000-4000-8000-0000000000bb"

// plantPastProjectOrgKey writes one row as a database from before migration 00124 holds it: the
// composite key status_pages_project_org_fkey, which refuses a page on another organization's
// project, is dropped and put back NOT VALID around the statement, in one transaction.
func plantPastProjectOrgKey(t *testing.T, d *boundsDB, query string, args ...any) string {
	t.Helper()
	tx, err := d.conn.Begin(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(d.ctx) //nolint:errcheck // no-op after commit
	var def string
	if err := tx.QueryRow(d.ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid = 'status_pages'::regclass AND conname = 'status_pages_project_org_fkey'`).Scan(&def); err != nil {
		t.Fatalf("read status_pages_project_org_fkey: %v", err)
	}
	if _, err := tx.Exec(d.ctx, `ALTER TABLE status_pages DROP CONSTRAINT status_pages_project_org_fkey`); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := tx.QueryRow(d.ctx, query, args...).Scan(&id); err != nil {
		t.Fatalf("plant: %v", err)
	}
	if _, err := tx.Exec(d.ctx, `ALTER TABLE status_pages ADD CONSTRAINT status_pages_project_org_fkey `+def); err != nil {
		t.Fatalf("restore status_pages_project_org_fkey: %v", err)
	}
	if err := tx.Commit(d.ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

// Creating a page of organization B on organization A's project answers exactly what a project that
// does not exist answers — 400 {"error":"could not create status page"} — for B's administrator and
// for a global administrator alike, and writes nothing.
func TestCreateStatusPageOnAnotherOrganizationsProjectAnswersAsANonexistentOne(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	path := "/api/v1/organizations/" + b.orgID + "/status-pages"
	for _, who := range []struct {
		name string
		p    authz.Principal
	}{{"organization B's admin", b.admin}, {"a global admin", d.admin}} {
		missing := do(d.h, who.p, http.MethodPost, path, `{"slug":"`+d.uniq("none")+`","title":"T","project_id":"`+absentProject+`"}`)
		if missing.Code != http.StatusBadRequest || missing.Body.String() != "{\"error\":\"could not create status page\"}\n" {
			t.Fatalf("%s, nonexistent project = %d %s, want 400 could not create status page", who.name, missing.Code, missing.Body.String())
		}
		foreign := do(d.h, who.p, http.MethodPost, path, `{"slug":"`+d.uniq("foreign")+`","title":"T","project_id":"`+d.projID+`"}`)
		sameAnswer(t, who.name+", organization A's project", foreign, missing)
	}
	var n int
	if err := d.conn.QueryRow(d.ctx, `SELECT count(*) FROM status_pages WHERE org_id = $1`, b.orgID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("organization B holds %d pages after refused creates, want 0", n)
	}
	d.created("a page of organization B's own project",
		do(d.h, b.admin, http.MethodPost, path, `{"slug":"b-own","title":"T","project_id":"`+b.projID+`"}`))
}

// The update door takes no project: PATCH refuses the field as an unknown one, with one answer for a
// foreign and a nonexistent project, and the page keeps the project it had.
func TestUpdateStatusPageCannotRebindItsProject(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	id := d.createdID("page B", do(d.h, b.admin, http.MethodPost,
		"/api/v1/organizations/"+b.orgID+"/status-pages", `{"slug":"b-page","title":"T","project_id":"`+b.projID+`"}`))
	path := "/api/v1/status-pages/" + id
	missing := do(d.h, b.admin, http.MethodPatch, path, `{"title":"T2","project_id":"`+absentProject+`"}`)
	if missing.Code != http.StatusBadRequest || missing.Body.String() != "{\"error\":\"invalid JSON body\"}\n" {
		t.Fatalf("PATCH with a nonexistent project = %d %s, want 400 invalid JSON body", missing.Code, missing.Body.String())
	}
	sameAnswer(t, "PATCH with organization A's project", do(d.h, b.admin, http.MethodPatch, path,
		`{"title":"T2","project_id":"`+d.projID+`"}`), missing)
	got := d.created("GET page B", do(d.h, b.admin, http.MethodGet, path, ""))
	if got["project_id"] != b.projID || got["title"] != "T" {
		t.Fatalf("page B after refused PATCHes = %v, want project %s and title T", got, b.projID)
	}
}

// A page stored on another organization's project before the fix (planted in SQL, past every door)
// shows nothing of that project on any read — the public and authenticated render, incident history
// and feed — while the project's own page still shows it.
func TestAPageStoredOnAnotherOrganizationsProjectShowsNothingOfIt(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	foreignID := plantPastProjectOrgKey(t, d, `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, 'planted', 'Planted', 'public') RETURNING id`, b.orgID, d.projID)
	d.created("organization A's own page", d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages",
		`{"slug":"a-own","title":"A","visibility":"public","project_id":"`+d.projID+`"}`))
	now := time.Now()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO incidents (project_id, title, status, impact, source) VALUES ($1, 'tenant-a-secret-active', 'investigating', 'major', 'manual')`, []any{d.projID}},
		{`INSERT INTO incidents (project_id, title, status, impact, source, started_at, resolved_at)
		  VALUES ($1, 'tenant-a-secret-past', 'resolved', 'minor', 'manual', $2, $3)`, []any{d.projID, now.Add(-2 * time.Hour), now.Add(-time.Hour)}},
		{`INSERT INTO maintenance_windows (project_id, starts_at, ends_at, reason) VALUES ($1, $2, $3, 'tenant-a-secret-maintenance')`,
			[]any{d.projID, now.Add(time.Hour), now.Add(2 * time.Hour)}},
	} {
		if _, err := d.conn.Exec(d.ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed organization A: %v", err)
		}
	}
	public := api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).PublicRouter()
	reads := []struct {
		name string
		h    http.Handler
		p    authz.Principal
		path string
	}{
		{"public render", public, authz.Principal{}, "/api/v1/public/status-pages/planted"},
		{"public history", public, authz.Principal{}, "/api/v1/public/status-pages/planted/history"},
		{"public feed", public, authz.Principal{}, "/api/v1/public/status-pages/planted/feed"},
		{"authenticated render", d.h, b.admin, "/api/v1/status-pages/" + foreignID + "/render"},
		{"authenticated history", d.h, b.admin, "/api/v1/status-pages/" + foreignID + "/history"},
		{"authenticated feed", d.h, b.admin, "/api/v1/status-pages/" + foreignID + "/feed"},
		{"authenticated components", d.h, b.admin, "/api/v1/status-pages/" + foreignID + "/components"},
	}
	for _, r := range reads {
		rec := do(r.h, r.p, http.MethodGet, r.path, "")
		if rec.Code != http.StatusOK {
			t.Errorf("%s = %d %s, want 200", r.name, rec.Code, truncate(rec.Body.String()))
			continue
		}
		if strings.Contains(rec.Body.String(), "tenant-a-secret") {
			t.Errorf("%s of organization B's page shows organization A's data: %s", r.name, truncate(rec.Body.String()))
		}
	}
	// The control: the same reads of A's own page do show A's incidents and maintenance, so the
	// absence above is the page's organization filtering and not an empty dataset.
	own := do(public, authz.Principal{}, http.MethodGet, "/api/v1/public/status-pages/a-own", "").Body.String()
	for _, want := range []string{"tenant-a-secret-active", "tenant-a-secret-past", "tenant-a-secret-maintenance"} {
		if !strings.Contains(own, want) {
			t.Errorf("organization A's own page does not show %s: %s", want, truncate(own))
		}
	}
}
