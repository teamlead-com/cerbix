package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// OIDC just-in-time provisioning, split by who is signing in (sec-hardening-2 H-1). Both methods
// key on the OIDC identity (issuer, subject) — not the subject alone, so two providers minting the
// same `sub` map to distinct accounts (migration 00056) — and never match by email.

// ErrSubjectIsHuman is returned by UpsertMachineUserByOIDCIdentity when the OIDC identity belongs
// to a human user: the bearer path never authenticates a human.
var ErrSubjectIsHuman = errors.New("store: oidc subject belongs to a human user")

// HumanFlip reports what UpsertHumanUserByOIDCIdentity did to a row that was a machine.
type HumanFlip struct {
	Flipped        bool                // the row was a machine and is now human
	WasGlobalAdmin bool                // the machine row held the global-admin flag (now cleared)
	Revoked        []domain.Membership // every membership the machine held, now deleted
}

// claimLegacyOIDCUser is the one-time claim of a row provisioned before the issuer column existed
// (issuer NULL, this subject): it adopts the current issuer, unless (issuer, sub) already exists —
// never steal a bound identity. Both upserts run it inside their transaction, so a refusal rolls
// the claim back with everything else.
func claimLegacyOIDCUser(ctx context.Context, tx pgx.Tx, issuer, sub string) error {
	if _, err := tx.Exec(ctx,
		`UPDATE users SET oidc_issuer = $1
		   WHERE oidc_issuer IS NULL AND oidc_sub = $2
		     AND NOT EXISTS (SELECT 1 FROM users u2 WHERE u2.oidc_issuer = $1 AND u2.oidc_sub = $2)`,
		issuer, sub); err != nil {
		return identityWriteErr(err, "store: claim legacy oidc user: %w")
	}
	return nil
}

// identityWriteErr is the error of a statement that writes a new identity into the index of
// (oidc_issuer, oidc_sub): ErrOIDCIdentityTooLong when the entry does not fit (FR-047 D5) — told by
// IndexEntryTooLarge's yes or no alone, since above 8,191 bytes PostgreSQL names no constraint. It is
// the only entry these statements can overflow: the other indexes of users hold the id, and the email
// of a row with a password, which an OIDC row has not. Otherwise err is wrapped with format.
func identityWriteErr(err error, format string) error {
	if _, ok := IndexEntryTooLarge(err); ok {
		return ErrOIDCIdentityTooLong
	}
	return fmt.Errorf(format, err)
}

// ErrOIDCSubjectTooLong is returned by both upserts when no user is stored under the identity and its
// subject is over domain.OIDCSubjectMaxBytes (FR-046 D5): the user cannot be created, and the caller
// refuses the sign-in as a sign-in. A user already stored under a longer subject is never refused.
// The error names no value.
var ErrOIDCSubjectTooLong = errors.New("store: oidc subject is too long to create a user")

// ErrOIDCIdentityTooLong is returned by both upserts when a NEW identity (issuer, subject) does not
// fit the index of users_oidc_issuer_sub_key (FR-047 D5) — in the claim of a legacy user or in the
// insert. The transaction has written nothing: no new row, and a legacy row still has no issuer. The
// caller refuses the sign-in as a sign-in. The error names no value.
var ErrOIDCIdentityTooLong = errors.New("store: oidc identity is too long to be stored")

// UpsertMachineUserByOIDCIdentity provisions the identity of an OIDC client-credentials token on
// the bearer path: it creates a `machine` user, or refreshes the email and display name of the
// machine already there. When the identity is a HUMAN it returns ErrSubjectIsHuman and the
// transaction rolls back, so a refusal changes no row — not even the legacy issuer claim. It never
// grants global admin.
func (s *Store) UpsertMachineUserByOIDCIdentity(ctx context.Context, issuer, sub, email, displayName string) (domain.User, error) {
	// FR-044 D2: a display name from a token is cut, never refused (the sign-in trims and falls back
	// first, domain.SignInDisplayName); the cut here holds for any caller.
	displayName = alerttext.Cut(displayName, alerttext.DisplayNameMax)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.User{}, fmt.Errorf("store: begin upsert machine user: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	if err := claimLegacyOIDCUser(ctx, tx, issuer, sub); err != nil {
		return domain.User{}, err
	}
	if !domain.OIDCSubjectStorable(sub) {
		// FR-046 D5: the INSERT below would overflow the identity's index before its conflict with a
		// stored row is seen, so a subject over the limit reads the row first and never inserts.
		return s.refreshStoredMachineTx(ctx, tx, issuer, sub, email, displayName)
	}
	// ON CONFLICT … WHERE: a human row is not updated and RETURNING yields nothing. A row locked by
	// a concurrent sign-in is waited for, and the WHERE is re-checked against its new version.
	u, err := scanUser(tx.QueryRow(ctx,
		`INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
		 VALUES ($1, $2, $3, $4, 'machine')
		 ON CONFLICT (oidc_issuer, oidc_sub) WHERE oidc_sub IS NOT NULL
		 DO UPDATE SET email = EXCLUDED.email, display_name = EXCLUDED.display_name, updated_at = now()
		 WHERE users.kind = 'machine'
		 RETURNING `+userColumns,
		issuer, sub, email, displayName))
	if noRows(err) {
		return domain.User{}, ErrSubjectIsHuman // the deferred rollback undoes the legacy claim too
	}
	if err != nil {
		return domain.User{}, identityWriteErr(err, "store: upsert machine user: %w")
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.User{}, fmt.Errorf("store: commit upsert machine user: %w", err)
	}
	return u, nil
}

// refreshStoredMachineTx is the machine upsert of a subject over domain.OIDCSubjectMaxBytes (FR-046
// D5): the row stored under the identity is locked and read; a machine has its email and display
// name refreshed as the INSERT … ON CONFLICT DO UPDATE would have done, a human is
// ErrSubjectIsHuman, and no row is ErrOIDCSubjectTooLong — nothing is inserted. It locks the same
// row the conflict branch locks, and nothing else.
func (s *Store) refreshStoredMachineTx(ctx context.Context, tx pgx.Tx, issuer, sub, email, displayName string) (domain.User, error) {
	var id, kind string
	err := tx.QueryRow(ctx,
		`SELECT id, kind FROM users WHERE oidc_issuer = $1 AND oidc_sub = $2 FOR UPDATE`, issuer, sub).Scan(&id, &kind)
	if noRows(err) {
		return domain.User{}, ErrOIDCSubjectTooLong // the deferred rollback undoes nothing: the claim matched no row
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("store: lock oidc machine user: %w", err)
	}
	if kind != domain.UserKindMachine {
		return domain.User{}, ErrSubjectIsHuman
	}
	u, err := scanUser(tx.QueryRow(ctx,
		`UPDATE users SET email = $2, display_name = $3, updated_at = now()
		  WHERE id = $1
		 RETURNING `+userColumns,
		id, email, displayName))
	if err != nil {
		return domain.User{}, fmt.Errorf("store: refresh machine user: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.User{}, fmt.Errorf("store: commit upsert machine user: %w", err)
	}
	return u, nil
}

// UpsertHumanUserByOIDCIdentity provisions the identity of an interactive OIDC sign-in. The row
// becomes `human`, permanently. When it was a `machine`, everything granted to the machine goes in
// the same transaction — every membership and the global-admin flag — with audit rows: a person
// must never inherit what was granted to something badged as a machine.
//
// The existing row is read FOR UPDATE because the old kind must be known. When that read finds no
// row it locks nothing, so the insert is ON CONFLICT DO NOTHING: an empty result means a concurrent
// bearer request created the row first, and the FOR UPDATE branch runs again — it then sees the
// machine and strips it. (ON CONFLICT DO UPDATE SET kind = 'human' would flip the row while
// skipping the strip and the audit.)
func (s *Store) UpsertHumanUserByOIDCIdentity(ctx context.Context, issuer, sub, email, displayName string) (domain.User, HumanFlip, error) {
	displayName = alerttext.Cut(displayName, alerttext.DisplayNameMax) // FR-044 D2, as for a machine
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.User{}, HumanFlip{}, fmt.Errorf("store: begin upsert human user: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	if err := claimLegacyOIDCUser(ctx, tx, issuer, sub); err != nil {
		return domain.User{}, HumanFlip{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		var (
			id, kind string
			admin    bool
		)
		// A machine's tenants before its row, in the order DeleteUser takes them (lock_order.go,
		// keyShareUserTenantsTx): the flip deletes the machine's memberships and audits per
		// organization while it holds the user's row. This brings the path in line with the
		// store-wide rule; it does not fix a deadlock anyone reproduced. The three-party cycle the
		// review described (this transaction behind a DeleteOrganization that waits for DeleteUser's
		// FOR KEY SHARE on the organization) does not close: PostgreSQL grants a compatible FOR KEY
		// SHARE at once, even while a DELETE waits on the row, so the flip passes the waiting
		// deletion (TestMachineFlipTakesItsTenantsBeforeItsUserRow pins the new order and says so).
		// The read is unlocked: the kind it sees decides only whether to take these locks,
		// and the FOR UPDATE below decides everything else, as before. A human row (it stays human
		// for good) and a new identity take nothing.
		var seen string
		err := tx.QueryRow(ctx, `SELECT id::text FROM users
			  WHERE oidc_issuer = $1 AND oidc_sub = $2 AND kind = 'machine'`, issuer, sub).Scan(&seen)
		if err != nil && !noRows(err) {
			return domain.User{}, HumanFlip{}, fmt.Errorf("store: read oidc user: %w", err)
		}
		if err == nil {
			if err := keyShareUserTenantsTx(ctx, tx, seen); err != nil {
				return domain.User{}, HumanFlip{}, err
			}
		}
		err = tx.QueryRow(ctx,
			`SELECT id, kind, is_global_admin FROM users
			  WHERE oidc_issuer = $1 AND oidc_sub = $2 FOR UPDATE`, issuer, sub).Scan(&id, &kind, &admin)
		if noRows(err) {
			if !domain.OIDCSubjectStorable(sub) {
				// FR-046 D5: no user under this identity, and its subject cannot be stored.
				return domain.User{}, HumanFlip{}, ErrOIDCSubjectTooLong
			}
			u, ierr := scanUser(tx.QueryRow(ctx,
				`INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
				 VALUES ($1, $2, $3, $4, 'human')
				 ON CONFLICT (oidc_issuer, oidc_sub) WHERE oidc_sub IS NOT NULL DO NOTHING
				 RETURNING `+userColumns,
				issuer, sub, email, displayName))
			if noRows(ierr) {
				continue // a concurrent transaction created the row: take the FOR UPDATE branch
			}
			if ierr != nil {
				return domain.User{}, HumanFlip{}, identityWriteErr(ierr, "store: insert human user: %w")
			}
			if err := tx.Commit(ctx); err != nil {
				return domain.User{}, HumanFlip{}, fmt.Errorf("store: commit upsert human user: %w", err)
			}
			return u, HumanFlip{}, nil
		}
		if err != nil {
			return domain.User{}, HumanFlip{}, fmt.Errorf("store: lock oidc user: %w", err)
		}

		var flip HumanFlip
		if kind == domain.UserKindMachine {
			if flip, err = stripMachineGrants(ctx, tx, id, email, admin); err != nil {
				return domain.User{}, HumanFlip{}, err
			}
		}
		u, err := scanUser(tx.QueryRow(ctx,
			`UPDATE users SET kind = 'human', email = $2, display_name = $3, updated_at = now(),
			        is_global_admin = CASE WHEN $4 THEN false ELSE is_global_admin END
			  WHERE id = $1
			 RETURNING `+userColumns,
			id, email, displayName, flip.Flipped))
		if err != nil {
			return domain.User{}, HumanFlip{}, fmt.Errorf("store: update human user: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return domain.User{}, HumanFlip{}, fmt.Errorf("store: commit upsert human user: %w", err)
		}
		return u, flip, nil
	}
	return domain.User{}, HumanFlip{}, errors.New("store: upsert human user: row neither found nor inserted")
}

// stripMachineGrants deletes every membership of a machine row that is becoming human and writes
// the audit trail: one instance-level row, and one row per organization that lost grants, so each
// organization's own audit log shows what its machine integration lost. The actor is the user.
func stripMachineGrants(ctx context.Context, tx pgx.Tx, userID, email string, wasAdmin bool) (HumanFlip, error) {
	flip := HumanFlip{Flipped: true, WasGlobalAdmin: wasAdmin}
	// The organizations of the grants FOR KEY SHARE and in id order (iter-0220, lock_order.go): each
	// organization's audit row below asks for its organization after the grants are deleted, and
	// DeleteOrganization holds the organization while its cascade waits for them. The caller took
	// them already, before the user's row (keyShareUserTenantsTx), and re-taking a held lock is free;
	// this statement still covers a grant committed between that lock and the user's row.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations
		 WHERE id IN (SELECT org_id FROM memberships WHERE user_id = $1)
		 ORDER BY id FOR KEY SHARE`, userID); err != nil {
		return HumanFlip{}, fmt.Errorf("store: key-share the grants' organizations: %w", err)
	}
	rows, err := tx.Query(ctx, `DELETE FROM memberships WHERE user_id = $1 RETURNING `+membershipColumns, userID)
	if err != nil {
		return HumanFlip{}, fmt.Errorf("store: revoke machine grants: %w", err)
	}
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			rows.Close()
			return HumanFlip{}, fmt.Errorf("store: scan revoked grant: %w", err)
		}
		flip.Revoked = append(flip.Revoked, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return HumanFlip{}, fmt.Errorf("store: revoke machine grants: %w", err)
	}
	sort.Slice(flip.Revoked, func(i, j int) bool {
		a, b := flip.Revoked[i], flip.Revoked[j]
		if a.OrgID != b.OrgID {
			return a.OrgID < b.OrgID
		}
		return a.ProjectID < b.ProjectID
	})

	audit := func(orgID *string, action, target string) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target) VALUES ($1, $2, false, $3, $4)`,
			orgID, userID, action, target); err != nil {
			return fmt.Errorf("store: audit machine flip: %w", err)
		}
		return nil
	}
	if err := audit(nil, "user.kind_human", fmt.Sprintf(
		"%s · user %s · machine became human on sign-in; revoked %d membership(s); global admin cleared: %v",
		email, userID, len(flip.Revoked), wasAdmin)); err != nil {
		return HumanFlip{}, err
	}
	byOrg := map[string][]string{}
	var orgs []string
	for _, m := range flip.Revoked {
		if _, ok := byOrg[m.OrgID]; !ok {
			orgs = append(orgs, m.OrgID)
		}
		byOrg[m.OrgID] = append(byOrg[m.OrgID], grantLabel(m))
	}
	for _, org := range orgs {
		if err := audit(&org, "member.revoke_machine_grants", fmt.Sprintf("%s · user %s · revoked: %s",
			email, userID, strings.Join(byOrg[org], "; "))); err != nil {
			return HumanFlip{}, err
		}
	}
	return flip, nil
}

func grantLabel(m domain.Membership) string {
	if m.ProjectID == "" {
		return "org " + m.OrgID + " role " + string(m.Role)
	}
	return "project " + m.ProjectID + " role " + string(m.Role)
}
