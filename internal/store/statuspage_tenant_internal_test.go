package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Defect K (iter-0227): a status page could be bound to another organization's project. The column
// `status_pages.project_id` references `projects (id)` alone, so the foreign key proves the project
// exists and nothing about whose it is, and `status_pages_scope_trg` fires only on UPDATE OF
// project_id and compares the page's components with the new project — never the organization.

// twoTenants is organization A with a project, monitor and service, and organization B with a
// project of its own.
type twoTenants struct {
	orgA, projA, monA, svcA string
	orgB, projB             string
}

func seedTwoTenants(t *testing.T, st *Store) twoTenants {
	t.Helper()
	ctx := t.Context()
	var tt twoTenants
	orgA, err := st.CreateOrganization(ctx, "tenant-a", "Tenant A")
	if err != nil {
		t.Fatalf("org A: %v", err)
	}
	orgB, err := st.CreateOrganization(ctx, "tenant-b", "Tenant B")
	if err != nil {
		t.Fatalf("org B: %v", err)
	}
	projA, err := st.CreateProject(ctx, orgA.ID, "a-prod", "A Prod")
	if err != nil {
		t.Fatalf("project A: %v", err)
	}
	projB, err := st.CreateProject(ctx, orgB.ID, "b-prod", "B Prod")
	if err != nil {
		t.Fatalf("project B: %v", err)
	}
	monA, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1, ProjectID: projA.ID, Name: "a-api", Type: domain.MonitorHTTP,
		Target: "https://a.example.com/healthz", IntervalSeconds: 60, TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("monitor A: %v", err)
	}
	svcA, err := st.CreateService(ctx, domain.Service{ProjectID: projA.ID, Slug: "a-checkout", Name: "A Checkout"})
	if err != nil {
		t.Fatalf("service A: %v", err)
	}
	tt.orgA, tt.projA, tt.monA, tt.svcA = orgA.ID, projA.ID, monA.ID, svcA.ID
	tt.orgB, tt.projB = orgB.ID, projB.ID
	return tt
}

// The store does not write a page of organization B on organization A's project, whoever asks: the
// refusal is ErrStatusPageProjectNotFound, the same as for a project that does not exist, and no row
// is left behind.
func TestAStatusPageIsNotCreatedOnAnotherOrganizationsProject(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)

	foreign, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, ProjectID: tt.projA, Slug: "b-on-a", Title: "B on A", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err == nil {
		t.Fatalf("organization B created a page on organization A's project: %+v", foreign)
	}
	_, missingErr := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, ProjectID: "00000000-0000-4000-8000-0000000000aa", Slug: "b-on-none", Title: "B on none",
		Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	for name, e := range map[string]error{"foreign": err, "nonexistent": missingErr} {
		if !errors.Is(e, ErrStatusPageProjectNotFound) {
			t.Errorf("%s project: err = %v, want ErrStatusPageProjectNotFound — a foreign project and "+
				"a missing one must be one answer", name, e)
		}
	}
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM status_pages WHERE org_id = $1`, tt.orgB).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("organization B holds %d pages after two refused creates, want 0", n)
	}

	// What must keep working: a page of the organization's own project, and an organization page.
	own, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, ProjectID: tt.projB, Slug: "b-own", Title: "B own", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err != nil || own.ProjectID != tt.projB {
		t.Fatalf("a page on the organization's own project = %+v, %v", own, err)
	}
	orgPage, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, Slug: "b-org", Title: "B org", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err != nil || orgPage.ProjectID != "" {
		t.Fatalf("an organization page = %+v, %v", orgPage, err)
	}
}

// plantForeignPage writes, bypassing every door, the row the defect could leave behind: a public
// page of organization B bound to organization A's project. Since migration 00124 the schema refuses
// such a row, so it is written past that key as a database from before it holds one.
func plantForeignPage(t *testing.T, st *Store, tt twoTenants, slug string) string {
	t.Helper()
	return plantPastProjectOrgKey(t, st, t.Context(), `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, $3, $3, 'public') RETURNING id`, tt.orgB, tt.projA, slug)
}

// A page already stored on another organization's project reports nothing of that project: its
// project set (the render, the incident history and the feed all read it) leaves the project out,
// and an incident of that project mails none of the page's subscribers. The page of the project's
// own organization keeps both.
func TestAStoredForeignPageReportsNothingOfTheForeignProject(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)
	foreign := plantForeignPage(t, st, tt, "planted")
	ownPage, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgA, ProjectID: tt.projA, Slug: "a-own", Title: "A own", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err != nil {
		t.Fatalf("own page: %v", err)
	}
	for page, email := range map[string]string{foreign: "b-reader@example.com", ownPage.ID: "a-reader@example.com"} {
		sub, err := st.CreateSubscriber(ctx, domain.Subscriber{StatusPageID: page, Email: email, ConfirmToken: "tok-" + email})
		if err != nil {
			t.Fatalf("subscriber %s: %v", email, err)
		}
		if _, err := st.ConfirmSubscriber(ctx, sub.ConfirmToken); err != nil {
			t.Fatalf("confirm %s: %v", email, err)
		}
	}

	got, err := st.StatusPageProjectIDs(ctx, foreign)
	if err != nil {
		t.Fatalf("foreign page projects: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("a page of organization B stored on organization A's project reports %v, want none: "+
			"the render, the history and the feed would show A's incidents and maintenance", got)
	}
	emails, err := st.ConfirmedSubscriberEmailsForProject(ctx, tt.projA)
	if err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	if !slices.Equal(emails, []string{"a-reader@example.com"}) {
		t.Errorf("an incident of organization A's project mails %v, want only [a-reader@example.com]: "+
			"a subscriber of organization B's page would receive A's incident", emails)
	}
	own, err := st.StatusPageProjectIDs(ctx, ownPage.ID)
	if err != nil || !slices.Equal(own, []string{tt.projA}) {
		t.Errorf("the project's own page reports %v (%v), want [%s]", own, err, tt.projA)
	}
}

// Components were never open: their organization, project, monitor and service are tied to the
// page's organization by composite foreign keys (migration 00081), so even a direct writer cannot
// put another organization's monitor, service or project on a page.
func TestAComponentCannotBeStoredWithAnotherOrganizationsBinding(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)
	pageB, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, Slug: "b-org", Title: "B org", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err != nil {
		t.Fatalf("page B: %v", err)
	}
	for _, tc := range []struct {
		name, sql string
		args      []any
	}{
		{"monitor of A under B's project", `INSERT INTO components (status_page_id, org_id, source_project, source, name, monitor_id)
			VALUES ($1, $2, $3, 'monitor', 'x', $4)`, []any{pageB.ID, tt.orgB, tt.projB, tt.monA}},
		{"service of A under B's project", `INSERT INTO components (status_page_id, org_id, source_project, source, name, service_id)
			VALUES ($1, $2, $3, 'service', 'x', $4)`, []any{pageB.ID, tt.orgB, tt.projB, tt.svcA}},
		{"A's project on B's page", `INSERT INTO components (status_page_id, org_id, source_project, source, name, monitor_id)
			VALUES ($1, $2, $3, 'monitor', 'x', $4)`, []any{pageB.ID, tt.orgB, tt.projA, tt.monA}},
		{"A's organization on B's page", `INSERT INTO components (status_page_id, org_id, source, name)
			VALUES ($1, $2, 'manual', 'x')`, []any{pageB.ID, tt.orgA}},
	} {
		_, err := st.pool.Exec(ctx, tc.sql, tc.args...)
		if err == nil || !strings.Contains(err.Error(), "23503") {
			t.Errorf("%s: err = %v, want a foreign-key violation (23503)", tc.name, err)
		}
	}
}

// foreignPageBindingsSQL is the read-only check an operator runs for rows the defect may have left:
// every page, and every component, whose project, monitor or service belongs to another organization
// than the page. The component arms cannot match while migration 00081's foreign keys stand; they are
// there so the one query answers the whole question.
const foreignPageBindingsSQL = `
SELECT kind, page_id::text, page_slug, page_org::text, COALESCE(component_id::text, ''), ref_id::text, ref_org::text
  FROM (
    SELECT 'page_project' AS kind, sp.id AS page_id, sp.slug AS page_slug, sp.org_id AS page_org,
           NULL::uuid AS component_id, sp.project_id AS ref_id, p.org_id AS ref_org
      FROM status_pages sp JOIN projects p ON p.id = sp.project_id
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_org', sp.id, sp.slug, sp.org_id, c.id, c.org_id, c.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
     WHERE c.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_project', sp.id, sp.slug, sp.org_id, c.id, c.source_project, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN projects p ON p.id = c.source_project
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_monitor', sp.id, sp.slug, sp.org_id, c.id, c.monitor_id, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN monitors m ON m.id = c.monitor_id JOIN projects p ON p.id = m.project_id
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_service', sp.id, sp.slug, sp.org_id, c.id, c.service_id, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN services s ON s.id = c.service_id JOIN projects p ON p.id = s.project_id
     WHERE p.org_id <> sp.org_id
  ) found
 ORDER BY kind, page_slug, component_id`

func runForeignPageBindings(t *testing.T, st *Store) []string {
	t.Helper()
	rows, err := st.pool.Query(t.Context(), foreignPageBindingsSQL)
	if err != nil {
		t.Fatalf("detection query: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, page, slug, pageOrg, comp, ref, refOrg string
		if err := rows.Scan(&kind, &page, &slug, &pageOrg, &comp, &ref, &refOrg); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, kind+" "+slug+" "+comp+" "+ref+" "+refOrg)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	return out
}

// The detection query finds nothing in a clean dataset of two organizations with project pages,
// organization pages and monitor, service and manual components, and finds exactly the rows planted
// past the doors.
func TestTheForeignPageBindingQueryFindsExactlyThePlantedRows(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)
	svcB, err := st.CreateService(ctx, domain.Service{ProjectID: tt.projB, Slug: "b-svc", Name: "B svc"})
	if err != nil {
		t.Fatalf("service B: %v", err)
	}
	pageA, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: tt.orgA, ProjectID: tt.projA, Slug: "a-own", Title: "A", Visibility: domain.VisibilityPublic}, fixtureActor)
	if err != nil {
		t.Fatalf("page A: %v", err)
	}
	pageBOrg, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: tt.orgB, Slug: "b-org", Title: "B", Visibility: domain.VisibilityPublic}, fixtureActor)
	if err != nil {
		t.Fatalf("page B org: %v", err)
	}
	pageBProj, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: tt.orgB, ProjectID: tt.projB, Slug: "b-proj", Title: "B", Visibility: domain.VisibilityPublic}, fixtureActor)
	if err != nil {
		t.Fatalf("page B project: %v", err)
	}
	for _, c := range []domain.Component{
		{StatusPageID: pageA.ID, Name: "A api", MonitorID: tt.monA},
		{StatusPageID: pageA.ID, Name: "A checkout", ServiceID: tt.svcA},
		{StatusPageID: pageBOrg.ID, Name: "B by hand"},
		{StatusPageID: pageBProj.ID, Name: "B svc", ServiceID: svcB.ID},
	} {
		if _, err := st.CreateComponent(ctx, c, fixtureActor); err != nil {
			t.Fatalf("component %s: %v", c.Name, err)
		}
	}
	if got := runForeignPageBindings(t, st); len(got) != 0 {
		t.Fatalf("a clean dataset: the query found %v, want nothing", got)
	}

	plantForeignPage(t, st, tt, "planted-page")
	want := []string{"page_project planted-page  " + tt.projA + " " + tt.orgA}

	// The component arms: rows the composite foreign keys refuse, written with the foreign-key
	// triggers off (session_replication_role, which needs a superuser).
	var super bool
	if err := st.pool.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if super {
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		plant := func(sql string, args ...any) string {
			t.Helper()
			var id string
			if err := tx.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
				t.Fatalf("plant a component: %v", err)
			}
			return id
		}
		cOrg := plant(`INSERT INTO components (status_page_id, org_id, source, name)
			VALUES ($1, $2, 'manual', 'org of A') RETURNING id`, pageBOrg.ID, tt.orgA)
		cMon := plant(`INSERT INTO components (status_page_id, org_id, source_project, source, name, monitor_id)
			VALUES ($1, $2, $3, 'monitor', 'monitor of A', $4) RETURNING id`, pageBOrg.ID, tt.orgB, tt.projB, tt.monA)
		cProj := plant(`INSERT INTO components (status_page_id, org_id, source_project, source, name, service_id)
			VALUES ($1, $2, $3, 'service', 'project and service of A', $4) RETURNING id`, pageBOrg.ID, tt.orgB, tt.projA, tt.svcA)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		want = append(want,
			"component_monitor b-org "+cMon+" "+tt.monA+" "+tt.orgA,
			"component_org b-org "+cOrg+" "+tt.orgA+" "+tt.orgA,
			"component_project b-org "+cProj+" "+tt.projA+" "+tt.orgA,
			"component_service b-org "+cProj+" "+tt.svcA+" "+tt.orgA,
		)
	} else {
		t.Log("not a superuser: the component arms are not planted")
	}
	slices.Sort(want)
	got := runForeignPageBindings(t, st)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("the query found\n  %s\nwant exactly\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// The organization is checked in the INSERT against the project as it is when the statement takes
// it, not as an earlier snapshot saw it. No code moves a project between organizations; a direct
// writer that does so while a page is being created makes the create wait for it and then refuses,
// because the subquery's FOR KEY SHARE re-reads the committed row. A plain EXISTS would have passed on
// the old organization and the foreign key check, which proves only that the id exists, would have
// let the page through on a project of another organization.
func TestCreateStatusPageRechecksAProjectMovedMeanwhile(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)
	mover, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mover.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := mover.Exec(ctx, `UPDATE projects SET org_id = $1 WHERE id = $2`, tt.orgA, tt.projB); err != nil {
		t.Fatalf("move project B to organization A: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.CreateStatusPage(ctx, domain.StatusPage{
			OrgID: tt.orgB, ProjectID: tt.projB, Slug: "b-moving", Title: "B", Visibility: domain.VisibilityPublic,
		}, fixtureActor)
		done <- err
	}()
	waitForBlockedBackends(t, st, ctx, backendPID(t, ctx, mover), 1)
	if err := mover.Commit(ctx); err != nil {
		t.Fatalf("commit the move: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrStatusPageProjectNotFound) {
		t.Fatalf("a page of organization B on a project moved to organization A meanwhile: err = %v, "+
			"want ErrStatusPageProjectNotFound", err)
	}
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM status_pages WHERE slug = 'b-moving'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the page was written on a project of another organization")
	}
}
