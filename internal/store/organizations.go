package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const orgColumns = "id, slug, name, created_at, updated_at"

func scanOrg(row pgx.Row) (domain.Organization, error) {
	var o domain.Organization
	err := row.Scan(&o.ID, &o.Slug, &o.Name, &o.CreatedAt, &o.UpdatedAt)
	return o, err
}

// CreateOrganization inserts a new organization.
func (s *Store) CreateOrganization(ctx context.Context, slug, name string) (domain.Organization, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO organizations (slug, name) VALUES ($1, $2) RETURNING `+orgColumns,
		slug, name)
	o, err := scanOrg(row)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.Organization{}, ErrConflict
		}
		return domain.Organization{}, fmt.Errorf("store: create organization: %w", err)
	}
	return o, nil
}

// GetOrganization returns an organization by id.
func (s *Store) GetOrganization(ctx context.Context, id string) (domain.Organization, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+orgColumns+` FROM organizations WHERE id = $1`, id)
	o, err := scanOrg(row)
	if noRows(err) {
		return domain.Organization{}, ErrNotFound
	}
	if err != nil {
		return domain.Organization{}, fmt.Errorf("store: get organization: %w", err)
	}
	return o, nil
}

// DeleteOrganization removes an organization and (via ON DELETE CASCADE) everything it
// owns — projects and their subtrees, memberships, org-level status pages, org-scoped
// tokens/webhooks, and the org's audit rows. Returns ErrNotFound when 0 rows match, and
// ErrManagedByFile when the org owns file-provider-managed projects/monitors (deleting it
// would leave the reconcile unable to resolve its tenant on every pass — spec
// func-org-deletion §7.2). The ownership check and the delete share one transaction.
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go): the whole transaction is one unit, so a re-run sees the tree as it is then.
//
// Its `org.delete` audit row is written in its transaction, naming the actor (iter-0232 round 7, step
// 13). The row is instance-level (org_id NULL), so it survives the cascade that removes the
// organization's own audit rows, and it names the organization by slug and name as well as by orgID
// as the caller spelled it: once the organization is gone, its id alone names nothing.
func (s *Store) DeleteOrganization(ctx context.Context, orgID string, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	return s.retryOnDeadlock(ctx, func() error { return s.deleteOrganizationOnce(ctx, orgID, actor) })
}

// deleteOrganizationLockSQL and deleteOrganizationProjectsLockSQL are DeleteOrganization's first locks,
// before its cascade: the organization's row, then its projects' in id order — the statements a writer
// holding them FOR KEY SHARE makes it wait at. The first reads the slug and the name its audit row names
// the organization by (iter-0232 round 7, step 13).
const (
	deleteOrganizationLockSQL         = `SELECT slug, name FROM organizations WHERE id = $1 FOR UPDATE`
	deleteOrganizationProjectsLockSQL = `SELECT 1 FROM projects WHERE org_id = $1 ORDER BY id FOR UPDATE`
)

// deleteOrganizationOnce is one attempt of DeleteOrganization: its whole transaction.
//
// The organization's row FOR UPDATE first — the lock its DELETE takes — then its projects, monitors
// and services, and only then the actor (keyShareActorTx): DeleteUser takes the person's organizations
// and projects FOR KEY SHARE before the person, so an organization's deletion that held the actor first
// and then waited for the organization or a project closed a cycle with the actor's own deletion.
func (s *Store) deleteOrganizationOnce(ctx context.Context, orgID string, actor AuditActor) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: delete organization: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var slug, name string
	err = tx.QueryRow(ctx, deleteOrganizationLockSQL, orgID).Scan(&slug, &name)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete organization: lock the organization: %w", err)
	}

	var one int
	err = tx.QueryRow(ctx,
		`SELECT 1 WHERE EXISTS (SELECT 1 FROM file_provider_bundles WHERE org_id = $1)
		              OR EXISTS (SELECT 1 FROM managed_monitors WHERE org_id = $1)`,
		orgID).Scan(&one)
	if err == nil {
		return ErrManagedByFile
	}
	if !noRows(err) {
		return fmt.Errorf("store: delete organization: ownership check: %w", err)
	}

	// The organization (locked above), its projects, and then every monitor and every service of them, FOR UPDATE,
	// each in ONE pass in id order (lock_order.go, "Rows of services"), before the cascade, which takes
	// them in the order of its own scans and triggers: a check result holds its monitor and key-shares
	// the monitor's services in id order without the tenant, and against the cascade's order it held a
	// lower service while the deletion held a higher one (40P01; iter-0232 round 7).
	if pgUUIDText(orgID) {
		if _, err := tx.Exec(ctx, deleteOrganizationProjectsLockSQL, orgID); err != nil {
			return fmt.Errorf("store: delete organization: lock the projects: %w", err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM monitors WHERE project_id IN (SELECT id FROM projects WHERE org_id = $1)
			 ORDER BY id FOR UPDATE`, orgID); err != nil {
			return fmt.Errorf("store: delete organization: lock its monitors: %w", err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE project_id IN (SELECT id FROM projects WHERE org_id = $1)
			 ORDER BY id FOR UPDATE`, orgID); err != nil {
			return fmt.Errorf("store: delete organization: lock its services: %w", err)
		}
	}
	// The actor after the whole tenant (keyShareActorTx): DeleteUser takes the person's organizations
	// and projects FOR KEY SHARE before the person.
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
	if err != nil {
		return fmt.Errorf("store: delete organization: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := insertAuditTx(ctx, tx, "", actor, "org.delete", OrgDeleteAuditTarget(slug, name, orgID)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: delete organization: commit: %w", err)
	}
	return nil
}

// ListOrganizations returns all organizations (for Global Admin use).
func (s *Store) ListOrganizations(ctx context.Context) ([]domain.Organization, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+orgColumns+` FROM organizations ORDER BY slug`)
	if err != nil {
		return nil, fmt.Errorf("store: list organizations: %w", err)
	}
	return collectOrgs(rows)
}

// ListOrganizationsForUser returns only organizations the user is a member of.
// This enforces tenant isolation at the query level.
func (s *Store) ListOrganizationsForUser(ctx context.Context, userID string) ([]domain.Organization, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+orgColumns+` FROM organizations o
		 WHERE EXISTS (
		     SELECT 1 FROM memberships m WHERE m.user_id = $1 AND m.org_id = o.id
		 )
		 ORDER BY o.slug`,
		userID)
	if err != nil {
		return nil, fmt.Errorf("store: list organizations for user: %w", err)
	}
	return collectOrgs(rows)
}

func collectOrgs(rows pgx.Rows) ([]domain.Organization, error) {
	defer rows.Close()
	var out []domain.Organization
	for rows.Next() {
		o, err := scanOrg(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan organization: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate organizations: %w", err)
	}
	return out, nil
}
