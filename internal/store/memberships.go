package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const membershipColumns = "id, user_id, org_id, project_id, role, created_at"

func scanMembership(row pgx.Row) (domain.Membership, error) {
	var (
		m         domain.Membership
		projectID *string
		role      string
	)
	if err := row.Scan(&m.ID, &m.UserID, &m.OrgID, &projectID, &role, &m.CreatedAt); err != nil {
		return domain.Membership{}, err
	}
	if projectID != nil {
		m.ProjectID = *projectID
	}
	m.Role = domain.Role(role)
	return m, nil
}

// CreateMembership grants a user a role. The membership is validated in the
// domain layer before insertion; the schema re-enforces role/scope and that the
// project (if any) belongs to the org.
//
// The grant's `member.add` audit row is written in its transaction, naming the actor (iter-0232
// round 7, step 13).
func (s *Store) CreateMembership(ctx context.Context, m domain.Membership, actor AuditActor) (domain.Membership, error) {
	if err := m.Validate(); err != nil {
		return domain.Membership{}, fmt.Errorf("store: invalid membership: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.Membership{}, err
	}
	var projectID *string
	if m.ProjectID != "" {
		projectID = &m.ProjectID
	}
	// The organization first (iter-0220, insertUnderOrgTx): a project grant checks the organization
	// and the project in one statement.
	var created domain.Membership
	err := s.insertUnderOrgTx(ctx, m.OrgID, "", func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		created, err = scanMembership(tx.QueryRow(ctx,
			`INSERT INTO memberships (user_id, org_id, project_id, role)
			 VALUES ($1, $2, $3, $4) RETURNING `+membershipColumns,
			m.UserID, m.OrgID, projectID, string(m.Role)))
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, created.OrgID, actor, "member.add", MemberAuditTarget(created))
	})
	if membershipRefused(err) {
		return domain.Membership{}, fmt.Errorf("store: create membership: %w: %w", ErrMembershipRefused, err)
	}
	if err != nil {
		return domain.Membership{}, fmt.Errorf("store: create membership: %w", err)
	}
	return created, nil
}

// ErrMembershipRefused is a membership the memberships table's own constraints refused: the request's
// refusal, never the server's failure (iter-0232 round 7, step 12) — a grant the person already holds
// (the unique indexes, 23505), a person who does not exist (memberships_user_id_fkey, 23503; deleted
// meanwhile included), a project not of the organization or an organization gone (the composite and
// the organization's foreign keys, 23503), a role that does not fit its scope
// (memberships_role_scope_chk, 23514). CreateMembership wraps the database's error with it.
var ErrMembershipRefused = errors.New("store: the membership was refused")

// membershipRefused reports an integrity-constraint violation (SQLSTATE class 23) raised on the
// memberships table itself. A violation on another table — the audit row's actor, written in the same
// transaction — is not the request's refusal of the grant.
func membershipRefused(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") && pgErr.TableName == "memberships"
}

// ListMembershipsByOrg returns every membership within an organization.
// Test support; the API serves the enriched ListOrgMembers.
func (s *Store) ListMembershipsByOrg(ctx context.Context, orgID string) ([]domain.Membership, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+membershipColumns+` FROM memberships WHERE org_id = $1 ORDER BY project_id NULLS FIRST, user_id`,
		orgID)
	if err != nil {
		return nil, fmt.Errorf("store: list memberships by org: %w", err)
	}
	defer rows.Close()
	var out []domain.Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan membership: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate memberships: %w", err)
	}
	return out, nil
}

// ListOrgMembers returns an org's memberships enriched with each user's
// identity (email, display name) and last-seen time (users.last_seen_at, iter-0205).
func (s *Store) ListOrgMembers(ctx context.Context, orgID string) ([]domain.Member, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.id, m.user_id, m.org_id, m.project_id, m.role, m.created_at,
		        u.email, u.display_name,
		        u.last_seen_at, u.kind
		   FROM memberships m JOIN users u ON u.id = m.user_id
		  WHERE m.org_id = $1
		  ORDER BY m.project_id NULLS FIRST, u.display_name, u.email`,
		orgID)
	if err != nil {
		return nil, fmt.Errorf("store: list org members: %w", err)
	}
	defer rows.Close()
	var out []domain.Member
	for rows.Next() {
		var (
			mem       domain.Member
			projectID *string
			role      string
			lastSeen  *time.Time
		)
		if err := rows.Scan(&mem.ID, &mem.UserID, &mem.OrgID, &projectID, &role, &mem.CreatedAt,
			&mem.Email, &mem.DisplayName, &lastSeen, &mem.Kind); err != nil {
			return nil, fmt.Errorf("store: scan member: %w", err)
		}
		if projectID != nil {
			mem.ProjectID = *projectID
		}
		mem.Role = domain.Role(role)
		mem.LastActiveAt = lastSeen
		out = append(out, mem)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate members: %w", err)
	}
	return out, nil
}

// GetMembership returns a membership by id, or ErrNotFound.
func (s *Store) GetMembership(ctx context.Context, id string) (domain.Membership, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+membershipColumns+` FROM memberships WHERE id = $1`, id)
	m, err := scanMembership(row)
	if noRows(err) {
		return domain.Membership{}, ErrNotFound
	}
	if err != nil {
		return domain.Membership{}, fmt.Errorf("store: get membership: %w", err)
	}
	return m, nil
}

// UpdateMembershipRole changes a membership's role, returning the updated row, or ErrNotFound. Its
// `member.role_change` audit row is written in its transaction, naming the actor (iter-0232 round 7,
// step 13).
func (s *Store) UpdateMembershipRole(ctx context.Context, id string, role domain.Role, actor AuditActor) (domain.Membership, error) {
	return s.membershipActTx(ctx, id, actor, "member.role_change", "update membership role", func(tx pgx.Tx) (domain.Membership, string, error) {
		m, err := scanMembership(tx.QueryRow(ctx,
			`UPDATE memberships SET role = $2 WHERE id = $1 RETURNING `+membershipColumns, id, string(role)))
		return m, MemberAuditTarget(m), err
	})
}

// DeleteMembership removes a membership and returns it, or ErrNotFound. Its `member.remove` audit row
// is written in its transaction, naming the actor (iter-0232 round 7, step 13).
func (s *Store) DeleteMembership(ctx context.Context, id string, actor AuditActor) (domain.Membership, error) {
	return s.membershipActTx(ctx, id, actor, "member.remove", "delete membership", func(tx pgx.Tx) (domain.Membership, string, error) {
		m, err := scanMembership(tx.QueryRow(ctx,
			`DELETE FROM memberships WHERE id = $1 RETURNING `+membershipColumns, id))
		return m, MemberRemoveAuditTarget(m), err
	})
}

// membershipActTx runs one write of a membership row and its audit row in one transaction: the
// membership's organization (read unlocked: a membership never changes its organization), then the
// actor, then the row (lock_order.go). A membership that does not exist is ErrNotFound.
func (s *Store) membershipActTx(ctx context.Context, id string, actor AuditActor, action, what string,
	write func(tx pgx.Tx) (domain.Membership, string, error)) (domain.Membership, error) {
	if err := actor.valid(); err != nil {
		return domain.Membership{}, err
	}
	var m domain.Membership
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID string
		if pgUUIDText(id) {
			err := tx.QueryRow(ctx, `SELECT org_id::text FROM memberships WHERE id = $1`, id).Scan(&orgID)
			if err != nil && !noRows(err) {
				return fmt.Errorf("read the membership's organization: %w", err)
			}
		}
		if err := keyShareOrgTx(ctx, tx, orgID); err != nil {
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
		if noRows(err) {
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

// CountOrgAdmins counts an org's org-level admins (project_id IS NULL,
// role = org_admin) — used to prevent removing/demoting the last one.
func (s *Store) CountOrgAdmins(ctx context.Context, orgID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM memberships WHERE org_id = $1 AND project_id IS NULL AND role = 'org_admin'`,
		orgID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count org admins: %w", err)
	}
	return n, nil
}

// ListMembershipsForUser returns every membership held by a user.
func (s *Store) ListMembershipsForUser(ctx context.Context, userID string) ([]domain.Membership, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+membershipColumns+` FROM memberships WHERE user_id = $1 ORDER BY org_id, project_id NULLS FIRST`,
		userID)
	if err != nil {
		return nil, fmt.Errorf("store: list memberships for user: %w", err)
	}
	defer rows.Close()
	var out []domain.Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan membership: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate memberships: %w", err)
	}
	return out, nil
}
