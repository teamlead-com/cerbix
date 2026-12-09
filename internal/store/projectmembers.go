package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Project-scoped membership queries (iter-0206, FR-040, func-project-members.md). A project admin
// manages the members of their own project; the SCOPE is held here, in the SQL, not only in the
// handler: every statement names the project, so no id — an org-level membership, another
// project's, another org's — is reachable through a project.

// ErrUnknownUser is returned when a membership names a user that does not exist.
var ErrUnknownUser = errors.New("store: unknown user")

// ListProjectMembers returns the project-scoped memberships of one project, enriched with each
// user's identity and last-seen time (the shape of an org member row).
func (s *Store) ListProjectMembers(ctx context.Context, projectID string) ([]domain.Member, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.id, m.user_id, m.org_id, m.project_id, m.role, m.created_at,
		        u.email, u.display_name, u.last_seen_at, u.kind
		   FROM memberships m JOIN users u ON u.id = m.user_id
		  WHERE m.project_id = $1
		  ORDER BY u.display_name, u.email`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list project members: %w", err)
	}
	defer rows.Close()
	out := []domain.Member{}
	for rows.Next() {
		var (
			mem       domain.Member
			projectID *string
			role      string
			lastSeen  *time.Time
		)
		if err := rows.Scan(&mem.ID, &mem.UserID, &mem.OrgID, &projectID, &role, &mem.CreatedAt,
			&mem.Email, &mem.DisplayName, &lastSeen, &mem.Kind); err != nil {
			return nil, fmt.Errorf("store: scan project member: %w", err)
		}
		if projectID != nil {
			mem.ProjectID = *projectID
		}
		mem.Role = domain.Role(role)
		mem.LastActiveAt = lastSeen
		out = append(out, mem)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate project members: %w", err)
	}
	return out, nil
}

// ListProjectInheritedMembers returns the ORG-level memberships of the project's organization —
// who reaches the project through the organization — as role, email and name only.
func (s *Store) ListProjectInheritedMembers(ctx context.Context, projectID string) ([]domain.InheritedMember, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.role, u.email, u.display_name, u.kind
		   FROM projects p
		   JOIN memberships m ON m.org_id = p.org_id AND m.project_id IS NULL
		   JOIN users u ON u.id = m.user_id
		  WHERE p.id = $1
		  ORDER BY u.display_name, u.email`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list inherited members: %w", err)
	}
	defer rows.Close()
	out := []domain.InheritedMember{}
	for rows.Next() {
		var (
			im   domain.InheritedMember
			role string
		)
		if err := rows.Scan(&role, &im.Email, &im.DisplayName, &im.Kind); err != nil {
			return nil, fmt.Errorf("store: scan inherited member: %w", err)
		}
		im.Role = domain.Role(role)
		out = append(out, im)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate inherited members: %w", err)
	}
	return out, nil
}

// CreateProjectMembership grants userID a project role on projectID; the organization is the
// project's own. Failures are told apart: the project is gone → ErrNotFound; the user already has
// a membership in this project → ErrConflict; the user does not exist → ErrUnknownUser. A role
// that is not a project role is refused by the domain check and, behind it, by the schema.
//
// The grant's `member.add` audit row is written in its transaction, naming the actor (iter-0232
// round 7, step 13).
func (s *Store) CreateProjectMembership(ctx context.Context, projectID, userID string, role domain.Role, actor AuditActor) (domain.Membership, error) {
	if !role.ValidForScope(domain.ScopeProject) {
		return domain.Membership{}, fmt.Errorf("store: %q is not a project role", role)
	}
	if err := actor.valid(); err != nil {
		return domain.Membership{}, err
	}
	// The project's organization first (iter-0220, insertUnderOrgTx): the grant checks the
	// organization and the project in one statement.
	var m domain.Membership
	err := s.insertUnderOrgTx(ctx, "", projectID, func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		m, err = scanMembership(tx.QueryRow(ctx,
			`INSERT INTO memberships (user_id, org_id, project_id, role)
			 SELECT $2, p.org_id, p.id, $3 FROM projects p WHERE p.id = $1
			 RETURNING `+membershipColumns,
			projectID, userID, string(role)))
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, m.OrgID, actor, "member.add", MemberAuditTarget(m))
	})
	switch {
	case noRows(err):
		return domain.Membership{}, ErrNotFound
	case isUniqueViolation(err):
		return domain.Membership{}, ErrConflict
	case isUnknownUserError(err):
		return domain.Membership{}, ErrUnknownUser
	case ActingUserGone(err):
		return domain.Membership{}, fmt.Errorf("store: create project membership: %w", err)
	case isForeignKeyViolation(err):
		// The project row was read and is gone by the INSERT's FK check.
		return domain.Membership{}, ErrNotFound
	case err != nil:
		return domain.Membership{}, fmt.Errorf("store: create project membership: %w", err)
	}
	return m, nil
}

// UpdateProjectMembershipRole changes the role of a project-scoped membership OF THIS PROJECT, or
// returns ErrNotFound — for an org-level row, another project's row, an unknown id, or a row that
// vanished since the caller looked. Its `member.role_change` audit row is written in its transaction,
// naming the actor (iter-0232 round 7, step 13).
func (s *Store) UpdateProjectMembershipRole(ctx context.Context, projectID, id string, role domain.Role, actor AuditActor) (domain.Membership, error) {
	if !role.ValidForScope(domain.ScopeProject) {
		return domain.Membership{}, fmt.Errorf("store: %q is not a project role", role)
	}
	return s.projectMembershipActTx(ctx, projectID, actor, "member.role_change", "update project membership role", func(tx pgx.Tx) (domain.Membership, string, error) {
		m, err := scanMembership(tx.QueryRow(ctx,
			`UPDATE memberships SET role = $3 WHERE id = $1 AND project_id = $2 RETURNING `+membershipColumns,
			id, projectID, string(role)))
		return m, MemberAuditTarget(m), err
	})
}

// DeleteProjectMembership removes a project-scoped membership OF THIS PROJECT and returns it, or
// ErrNotFound. Its `member.remove` audit row is written in its transaction, naming the actor
// (iter-0232 round 7, step 13).
func (s *Store) DeleteProjectMembership(ctx context.Context, projectID, id string, actor AuditActor) (domain.Membership, error) {
	return s.projectMembershipActTx(ctx, projectID, actor, "member.remove", "delete project membership", func(tx pgx.Tx) (domain.Membership, string, error) {
		m, err := scanMembership(tx.QueryRow(ctx,
			`DELETE FROM memberships WHERE id = $1 AND project_id = $2 RETURNING `+membershipColumns,
			id, projectID))
		return m, MemberRemoveAuditTarget(m), err
	})
}

// projectMembershipActTx runs one write of a project's membership row and its audit row in one
// transaction: the project's tenant, then the actor, then the row (lock_order.go). An id that names
// no row of the project — or is not a uuid — is ErrNotFound.
func (s *Store) projectMembershipActTx(ctx context.Context, projectID string, actor AuditActor, action, what string,
	write func(tx pgx.Tx) (domain.Membership, string, error)) (domain.Membership, error) {
	if err := actor.valid(); err != nil {
		return domain.Membership{}, err
	}
	var m domain.Membership
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareTenantTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var (
			target string
			err    error
		)
		m, target, err = write(tx)
		if noRows(err) || isInvalidTextRepresentation(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, m.OrgID, actor, action, target)
	})
	if errors.Is(err, ErrNotFound) {
		return domain.Membership{}, ErrNotFound
	}
	if err != nil {
		return domain.Membership{}, fmt.Errorf("store: %s: %w", what, err)
	}
	return m, nil
}

// isUnknownUserError: the user foreign key failed, or the user id is not even a uuid.
func isUnknownUserError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return (pgErr.Code == "23503" && pgErr.ConstraintName == "memberships_user_id_fkey") || pgErr.Code == "22P02"
}
