package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/deliveryfail"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// A project's own telephony block (FR-041c §6.5). The read answers `{ own, effective }`: `effective` —
// whether the project can ring and call, its inbound state, whether it has a block of its own — to
// `project:write`, and nothing of the instance's secrets or figures; `own` — the block in the shape of
// the instance's read (§4.1), secrets as `*_set`, with `encryption_key_configured` and its `inbound`
// object — to `project:manage`, and null for anyone else or when there is no block. The writes, its test
// SMS and its route key are `project:manage`'s. The store audits every write in its own transaction
// (`project.telephony.update`, `.delete`, `.routes.regenerate`), its organization locked first.
//
// The instance's switch stays the master switch: a block chooses the account and can switch its project
// off, never on while the instance's is off (owner, 2026-11-23).

// setProjectTelephonyRequest is the PUT body (openapi SetProjectTelephony): the instance's group minus
// public_base_url — the inbound URL is the instance's — plus the block's own quota pair (PLAN L14:
// absent keeps, null clears, 0 is a 400). A whole-group write otherwise, as the instance's.
type setProjectTelephonyRequest struct {
	Enabled           *bool                           `json:"enabled" contract:"required"`
	Provider          string                          `json:"provider"`
	Twilio            *setTelephonyTwilioRequest      `json:"twilio"`
	GenericHTTP       *setTelephonyGenericHTTPRequest `json:"generic_http"`
	VoiceLanguage     string                          `json:"voice_language"`
	SMSEncoding       string                          `json:"sms_encoding"`
	SMSMaxSegments    int                             `json:"sms_max_segments"`
	Storm             *telephonyStormBody             `json:"storm"`
	QuotaSMSSegments  optionalLimit                   `json:"quota_sms_segments" contract:"type=integer"`
	QuotaCallMinutes  optionalLimit                   `json:"quota_call_minutes" contract:"type=integer"`
	ConfirmUnroutable bool                            `json:"confirm_unroutable"`
}

func (r setProjectTelephonyRequest) block() (domain.ProjectTelephony, domain.TelephonySaveOptions) {
	pt := domain.ProjectTelephony{
		Enabled: *r.Enabled, Provider: r.Provider, VoiceLanguage: r.VoiceLanguage, SMSEncoding: r.SMSEncoding,
		SMSMaxSegments: r.SMSMaxSegments, QuotaSMSSegments: r.QuotaSMSSegments.Value, QuotaCallMinutes: r.QuotaCallMinutes.Value,
	}
	opts := domain.TelephonySaveOptions{ConfirmUnroutable: r.ConfirmUnroutable}
	opts.KeepQuota.SMSSegments, opts.KeepQuota.CallMinutes = !r.QuotaSMSSegments.Present, !r.QuotaCallMinutes.Present
	if r.Twilio != nil {
		pt.Twilio = domain.TelephonyTwilio{AccountSID: r.Twilio.AccountSID, AuthToken: r.Twilio.AuthToken, From: r.Twilio.From}
	}
	if g := r.GenericHTTP; g != nil {
		pt.GenericHTTP = domain.TelephonyGenericHTTP{
			Method: g.Method, URL: g.URL, Headers: g.Headers, ContentType: g.ContentType,
			BodyTemplate: g.BodyTemplate, From: g.From, ResponseCodeField: g.ResponseCodeField,
		}
		opts.HeadersClear = g.HeadersClear
	}
	if r.Storm != nil {
		pt.Storm = domain.TelephonyStorm{PerIncidentPerHour: r.Storm.PerIncidentPerHour, PerNumberPerHour: r.Storm.PerNumberPerHour}
	}
	return pt, opts
}

// projectTelephonyEffectiveView is what a channel editor needs to know (openapi
// ProjectTelephonyEffective): whether the project's phones ring and call, its inbound state, and
// whether it has its own block — never the instance's secrets or figures — and whether the instance's
// at-rest key is configured (owner's answer O5), without which no block can be saved (D29).
type projectTelephonyEffectiveView struct {
	Enabled                 bool   `json:"enabled"`
	CanCall                 bool   `json:"can_call"`
	InboundState            string `json:"inbound_state"`
	OwnBlock                bool   `json:"own_block"`
	EncryptionKeyConfigured bool   `json:"encryption_key_configured"`
}

// projectTelephonyView is the block as its admin reads it (openapi ProjectTelephonyView): never a
// secret. `enabled` is the block's own switch, not the effective one.
type projectTelephonyView struct {
	EncryptionKeyConfigured bool                     `json:"encryption_key_configured"`
	Enabled                 bool                     `json:"enabled"`
	Provider                string                   `json:"provider"`
	Twilio                  telephonyTwilioView      `json:"twilio"`
	GenericHTTP             telephonyGenericHTTPView `json:"generic_http"`
	VoiceLanguage           string                   `json:"voice_language"`
	SMSEncoding             string                   `json:"sms_encoding"`
	SMSMaxSegments          int                      `json:"sms_max_segments"`
	Storm                   telephonyStormBody       `json:"storm"`
	QuotaSMSSegments        *int                     `json:"quota_sms_segments"`
	QuotaCallMinutes        *int                     `json:"quota_call_minutes"`
	Inbound                 domain.TelephonyInbound  `json:"inbound"`
}

// projectTelephonyRead is the read (openapi ProjectTelephonyRead).
type projectTelephonyRead struct {
	Own       *projectTelephonyView         `json:"own"`
	Effective projectTelephonyEffectiveView `json:"effective"`
}

func newProjectTelephonyView(pt domain.ProjectTelephony, keyConfigured bool, inbound domain.TelephonyInbound) *projectTelephonyView {
	ts := pt.Settings("", pt.Enabled)
	v := telephonyView(ts, keyConfigured, inbound)
	return &projectTelephonyView{
		EncryptionKeyConfigured: keyConfigured, Enabled: pt.Enabled, Provider: pt.Provider,
		Twilio: v.Twilio, GenericHTTP: v.GenericHTTP, VoiceLanguage: pt.VoiceLanguage, SMSEncoding: pt.SMSEncoding,
		SMSMaxSegments: pt.SMSMaxSegments, Storm: v.Storm,
		QuotaSMSSegments: pt.QuotaSMSSegments, QuotaCallMinutes: pt.QuotaCallMinutes, Inbound: inbound,
	}
}

// readProjectTelephony is the read of proj for the request's principal: `own` only for project:manage.
func (h *Handler) readProjectTelephony(r *http.Request, proj domain.Project) (projectTelephonyRead, error) {
	ctx := r.Context()
	eff, err := h.store.ProjectTelephonyEffective(ctx, proj.ID)
	if err != nil {
		return projectTelephonyRead{}, err
	}
	out := projectTelephonyRead{Effective: projectTelephonyEffectiveView{
		Enabled: eff.Enabled, CanCall: eff.CanCall, InboundState: eff.InboundState, OwnBlock: eff.OwnBlock,
		EncryptionKeyConfigured: h.store.EncryptionKeyConfigured(),
	}}
	p, _ := h.principal(r)
	if !eff.OwnBlock || !p.Can(authz.ActionProjectManage, proj.OrgID, proj.ID) {
		return out, nil
	}
	block, ok, err := h.store.GetProjectTelephony(ctx, proj.ID)
	if err != nil {
		return projectTelephonyRead{}, err
	}
	if !ok {
		return out, nil // removed between the two reads: there is no block to show
	}
	inbound, err := h.store.ProjectTelephonyInbound(ctx, proj.ID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return projectTelephonyRead{}, err
	}
	out.Own = newProjectTelephonyView(block, h.store.EncryptionKeyConfigured(), inbound)
	return out, nil
}

func (h *Handler) writeProjectTelephony(w http.ResponseWriter, r *http.Request, proj domain.Project) {
	read, err := h.readProjectTelephony(r, proj)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "project_telephony", err)
		return
	}
	writeJSON(w, http.StatusOK, read)
}

// getProjectTelephony is GET /projects/{projectID}/telephony (§6.5): project:write; `own` for
// project:manage.
func (h *Handler) getProjectTelephony(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	h.writeProjectTelephony(w, r, proj)
}

// putProjectTelephony writes the project's block (§6.5): the instance's rules on the same fields — blank
// secrets keep, headers_clear, the at-rest key (409), the 409 of §4.1 for the project's services unless
// confirmed — and the block's own quota pair (PLAN L14). Answers the read.
func (h *Handler) putProjectTelephony(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectManage)
	if !ok {
		return
	}
	var body setProjectTelephonyRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled is required")
		return
	}
	// D29: nothing is judged before the refusal the admin cannot fix in this form.
	if !h.store.EncryptionKeyConfigured() {
		writeErrorReason(w, http.StatusConflict, reasonEncryptionKeyMissing, domain.ErrEncryptionKeyMissing.Error())
		return
	}
	pt, opts := body.block()
	if opts.HeadersClear && len(pt.GenericHTTP.Headers) > 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonHeadersConflict, domain.ErrTelephonyHeadersConflict.Error())
		return
	}
	pt.Normalize()
	if err := telephony.ValidateProjectSettings(pt); err != nil {
		if !writeTelephonySaveError(w, err) {
			h.serverError(w, "validate_project_telephony", err)
		}
		return
	}
	p, _ := h.principal(r)
	err := h.store.SaveProjectTelephony(r.Context(), proj.ID, pt, opts, auditActor(p))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		if !writeTelephonySaveError(w, err) {
			h.serverError(w, "save_project_telephony", err)
		}
		return
	}
	h.logEvent(r, "project_telephony_saved", "project_id", proj.ID)
	h.writeProjectTelephony(w, r, proj)
}

// deleteProjectTelephony removes the project's block (§6.5): the project returns to the instance's
// configuration, its route key goes and the codes issued through it close. `?confirm_unroutable=true`
// is the 409's confirmation. 404 when the project has no block of its own.
func (h *Handler) deleteProjectTelephony(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectManage)
	if !ok {
		return
	}
	opts := domain.TelephonySaveOptions{ConfirmUnroutable: r.URL.Query().Get("confirm_unroutable") == "true"}
	p, _ := h.principal(r)
	err := h.store.DeleteProjectTelephony(r.Context(), proj.ID, opts, auditActor(p))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "this project has no telephony settings of its own")
		return
	}
	if err != nil {
		if !writeTelephonySaveError(w, err) {
			h.serverError(w, "delete_project_telephony", err)
		}
		return
	}
	h.logEvent(r, "project_telephony_deleted", "project_id", proj.ID)
	w.WriteHeader(http.StatusNoContent)
}

// postProjectTelephonyRegenerateRoutes replaces the project's route key (§6.5) and answers its new
// `inbound` object; 409 `telephony_not_configured` when it has none — no block, or a block whose
// provider has no inbound.
func (h *Handler) postProjectTelephonyRegenerateRoutes(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectManage)
	if !ok {
		return
	}
	p, _ := h.principal(r)
	inbound, err := h.store.RegenerateProjectTelephonyRoutes(r.Context(), proj.ID, auditActor(p))
	switch {
	case errors.Is(err, store.ErrTelephonyNotConfigured):
		writeErrorReason(w, http.StatusConflict, reasonTelephonyNotConfigured,
			"this project has no inbound URLs of its own: its telephony settings have no provider that receives replies")
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case err != nil:
		h.serverError(w, "regenerate_project_telephony_routes", err)
		return
	}
	h.logEvent(r, "project_telephony_routes_regenerated", "project_id", proj.ID)
	writeJSON(w, http.StatusOK, inbound)
}

// postProjectTelephonyTestSMS sends the fixed test text through the project's OWN account to the
// calling admin's own verified number (§6.5); a project on the instance's provider has none (409
// `telephony_not_configured`). Refused while the instance's switch is off (the master switch, PLAN L7)
// and while the block's own is. Not an alert: no delivery row. The answer is the instance test SMS's.
func (h *Handler) postProjectTelephonyTestSMS(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectManage)
	if !ok {
		return
	}
	p, _ := h.principal(r)
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if h.phones == nil {
		writeError(w, http.StatusNotImplemented, "phone alerts are not available on this server")
		return
	}
	eff, err := h.store.ProjectTelephonyEffective(r.Context(), proj.ID)
	if err != nil {
		if targetGone(w, err) { // deleted after the access check (iter-0232 round 7)
			return
		}
		h.serverError(w, "project_telephony", err)
		return
	}
	if !eff.OwnBlock {
		writeErrorReason(w, http.StatusConflict, reasonTelephonyNotConfigured,
			"this project sends through the instance's provider and has no test message of its own")
		return
	}
	on, ok := h.telephonyEnabled(w, r)
	if !ok {
		return
	}
	if !on {
		writeErrorReason(w, http.StatusConflict, reasonTelephonyDisabled, "phone alerts are turned off on this instance")
		return
	}
	if !eff.Enabled {
		// The instance's switch is on, so the block's own is off: refused before the caller's number is
		// read, as the instance's test SMS refuses, in the project's words (§6.5).
		writePhoneChannelError(w, domain.ErrPhoneProjectTelephonyDisabled)
		return
	}
	number, err := h.store.VerifiedUserPhoneNumber(r.Context(), p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusConflict, reasonNoVerifiedNumber,
			"verify your own phone number in your profile first; the test message goes only there")
		return
	}
	if err != nil {
		if !writePhoneError(w, err) {
			h.serverError(w, "verified_user_phone", err)
		}
		return
	}
	provider, used, ok := h.projectPhoneProvider(w, r, proj.ID)
	if !ok {
		return
	}
	if !used.OwnBlock {
		// The block was removed since the read above: nothing of this project's own to test.
		writeErrorReason(w, http.StatusConflict, reasonTelephonyNotConfigured,
			"this project sends through the instance's provider and has no test message of its own")
		return
	}
	// FR-041c §6.1, §6.5: a project's own test SMS counts in the project's SMS quota only; refused on a
	// spent one, given back when the provider does not take it.
	charge := testSMSCharge(proj.ID)
	if err := h.store.ReservePhoneQuota(r.Context(), charge); err != nil {
		if !h.writeQuotaRefusal(w, err, quotaFiguresSentence) {
			h.serverError(w, "project_telephony_test_sms_quota", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), providerSendTimeout)
	defer cancel()
	res := provider.SendSMS(ctx, number, telephony.TestMessageText, telephony.SendOptions{})
	if res.Outcome != telephony.Sent {
		h.releaseQuota(r, charge)
	}
	out := telephonyTestSMSResult{Outcome: testSMSOutcomes[res.Outcome], HTTPStatus: res.HTTPStatus, ProviderCode: res.Code}
	if out.Outcome == "" {
		out.Outcome = testSMSOutcomes[telephony.Rejected]
	}
	if res.Outcome == telephony.Unreachable && res.HTTPStatus == 0 && deliveryfail.IsClass(res.TransportClass) {
		out.TransportClass = res.TransportClass
	}
	h.logEvent(r, "project_telephony_test_sms", "project_id", proj.ID, "provider", provider.Name(), "outcome", out.Outcome,
		"http_status", res.HTTPStatus, "provider_code", res.Code, "transport_class", out.TransportClass)
	writeJSON(w, http.StatusOK, out)
}

// projectPhoneProvider is the provider of a project's effective configuration as stored now (§6.5),
// or the refusal written: 501 without telephony wiring; 409 `telephony_disabled` while the effective
// switch is off — worded for the project when its own block switched it off (§6.5 "Words"), for the
// instance otherwise; 503 when the secret of the provider in force cannot be opened.
func (h *Handler) projectPhoneProvider(w http.ResponseWriter, r *http.Request, projectID string) (telephony.Provider, domain.EffectiveTelephony, bool) {
	if h.phones == nil {
		writeError(w, http.StatusNotImplemented, "phone alerts are not available on this server")
		return nil, domain.EffectiveTelephony{}, false
	}
	p, eff, err := h.phones.CurrentProjectProvider(r.Context(), projectID)
	switch {
	case err == nil:
		return p, eff, true
	case errors.Is(err, telephony.ErrTelephonyDisabled):
		if eff.OwnBlock {
			writePhoneChannelError(w, domain.ErrPhoneProjectTelephonyDisabled)
		} else {
			writeErrorReason(w, http.StatusConflict, reasonTelephonyDisabled, "phone alerts are turned off on this instance")
		}
	case errors.Is(err, telephony.ErrSecretsUnreadable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		h.serverError(w, "telephony_project_provider", err)
	}
	return nil, domain.EffectiveTelephony{}, false
}
