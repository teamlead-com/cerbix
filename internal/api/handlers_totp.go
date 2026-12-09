package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/totp"
)

const totpIssuer = "cerbix"

// totpEnroll generates a pending TOTP secret for the current user (2FA not yet
// enabled) and returns it plus an otpauth:// URI for the authenticator app.
func (h *Handler) totpEnroll(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "2FA is for interactive local accounts")
		return
	}
	// Only local accounts have a password; OIDC users get MFA from their provider.
	if _, err := h.store.PasswordHashByID(r.Context(), p.UserID); err != nil {
		writeError(w, http.StatusBadRequest, "two-factor auth is only for local accounts")
		return
	}
	// Refuse to re-enroll an already-enabled account: overwriting the live secret would
	// break the user's authenticator and lock them out (they must disable TOTP first).
	if _, enabled, err := h.store.GetTOTP(r.Context(), p.UserID); err == nil && enabled {
		writeError(w, http.StatusBadRequest, "two-factor auth is already enabled; disable it before re-enrolling")
		return
	}
	secret, err := totp.GenerateSecret()
	if err != nil {
		h.serverError(w, "totp_generate", err)
		return
	}
	// The check above is advisory; this write is the guard: it never replaces the secret of an
	// enabled 2FA, so a confirmation that commits between the check and here is not undone.
	if err := h.store.SetTOTPSecret(r.Context(), p.UserID, secret); err != nil {
		if errors.Is(err, store.ErrTOTPAlreadyEnabled) {
			writeError(w, http.StatusBadRequest, "two-factor auth is already enabled; disable it before re-enrolling")
			return
		}
		// The person was deleted while enrolling (iter-0232 round 7): as GET /me answers it.
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h.serverError(w, "totp_set_secret", err)
		return
	}
	u, _ := h.store.GetUser(r.Context(), p.UserID)
	account := u.Email
	if account == "" {
		account = p.UserID
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret, "uri": totp.URI(secret, account, totpIssuer)})
}

// totpEnable confirms enrollment by verifying a code against the pending secret,
// enables 2FA, and returns freshly-generated single-use recovery codes.
func (h *Handler) totpEnable(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "2FA is for interactive local accounts")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	secret, enabled, err := h.store.GetTOTP(r.Context(), p.UserID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.serverError(w, "totp_get", err)
		return
	}
	if err != nil || secret == "" {
		writeError(w, http.StatusBadRequest, "start enrollment first")
		return
	}
	if enabled {
		writeError(w, http.StatusBadRequest, "two-factor auth is already enabled")
		return
	}
	// The step is NOT recorded here (sec-hardening-2 H-7): a person who enables 2FA and signs in
	// with the same code inside the same 30 s must succeed both times. The confirmation is made
	// single-use by EnableTOTP's own guard instead.
	if _, ok := totp.Validate(secret, body.Code); !ok {
		writeError(w, http.StatusBadRequest, "code did not match — check the time on your device")
		return
	}
	// The recovery codes are stored in the SAME transaction that flips the enabled flag, and only
	// if 2FA is not enabled yet: the account is never TOTP-required without recovery codes (a
	// permanent lockout on a lost device), and of concurrent confirmations exactly one enables and
	// stores the codes it shows — a loser writes nothing.
	codes, hashes, err := generateRecoveryCodes(8)
	if err != nil {
		h.serverError(w, "totp_recovery_generate", err)
		return
	}
	// EnableTOTP is given the secret the code was validated against and refuses if the stored one
	// changed since this handler read it (a concurrent disable or re-enrollment).
	if err := h.store.EnableTOTP(r.Context(), p.UserID, secret, hashes); err != nil {
		if errors.Is(err, store.ErrTOTPAlreadyEnabled) {
			writeError(w, http.StatusBadRequest, "two-factor auth is already enabled")
			return
		}
		if errors.Is(err, store.ErrTOTPSecretChanged) {
			writeError(w, http.StatusBadRequest, "the pending two-factor setup changed — start enrollment again")
			return
		}
		// The person was deleted after the read above (iter-0232 round 6, item 10): nothing is
		// pending for them any more — the answer the read itself gives a person it does not find.
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "start enrollment first")
			return
		}
		h.serverError(w, "totp_enable", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

// totpDisable turns off 2FA after re-verifying the account password.
func (h *Handler) totpDisable(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "2FA is for interactive local accounts")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	hash, err := h.store.PasswordHashByID(r.Context(), p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "not a local account")
		return
	}
	if err != nil {
		h.serverError(w, "password_hash", err)
		return
	}
	if ok, verr := auth.VerifyPassword(hash, body.Password); verr != nil || !ok {
		writeError(w, http.StatusBadRequest, "incorrect password")
		return
	}
	if err := h.store.DisableTOTP(r.Context(), p.UserID); err != nil {
		h.serverError(w, "totp_disable", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// generateRecoveryCodes returns n random codes plus their store hashes.
func generateRecoveryCodes(n int) (codes, hashes []string, err error) {
	for i := 0; i < n; i++ {
		b := make([]byte, 5)
		if _, err = rand.Read(b); err != nil {
			return nil, nil, err
		}
		code := hex.EncodeToString(b) // 10 hex chars
		codes = append(codes, code)
		hashes = append(hashes, store.HashToken(code))
	}
	return codes, hashes, nil
}
