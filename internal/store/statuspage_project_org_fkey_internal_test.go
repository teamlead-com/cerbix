package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Defect E (iter-0229, D-0294): `status_pages.project_id` referenced `projects (id)` alone, so the
// schema let any writer past CreateStatusPage (defect K, iter-0227) bind a page to another
// organization's project. Migration 00124 adds the composite key below, NOT VALID: a row stored
// before it survives the upgrade, stays editable, and is found and cleaned by docs/runbook.md, whose
// last step is the VALIDATE CONSTRAINT the migration does not run.

const pageProjectOrgKey = "status_pages_project_org_fkey"

// projectOrgKeyMigration is the version that adds pageProjectOrgKey.
const projectOrgKeyMigration = 124

// wantProjectOrgKeyRefusal asserts err is the composite key's foreign-key violation, by SQLSTATE and
// constraint name — not the 00007 key's, not the 00081 scope trigger's.
func wantProjectOrgKeyRefusal(t *testing.T, label string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != pageProjectOrgKey {
		t.Fatalf("%s: err = %v, want SQLSTATE 23503 on %s", label, err, pageProjectOrgKey)
	}
}

// plantPastProjectOrgKey runs one statement as a database from before migration 00124 would have
// stored it: the composite key is dropped and put back, NOT VALID as the migration leaves it, in one
// transaction around the statement — a table owner's way, no superuser needed.
func plantPastProjectOrgKey(t *testing.T, st *Store, ctx context.Context, query string, args ...any) string {
	t.Helper()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var def string
	if err := tx.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid = 'status_pages'::regclass AND conname = $1`, pageProjectOrgKey).Scan(&def); err != nil {
		t.Fatalf("read %s: %v", pageProjectOrgKey, err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE status_pages DROP CONSTRAINT `+pageProjectOrgKey); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := tx.QueryRow(ctx, query, args...).Scan(&id); err != nil {
		t.Fatalf("plant past %s: %v", pageProjectOrgKey, err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE status_pages ADD CONSTRAINT `+pageProjectOrgKey+` `+def); err != nil {
		t.Fatalf("restore %s (%s): %v", pageProjectOrgKey, def, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

// The database itself refuses a page of organization B on organization A's project — a direct
// INSERT, a direct UPDATE of project_id and one of org_id — with the composite key's 23503. The
// update is refused by the key at the end of its statement: status_pages_scope_trg (00081) is
// DEFERRABLE INITIALLY DEFERRED and would only run at commit. What stays allowed: a page of the
// organization's own project, an organization page without a project, and moving such a page's
// project within its organization.
func TestTheSchemaRefusesAPageOnAnotherOrganizationsProject(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tt := seedTwoTenants(t, st)

	_, err := st.pool.Exec(ctx, `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, 'b-on-a', 'B on A', 'public')`, tt.orgB, tt.projA)
	wantProjectOrgKeyRefusal(t, "INSERT of a page of B on A's project", err)

	own, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, ProjectID: tt.projB, Slug: "b-own", Title: "B own", Visibility: domain.VisibilityPublic,
	}, fixtureActor)
	if err != nil {
		t.Fatalf("a page of B's own project: %v", err)
	}
	if _, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: tt.orgB, Slug: "b-org", Title: "B org", Visibility: domain.VisibilityPublic,
	}, fixtureActor); err != nil {
		t.Fatalf("an organization page without a project: %v", err)
	}

	_, err = st.pool.Exec(ctx, `UPDATE status_pages SET project_id = $2 WHERE id = $1`, own.ID, tt.projA)
	wantProjectOrgKeyRefusal(t, "UPDATE of B's page to A's project", err)
	_, err = st.pool.Exec(ctx, `UPDATE status_pages SET org_id = $2 WHERE id = $1`, own.ID, tt.orgA)
	wantProjectOrgKeyRefusal(t, "UPDATE of B's page to organization A", err)
	// A project that a page names cannot be moved to another organization under it either.
	_, err = st.pool.Exec(ctx, `UPDATE projects SET org_id = $2 WHERE id = $1`, tt.projB, tt.orgA)
	wantProjectOrgKeyRefusal(t, "moving B's project to organization A", err)

	projB2, err := st.CreateProject(ctx, tt.orgB, "b-stage", "B Stage")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE status_pages SET project_id = $2 WHERE id = $1`, own.ID, projB2.ID); err != nil {
		t.Fatalf("moving B's page to another project of B: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE status_pages SET project_id = NULL WHERE id = $1`, own.ID); err != nil {
		t.Fatalf("making B's page an organization page: %v", err)
	}
	var page domain.StatusPage
	if page, err = st.GetStatusPage(ctx, own.ID); err != nil || page.OrgID != tt.orgB || page.ProjectID != "" {
		t.Fatalf("B's page after the refused updates = %+v, %v; want organization B, no project", page, err)
	}
}

// probeStore opens a Store on a probe database made by probeDatabaseAt.
func probeStore(t *testing.T, ctx context.Context, db *sql.DB) *Store {
	t.Helper()
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	probe, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open probe: %v", err)
	}
	return probe
}

// keyState is pageProjectOrgKey as pg_constraint has it: "" when absent, else its definition and
// whether it is validated.
func keyState(t *testing.T, ctx context.Context, db *sql.DB) (def string, validated bool) {
	t.Helper()
	err := db.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid), convalidated FROM pg_constraint
		 WHERE conrelid = 'status_pages'::regclass AND conname = $1`, pageProjectOrgKey).Scan(&def, &validated)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return def, validated
}

// seedTwoTenantsSQL writes two organizations with a project each at any schema version, and returns
// org A, project A, org B, project B.
func seedTwoTenantsSQL(t *testing.T, ctx context.Context, db *sql.DB) (orgA, projA, orgB, projB string) {
	t.Helper()
	for _, q := range []struct {
		sql string
		out *string
	}{
		{`INSERT INTO organizations (slug, name) VALUES ('tenant-a', 'Tenant A') RETURNING id`, &orgA},
		{`INSERT INTO organizations (slug, name) VALUES ('tenant-b', 'Tenant B') RETURNING id`, &orgB},
	} {
		if err := db.QueryRowContext(ctx, q.sql).Scan(q.out); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO projects (org_id, slug, name) VALUES ($1, 'a-prod', 'A Prod') RETURNING id`,
		orgA).Scan(&projA); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO projects (org_id, slug, name) VALUES ($1, 'b-prod', 'B Prod') RETURNING id`,
		orgB).Scan(&projB); err != nil {
		t.Fatal(err)
	}
	return orgA, projA, orgB, projB
}

// A page stored on another organization's project before migration 00124 does not fail the
// upgrade: the key arrives NOT VALID with the row still there, unchanged. The row stays readable
// and editable — title, visibility and its unlisted token, and a component — because an UPDATE that
// changes neither project_id nor org_id is not checked again. VALIDATE CONSTRAINT, the runbook's
// last step, refuses with 23503 while the row is there, and succeeds once it is gone.
func TestAPageStoredOnAForeignProjectBeforeTheKeySurvivesTheUpgradeAndStaysEditable(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "pageorgkey", projectOrgKeyMigration-1)
	defer cleanup()
	_, projA, orgB, _ := seedTwoTenantsSQL(t, ctx, db)
	var planted string
	if err := db.QueryRowContext(ctx, `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, 'planted', 'Planted', 'public') RETURNING id`, orgB, projA).Scan(&planted); err != nil {
		t.Fatalf("plant a page of B on A's project at %05d: %v", projectOrgKeyMigration-1, err)
	}

	if err := goose.UpToContext(ctx, db, "migrations", projectOrgKeyMigration); err != nil {
		t.Fatalf("the upgrade to %05d failed on a database holding a foreign-bound page: %v", projectOrgKeyMigration, err)
	}
	def, validated := keyState(t, ctx, db)
	const wantDef = "FOREIGN KEY (project_id, org_id) REFERENCES projects(id, org_id) ON DELETE CASCADE NOT VALID"
	if def != wantDef || validated {
		t.Fatalf("%s after the upgrade = %q (validated %v), want %q, not validated", pageProjectOrgKey, def, validated, wantDef)
	}

	probe := probeStore(t, ctx, db)
	defer probe.Close()
	sp, err := probe.GetStatusPage(ctx, planted)
	if err != nil || sp.OrgID != orgB || sp.ProjectID != projA {
		t.Fatalf("the planted page after the upgrade = %+v, %v; want it unchanged", sp, err)
	}
	sp.Title, sp.Visibility, sp.UnlistedToken = "Planted, renamed", domain.VisibilityUnlisted, "tok-planted"
	updated, err := probe.UpdateStatusPage(ctx, sp, fixtureActor)
	if err != nil {
		t.Fatalf("editing the title and visibility of the planted page: %v", err)
	}
	if updated.Title != "Planted, renamed" || updated.Visibility != domain.VisibilityUnlisted || updated.ProjectID != projA {
		t.Fatalf("the planted page after the edit = %+v", updated)
	}
	if _, err := probe.CreateComponent(ctx, domain.Component{StatusPageID: planted, Name: "by hand"}, fixtureActor); err != nil {
		t.Fatalf("a manual component on the planted page: %v", err)
	}
	// And the key holds for every new write of the same database.
	_, err = probe.pool.Exec(ctx, `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, 'b-on-a', 'B on A', 'public')`, orgB, projA)
	wantProjectOrgKeyRefusal(t, "a new page of B on A's project after the upgrade", err)

	_, err = db.ExecContext(ctx, `ALTER TABLE status_pages VALIDATE CONSTRAINT `+pageProjectOrgKey)
	wantProjectOrgKeyRefusal(t, "VALIDATE CONSTRAINT with the planted page still there", err)
	if _, err := probe.pool.Exec(ctx, `UPDATE status_pages SET project_id = NULL WHERE id = $1`, planted); err != nil {
		t.Fatalf("the runbook's unbinding of the planted page: %v", err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE status_pages VALIDATE CONSTRAINT `+pageProjectOrgKey); err != nil {
		t.Fatalf("VALIDATE CONSTRAINT after the cleanup: %v", err)
	}
	if _, validated := keyState(t, ctx, db); !validated {
		t.Fatalf("%s is not validated after VALIDATE CONSTRAINT", pageProjectOrgKey)
	}
}

// The Down removes the key and nothing else of status_pages — a foreign-bound page is accepted again
// at 00123 — and the Up after it puts the key back as it was; the Up's guard makes a second run of
// its block a no-op.
func TestTheProjectOrgKeyMigrationGoesDownAndUpAgain(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "pageorgkeydown", projectOrgKeyMigration)
	defer cleanup()
	_, projA, orgB, _ := seedTwoTenantsSQL(t, ctx, db)
	upDef, _ := keyState(t, ctx, db)
	if upDef == "" {
		t.Fatalf("%s is missing at %05d", pageProjectOrgKey, projectOrgKeyMigration)
	}

	if err := goose.DownToContext(ctx, db, "migrations", projectOrgKeyMigration-1); err != nil {
		t.Fatalf("the Down: %v", err)
	}
	if def, _ := keyState(t, ctx, db); def != "" {
		t.Fatalf("%s survived the Down: %q", pageProjectOrgKey, def)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO status_pages (org_id, project_id, slug, title, visibility)
		 VALUES ($1, $2, 'after-down', 'After down', 'public')`, orgB, projA); err != nil {
		t.Fatalf("at %05d a foreign-bound page is a row the schema took before; refused: %v", projectOrgKeyMigration-1, err)
	}

	if err := goose.UpToContext(ctx, db, "migrations", projectOrgKeyMigration); err != nil {
		t.Fatalf("the Up after the Down, with a foreign-bound page stored meanwhile: %v", err)
	}
	if def, _ := keyState(t, ctx, db); def != upDef {
		t.Fatalf("%s after Down and Up = %q, want %q", pageProjectOrgKey, def, upDef)
	}

	src, err := migrationsFS.ReadFile("migrations/00124_status_page_project_org_fkey.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(src), "-- +goose Down")
	_, block, _ := strings.Cut(up, "-- +goose StatementBegin")
	block, _, _ = strings.Cut(block, "-- +goose StatementEnd")
	if _, err := db.ExecContext(ctx, block); err != nil {
		t.Fatalf("a second run of the Up block: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
		 WHERE conrelid = 'status_pages'::regclass AND contype = 'f' AND confrelid = 'projects'::regclass`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("status_pages has %d foreign keys to projects after a second run of the Up, want 2 (00007's and %s)", n, pageProjectOrgKey)
	}
}
