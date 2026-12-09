package store

import (
	"context"
	"fmt"
	"time"
)

// CreatePasswordResetToken stores a single-use password-reset token hash for a
// user with the given expiry. Only the hash is persisted. ErrNotFound when the user does not exist —
// deleted after the caller read their credential, met at the token's foreign key on its user
// (iter-0232 round 7).
func (s *Store) CreatePasswordResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO password_reset_tokens (user_id, token_hash, expires_at) VALUES ($1, $2, $3)`,
		userID, tokenHash, expiresAt)
	if isFKViolationOn(err, "password_reset_tokens_user_id_fkey") {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: create password reset token: %w", err)
	}
	return nil
}

// ConsumePasswordResetToken atomically marks a valid (unused, unexpired) token as
// used and returns its user id. Returns ErrNotFound when the token is unknown,
// already used, or expired.
func (s *Store) ConsumePasswordResetToken(ctx context.Context, tokenHash string) (string, error) {
	var userID string
	err := s.pool.QueryRow(ctx,
		`UPDATE password_reset_tokens SET used_at = now()
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()
		  RETURNING user_id`, tokenHash).Scan(&userID)
	if noRows(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: consume password reset token: %w", err)
	}
	return userID, nil
}

// ResetPasswordWithToken consumes a valid reset token, sets the new password hash and revokes
// every session of the user in ONE transaction, so a failure to write the password never burns
// the token (leaving the user with a dead link and an unchanged password). Returns the affected
// user id. ErrNotFound if the token is unknown/used/expired or the user is gone.
//
// The user's row is locked FIRST, before the token (iter-0220 § 7 item 3): DeleteUser locks the user
// FOR UPDATE and then, deleting it, cascades into the reset tokens. Taking the token first and the
// user second (its password UPDATE) closed a cycle with a deletion in between (40P01). The token's
// user is found by an unlocked read — a token's user never changes — and the consuming UPDATE then
// re-checks everything under the user's lock, so the token stays single-use: of two resets with one
// token, the second waits for the first at the user and finds the token used.
func (s *Store) ResetPasswordWithToken(ctx context.Context, tokenHash, passwordHash string) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("store: begin reset password: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var userID string
	err = tx.QueryRow(ctx,
		`SELECT user_id FROM password_reset_tokens
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()`, tokenHash).Scan(&userID)
	if noRows(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: find reset token: %w", err)
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID).Scan(&one)
	if noRows(err) {
		return "", ErrNotFound // user deleted concurrently: its tokens went with it
	}
	if err != nil {
		return "", fmt.Errorf("store: lock user for reset: %w", err)
	}
	err = tx.QueryRow(ctx,
		`UPDATE password_reset_tokens SET used_at = now()
		  WHERE token_hash = $1 AND user_id = $2 AND used_at IS NULL AND expires_at > now()
		  RETURNING user_id`, tokenHash, userID).Scan(&userID)
	if noRows(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: consume reset token: %w", err)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE users SET password_hash = $2, updated_at = now() WHERE id = $1`, userID, passwordHash)
	if err != nil {
		return "", fmt.Errorf("store: reset set password: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", ErrNotFound // user deleted between token issue and reset → rollback consumes nothing
	}
	// sec-hardening-2 H-5 (amends D-0139 item 3): a reset is what an owner does when the password
	// is believed compromised — every existing session dies with it, in this transaction. A failed
	// delete rolls back the token and the hash too. API tokens are not touched.
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
		return "", fmt.Errorf("store: reset revoke sessions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("store: commit reset password: %w", err)
	}
	return userID, nil
}
