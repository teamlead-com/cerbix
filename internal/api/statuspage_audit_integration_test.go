package api_test

// Defect B (iter-0229, D-0294): creating, editing and deleting a status page, and creating, editing
// and deleting one of its components, wrote no audit row — only the access log showed who did it.
// Over the REAL store, in a database of its own (newBoundsDB): organization B and its administrator
// come from newTenantB; every row the handlers write is read back from audit_logs.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

type auditRow struct {
	orgID, actor, action, target string
	viaToken                     bool
}

// auditRows is every audit row of the database, oldest first.
func (d *boundsDB) auditRows() []auditRow {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx, `SELECT coalesce(org_id::text, ''), coalesce(actor_user_id::text, ''),
		via_token, action, target FROM audit_logs ORDER BY created_at, id`)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.orgID, &r.actor, &r.viaToken, &r.action, &r.target); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// audited sends one mutation that must answer status, asserts it wrote exactly one audit row and
// returns the response and that row.
func (d *boundsDB) audited(label string, p authz.Principal, status int, method, path, body string) (*httptest.ResponseRecorder, auditRow) {
	d.t.Helper()
	before := len(d.auditRows())
	rec := do(d.h, p, method, path, body)
	if rec.Code != status {
		d.t.Fatalf("%s = %d %s, want %d", label, rec.Code, truncate(rec.Body.String()), status)
	}
	after := d.auditRows()
	if len(after) != before+1 {
		d.t.Fatalf("%s wrote %d audit rows, want exactly 1: %+v", label, len(after)-before, after[before:])
	}
	return rec, after[before]
}

// unaudited sends one mutation that must be refused with status and asserts it wrote no audit row.
func (d *boundsDB) unaudited(label string, p authz.Principal, status int, method, path, body string) {
	d.t.Helper()
	before := len(d.auditRows())
	rec := do(d.h, p, method, path, body)
	if rec.Code != status {
		d.t.Fatalf("%s = %d %s, want %d", label, rec.Code, truncate(rec.Body.String()), status)
	}
	if after := d.auditRows(); len(after) != before {
		d.t.Fatalf("refused %s wrote audit rows: %+v", label, after[before:])
	}
}

func wantAudit(t *testing.T, label string, got, want auditRow) {
	t.Helper()
	if got != want {
		t.Fatalf("%s audit row =\n  %+v\nwant\n  %+v", label, got, want)
	}
}

// newTenantBViewer is a viewer of organization B: a member who may read its pages and change none.
func newTenantBViewer(t *testing.T, d *boundsDB, b tenantB) authz.Principal {
	t.Helper()
	u, err := d.st.CreateLocalUser(d.ctx, "b-viewer@example.com", "B Viewer", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.st.CreateMembership(d.ctx, domain.Membership{UserID: u.ID, OrgID: b.orgID, Role: domain.RoleViewer}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	return authz.Principal{UserID: u.ID, Memberships: []domain.Membership{m}}
}

// pageToken is the unlisted token a manager's answer carries, or "".
func pageToken(t *testing.T, d *boundsDB, label string, rec *httptest.ResponseRecorder) string {
	t.Helper()
	tok, _ := d.created(label, rec)["unlisted_token"].(string)
	return tok
}

// A page's create, every kind of edit and its delete each write exactly one audit row — the page's
// organization, the acting user, the action, the page's slug and id and, for an edit, the fields it
// changed. The unlisted page's secret token is in none of them: not when a page is created unlisted,
// not when an edit makes a page unlisted and mints one. An API token's delete is recorded as the
// token's (no user, via_token).
func TestStatusPageCreateUpdateAndDeleteAreAudited(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	row := func(action, target string) auditRow {
		return auditRow{orgID: b.orgID, actor: b.admin.UserID, action: action, target: target}
	}
	create := "/api/v1/organizations/" + b.orgID + "/status-pages"
	var tokens []string

	rec, got := d.audited("create an internal page", b.admin, http.StatusCreated, http.MethodPost, create,
		`{"slug":"b-status","title":"B status","project_id":"`+b.projID+`"}`)
	id := d.createdID("create an internal page", rec)
	wantAudit(t, "create an internal page", got,
		row("statuspage.create", "page b-status · id "+id+" · visibility internal · project "+b.projID))
	path := "/api/v1/status-pages/" + id

	_, got = d.audited("edit the title", b.admin, http.StatusOK, http.MethodPatch, path, `{"title":"B status, renamed"}`)
	wantAudit(t, "edit the title", got, row("statuspage.update", "page b-status · id "+id+" · changed: title"))

	rec, got = d.audited("make the page unlisted", b.admin, http.StatusOK, http.MethodPatch, path, `{"visibility":"unlisted"}`)
	tok := pageToken(t, d, "make the page unlisted", rec)
	if tok == "" {
		t.Fatal("making the page unlisted minted no token")
	}
	tokens = append(tokens, tok)
	wantAudit(t, "make the page unlisted", got,
		row("statuspage.update", "page b-status · id "+id+" · changed: visibility internal → unlisted"))

	_, got = d.audited("edit the title and make the page public", b.admin, http.StatusOK, http.MethodPatch, path,
		`{"title":"B","visibility":"public"}`)
	wantAudit(t, "edit the title and make the page public", got,
		row("statuspage.update", "page b-status · id "+id+" · changed: title, visibility unlisted → public"))

	rec, got = d.audited("make the page unlisted again", b.admin, http.StatusOK, http.MethodPatch, path, `{"visibility":"unlisted"}`)
	again := pageToken(t, d, "make the page unlisted again", rec)
	if again == "" || again == tok {
		t.Fatalf("making the page unlisted again minted %q, want a new token", again)
	}
	tokens = append(tokens, again)
	wantAudit(t, "make the page unlisted again", got,
		row("statuspage.update", "page b-status · id "+id+" · changed: visibility public → unlisted"))

	_, got = d.audited("an edit that changes nothing", b.admin, http.StatusOK, http.MethodPatch, path, `{"title":"B"}`)
	wantAudit(t, "an edit that changes nothing", got, row("statuspage.update", "page b-status · id "+id+" · changed: nothing"))

	_, got = d.audited("delete the page", b.admin, http.StatusNoContent, http.MethodDelete, path, "")
	wantAudit(t, "delete the page", got, row("statuspage.delete", "page b-status · id "+id))

	// A page created unlisted, with no project, deleted by an API token of the organization.
	rec, got = d.audited("create an unlisted page", b.admin, http.StatusCreated, http.MethodPost, create,
		`{"slug":"b-secret","title":"B secret","visibility":"unlisted"}`)
	secretID := d.createdID("create an unlisted page", rec)
	created := pageToken(t, d, "create an unlisted page", rec)
	if created == "" {
		t.Fatal("creating an unlisted page minted no token")
	}
	tokens = append(tokens, created)
	wantAudit(t, "create an unlisted page", got,
		row("statuspage.create", "page b-secret · id "+secretID+" · visibility unlisted"))
	token := authz.Principal{UserID: authz.SyntheticTokenActorPrefix + "b-token", ViaToken: true,
		Memberships: []domain.Membership{{OrgID: b.orgID, Role: domain.RoleOrgAdmin}}}
	_, got = d.audited("an API token deletes the page", token, http.StatusNoContent, http.MethodDelete,
		"/api/v1/status-pages/"+secretID, "")
	wantAudit(t, "an API token deletes the page", got, auditRow{orgID: b.orgID, viaToken: true,
		action: "statuspage.delete", target: "page b-secret · id " + secretID})

	for _, r := range d.auditRows() {
		for _, tok := range tokens {
			if strings.Contains(r.target, tok) || strings.Contains(r.action, tok) {
				t.Fatalf("audit row %+v carries the unlisted token %s", r, tok)
			}
		}
	}
}

// A refused page mutation writes no audit row: a create refused for its body, for the caller's role
// and for a project of another organization; an edit refused for its body and for the caller's role;
// a delete refused for the caller's role, and one of a page that does not exist.
func TestARefusedStatusPageMutationIsNotAudited(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	viewer := newTenantBViewer(t, d, b)
	create := "/api/v1/organizations/" + b.orgID + "/status-pages"
	id := d.createdID("page B", do(d.h, b.admin, http.MethodPost, create, `{"slug":"b-page","title":"T"}`))
	path := "/api/v1/status-pages/" + id
	before := len(d.auditRows())

	d.unaudited("create without a title", b.admin, http.StatusBadRequest, http.MethodPost, create, `{"slug":"b-x"}`)
	d.unaudited("create with a taken slug", b.admin, http.StatusBadRequest, http.MethodPost, create, `{"slug":"b-page","title":"T"}`)
	d.unaudited("create on organization A's project", b.admin, http.StatusBadRequest, http.MethodPost, create,
		`{"slug":"b-y","title":"T","project_id":"`+d.projID+`"}`)
	d.unaudited("create by a viewer", viewer, http.StatusForbidden, http.MethodPost, create, `{"slug":"b-z","title":"T"}`)
	d.unaudited("edit to an unknown visibility", b.admin, http.StatusBadRequest, http.MethodPatch, path, `{"visibility":"everyone"}`)
	d.unaudited("edit by a viewer", viewer, http.StatusForbidden, http.MethodPatch, path, `{"title":"T2"}`)
	d.unaudited("delete by a viewer", viewer, http.StatusForbidden, http.MethodDelete, path, "")
	d.unaudited("delete of a page that does not exist", b.admin, http.StatusNotFound, http.MethodDelete,
		"/api/v1/status-pages/"+absentProject, "")
	if n := len(d.auditRows()); n != before {
		t.Fatalf("refused mutations left %d audit rows, want %d", n, before)
	}
}

// A component's create, edit and delete each write exactly one audit row naming the page, the
// component's id and name and, for an edit, the fields it changed; refused ones write none.
func TestStatusPageComponentMutationsAreAudited(t *testing.T) {
	d := newBoundsDB(t)
	b := newTenantB(t, d)
	viewer := newTenantBViewer(t, d, b)
	row := func(action, target string) auditRow {
		return auditRow{orgID: b.orgID, actor: b.admin.UserID, action: action, target: target}
	}
	pageID := d.createdID("page B", do(d.h, b.admin, http.MethodPost, "/api/v1/organizations/"+b.orgID+"/status-pages",
		`{"slug":"b-page","title":"T","project_id":"`+b.projID+`"}`))
	components := "/api/v1/status-pages/" + pageID + "/components"

	rec, got := d.audited("create a component", b.admin, http.StatusCreated, http.MethodPost, components,
		`{"name":"API","group":"Core","manual_status":"operational"}`)
	cid := d.createdID("create a component", rec)
	wantAudit(t, "create a component", got, row("statuspage.component.create", "page b-page · component "+cid+" · API"))
	path := "/api/v1/components/" + cid

	_, got = d.audited("edit a component", b.admin, http.StatusOK, http.MethodPatch, path,
		`{"name":"Public API","description":"The REST API","position":3}`)
	wantAudit(t, "edit a component", got,
		row("statuspage.component.update", "page b-page · component "+cid+" · Public API · changed: name, description, position"))

	_, got = d.audited("an edit that changes nothing", b.admin, http.StatusOK, http.MethodPatch, path, `{}`)
	wantAudit(t, "an edit that changes nothing", got,
		row("statuspage.component.update", "page b-page · component "+cid+" · Public API · changed: nothing"))

	d.unaudited("create a component without a name", b.admin, http.StatusBadRequest, http.MethodPost, components, `{"group":"Core"}`)
	d.unaudited("create a component on a monitor that does not exist", b.admin, http.StatusBadRequest, http.MethodPost, components,
		`{"name":"X","monitor_id":"`+absentProject+`"}`)
	d.unaudited("create a component by a viewer", viewer, http.StatusForbidden, http.MethodPost, components, `{"name":"X"}`)
	d.unaudited("edit a component to a computed status", b.admin, http.StatusBadRequest, http.MethodPatch, path, `{"manual_status":"no_data"}`)
	d.unaudited("edit a component by a viewer", viewer, http.StatusForbidden, http.MethodPatch, path, `{"name":"X"}`)
	d.unaudited("delete a component by a viewer", viewer, http.StatusForbidden, http.MethodDelete, path, "")

	_, got = d.audited("delete a component", b.admin, http.StatusNoContent, http.MethodDelete, path, "")
	wantAudit(t, "delete a component", got, row("statuspage.component.delete", "page b-page · component "+cid+" · Public API"))
	d.unaudited("delete a component that is gone", b.admin, http.StatusNotFound, http.MethodDelete, path, "")
}
