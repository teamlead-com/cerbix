package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// Telephony settings (FR-041a §4.1). Global admin only. The two secrets — Twilio's auth token and the
// generic_http headers map — are written here and never read back: the view says only whether each
// is stored. A blank or omitted secret keeps what is stored; generic_http.headers_clear removes the
// headers.

// Machine reasons of the telephony settings refusals (R7).
const (
	reasonEncryptionKeyMissing = "encryption_key_missing"
	reasonHeadersConflict      = "headers_conflict"
	reasonTemplateInvalid      = "template_invalid"
	reasonServicesWithoutRoute = "services_without_route"
	// reasonTelephonyNotConfigured: Regenerate URLs before the group was first saved (§5.1, R39).
	reasonTelephonyNotConfigured = "telephony_not_configured"
)

// setTelephonySettingsRequest is the PUT body (openapi SetTelephonySettings). A whole-group write:
// every non-secret field is what the request says.
type setTelephonySettingsRequest struct {
	Enabled           *bool                           `json:"enabled" contract:"required"`
	Provider          string                          `json:"provider"`
	Twilio            *setTelephonyTwilioRequest      `json:"twilio"`
	GenericHTTP       *setTelephonyGenericHTTPRequest `json:"generic_http"`
	PublicBaseURL     string                          `json:"public_base_url"`
	VoiceLanguage     string                          `json:"voice_language"`
	SMSEncoding       string                          `json:"sms_encoding"`
	SMSMaxSegments    int                             `json:"sms_max_segments"`
	Storm             *telephonyStormBody             `json:"storm"`
	ConfirmUnroutable bool                            `json:"confirm_unroutable"`
	// The four quota limits (FR-041c §4.1, §6.1; PLAN L14): absent keeps the stored limit, null clears
	// it ("no limit"), a whole number from 1 sets it; 0 is a 400.
	QuotaSMSSegments        optionalLimit `json:"quota_sms_segments" contract:"type=integer"`
	QuotaCallMinutes        optionalLimit `json:"quota_call_minutes" contract:"type=integer"`
	ProjectQuotaSMSSegments optionalLimit `json:"project_quota_sms_segments" contract:"type=integer"`
	ProjectQuotaCallMinutes optionalLimit `json:"project_quota_call_minutes" contract:"type=integer"`
}

// optionalLimit is a quota limit in a settings write (PLAN L14) that tells an absent key — keep what is
// stored — from null — no limit. Present is false only when the key is absent.
type optionalLimit struct {
	Present bool
	Value   *int
}

// UnmarshalJSON is called for a key that is present, null included.
func (o *optionalLimit) UnmarshalJSON(b []byte) error {
	o.Present, o.Value = true, nil
	if string(b) == "null" {
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	o.Value = &n
	return nil
}

// setTelephonyTwilioRequest is the twilio block (openapi SetTelephonyTwilio).
type setTelephonyTwilioRequest struct {
	AccountSID string `json:"account_sid"`
	AuthToken  string `json:"auth_token"` // blank or omitted keeps the stored token
	From       string `json:"from"`
}

// setTelephonyGenericHTTPRequest is the generic_http block (openapi SetTelephonyGenericHTTP).
type setTelephonyGenericHTTPRequest struct {
	Method            string            `json:"method"`
	URL               string            `json:"url"`
	Headers           map[string]string `json:"headers"`       // empty or omitted keeps the stored map
	HeadersClear      bool              `json:"headers_clear"` // removes the stored map
	ContentType       string            `json:"content_type"`
	BodyTemplate      string            `json:"body_template"`
	From              string            `json:"from"`
	ResponseCodeField string            `json:"response_code_field"`
}

// telephonyStormBody is the storm guard's bounds, in the request and in the view (openapi
// TelephonyStorm).
type telephonyStormBody struct {
	PerIncidentPerHour int `json:"per_incident_per_hour"`
	PerNumberPerHour   int `json:"per_number_per_hour"`
}

// *_set says a secret is stored; *_unreadable that it is stored but the configured keys cannot open it
// (re-enter it, or restore the key and run `cerbix reencrypt`).
type telephonyTwilioView struct {
	AccountSID          string `json:"account_sid"`
	AuthTokenSet        bool   `json:"auth_token_set"`
	AuthTokenUnreadable bool   `json:"auth_token_unreadable"`
	From                string `json:"from"`
}

type telephonyGenericHTTPView struct {
	Method            string `json:"method"`
	URL               string `json:"url"`
	HeadersSet        bool   `json:"headers_set"`
	HeadersUnreadable bool   `json:"headers_unreadable"`
	ContentType       string `json:"content_type"`
	BodyTemplate      string `json:"body_template"`
	From              string `json:"from"`
	ResponseCodeField string `json:"response_code_field"`
}

// telephonySettingsView is the read model (openapi TelephonySettingsView): never a secret.
type telephonySettingsView struct {
	Configured              bool                     `json:"configured"`
	EncryptionKeyConfigured bool                     `json:"encryption_key_configured"`
	Enabled                 bool                     `json:"enabled"`
	Provider                string                   `json:"provider"`
	Twilio                  telephonyTwilioView      `json:"twilio"`
	GenericHTTP             telephonyGenericHTTPView `json:"generic_http"`
	PublicBaseURL           string                   `json:"public_base_url"`
	VoiceLanguage           string                   `json:"voice_language"`
	SMSEncoding             string                   `json:"sms_encoding"`
	SMSMaxSegments          int                      `json:"sms_max_segments"`
	Storm                   telephonyStormBody       `json:"storm"`
	// The quota limits (FR-041c §4.1): null for "no limit".
	QuotaSMSSegments        *int `json:"quota_sms_segments"`
	QuotaCallMinutes        *int `json:"quota_call_minutes"`
	ProjectQuotaSMSSegments *int `json:"project_quota_sms_segments"`
	ProjectQuotaCallMinutes *int `json:"project_quota_call_minutes"`
	// Inbound is the state of the reply path and the three URLs to enter at the provider (§5.1).
	Inbound domain.TelephonyInbound `json:"inbound"`
}

func telephonyView(ts domain.TelephonySettings, keyConfigured bool, inbound domain.TelephonyInbound) telephonySettingsView {
	g := ts.GenericHTTP
	return telephonySettingsView{
		Inbound:    inbound,
		Configured: ts.Configured, EncryptionKeyConfigured: keyConfigured, Enabled: ts.Enabled, Provider: ts.Provider,
		Twilio: telephonyTwilioView{
			AccountSID: ts.Twilio.AccountSID, AuthTokenSet: ts.AuthTokenStored(),
			AuthTokenUnreadable: ts.AuthTokenUnreadable, From: ts.Twilio.From,
		},
		GenericHTTP: telephonyGenericHTTPView{
			Method: g.Method, URL: g.URL, HeadersSet: ts.HeadersStored(), HeadersUnreadable: ts.HeadersUnreadable,
			ContentType:  g.ContentType,
			BodyTemplate: g.BodyTemplate, From: g.From, ResponseCodeField: g.ResponseCodeField,
		},
		PublicBaseURL: ts.PublicBaseURL, VoiceLanguage: ts.VoiceLanguage, SMSEncoding: ts.SMSEncoding,
		SMSMaxSegments: ts.SMSMaxSegments,
		Storm: telephonyStormBody{
			PerIncidentPerHour: ts.Storm.PerIncidentPerHour, PerNumberPerHour: ts.Storm.PerNumberPerHour,
		},
		QuotaSMSSegments: ts.QuotaSMSSegments, QuotaCallMinutes: ts.QuotaCallMinutes,
		ProjectQuotaSMSSegments: ts.ProjectQuotaSMSSegments, ProjectQuotaCallMinutes: ts.ProjectQuotaCallMinutes,
	}
}

func (r setTelephonySettingsRequest) settings() (domain.TelephonySettings, domain.TelephonySaveOptions) {
	ts := domain.TelephonySettings{
		Enabled: *r.Enabled, Provider: r.Provider, PublicBaseURL: r.PublicBaseURL,
		VoiceLanguage: r.VoiceLanguage, SMSEncoding: r.SMSEncoding, SMSMaxSegments: r.SMSMaxSegments,
	}
	opts := domain.TelephonySaveOptions{ConfirmUnroutable: r.ConfirmUnroutable}
	ts.QuotaSMSSegments, opts.KeepQuota.SMSSegments = r.QuotaSMSSegments.Value, !r.QuotaSMSSegments.Present
	ts.QuotaCallMinutes, opts.KeepQuota.CallMinutes = r.QuotaCallMinutes.Value, !r.QuotaCallMinutes.Present
	ts.ProjectQuotaSMSSegments, opts.KeepQuota.ProjectSMSSegments = r.ProjectQuotaSMSSegments.Value, !r.ProjectQuotaSMSSegments.Present
	ts.ProjectQuotaCallMinutes, opts.KeepQuota.ProjectCallMinutes = r.ProjectQuotaCallMinutes.Value, !r.ProjectQuotaCallMinutes.Present
	if r.Twilio != nil {
		ts.Twilio = domain.TelephonyTwilio{AccountSID: r.Twilio.AccountSID, AuthToken: r.Twilio.AuthToken, From: r.Twilio.From}
	}
	if g := r.GenericHTTP; g != nil {
		ts.GenericHTTP = domain.TelephonyGenericHTTP{
			Method: g.Method, URL: g.URL, Headers: g.Headers, ContentType: g.ContentType,
			BodyTemplate: g.BodyTemplate, From: g.From, ResponseCodeField: g.ResponseCodeField,
		}
		opts.HeadersClear = g.HeadersClear
	}
	if r.Storm != nil {
		ts.Storm = domain.TelephonyStorm{PerIncidentPerHour: r.Storm.PerIncidentPerHour, PerNumberPerHour: r.Storm.PerNumberPerHour}
	}
	return ts, opts
}

func (h *Handler) getTelephonySettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	// `inbound` is read from the database; the rest of the view is the settings snapshot.
	inbound, err := h.store.TelephonyInbound(r.Context())
	if err != nil {
		h.serverError(w, "telephony_inbound", err)
		return
	}
	writeJSON(w, http.StatusOK, telephonyView(h.settings.Telephony(), h.settings.EncryptionKeyConfigured(), inbound))
}

func (h *Handler) putTelephonySettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	var body setTelephonySettingsRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled is required")
		return
	}
	// D29: nothing is judged before the refusal the admin cannot fix in this form.
	if !h.settings.EncryptionKeyConfigured() {
		writeErrorReason(w, http.StatusConflict, reasonEncryptionKeyMissing, domain.ErrEncryptionKeyMissing.Error())
		return
	}
	ts, opts := body.settings()
	if opts.HeadersClear && len(ts.GenericHTTP.Headers) > 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonHeadersConflict, domain.ErrTelephonyHeadersConflict.Error())
		return
	}
	// FR-046 D1/D3: the public base URL as stored (Normalize trims it), length before today's format
	// check, unless sent exactly as the GET returns it now.
	if !h.settingsBounded(w, r, []settingsBound{
		{domain.FieldPublicBaseURL, body.PublicBaseURL, strings.TrimSpace(body.PublicBaseURL), domain.URLMax,
			func(s domain.InstanceSettings) string { return s.Telephony.PublicBaseURL }},
	}) {
		return
	}
	if err := h.settings.SaveTelephony(r.Context(), ts, opts); err != nil {
		if !writeTelephonySaveError(w, err) {
			h.serverError(w, "save_telephony", err)
		}
		return
	}
	h.audit(r, "", "settings.telephony.update", "telephony")
	h.logEvent(r, "settings_saved", "group", "telephony")
	// `inbound` is read from the database; the rest of the view is the settings snapshot.
	inbound, err := h.store.TelephonyInbound(r.Context())
	if err != nil {
		h.serverError(w, "telephony_inbound", err)
		return
	}
	writeJSON(w, http.StatusOK, telephonyView(h.settings.Telephony(), h.settings.EncryptionKeyConfigured(), inbound))
}

// writeTelephonySaveError answers a refusal of a telephony write — the instance's group or a project's
// block (§4.1, §6.5) — or reports false for an error it does not know.
func writeTelephonySaveError(w http.ResponseWriter, err error) bool {
	var unroutable *domain.ServicesWithoutRouteError
	switch {
	case errors.As(err, &unroutable):
		services := unroutable.Services
		if services == nil {
			services = []domain.ServiceWithoutRoute{}
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":                        unroutable.Error(),
			"reason":                       reasonServicesWithoutRoute,
			"services_without_route":       services,
			"services_without_route_total": unroutable.Total,
		})
	case errors.Is(err, domain.ErrEncryptionKeyMissing):
		writeErrorReason(w, http.StatusConflict, reasonEncryptionKeyMissing, err.Error())
	case errors.Is(err, domain.ErrTelephonyHeadersConflict):
		writeErrorReason(w, http.StatusBadRequest, reasonHeadersConflict, err.Error())
	case errors.Is(err, telephony.ErrTemplate):
		writeErrorReason(w, http.StatusBadRequest, reasonTemplateInvalid, err.Error())
	case errors.Is(err, domain.ErrInvalidTelephonySettings):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		return false
	}
	return true
}

// postTelephonyRegenerateRoutes replaces the instance's route key (§5.1): the old URLs stop selecting a
// configuration at once, and the answer is the new `inbound` object. Global admin, no body, allowed in
// every inbound state; 501 as the settings GET and PUT answer it when the deployment has no instance settings; 409 `telephony_not_configured` only while the group was never saved. The store
// writes the audit row in the key's own transaction (target names the instance, never a key).
func (h *Handler) postTelephonyRegenerateRoutes(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) || !h.settingsReady(w) {
		return
	}
	p, _ := h.principal(r)
	inbound, err := h.store.RegenerateTelephonyRoutes(r.Context(), auditActor(p))
	if errors.Is(err, store.ErrTelephonyNotConfigured) {
		writeErrorReason(w, http.StatusConflict, reasonTelephonyNotConfigured,
			"phone alerts have not been set up yet; save the telephony settings first")
		return
	}
	if err != nil {
		h.serverError(w, "regenerate_telephony_routes", err)
		return
	}
	h.logEvent(r, "telephony_routes_regenerated", "group", "telephony")
	writeJSON(w, http.StatusOK, inbound)
}
