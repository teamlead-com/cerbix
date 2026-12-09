package api

import (
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// settingsReady guards the instance-settings endpoints when the service isn't wired.
func (h *Handler) settingsReady(w http.ResponseWriter) bool {
	if h.settings == nil {
		writeError(w, http.StatusNotImplemented, "instance settings are not configurable in this deployment")
		return false
	}
	return true
}

// ── Branding (global-admin) ───────────────────────────────────────────────

func (h *Handler) getBranding(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, h.settings.Branding())
}

func (h *Handler) putBranding(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var b domain.Branding
	if !decodeJSON(w, r, &b) {
		return
	}
	sentSupportURL := b.SupportURL
	// Trimmed before it is checked, as setOIDCSettings trims post_logout_url (review of iter-0212,
	// P2-3): a pasted stray space is saved clean rather than refused.
	b.SupportURL = strings.TrimSpace(b.SupportURL)
	// FR-046 D1/D3: the five bounded fields, length before format; a value equal to the one in force
	// is not measured.
	if !h.settingsBounded(w, r, []settingsBound{
		{domain.FieldProductName, b.ProductName, b.ProductName, domain.ProductNameMax, func(s domain.InstanceSettings) string { return s.Branding.ProductName }},
		{domain.FieldLogoURL, b.LogoURL, b.LogoURL, domain.LogoURLMax(b.LogoURL), func(s domain.InstanceSettings) string { return s.Branding.LogoURL }},
		{domain.FieldFooterText, b.FooterText, b.FooterText, domain.BrandingTextMax, func(s domain.InstanceSettings) string { return s.Branding.FooterText }},
		{domain.FieldSupportURL, sentSupportURL, b.SupportURL, domain.URLMax, func(s domain.InstanceSettings) string { return s.Branding.SupportURL }},
		{domain.FieldAnnouncementText, b.Announcement.Text, b.Announcement.Text, domain.BrandingTextMax,
			func(s domain.InstanceSettings) string { return s.Branding.Announcement.Text }},
	}) {
		return
	}
	if err := b.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.settings.SaveBranding(r.Context(), b); err != nil {
		h.serverError(w, "save_branding", err)
		return
	}
	h.logEvent(r, "settings_saved", "group", "branding")
	writeJSON(w, http.StatusOK, h.settings.Branding())
}

// publicBranding exposes branding to unauthenticated clients (login page, public
// status pages). No secrets live in branding; the configured flag is omitted. A stored
// support_url that fails the rule — saved before the rule existed — is served as "" (S10).
func (h *Handler) publicBranding(w http.ResponseWriter, r *http.Request) {
	if h.settings == nil {
		writeJSON(w, http.StatusOK, map[string]any{"product_name": "cerbix"})
		return
	}
	b := h.settings.Branding()
	if !domain.SupportURLAllowed(b.SupportURL) {
		b.SupportURL = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"product_name": b.ProductName,
		"accent_color": b.AccentColor,
		"logo_url":     b.LogoURL,
		"footer_text":  b.FooterText,
		"support_url":  b.SupportURL,
		"announcement": b.Announcement,
	})
}

// ── Auth policy (global-admin) ────────────────────────────────────────────

func (h *Handler) getAuthPolicy(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, authPolicyOut(h.settings.AuthPolicy()))
}

func (h *Handler) putAuthPolicy(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var p domain.AuthPolicy
	if !decodeJSON(w, r, &p) {
		return
	}
	p.Normalize()
	if err := p.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.settings.SaveAuthPolicy(r.Context(), p); err != nil {
		h.serverError(w, "save_auth_policy", err)
		return
	}
	h.logEvent(r, "settings_saved", "group", "auth_policy")
	writeJSON(w, http.StatusOK, authPolicyOut(h.settings.AuthPolicy()))
}

// ── Alerting (global-admin) ───────────────────────────────────────────────

func (h *Handler) getAlerting(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, h.settings.Alerting())
}

func (h *Handler) putAlerting(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var a domain.Alerting
	if !decodeJSON(w, r, &a) {
		return
	}
	if err := a.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.settings.SaveAlerting(r.Context(), a); err != nil {
		h.serverError(w, "save_alerting", err)
		return
	}
	h.logEvent(r, "settings_saved", "group", "alerting")
	writeJSON(w, http.StatusOK, h.settings.Alerting())
}

// ── Monitor defaults (global-admin) ───────────────────────────────────────

func (h *Handler) getMonitorDefaults(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, h.settings.MonitorDefaults())
}

func (h *Handler) putMonitorDefaults(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var d domain.MonitorDefaults
	if !decodeJSON(w, r, &d) {
		return
	}
	if err := d.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.settings.SaveMonitorDefaults(r.Context(), d); err != nil {
		h.serverError(w, "save_monitor_defaults", err)
		return
	}
	h.logEvent(r, "settings_saved", "group", "monitor_defaults")
	writeJSON(w, http.StatusOK, h.settings.MonitorDefaults())
}

// ── Mail / SMTP (global-admin) ────────────────────────────────────────────

// mailSettingsView is the redacted read model: the SMTP password is never emitted,
// only whether one is stored.
type mailSettingsView struct {
	Configured    bool   `json:"configured"`
	Enabled       bool   `json:"enabled"`
	SMTPHost      string `json:"smtp_host"`
	SMTPPort      int    `json:"smtp_port"`
	SMTPUsername  string `json:"smtp_username"`
	PasswordSet   bool   `json:"smtp_password_set"`
	From          string `json:"from"`
	PublicBaseURL string `json:"public_base_url"`
	Deliverable   bool   `json:"deliverable"`
}

func mailView(m domain.MailSettings) mailSettingsView {
	return mailSettingsView{
		Configured: m.Configured, Enabled: m.Enabled, SMTPHost: m.SMTPHost, SMTPPort: m.SMTPPort,
		SMTPUsername: m.SMTPUsername, PasswordSet: m.SMTPPassword != "", From: m.From,
		PublicBaseURL: m.PublicBaseURL, Deliverable: m.Deliverable(),
	}
}

func (h *Handler) getMail(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, mailView(h.settings.Mail()))
}

func (h *Handler) putMail(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var body struct {
		Enabled       bool    `json:"enabled"`
		SMTPHost      string  `json:"smtp_host"`
		SMTPPort      int     `json:"smtp_port"`
		SMTPUsername  string  `json:"smtp_username"`
		SMTPPassword  *string `json:"smtp_password"` // omitted/null → keep stored password
		From          string  `json:"from"`
		PublicBaseURL string  `json:"public_base_url"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	// Preserve the stored password on a blank/omitted submit.
	password := ""
	if body.SMTPPassword != nil {
		password = *body.SMTPPassword
	}
	if strings.TrimSpace(password) == "" {
		password = h.settings.Mail().SMTPPassword
	}
	m := domain.MailSettings{
		Enabled: body.Enabled, SMTPHost: strings.TrimSpace(body.SMTPHost), SMTPPort: body.SMTPPort,
		SMTPUsername: body.SMTPUsername, SMTPPassword: password, From: strings.TrimSpace(body.From),
		PublicBaseURL: strings.TrimSpace(body.PublicBaseURL),
	}
	// FR-046 D1/D3: measured as stored (trimmed), unless sent exactly as the GET returns it now —
	// which includes a value of the configuration file while the group was never saved.
	if !h.settingsBounded(w, r, []settingsBound{
		{domain.FieldPublicBaseURL, body.PublicBaseURL, m.PublicBaseURL, domain.URLMax, func(s domain.InstanceSettings) string { return s.Mail.PublicBaseURL }},
	}) {
		return
	}
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.settings.SaveMail(r.Context(), m); err != nil {
		h.serverError(w, "save_mail", err)
		return
	}
	h.logEvent(r, "settings_saved", "group", "mail")
	writeJSON(w, http.StatusOK, mailView(h.settings.Mail()))
}

// settingsBound is one D1 field of a whole-group settings write (FR-046 D3): the value as sent, the
// value as the door stores it (trimmed where the door trims), its limit in characters, and where the
// group's GET finds it in the settings in force.
type settingsBound struct {
	field   string
	sent    string
	stored  string
	max     int
	inForce func(domain.InstanceSettings) string
}

// settingsBounded applies D3 to the bounded fields of a settings write: a value within its limit as
// stored goes through today's path; one over it goes through today's path only when it is byte for
// byte what the group's GET would return now — read from the database for the request, never from
// the settings cache — and is refused with D2's sentence
// otherwise. The row is read only when a value is over its limit, so a write within the limits does
// exactly what it did before. It answers the refusal (or a read failure) and reports false.
func (h *Handler) settingsBounded(w http.ResponseWriter, r *http.Request, fields []settingsBound) bool {
	var cur *domain.InstanceSettings
	for _, f := range fields {
		err := domain.CheckNewText(f.field, f.stored, f.max)
		if err == nil {
			continue
		}
		if cur == nil {
			s, lerr := h.settings.InForce(r.Context())
			if lerr != nil {
				h.serverError(w, "settings_in_force", lerr)
				return false
			}
			cur = &s
		}
		if f.sent == f.inForce(*cur) {
			continue
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}
