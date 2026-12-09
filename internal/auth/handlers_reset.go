package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// resetTokenTTL is how long a password-reset link stays valid.
const resetTokenTTL = time.Hour

// ResetRequestHandler starts a self-service password reset: it emails a one-time
// reset link to the address if it belongs to a local account. The response is
// always 200 with a generic message so it can't be used to enumerate accounts.
func (a *Authenticator) ResetRequestHandler(w http.ResponseWriter, r *http.Request) {
	if refuseNonJSON(w, r) {
		return
	}
	ip := clientIP(r, a.trustedProxies, a.trustedProxyNets)
	if !a.limits.perIP.allow("reset|"+ip, time.Now()) {
		writeJSONError(w, http.StatusTooManyRequests, "too many requests, try again later")
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// The email is looked up as text: a NUL or bytes that are not UTF-8 are the request's, refused
	// before the database is asked (iter-0232 round 4). The answer tells nothing of any account.
	if domain.UnstorableText(body.Email) {
		writeJSONError(w, http.StatusBadRequest, domain.UnstorableTextSentence)
		return
	}
	if !a.limits.perIPEmail.allow("reset|"+ip+"|"+normalizeEmail(body.Email), time.Now()) {
		writeJSONError(w, http.StatusTooManyRequests, "too many requests, try again later")
		return
	}
	email := strings.TrimSpace(body.Email)
	// Always respond the same way; do the work best-effort behind the uniform reply.
	defer func() {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}()
	if email == "" || !a.resetEnabled() {
		return
	}
	cred, err := a.store.LocalCredentialByEmail(r.Context(), email)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			a.logStoreError("reset_lookup", err)
		}
		return // unknown/non-local email → silent (no enumeration)
	}
	token, err := randToken()
	if err != nil {
		a.logger.Error("reset_token_generate_failed", "error", err.Error())
		return
	}
	if err := a.store.CreatePasswordResetToken(r.Context(), cred.UserID, store.HashToken(token), time.Now().Add(resetTokenTTL)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The person was deleted after their credential was read (iter-0232 round 7): no one to
			// reset, as for an unknown address — not a store failure.
			a.logger.Info("reset_user_deleted_meanwhile", "user_id", cred.UserID)
			return
		}
		a.logStoreError("reset_token_store", err)
		return
	}
	link := strings.TrimRight(a.mailer.BaseURL(), "/") + "/reset?token=" + token
	subject := "Reset your cerbix password"
	msg := "Someone requested a password reset for your cerbix account.\n\n" +
		"Open this link to choose a new password (valid for 1 hour):\n" + link +
		"\n\nIf you didn't request this, you can ignore this email."
	if err := a.mailer.Send(email, subject, msg); err != nil {
		a.logger.Error("reset_email_send_failed", "error", err.Error())
		return
	}
	a.logger.Info("password_reset_requested", "user_id", cred.UserID)
}

// ResetConfirmHandler completes a reset: it consumes a valid token and sets the
// new password. Tokens are single-use and expire after resetTokenTTL.
func (a *Authenticator) ResetConfirmHandler(w http.ResponseWriter, r *http.Request) {
	if refuseNonJSON(w, r) {
		return
	}
	// sec-hardening-2 H-6: limited per IP BEFORE the body is read — this path runs Argon2id
	// (64 MiB) before it looks at the token.
	if !a.limits.perIP.allow("reset|"+clientIP(r, a.trustedProxies, a.trustedProxyNets), time.Now()) {
		writeJSONError(w, http.StatusTooManyRequests, "too many requests, try again later")
		return
	}
	var body struct {
		Token       string `json:"token"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// Live policy (DB → config → default), not the startup config snapshot.
	if len(body.NewPassword) < a.authPolicy().MinPasswordLen {
		writeJSONError(w, http.StatusBadRequest, "new password too short")
		return
	}
	if len(body.NewPassword) > MaxPasswordBytes {
		writeJSONError(w, http.StatusBadRequest, "new password too long")
		return
	}
	// Hash BEFORE touching the token (Argon2 can fail / be slow) — a hash failure must not
	// consume the link. Then consume the token AND set the password atomically, so a write
	// failure never burns a valid link with the password left unchanged.
	hash, err := HashPassword(body.NewPassword)
	if err != nil {
		a.logger.Error("reset_hash_failed", "error", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	userID, err := a.store.ResetPasswordWithToken(r.Context(), store.HashToken(strings.TrimSpace(body.Token)), hash)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusBadRequest, "invalid or expired reset link")
		return
	}
	if err != nil {
		a.storeFailed(w, "reset_password", err)
		return
	}
	a.logger.Info("password_reset_completed", "user_id", userID)
	w.WriteHeader(http.StatusNoContent)
}

// writeJSONError writes a JSON {"error": msg} with the given status.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
