package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const projectColumns = "id, org_id, slug, name, created_at, updated_at, default_incident_impact"

func scanProject(row pgx.Row) (domain.Project, error) {
	var p domain.Project
	err := row.Scan(&p.ID, &p.OrgID, &p.Slug, &p.Name, &p.CreatedAt, &p.UpdatedAt, &p.DefaultIncidentImpact)
	return p, err
}

// CreateProject inserts a new project within an organization.
func (s *Store) CreateProject(ctx context.Context, orgID, slug, name string) (domain.Project, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO projects (org_id, slug, name) VALUES ($1, $2, $3) RETURNING `+projectColumns,
		orgID, slug, name)
	p, err := scanProject(row)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.Project{}, ErrConflict
		}
		if isOrgFKViolation(err, "projects") {
			return domain.Project{}, ErrNotFound
		}
		return domain.Project{}, fmt.Errorf("store: create project: %w", err)
	}
	return p, nil
}

// GetProject returns a project by id.
func (s *Store) GetProject(ctx context.Context, id string) (domain.Project, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = $1`, id)
	p, err := scanProject(row)
	if noRows(err) {
		return domain.Project{}, ErrNotFound
	}
	if err != nil {
		return domain.Project{}, fmt.Errorf("store: get project: %w", err)
	}
	return p, nil
}

// DeleteProject permanently removes a project and everything it owns. The database's
// ON DELETE CASCADE fanout (monitors + heartbeats/rollups, incidents, SLA, escalation,
// on-call, notification channels, project-scoped tokens/webhooks/status-pages, file
// bundles) does the child cleanup in one transaction (spec func-project-deletion §5).
//
// Scoped by org for tenant safety: a wrong (id, org_id) pair matches 0 rows and returns
// ErrNotFound — never a cross-tenant delete. Returns ErrManagedByFile when the project is
// owned by a file provider (a reconcile would recreate it — remove the provider's files
// instead, §7.3). The ownership check and the delete share one transaction so a concurrent
// file apply cannot claim ownership between the check and the delete.
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go): the whole transaction is one unit, so a re-run sees the tree as it is then.
//
// Its `project.delete` audit row is written in the organization's trail in its transaction, naming
// the actor (iter-0232 round 7, step 13).
func (s *Store) DeleteProject(ctx context.Context, orgID, projectID string, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	return s.retryOnDeadlock(ctx, func() error { return s.deleteProjectOnce(ctx, orgID, projectID, actor) })
}

// deleteProjectLockSQL is DeleteProject's lock on the project's row, before the pages of its components
// and before its cascade: the statement a writer holding the project FOR KEY SHARE makes it wait at.
const deleteProjectLockSQL = `SELECT 1 FROM projects WHERE id = $1 AND org_id = $2 FOR UPDATE`

// deleteProjectOnce is one attempt of DeleteProject: its whole transaction, from Begin to Commit.
func (s *Store) deleteProjectOnce(ctx context.Context, orgID, projectID string, actor AuditActor) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: delete project: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The organization first (lock_order.go): a DeleteOrganization that comes in between then waits
	// for this deletion at its first row, or this one for it holding nothing. Without it, on a
	// database whose cascade from the organization reaches its status pages before its projects, the
	// organization's deletion held a page this cascade bumps at the end of its statement, and waited
	// for the project this deletion holds.
	if err := keyShareOrgTx(ctx, tx, orgID); err != nil {
		return err
	}

	var one int
	err = tx.QueryRow(ctx,
		`SELECT 1 WHERE EXISTS (SELECT 1 FROM file_provider_bundles WHERE project_id = $1)
		              OR EXISTS (SELECT 1 FROM managed_monitors WHERE project_id = $1)`,
		projectID).Scan(&one)
	if err == nil {
		return ErrManagedByFile
	}
	if !noRows(err) {
		return fmt.Errorf("store: delete project: ownership check: %w", err)
	}

	// The project, then — before the cascade — every status page that shows a component sourced from
	// it, FOR UPDATE and in id order. The cascade otherwise takes those pages in an order of its own:
	// a monitor's deletion locks the pages that show the monitor (monitor_delete_release_components,
	// migration 00081), and the components it deletes bump their pages at the end of the statement,
	// after it already holds those components. Two such deletions over the same organization pages,
	// or a page writer that took the page before the component, met it in the other order. The
	// project comes first because every writer of a component takes the project FOR KEY SHARE before
	// the page (keyShareComponentTenantTx): a page held here before the project would be the other
	// half of that cycle. No new component can be sourced from the project while this holds it.
	if err := tx.QueryRow(ctx, deleteProjectLockSQL, projectID, orgID).Scan(&one); noRows(err) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("store: delete project: lock the project: %w", err)
	}
	// The actor after the tenant (keyShareActorTx): DeleteUser takes the person's projects FOR KEY
	// SHARE before the person.
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM status_pages
		 WHERE id IN (SELECT status_page_id FROM components WHERE source_project = $1)
		 ORDER BY id FOR UPDATE`, projectID); err != nil {
		return fmt.Errorf("store: delete project: lock the pages of its components: %w", err)
	}
	// Then every monitor of the project and every service of it, FOR UPDATE, each in ONE pass in id
	// order (lock_order.go, "Rows of services"), before the cascade, which takes the services in the
	// order of its own scan — by slug, or by the heap — and only then the monitors, or the other way
	// round, by its triggers' names. A check result holds its monitor and key-shares the monitor's
	// services in id order without the tenant; against the cascade's order it held a lower service
	// while the deletion held a higher one (40P01; iter-0232 round 7). Every other writer of the
	// project waits for the project's row above.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM monitors WHERE project_id = $1 ORDER BY id FOR UPDATE`, projectID); err != nil {
		return fmt.Errorf("store: delete project: lock its monitors: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE project_id = $1 ORDER BY id FOR UPDATE`, projectID); err != nil {
		return fmt.Errorf("store: delete project: lock its services: %w", err)
	}

	tag, err := tx.Exec(ctx, `DELETE FROM projects WHERE id = $1 AND org_id = $2`, projectID, orgID)
	if err != nil {
		return fmt.Errorf("store: delete project: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := insertAuditTx(ctx, tx, orgID, actor, "project.delete", projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: delete project: commit: %w", err)
	}
	return nil
}

// ListProjectsByOrg returns all projects in an organization.
func (s *Store) ListProjectsByOrg(ctx context.Context, orgID string) ([]domain.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE org_id = $1 ORDER BY slug`, orgID)
	if err != nil {
		return nil, fmt.Errorf("store: list projects by org: %w", err)
	}
	return collectProjects(rows)
}

// ListProjectsForUser returns only projects the user may access: those in an org
// where the user has an org-level grant (project_id IS NULL), plus those the user
// has a project-level grant on. Enforces tenant isolation at the query level.
func (s *Store) ListProjectsForUser(ctx context.Context, userID string) ([]domain.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+` FROM projects p
		 WHERE EXISTS (
		     SELECT 1 FROM memberships m
		     WHERE m.user_id = $1
		       AND m.org_id = p.org_id
		       AND (m.project_id IS NULL OR m.project_id = p.id)
		 )
		 ORDER BY p.slug`,
		userID)
	if err != nil {
		return nil, fmt.Errorf("store: list projects for user: %w", err)
	}
	return collectProjects(rows)
}

func collectProjects(rows pgx.Rows) ([]domain.Project, error) {
	defer rows.Close()
	var out []domain.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan project: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate projects: %w", err)
	}
	return out, nil
}

// SetProjectDefaultIncidentImpact sets the impact this project's monitor auto-incidents open with
// (FR-042 §4.4). The row is locked, an unchanged value commits nothing (no updated_at, no audit),
// and a change writes its audit row in the SAME transaction, so an unattributed write cannot
// survive. A file-managed project takes it like any other: the default is not declarable in
// Monitoring-as-Code (D14), so there is no file value to contradict.
func (s *Store) SetProjectDefaultIncidentImpact(ctx context.Context, projectID string,
	impact domain.IncidentImpact, actor AuditActor) (domain.Project, error) {
	if !impact.Valid() {
		return domain.Project{}, fmt.Errorf("store: invalid project default incident impact %q", impact)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Project{}, fmt.Errorf("store: begin set project default impact: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The organization before the project's row: the audit row below needs it (lock_order.go).
	if err := keyShareOrgOfProjectTx(ctx, tx, projectID); err != nil {
		return domain.Project{}, err
	}

	cur, err := scanProject(tx.QueryRow(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE id = $1 FOR UPDATE`, projectID))
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.Project{}, ErrNotFound
	}
	if err != nil {
		return domain.Project{}, fmt.Errorf("store: lock project: %w", err)
	}
	if cur.DefaultIncidentImpact == impact {
		if err := tx.Commit(ctx); err != nil {
			return domain.Project{}, fmt.Errorf("store: commit set project default impact: %w", err)
		}
		return cur, nil
	}
	updated, err := scanProject(tx.QueryRow(ctx,
		`UPDATE projects SET default_incident_impact = $2, updated_at = now() WHERE id = $1 RETURNING `+projectColumns,
		projectID, string(impact)))
	if err != nil {
		return domain.Project{}, fmt.Errorf("store: set project default impact: %w", err)
	}
	target := incidentAuditTarget(actor, fmt.Sprintf("%s %s→%s", updated.Slug, cur.DefaultIncidentImpact, impact))
	if err := insertProjectAudit(ctx, tx, projectID, actor, ProjectAuditDefaultIncidentImpact, target); err != nil {
		return domain.Project{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Project{}, fmt.Errorf("store: commit set project default impact: %w", err)
	}
	return updated, nil
}
