package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const agentTokenColumns = "id, name, region, created_at, revoked_at"

// CreateAgentToken inserts a pull-agent token, storing only the supplied hash, and its
// `agenttoken.create` audit row (instance-level) in the same transaction, naming the actor.
func (s *Store) CreateAgentToken(ctx context.Context, name, region, hash string, actor AuditActor) (domain.AgentToken, error) {
	if err := actor.valid(); err != nil {
		return domain.AgentToken{}, err
	}
	var created domain.AgentToken
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		created, err = scanAgentToken(tx.QueryRow(ctx,
			`INSERT INTO agent_tokens (name, region, token_hash) VALUES ($1,$2,$3) RETURNING `+agentTokenColumns,
			name, region, hash))
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, "", actor, "agenttoken.create", AgentTokenAuditTarget(created))
	})
	if err != nil {
		return domain.AgentToken{}, fmt.Errorf("store: create agent token: %w", err)
	}
	return created, nil
}

// ResolveAgentTokenRegion returns the region a live (non-revoked) token authorizes.
func (s *Store) ResolveAgentTokenRegion(ctx context.Context, hash string) (region string, ok bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT region FROM agent_tokens WHERE token_hash = $1 AND revoked_at IS NULL`, hash).Scan(&region)
	if noRows(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: resolve agent token: %w", err)
	}
	return region, true, nil
}

// ListAgentTokens returns all agent tokens (newest first), without the secret.
func (s *Store) ListAgentTokens(ctx context.Context) ([]domain.AgentToken, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+agentTokenColumns+` FROM agent_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list agent tokens: %w", err)
	}
	defer rows.Close()
	var out []domain.AgentToken
	for rows.Next() {
		t, err := scanAgentToken(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan agent token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAgentToken marks a token revoked (idempotent) and reports whether THIS call revoked it: false
// for a token that was already revoked, which stays as it was and writes no audit row (item 20,
// iter-0232). ErrNotFound if it does not exist. Two concurrent revokes of a live token: the second
// UPDATE waits for the first's row lock, re-reads the row and finds it revoked — one true. A revoke
// that changed the token writes its `agenttoken.revoke` row (instance-level) in its transaction,
// naming the token as the revoked row holds it.
func (s *Store) RevokeAgentToken(ctx context.Context, id string, actor AuditActor) (bool, error) {
	if err := actor.valid(); err != nil {
		return false, err
	}
	revoked := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		t, err := scanAgentToken(tx.QueryRow(ctx,
			`UPDATE agent_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL
			 RETURNING `+agentTokenColumns, id))
		if noRows(err) {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_tokens WHERE id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrNotFound
			}
			return nil
		}
		if err != nil {
			return err
		}
		revoked = true
		return insertAuditTx(ctx, tx, "", actor, "agenttoken.revoke", AgentTokenAuditTarget(t))
	})
	if errors.Is(err, ErrNotFound) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("store: revoke agent token: %w", err)
	}
	return revoked, nil
}

func scanAgentToken(row pgx.Row) (domain.AgentToken, error) {
	var t domain.AgentToken
	if err := row.Scan(&t.ID, &t.Name, &t.Region, &t.CreatedAt, &t.RevokedAt); err != nil {
		return domain.AgentToken{}, err
	}
	return t, nil
}
