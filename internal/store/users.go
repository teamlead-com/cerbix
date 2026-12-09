package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// userColumns is shared by every users SELECT/RETURNING; a new column appends at the end and to
// scanUser in exactly that order.
const userColumns = "id, oidc_sub, email, display_name, is_global_admin, created_at, updated_at, kind"

func scanUser(row pgx.Row) (domain.User, error) {
	var (
		u   domain.User
		sub *string // oidc_sub is nullable for local users
	)
	err := row.Scan(&u.ID, &sub, &u.Email, &u.DisplayName, &u.IsGlobalAdmin, &u.CreatedAt, &u.UpdatedAt, &u.Kind)
	if sub != nil {
		u.OIDCSub = *sub
	}
	return u, err
}

// OIDC provisioning lives in users_oidc.go (UpsertMachineUserByOIDCIdentity,
// UpsertHumanUserByOIDCIdentity).

// GetUser returns a user by id.
func (s *Store) GetUser(ctx context.Context, id string) (domain.User, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id)
	u, err := scanUser(row)
	if noRows(err) {
		return domain.User{}, ErrNotFound
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("store: get user: %w", err)
	}
	return u, nil
}

// GetUserByEmail returns a user by email, or ErrNotFound. Used to add a member
// by email (an already-provisioned colleague) instead of a raw user id.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (domain.User, error) {
	// A human first (sec-hardening-2 review, P2-1): a machine token's email is not verified, so an
	// older machine row carrying a person's address must not receive that person's invitation.
	row := s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE email = $1
		ORDER BY (kind = 'human') DESC, created_at LIMIT 1`, email)
	u, err := scanUser(row)
	if noRows(err) {
		return domain.User{}, ErrNotFound
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("store: get user by email: %w", err)
	}
	return u, nil
}

// GetUserByOIDCSub returns a user by OIDC subject.
// Test support; the sign-in paths use the Upsert*UserByOIDCIdentity methods.
func (s *Store) GetUserByOIDCSub(ctx context.Context, sub string) (domain.User, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE oidc_sub = $1`, sub)
	u, err := scanUser(row)
	if noRows(err) {
		return domain.User{}, ErrNotFound
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("store: get user by sub: %w", err)
	}
	return u, nil
}

// SetGlobalAdminByPrincipal toggles a user's global-admin flag for a person or a token, and writes its
// `user.global_admin` audit row (instance-level) in the same transaction, naming the actor and the
// user's email as the flipped row holds it (iter-0232 round 7, step 13). ErrNotFound for no such user.
func (s *Store) SetGlobalAdminByPrincipal(ctx context.Context, id string, admin bool, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var email string
		err := tx.QueryRow(ctx,
			`UPDATE users SET is_global_admin = $2, updated_at = now() WHERE id = $1 RETURNING email`, id, admin).Scan(&email)
		if noRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, "", actor, "user.global_admin", UserGlobalAdminAuditTarget(email, id, admin))
	})
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: set global admin: %w", err)
	}
	return nil
}

// SetGlobalAdmin toggles a user's global-admin flag for the bootstrap (a machine: the configured
// bootstrap admin's first sign-in), which writes no audit row. A person's or a token's flip is
// SetGlobalAdminByPrincipal.
func (s *Store) SetGlobalAdmin(ctx context.Context, id string, admin bool) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET is_global_admin = $2, updated_at = now() WHERE id = $1`, id, admin)
	if err != nil {
		return fmt.Errorf("store: set global admin: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
