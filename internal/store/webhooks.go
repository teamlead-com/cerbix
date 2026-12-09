package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const webhookColumns = "id, org_id, project_id, url, secret, enabled, created_by, created_at"

// scanWebhook scans a row and decrypts the signing secret (a no-op for plaintext
// or when encryption is disabled).
func (s *Store) scanWebhook(row pgx.Row) (domain.Webhook, error) {
	var (
		h    domain.Webhook
		proj *string
	)
	if err := row.Scan(&h.ID, &h.OrgID, &proj, &h.URL, &h.Secret, &h.Enabled, &h.CreatedBy, &h.CreatedAt); err != nil {
		return domain.Webhook{}, err
	}
	if proj != nil {
		h.ProjectID = *proj
	}
	secretPlain, err := s.cipher.Decrypt(h.Secret)
	if err != nil {
		return domain.Webhook{}, fmt.Errorf("store: decrypt webhook secret: %w", err)
	}
	h.Secret = secretPlain
	return h, nil
}

// CreateWebhook inserts a webhook subscription (validated in domain). The signing
// secret is encrypted at rest when a cipher is configured.
//
// Its `webhook.create` audit row is written in its transaction, naming the actor (iter-0232 round 7,
// step 13).
func (s *Store) CreateWebhook(ctx context.Context, h domain.Webhook, actor AuditActor) (domain.Webhook, error) {
	if err := h.Validate(); err != nil {
		return domain.Webhook{}, fmt.Errorf("store: invalid webhook: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.Webhook{}, err
	}
	var projID *string
	if h.ProjectID != "" {
		projID = &h.ProjectID
	}
	encSecret, err := s.cipher.Encrypt(h.Secret)
	if err != nil {
		return domain.Webhook{}, fmt.Errorf("store: encrypt webhook secret: %w", err)
	}
	// The organization first (iter-0220, insertUnderOrgTx): a project's webhook checks the
	// organization and the project in one statement.
	var created domain.Webhook
	err = s.insertUnderOrgTx(ctx, h.OrgID, "", func(tx pgx.Tx) error {
		if h.ProjectID != "" {
			if err := keyShareProjectOfOrgTx(ctx, tx, h.OrgID, h.ProjectID); err != nil {
				return err
			}
		}
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		created, err = s.scanWebhook(tx.QueryRow(ctx,
			`INSERT INTO webhooks (org_id, project_id, url, secret, enabled, created_by)
			 VALUES ($1,$2,$3,$4,$5,$6) RETURNING `+webhookColumns,
			h.OrgID, projID, h.URL, encSecret, h.Enabled, h.CreatedBy))
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, created.OrgID, actor, "webhook.create", created.AuditTarget())
	})
	if errors.Is(err, ErrProjectNotInOrganization) {
		return domain.Webhook{}, err
	}
	if isOrgFKViolation(err, "webhooks") {
		return domain.Webhook{}, ErrNotFound
	}
	if err != nil {
		return domain.Webhook{}, fmt.Errorf("store: create webhook: %w", err)
	}
	return created, nil
}

// GetWebhook returns a webhook by id, or ErrNotFound.
func (s *Store) GetWebhook(ctx context.Context, id string) (domain.Webhook, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE id = $1`, id)
	h, err := s.scanWebhook(row)
	if noRows(err) {
		return domain.Webhook{}, ErrNotFound
	}
	if err != nil {
		return domain.Webhook{}, fmt.Errorf("store: get webhook: %w", err)
	}
	return h, nil
}

// ListWebhooksByOrg lists an org's webhooks, newest first.
func (s *Store) ListWebhooksByOrg(ctx context.Context, orgID string) ([]domain.Webhook, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+webhookColumns+` FROM webhooks WHERE org_id = $1 ORDER BY created_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("store: list webhooks: %w", err)
	}
	defer rows.Close()
	return s.collectWebhooks(rows)
}

// ListEnabledWebhooksForProject returns the enabled webhooks that apply to an
// incident in the given project: project-scoped hooks for that project, plus
// org-wide hooks (project_id NULL) of the project's organization.
func (s *Store) ListEnabledWebhooksForProject(ctx context.Context, projectID string) ([]domain.Webhook, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+webhookColumns+` FROM webhooks w
		 WHERE w.enabled AND (
		   w.project_id = $1
		   OR (w.project_id IS NULL AND w.org_id = (SELECT org_id FROM projects WHERE id = $1))
		 )
		 ORDER BY w.created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list enabled webhooks: %w", err)
	}
	defer rows.Close()
	return s.collectWebhooks(rows)
}

func (s *Store) collectWebhooks(rows pgx.Rows) ([]domain.Webhook, error) {
	var out []domain.Webhook
	for rows.Next() {
		h, err := s.scanWebhook(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan webhook: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate webhooks: %w", err)
	}
	return out, nil
}

// DeleteWebhook removes a webhook subscription, or answers ErrNotFound. Its `webhook.delete` audit row
// is written in its transaction, naming the actor and the webhook as it was deleted (iter-0232 round
// 7, step 13).
func (s *Store) DeleteWebhook(ctx context.Context, id string, actor AuditActor) error {
	return s.webhookActTx(ctx, id, actor, "webhook.delete", "delete webhook", func(tx pgx.Tx) (domain.Webhook, string, error) {
		h, err := s.scanWebhook(tx.QueryRow(ctx, `DELETE FROM webhooks WHERE id = $1 RETURNING `+webhookColumns, id))
		return h, h.AuditTarget(), err
	})
}

// SetWebhookEnabled pauses or resumes deliveries for a webhook. Disabled is
// not deleted: the secret and config survive; delivery listing filters on
// the flag already. Its `webhook.toggle` audit row is written in its transaction, naming the actor
// (iter-0232 round 7, step 13).
func (s *Store) SetWebhookEnabled(ctx context.Context, id string, enabled bool, actor AuditActor) error {
	return s.webhookActTx(ctx, id, actor, "webhook.toggle", "set webhook enabled", func(tx pgx.Tx) (domain.Webhook, string, error) {
		h, err := s.scanWebhook(tx.QueryRow(ctx,
			`UPDATE webhooks SET enabled = $2 WHERE id = $1 RETURNING `+webhookColumns, id, enabled))
		return h, h.ToggleAuditTarget(enabled), err
	})
}

// webhookActTx runs one write of a webhook row and its audit row in one transaction: the webhook's
// organization (read unlocked: a webhook never changes its organization), then the actor, then the row
// (lock_order.go). A webhook that does not exist is ErrNotFound.
func (s *Store) webhookActTx(ctx context.Context, id string, actor AuditActor, action, what string,
	write func(tx pgx.Tx) (domain.Webhook, string, error)) error {
	if err := actor.valid(); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID string
		if pgUUIDText(id) {
			err := tx.QueryRow(ctx, `SELECT org_id::text FROM webhooks WHERE id = $1`, id).Scan(&orgID)
			if err != nil && !noRows(err) {
				return fmt.Errorf("read the webhook's organization: %w", err)
			}
		}
		if err := keyShareOrgTx(ctx, tx, orgID); err != nil {
			return err
		}
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		h, target, err := write(tx)
		if noRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, h.OrgID, actor, action, target)
	})
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	return nil
}
