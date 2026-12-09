package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Session is a server-side session. The raw token is never stored; only its
// SHA-256 hash is persisted, and the raw token lives in the client cookie.
type Session struct {
	ID        string
	UserID    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// HashToken returns the hex SHA-256 of a raw session token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession persists a session for userID, keyed by the hash of the raw token. Every sign-in
// path creates its session here, so this is also where users.last_seen_at is stamped — in the
// same statement (iter-0205).
func (s *Store) CreateSession(ctx context.Context, userID, token string, expiresAt time.Time) (Session, error) {
	var sess Session
	err := s.pool.QueryRow(ctx,
		`WITH seen AS (UPDATE users SET last_seen_at = now() WHERE id = $2)
		 INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)
		 RETURNING id, user_id, created_at, expires_at`,
		HashToken(token), userID, expiresAt).
		Scan(&sess.ID, &sess.UserID, &sess.CreatedAt, &sess.ExpiresAt)
	if err != nil {
		// The person was deleted while they signed in (iter-0232 round 6, item 10): DeleteUser held
		// their row, and the session's foreign key met it gone (23503). There is no one to sign in.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "sessions_user_id_fkey" {
			return Session{}, fmt.Errorf("store: create session: the user was deleted: %w", ErrNotFound)
		}
		return Session{}, fmt.Errorf("store: create session: %w", err)
	}
	return sess, nil
}

// SessionByToken returns a non-expired session for the raw token, or ErrNotFound.
func (s *Store) SessionByToken(ctx context.Context, token string) (Session, error) {
	var sess Session
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, created_at, expires_at FROM sessions
		 WHERE token_hash = $1 AND expires_at > now()`,
		HashToken(token)).
		Scan(&sess.ID, &sess.UserID, &sess.CreatedAt, &sess.ExpiresAt)
	if noRows(err) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: session by token: %w", err)
	}
	return sess, nil
}

// DeleteSession removes the session for the raw token (idempotent).
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, HashToken(token)); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// DeleteSessionsByUser removes every session for a user EXCEPT the one whose raw
// token is exceptToken (pass "" to drop all). Called on a password change/reset so a
// stolen or stale session can't outlive the credential rotation, while the actor's
// current session stays valid. Returns the number of sessions removed.
func (s *Store) DeleteSessionsByUser(ctx context.Context, userID, exceptToken string) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		// A blank exceptToken hashes to a value no real token matches, so the
		// `<>` predicate keeps nothing — i.e. all of the user's sessions are dropped.
		`DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, HashToken(exceptToken))
	if err != nil {
		return 0, fmt.Errorf("store: delete sessions by user: %w", err)
	}
	return tag.RowsAffected(), nil
}

// UserSeenRefresh is how stale users.last_seen_at must be before a request refreshes it
// (iter-0205, func-admin-users.md "Last active").
const UserSeenRefresh = 5 * time.Minute

// TouchUserSeen refreshes users.last_seen_at for a request made with a session, but only when the
// stamp is absent or older than UserSeenRefresh — the guard is in the SQL, so several API
// processes cannot multiply the writes. updated_at is left alone: being seen is not an edit.
func (s *Store) TouchUserSeen(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE users SET last_seen_at = now()
		  WHERE id = $1 AND (last_seen_at IS NULL OR last_seen_at < now() - $2 * interval '1 second')`,
		userID, int(UserSeenRefresh/time.Second))
	if err != nil {
		return fmt.Errorf("store: touch user seen: %w", err)
	}
	return nil
}

// DeleteExpiredSessions removes sessions past their expiry and returns the count.
func (s *Store) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("store: delete expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
