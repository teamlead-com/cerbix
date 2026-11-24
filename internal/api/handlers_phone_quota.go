package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §6.1 at the API: what the messages that are not alerts reserve, the refusal a spent quota
// answers with, and the two usage reads (§9).

// reasonQuotaExceeded is the refusal of a verification code or a test SMS by a spent monthly quota
// (§6.1 "A spent quota refuses more than alerts"): 409, like every other refusal by the state of the
// instance that a retry does not change (telephony_disabled) — not 429: no waiting a few seconds
// makes the month's limit fit; only the month's end or a higher limit does, and the sentence says so.
const reasonQuotaExceeded = "quota_exceeded"

// PhoneQuotaMetrics counts a quota's refusal (§9, L11): cerbix_phone_quota_events_total{scope,kind,
// event="exceeded"}. *metrics.Registry implements it; read from the Metrics wired with WithMetrics.
type PhoneQuotaMetrics interface {
	RecordPhoneQuotaEvent(scope, kind, event string)
}

// recordQuotaExceeded counts a refusal.
func (h *Handler) recordQuotaExceeded(qe *domain.PhoneQuotaExceededError) {
	if m, ok := h.metrics.(PhoneQuotaMetrics); ok {
		m.RecordPhoneQuotaEvent(qe.Scope, string(domain.PhoneQuotaChannelKind(qe.Kind)), "exceeded")
	}
}

// codeCharge is a verification code's cost (§6.1 "What else counts"): its SMS's segments, or one call
// minute for a code spoken by a call (§4.2), in the project's scope (projectID, "" for none) and, when
// instance, the instance's.
func codeCharge(via, projectID string, instance bool) *domain.PhoneQuotaCharge {
	c := &domain.PhoneQuotaCharge{ProjectID: projectID, Instance: instance, Kind: domain.PhoneQuotaSMSSegments,
		Amount: telephony.SMSSegments(telephony.VerificationCodeText("000000"))}
	if via == codeViaVoice {
		c.Kind, c.Amount = domain.PhoneQuotaCallMinutes, 1
	}
	return c
}

// testSMSCharge is a test SMS's cost (§4.1, §6.5): its segments, in the instance's scope or a
// project's.
func testSMSCharge(projectID string) *domain.PhoneQuotaCharge {
	return &domain.PhoneQuotaCharge{ProjectID: projectID, Instance: projectID == "", Kind: domain.PhoneQuotaSMSSegments,
		Amount: telephony.SMSSegments(telephony.TestMessageText)}
}

// quotaSentenceKind names a counter's kind in a sentence.
func quotaSentenceKind(kind string) (limit, unit string) {
	if kind == domain.PhoneQuotaCallMinutes {
		return "call-minute", "minutes"
	}
	return "SMS", "segments"
}

// quotaFiguresSentence is the refusal of a reader who may read the refusing scope's usage (mock 1w,
// 3q, 10i): the scope's limit for the month with its figures, and when it resets. The SPA puts "Not
// sent:" before it.
func quotaFiguresSentence(qe *domain.PhoneQuotaExceededError) string {
	limit, unit := quotaSentenceKind(qe.Kind)
	whose := "this instance's"
	if qe.Scope == domain.PhoneQuotaScopeProject {
		whose = "this project's"
	}
	return fmt.Sprintf("%s %s limit for %s is reached (%s of %s %s). It resets on %s.", whose, limit,
		domain.PhoneQuotaMonthOf(qe.Month).Month(), domain.PhoneQuotaFigure(qe.Used), domain.PhoneQuotaFigure(qe.Limit), unit, domain.PhoneQuotaResetText(qe.Month))
}

// quotaCodeSentence is the refusal of a verification code (mock 2v, 3q): with the project's figures
// when the project's quota refused (whoever may send that code may read the project's usage), and none
// when the instance's did — its usage is the global admin's to read (§9).
func quotaCodeSentence(qe *domain.PhoneQuotaExceededError) string {
	if qe.Scope == domain.PhoneQuotaScopeProject {
		return quotaFiguresSentence(qe)
	}
	if qe.Kind == domain.PhoneQuotaCallMinutes {
		return "this instance's monthly call-minute limit is reached. Codes can be spoken again from " +
			domain.PhoneQuotaResetText(qe.Month) + ", or once an administrator raises the limit."
	}
	return "this instance's monthly SMS limit is reached. Codes can be texted again from " +
		domain.PhoneQuotaResetText(qe.Month) + ", or once an administrator raises the limit."
}

// writeQuotaRefusal answers a quota's refusal with 409 quota_exceeded and the sentence, counted; false
// for any other error.
func (h *Handler) writeQuotaRefusal(w http.ResponseWriter, err error, sentence func(*domain.PhoneQuotaExceededError) string) bool {
	var qe *domain.PhoneQuotaExceededError
	if !errors.As(err, &qe) {
		return false
	}
	h.recordQuotaExceeded(qe)
	writeErrorReason(w, http.StatusConflict, reasonQuotaExceeded, sentence(qe))
	return true
}

// phoneQuotaReleaseTimeout bounds a give-back made after its request may have ended.
const phoneQuotaReleaseTimeout = 5 * time.Second

// releaseQuota gives a charge back after a send the provider rejected or never answered (PLAN L10), on a
// context of its own (T6 review): a client that left during the provider call must not keep the unit
// spent. A failure is logged — the unit stays counted, the safe side of a quota.
func (h *Handler) releaseQuota(r *http.Request, charge *domain.PhoneQuotaCharge) {
	if charge == nil || charge.Month.IsZero() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), phoneQuotaReleaseTimeout)
	defer cancel()
	if err := h.store.ReleasePhoneQuota(ctx, *charge); err != nil {
		h.logger.Warn("phone_quota_release_failed", "kind", charge.Kind, "error", err.Error())
	}
}

// replyFits reserves a reply to an inbound SMS in the scope of the route key it arrived on (§6.1): the
// instance's, or the project's own account's. False — the reply is not sent — when the quota is spent
// (counted) or the reservation could not be made (logged: no message is sent that was not counted);
// the act the reply would confirm stands either way.
func (h *Handler) replyFits(r *http.Request, route domain.TelephonyRoute, text string) bool {
	c := &domain.PhoneQuotaCharge{Kind: domain.PhoneQuotaSMSSegments, Amount: telephony.SMSSegments(text)}
	if route.Scope == domain.TelephonyRouteScopeProject {
		c.ProjectID = route.ProjectID
	} else {
		c.Instance = true
	}
	err := h.store.ReservePhoneQuota(r.Context(), c)
	var qe *domain.PhoneQuotaExceededError
	switch {
	case err == nil:
		return true
	case errors.As(err, &qe):
		h.recordQuotaExceeded(qe)
	default:
		h.logger.Error("phone_reply_quota_failed", "error", err.Error())
	}
	return false
}

// quotaCounterView is one kind's counter (§6.1 "The read-out").
type quotaCounterView struct {
	Used   int64  `json:"used"`
	Limit  *int64 `json:"limit"`
	Warned *int   `json:"warned"`
}

func counterView(c domain.PhoneQuotaCounter) quotaCounterView {
	return quotaCounterView{Used: c.Used, Limit: c.Limit, Warned: c.Warned}
}

// quotaUsageView is a project's usage read.
type quotaUsageView struct {
	Month       string           `json:"month"`
	ResetsAt    time.Time        `json:"resets_at"`
	SMSSegments quotaCounterView `json:"sms_segments"`
	CallMinutes quotaCounterView `json:"call_minutes"`
}

func usageView(u domain.PhoneQuotaUsage) quotaUsageView {
	return quotaUsageView{Month: u.Month.UTC().Format("2006-01"), ResetsAt: u.ResetsAt.UTC(),
		SMSSegments: counterView(u.SMSSegments), CallMinutes: counterView(u.CallMinutes)}
}

// ownProviderProjectView is a project on its own account in the instance's read (PLAN L6).
type ownProviderProjectView struct {
	Project     string           `json:"project"`
	Slug        string           `json:"slug"`
	SMSSegments quotaCounterView `json:"sms_segments"`
	CallMinutes quotaCounterView `json:"call_minutes"`
}

// instanceUsageView is the instance's usage read.
type instanceUsageView struct {
	quotaUsageView
	OwnProviderProjects []ownProviderProjectView `json:"own_provider_projects"`
}

// getTelephonyUsage is GET /api/v1/settings/telephony/usage (global admin, §9): the instance's usage
// this month against its own limits, and the projects on their own account with theirs.
func (h *Handler) getTelephonyUsage(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	u, own, err := h.store.InstancePhoneQuotaUsage(r.Context())
	if err != nil {
		h.serverError(w, "telephony_usage", err)
		return
	}
	out := instanceUsageView{quotaUsageView: usageView(u), OwnProviderProjects: make([]ownProviderProjectView, 0, len(own))}
	for _, p := range own {
		out.OwnProviderProjects = append(out.OwnProviderProjects, ownProviderProjectView{Project: p.Project, Slug: p.Slug,
			SMSSegments: counterView(p.SMSSegments), CallMinutes: counterView(p.CallMinutes)})
	}
	writeJSON(w, http.StatusOK, out)
}

// getProjectTelephonyUsage is GET /api/v1/projects/{projectID}/telephony/usage (project:read, §9): the
// project's usage this month against its limits — its block's, or the instance's per-project pair.
func (h *Handler) getProjectTelephonyUsage(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectRead)
	if !ok {
		return
	}
	u, err := h.store.ProjectPhoneQuotaUsage(r.Context(), proj.ID)
	if err != nil {
		h.serverError(w, "project_telephony_usage", err)
		return
	}
	writeJSON(w, http.StatusOK, usageView(u))
}
