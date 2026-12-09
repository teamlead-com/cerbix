package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// insertAuditTx writes one audit row inside the act's own transaction (iter-0232 round 7, step 13):
// the act and its row are both written or neither is. Every audited act of a person or a token that
// internal/api starts writes its row here or through insertProjectAudit — none after its commit.
// orgID "" is an instance-level row (org_id NULL): a global admin's own acts and a person's own
// account. A zero-valued actor is refused before anything runs.
//
// An error here aborts the act. The actor's foreign key (audit_logs_actor_user_id_fkey) refuses the
// row of a person deleted while the act ran (23503): ActingUserGone, which the API answers 401 —
// nothing of the act is kept.
func insertAuditTx(ctx context.Context, tx pgx.Tx, orgID string, actor AuditActor, action, target string) error {
	if err := actor.valid(); err != nil {
		return err
	}
	var org *string
	if orgID != "" {
		org = &orgID
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target)
		 VALUES ($1, $2, $3, $4, $5)`,
		org, actor.userID(), actor.ViaToken, action, target); err != nil {
		return fmt.Errorf("store: audit %s: %w", action, err)
	}
	return nil
}

// keyShareActorTx takes the acting person's user row FOR KEY SHARE, after the act's tenant and before
// any other row of the act (iter-0232 round 7, step 13). DeleteUser takes the person's organizations
// FOR KEY SHARE, then the person FOR UPDATE, then cascades into the person's memberships and phone
// rows: an act that held one of those rows and only then asked for the person — the audit row's
// foreign key does, at the end of its INSERT — closed a cycle with it. Held here, the deletion waits
// for the act; an act that comes after a deletion holds nothing of the person and its audit row is
// refused (ActingUserGone). A token principal (no user) and an id that is not a uuid lock nothing.
func keyShareActorTx(ctx context.Context, tx pgx.Tx, actor AuditActor) error {
	if !pgUUIDText(actor.ActorUserID) {
		return nil
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, actor.ActorUserID).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the acting person: %w", err)
	}
	return nil
}

// auditListSQL is the one read shape both listings share. The only difference is the WHERE
// clause, so the enrichment join, the ordering and the bound cannot drift between an org's
// view and the instance's.
const auditListSQL = `
	SELECT a.id, a.org_id, a.actor_user_id, a.via_token, a.action, a.target, a.created_at,
	       u.email, u.display_name
	  FROM audit_logs a LEFT JOIN users u ON u.id = a.actor_user_id
	 WHERE %s
	 ORDER BY a.created_at DESC
	 LIMIT $%d`

// auditLimit clamps a caller's limit into the same window for every audit read.
func auditLimit(limit int) int {
	if limit <= 0 || limit > 500 {
		return 100
	}
	return limit
}

// ListAuditByOrg returns an org's audit entries, newest first (bounded by limit),
// enriched with the actor's current identity.
func (s *Store) ListAuditByOrg(ctx context.Context, orgID string, limit int) ([]domain.AuditEntry, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(auditListSQL, "a.org_id = $1", 2), orgID, auditLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()
	return scanAuditEntries(rows)
}

// ListGlobalAudit returns the INSTANCE-level entries — the ones a global admin's actions leave,
// which carry no organization (`insertAuditTx` stores an empty OrgID as NULL). They are deliberately
// a separate read rather than an org listing with a wider filter: an org admin must never see
// instance-level history, and a query that could be widened by a parameter is one authz bug away
// from doing exactly that.
func (s *Store) ListGlobalAudit(ctx context.Context, limit int) ([]domain.AuditEntry, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(auditListSQL, "a.org_id IS NULL", 1), auditLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list global audit: %w", err)
	}
	defer rows.Close()
	return scanAuditEntries(rows)
}

// scanAuditEntries reads the shared row shape. `org_id` is scanned as NULLABLE because an
// instance-level entry has none — scanning it into a plain string would fail on exactly the rows
// this listing exists for.
func scanAuditEntries(rows pgx.Rows) ([]domain.AuditEntry, error) {
	var out []domain.AuditEntry
	for rows.Next() {
		var (
			e                       domain.AuditEntry
			org, actor, email, name *string
		)
		if err := rows.Scan(&e.ID, &org, &actor, &e.ViaToken, &e.Action, &e.Target, &e.CreatedAt, &email, &name); err != nil {
			return nil, fmt.Errorf("store: scan audit: %w", err)
		}
		if org != nil {
			e.OrgID = *org
		}
		if actor != nil {
			e.ActorUserID = *actor
		}
		if email != nil {
			e.ActorEmail = *email
		}
		if name != nil {
			e.ActorName = *name
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate audit: %w", err)
	}
	return out, nil
}
