package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// ErrTelephonyNotConfigured: the telephony group was never saved, so there is no route key to replace
// (§5.1, R39).
var ErrTelephonyNotConfigured = errors.New("store: telephony is not configured")

const (
	routeKeyLen      = 22
	routeKeyAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// newTelephonyRouteKey is 22 characters of [A-Za-z0-9] (~131 bits) from crypto/rand (R2). A byte of
// 248 or more is drawn again: 248 is the largest multiple of 62 a byte holds, so `% 62` is uniform.
func newTelephonyRouteKey() (string, error) {
	key := make([]byte, 0, routeKeyLen)
	buf := make([]byte, 32)
	for len(key) < routeKeyLen {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("store: draw a route key: %w", err)
		}
		for _, b := range buf {
			if b >= 248 {
				continue
			}
			key = append(key, routeKeyAlphabet[int(b)%len(routeKeyAlphabet)])
			if len(key) == routeKeyLen {
				break
			}
		}
	}
	return string(key), nil
}

// ensureInstanceRouteKeyTx creates the instance's route key when there is none and never changes an
// existing one (R2): the first save of the telephony group calls it in its own transaction.
func ensureInstanceRouteKeyTx(ctx context.Context, tx dbConn) error {
	key, err := newTelephonyRouteKey()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO telephony_routes (route_key, scope) VALUES ($1, 'instance')
		ON CONFLICT DO NOTHING`, key); err != nil {
		return fmt.Errorf("store: create the instance route key: %w", err)
	}
	return nil
}

// TelephonyInbound is the `inbound` object of the stored group (§5.1): its state and URLs under the
// instance's route key. Nothing is opened: no secret is read.
func (s *Store) TelephonyInbound(ctx context.Context) (domain.TelephonyInbound, error) {
	ts, err := s.GetTelephonySettings(ctx)
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	key, err := instanceRouteKeyTx(ctx, s.pool)
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	return domain.NewTelephonyInbound(ts, key), nil
}

// RegenerateTelephonyRoutes replaces the instance's route key (§5.1) and audits it in ONE
// transaction: the old key selects nothing once it commits, the audit row `telephony.routes.regenerate`
// (target `telephony routes · instance`, never a key; the organization is NULL) commits with it or the
// key is not rotated, and the answer is built from the key this call wrote. ErrTelephonyNotConfigured
// when there is no key yet (R39), with nothing written. Allowed in every inbound state.
func (s *Store) RegenerateTelephonyRoutes(ctx context.Context, actor AuditActor) (domain.TelephonyInbound, error) {
	if err := actor.valid(); err != nil {
		return domain.TelephonyInbound{}, err
	}
	key, err := newTelephonyRouteKey()
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	var in domain.TelephonyInbound
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var written string
		err := tx.QueryRow(ctx, `UPDATE telephony_routes SET route_key = $1 WHERE scope = 'instance' RETURNING route_key`, key).
			Scan(&written)
		if noRows(err) {
			return ErrTelephonyNotConfigured
		}
		if err != nil {
			return fmt.Errorf("store: regenerate the instance route key: %w", err)
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT telephony FROM instance_settings WHERE id = true`).Scan(&raw)
		ts := domain.DefaultTelephonySettings()
		switch {
		case noRows(err):
		case err != nil:
			return fmt.Errorf("store: get telephony settings: %w", err)
		default:
			if ts, err = s.decodeTelephony(raw); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target)
			VALUES (NULL, $1, $2, 'telephony.routes.regenerate', 'telephony routes · instance')`,
			actor.userID(), actor.ViaToken); err != nil {
			return fmt.Errorf("store: audit telephony.routes.regenerate: %w", err)
		}
		in = domain.NewTelephonyInbound(ts, written)
		return nil
	})
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	return in, nil
}

// TelephonyRouteByKey is the route whose key is exactly key; ErrNotFound otherwise. The comparison is
// an equality on the primary key — case, prefix and length all matter.
func (s *Store) TelephonyRouteByKey(ctx context.Context, key string) (domain.TelephonyRoute, error) {
	var r domain.TelephonyRoute
	var project *string
	err := s.pool.QueryRow(ctx,
		`SELECT route_key, scope, project_id::text FROM telephony_routes WHERE route_key = $1`, key).
		Scan(&r.Key, &r.Scope, &project)
	if noRows(err) {
		return domain.TelephonyRoute{}, ErrNotFound
	}
	if err != nil {
		return domain.TelephonyRoute{}, fmt.Errorf("store: telephony route by key: %w", err)
	}
	if project != nil {
		r.ProjectID = *project
	}
	return r, nil
}

// instanceRouteKeyTx is the instance's route key (§5.1, R2, R3), read on q — the pool, or the
// transaction a reservation, a retry claim or a settings read runs in (R4) — or "" when there is none:
// the telephony group was never saved, so there is no key yet. The key selects a configuration; it is
// never logged and never an audit target.
func instanceRouteKeyTx(ctx context.Context, q dbConn) (string, error) {
	var key string
	err := q.QueryRow(ctx, `SELECT route_key FROM telephony_routes WHERE scope = 'instance'`).Scan(&key)
	if noRows(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: instance route key: %w", err)
	}
	return key, nil
}
