package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// oidcSettingsView is the redacted read model for the settings API. The client
// secret is never emitted; only whether one is stored.
type oidcSettingsView struct {
	Configured      bool     `json:"configured"` // a DB override row exists (config file no longer in effect)
	Active          bool     `json:"active"`     // the provider is currently built and serving
	Enabled         bool     `json:"enabled"`
	Issuer          string   `json:"issuer"`
	ClientID        string   `json:"client_id"`
	ClientSecretSet bool     `json:"client_secret_set"`
	RedirectURL     string   `json:"redirect_url"`
	Scopes          []string `json:"scopes"`
	PostLogoutURL   string   `json:"post_logout_url"`
	ButtonLabel     string   `json:"button_label"`
	BootstrapAdmins []string `json:"bootstrap_admins"`
	MachineClients  []string `json:"machine_clients"`
	ReloadError     string   `json:"reload_error,omitempty"` // set when a save could not build the provider (e.g. IdP unreachable)
}

// getOIDCSettings returns the instance-wide OIDC override (global-admin only), with
// the client secret redacted. When no override is saved, Configured is false and the
// config-file bootstrap (if any) is what's in effect.
func (h *Handler) getOIDCSettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	view := oidcSettingsView{Active: h.oidc != nil && h.oidc.OIDCActive(), Scopes: []string{}, BootstrapAdmins: []string{}, MachineClients: []string{}}
	s, err := h.store.GetOIDCSettings(r.Context())
	if err == nil {
		view.Configured = true
		view.Enabled = s.Enabled
		view.Issuer = s.Issuer
		view.ClientID = s.ClientID
		view.ClientSecretSet = s.ClientSecret != ""
		view.RedirectURL = s.RedirectURL
		view.Scopes = nonNilStrings(s.Scopes)
		view.PostLogoutURL = s.PostLogoutURL
		view.ButtonLabel = s.ButtonLabel
		view.BootstrapAdmins = nonNilStrings(s.BootstrapAdmins)
		view.MachineClients = nonNilStrings(s.MachineClients)
	} else if !errors.Is(err, store.ErrNotFound) {
		h.serverError(w, "get_oidc_settings", err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// setOIDCSettings persists the OIDC override and rebuilds the live provider
// (global-admin only). Once saved, the DB override is authoritative and the YAML
// oidc: block is ignored. A blank client secret preserves the stored one. If the
// provider can't be built (e.g. the IdP is unreachable), the settings are still
// saved and Active is reported false — the background reloader keeps retrying.
func (h *Handler) setOIDCSettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	if h.oidc == nil {
		writeError(w, http.StatusNotImplemented, "oidc is not configurable in this deployment")
		return
	}
	var body struct {
		Enabled         bool     `json:"enabled"`
		Issuer          string   `json:"issuer"`
		ClientID        string   `json:"client_id"`
		ClientSecret    *string  `json:"client_secret"` // pointer: omitted/null → keep stored secret
		RedirectURL     string   `json:"redirect_url"`
		Scopes          []string `json:"scopes"`
		PostLogoutURL   string   `json:"post_logout_url"`
		ButtonLabel     string   `json:"button_label"`
		BootstrapAdmins []string `json:"bootstrap_admins"`
		// pointer: omitted/null → keep the stored list (a script written before the field existed
		// must not silently turn the bearer path off); [] clears it.
		MachineClients *[]string `json:"machine_clients"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !h.oidcBounded(w, r, body.Issuer, body.ButtonLabel) {
		return
	}
	body.Issuer = strings.TrimSpace(body.Issuer)
	body.ClientID = strings.TrimSpace(body.ClientID)
	body.RedirectURL = strings.TrimSpace(body.RedirectURL)
	body.PostLogoutURL = strings.TrimSpace(body.PostLogoutURL)
	// The SPA navigates to it with window.location.assign after sign-out (sec-hardening-2 H-9b), so
	// it is a DOM sink: a local path or http(s) with a host, nothing else. LogoutHandler checks it
	// again when serving it, for rows saved before this check existed.
	if !domain.PostLogoutURLAllowed(body.PostLogoutURL) {
		writeError(w, http.StatusBadRequest, "post_logout_url must be a local path (/…, not //…, no backslash or control character) or an http(s) URL with a host")
		return
	}
	if body.Enabled {
		if body.Issuer == "" || body.ClientID == "" || body.RedirectURL == "" {
			writeError(w, http.StatusBadRequest, "issuer, client_id and redirect_url are required when SSO is enabled")
			return
		}
	}

	// The stored row, when a preserved field needs it.
	var cur domain.OIDCSettings
	secret := ""
	if body.ClientSecret != nil {
		secret = *body.ClientSecret
	}
	if strings.TrimSpace(secret) == "" || body.MachineClients == nil {
		stored, err := h.store.GetOIDCSettings(r.Context())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			h.serverError(w, "get_oidc_settings", err)
			return
		}
		cur = stored
	}
	// Preserve the stored secret when the client sends an empty/omitted one.
	if strings.TrimSpace(secret) == "" {
		secret = cur.ClientSecret
	}
	requested := cur.MachineClients
	if body.MachineClients != nil {
		requested = *body.MachineClients
	}
	// A kept list is re-checked too: the client_id may have just changed to one of its entries.
	machineClients, err := domain.NormalizeMachineClients(requested, body.ClientID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	settings := domain.OIDCSettings{
		Enabled:         body.Enabled,
		Issuer:          body.Issuer,
		ClientID:        body.ClientID,
		ClientSecret:    secret,
		RedirectURL:     body.RedirectURL,
		Scopes:          nonNilStrings(body.Scopes),
		PostLogoutURL:   body.PostLogoutURL,
		ButtonLabel:     strings.TrimSpace(body.ButtonLabel),
		BootstrapAdmins: nonNilStrings(body.BootstrapAdmins),
		MachineClients:  machineClients,
	}
	if err := h.store.UpsertOIDCSettings(r.Context(), settings); err != nil {
		h.serverError(w, "upsert_oidc_settings", err)
		return
	}

	// Rebuild the live provider from the just-saved settings. A build failure is not
	// fatal to the save — report it so the admin knows SSO isn't active yet.
	view := oidcSettingsView{
		Configured: true, Enabled: settings.Enabled, Issuer: settings.Issuer, ClientID: settings.ClientID,
		ClientSecretSet: settings.ClientSecret != "", RedirectURL: settings.RedirectURL,
		Scopes: settings.Scopes, PostLogoutURL: settings.PostLogoutURL, ButtonLabel: settings.ButtonLabel,
		BootstrapAdmins: settings.BootstrapAdmins,
		MachineClients:  settings.MachineClients,
	}
	if err := h.oidc.SyncOIDC(r.Context()); err != nil {
		// The identity provider's own answer (discovery refused, unreachable) is the diagnostic
		// reload_error is documented to be. The settings read back failing is the server's: logged,
		// reported with a sentence of its own (iter-0232 item 19).
		view.ReloadError = err.Error()
		if errors.Is(err, auth.ErrOIDCSettingsUnreadable) {
			h.logger.Warn("oidc_reload_settings_unreadable", "error", err.Error())
			view.ReloadError = "the saved settings could not be read back; single sign-on was not reloaded"
		}
	}
	view.Active = h.oidc.OIDCActive()
	writeJSON(w, http.StatusOK, view)
}

// oidcBounded applies FR-046 D1/D3 to the issuer (bytes) and the button label (characters), each
// measured trimmed, as the door stores it. A value over its limit passes only when it is byte for
// byte what GET /api/v1/settings/oidc returns now — the stored row, or "" when nothing was saved, so
// SSO settings that exist only in the configuration file are measured on their first save. The row
// is read only when a value is over its limit.
func (h *Handler) oidcBounded(w http.ResponseWriter, r *http.Request, issuer, label string) bool {
	var cur *domain.OIDCSettings
	inForce := func() (domain.OIDCSettings, bool) {
		if cur == nil {
			s, err := h.store.GetOIDCSettings(r.Context())
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				h.serverError(w, "get_oidc_settings", err)
				return domain.OIDCSettings{}, false
			}
			cur = &s
		}
		return *cur, true
	}
	if err := domain.CheckNewTextBytes(domain.FieldIssuer, strings.TrimSpace(issuer), domain.OIDCIssuerMaxBytes); err != nil {
		s, ok := inForce()
		if !ok {
			return false
		}
		if issuer != s.Issuer {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
	}
	if err := domain.CheckNewText(domain.FieldButtonLabel, strings.TrimSpace(label), domain.ButtonLabelMax); err != nil {
		s, ok := inForce()
		if !ok {
			return false
		}
		if label != s.ButtonLabel {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
	}
	return true
}

// nonNilStrings guarantees a JSON array (not null) for optional string slices.
func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
