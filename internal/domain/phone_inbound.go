package domain

import (
	"net/url"
	"strings"
	"time"
)

// The FR-041b vocabulary (docs/specs/func-phone-alerts.md §5): the ACK code, snooze, the provider's
// callbacks and the voice retry, and the inbound path that carries the replies. The store, the
// inbound handlers and the retry pass all speak it; none of it changes a project without a phone
// channel (P14).

// A delivery's `ack` as both reads answer it (§4.5): no code was issued, the code is open, or it was
// closed. The code itself is never returned.
const (
	PhoneAckNone   = "none"
	PhoneAckOpen   = "open"
	PhoneAckClosed = "closed"
)

// The two actions a phone can take on an incident, and how it took them (§5.5, `phone_actions`).
const (
	PhoneActionAck    = "ack"
	PhoneActionSnooze = "snooze"

	PhoneViaSMS   = "sms"
	PhoneViaVoice = "voice"
)

// Bounds of part (b).
const (
	// SnoozeCap is the total pause one incident's ladder may take (§5.3): a request past it is
	// shortened to what is left, and refused with nothing left.
	SnoozeCap = 4 * time.Hour
	// SnoozeMinMinutes..SnoozeMaxMinutes is the range of `SNOOZE <minutes>`; SnoozeDefaultMinutes is
	// a bare `SNOOZE` and key 2.
	SnoozeMinMinutes     = 1
	SnoozeMaxMinutes     = 120
	SnoozeDefaultMinutes = 30
	// PhoneAckCodeTTL is how long an ACK code stays open at most (§5.2).
	PhoneAckCodeTTL = 24 * time.Hour
	// PhoneVoiceRetryDelay is how long after a `no-answer`, `busy` or `failed` the call is placed again,
	// once (§5.4, P8).
	PhoneVoiceRetryDelay = 120 * time.Second
	// PhoneVoiceRetryAbandonAfter is how late a retry may still be placed: one not placed this long
	// after its retry_at is abandoned — no retry row, no call (§5.4 "Not later than 10 minutes").
	PhoneVoiceRetryAbandonAfter = 10 * time.Minute
	// PhoneRetryPassTimeout bounds one pass of the leader's voice retry (FR-041c code review P2-3). A
	// retry closed by an obstacle, or refused by the provider, is handed to its fallback in the pass
	// that closed it, and a fallback message is started only when the time left covers its channel's:
	// an email may take 40 s (a 10 s dial and a 30 s session). Before it, every bounded step of the
	// slowest parent: the reads and the claim (allowed 5 s), the call (5 s), its record (5 s), the
	// fallback's source read (5 s), the fallback channel's read and claim (5 s) — 65 s in all
	// (notify's TestRetryPassHasTheTimeOfAnEmailFallback adds them up). Two minutes cover that with
	// 55 s to spare; the 30 s of a database sub-cadence could never start one mail, and every email
	// fallback of a retry waited for the leader's sweep. A parent met with less than a call's time
	// left is not claimed (notify phoneRetryClaimNeeds) and waits for the next pass. The value is the
	// sweep's bound (scheduler phoneFallbackSweepTimeout) for the same reason, but its own constant:
	// the retry pass also places calls, and the two are tuned apart. Passes never overlap, so a long
	// pass delays the next one: a retry falling due meanwhile is placed when it ends — within this
	// bound plus the 5 s cadence, far inside PhoneVoiceRetryAbandonAfter — and only while a channel
	// is slow to take a fallback; a pass that sends nothing slow ends in moments.
	PhoneRetryPassTimeout = 2 * time.Minute
	// PhoneOpenCodesListed is how many open codes a reply lists, newest first, before "and N more"
	// (§5.2).
	PhoneOpenCodesListed = 3
)

// PhoneAckKind reports whether an alert of kind alertKind is one a person can act on, and so may
// carry an ACK code (§5.2): a monitor DOWN, a service alert firing, an escalation step — never a
// recovery or a burn alert.
func PhoneAckKind(alertKind string) bool {
	switch alertKind {
	case PhoneAlertMonitorDown, PhoneAlertServiceHealth, PhoneAlertEscalationStep:
		return true
	}
	return false
}

// ValidPhoneAckCode reports whether s has an ACK code's shape: six ASCII digits.
func ValidPhoneAckCode(s string) bool { return phoneCodeRe.MatchString(s) }

// PhoneRetryableCallbackStatus reports whether a call's callback status asks for the one retry of
// §5.4: `no-answer`, `busy` or `failed`, as the provider spells them.
func PhoneRetryableCallbackStatus(s string) bool {
	switch s {
	case "no-answer", "busy", "failed":
		return true
	}
	return false
}

// PhoneAnsweredCallbackStatus reports whether a call's callback status ends it without asking for the
// retry of §5.4: `completed` or `canceled` — the terminal statuses that are not one of the three
// (revision 13). Arriving for a row whose retry is scheduled and not yet claimed, it cancels the retry;
// as the row's stored status, a late retryable one does not replace it and writes nothing.
func PhoneAnsweredCallbackStatus(s string) bool { return s == "completed" || s == "canceled" }

// phoneTerminalCallbackStatuses are the statuses a provider reports last for a message or a call
// (§4.5). Every other one — `queued`, `ringing`, `in-progress` and the like, or one not known here —
// is not terminal and never replaces a terminal one (R22).
var phoneTerminalCallbackStatuses = map[string]bool{
	"delivered": true, "undelivered": true, "failed": true, "busy": true, "no-answer": true,
	"completed": true, "canceled": true,
}

// PhoneTerminalCallbackStatus reports whether s is a terminal callback status.
func PhoneTerminalCallbackStatus(s string) bool { return phoneTerminalCallbackStatuses[s] }

// The states of the inbound path (§5.1), the first obstacle found: the provider, then the URL, then
// the switch.
const (
	TelephonyInboundActive                = "active"
	TelephonyInboundUnsupportedByProvider = "unsupported_by_provider"
	TelephonyInboundNoPublicURL           = "no_public_url"
	TelephonyInboundTelephonyDisabled     = "telephony_disabled"
)

// TelephonyInboundState is the inbound state of a telephony group (§5.1). The provider is checked only
// when there is one (R39: a never-saved group has none, and `unsupported_by_provider` is said only of
// a provider that exists): Twilio supports inbound, `generic_http` does not. The URL is the group's
// OWN public_base_url — the mail fallback builds the incident link and nothing else, because the
// provider signs the exact URL it called.
func TelephonyInboundState(ts TelephonySettings) string {
	switch {
	case ts.Provider != "" && !telephonyProviderSupportsInbound(ts.Provider):
		return TelephonyInboundUnsupportedByProvider
	case strings.TrimSpace(ts.PublicBaseURL) == "":
		return TelephonyInboundNoPublicURL
	case !ts.Enabled:
		return TelephonyInboundTelephonyDisabled
	}
	return TelephonyInboundActive
}

// telephonyProviderSupportsInbound: replies, keypresses and status callbacks exist for Twilio only.
func telephonyProviderSupportsInbound(provider string) bool {
	return provider == TelephonyProviderTwilio
}

// TelephonyInbound is the `inbound` object of the telephony settings (§5.1): the state and the three
// complete URLs, route key included. The URLs are null in `no_public_url` and
// `unsupported_by_provider` (nothing to build or to paste), and when there is no route key yet; in
// `telephony_disabled` they are returned, so the console can be set up before the switch.
type TelephonyInbound struct {
	State     string  `json:"state"`
	SMSURL    *string `json:"sms_url"`
	GatherURL *string `json:"gather_url"`
	StatusURL *string `json:"status_url"`
}

// NewTelephonyInbound builds the `inbound` object of ts under routeKey.
func NewTelephonyInbound(ts TelephonySettings, routeKey string) TelephonyInbound {
	in := TelephonyInbound{State: TelephonyInboundState(ts)}
	if in.State == TelephonyInboundNoPublicURL || in.State == TelephonyInboundUnsupportedByProvider || routeKey == "" {
		return in
	}
	prefix := telephonyRoutePrefix(ts.PublicBaseURL, routeKey)
	sms, gather, status := prefix+"/sms", prefix+"/voice/gather", prefix+"/status"
	in.SMSURL, in.GatherURL, in.StatusURL = &sms, &gather, &status
	return in
}

// telephonyRoutePrefix is `<base>/api/v1/telephony/<key>`, the base without its trailing slashes —
// the form R19 rebuilds a signed URL from.
func telephonyRoutePrefix(base, routeKey string) string {
	return strings.TrimRight(strings.TrimSpace(base), "/") + "/api/v1/telephony/" + routeKey
}

// PhoneInboundRoute is the inbound path a delivery's callbacks use (§5.1, R4): whether inbound is
// active, and the base URL and route key it was read with. Its URLs carry `d`, the delivery row's id.
type PhoneInboundRoute struct {
	Active   bool
	BaseURL  string
	RouteKey string
}

// StatusURL is `<base>/api/v1/telephony/<key>/status?d=<id>`, or "" when inbound is not active.
func (r PhoneInboundRoute) StatusURL(deliveryID string) string { return r.url("/status", deliveryID) }

// GatherURL is `<base>/api/v1/telephony/<key>/voice/gather?d=<id>`, or "" when inbound is not active.
func (r PhoneInboundRoute) GatherURL(deliveryID string) string {
	return r.url("/voice/gather", deliveryID)
}

func (r PhoneInboundRoute) url(path, deliveryID string) string {
	if !r.Active || strings.TrimSpace(r.BaseURL) == "" || r.RouteKey == "" {
		return ""
	}
	return telephonyRoutePrefix(r.BaseURL, r.RouteKey) + path + "?d=" + url.QueryEscape(deliveryID)
}

// Scopes of a route key (R3): the instance's configuration now, a project's override in FR-041c.
const (
	TelephonyRouteScopeInstance = "instance"
	TelephonyRouteScopeProject  = "project"
)

// TelephonyRoute is one row of `telephony_routes`: the key the inbound URLs carry and the
// configuration it selects. ProjectID is "" for the instance scope.
type TelephonyRoute struct {
	Key       string
	Scope     string
	ProjectID string
}

// Covers is R21 as FR-041c narrows it: whether a request on route may act on — or record a callback of —
// a delivery of projectID that went through the account providerScope names (PLAN L1). The instance's
// route covers the rows sent through the instance's account, of every project; a project's route only
// its own project's rows sent through its own block. So a code a project's block issued is answered on
// that project's key alone, and one the instance's account issued — before the project got a block, or
// after it lost one — still on the instance's key. An empty providerScope is the instance's.
func (r TelephonyRoute) Covers(projectID, providerScope string) bool {
	if providerScope == "" {
		providerScope = PhoneProviderScopeInstance
	}
	switch r.Scope {
	case TelephonyRouteScopeInstance:
		return providerScope == PhoneProviderScopeInstance
	case TelephonyRouteScopeProject:
		return providerScope == PhoneProviderScopeProject && r.ProjectID != "" && r.ProjectID == projectID
	}
	return false
}

// PhoneSender is the person an inbound SMS or keypress came from (§5.2, P11): the user whose CURRENT
// verified number it is, that number's keyed hash under every configured key (a key rotation window
// matches old rows too), and the person's alert language ("" for the instance's).
type PhoneSender struct {
	UserID   string
	Hashes   []string
	Language string
}

// PhoneOpenCode is one ACK code open for a sender (§5.2): the delivery that carries it and the alert
// it names. Code leaves the store only in the SMS reply to the number it was issued to — never a log
// line, a metric, an audit target or an API response.
type PhoneOpenCode struct {
	DeliveryID string
	Code       string
	ProjectID  string
	// ProviderScope is the account the row went through (`provider_scope`, PLAN L1): which route may
	// answer it (TelephonyRoute.Covers).
	ProviderScope string
	AlertKind     string
	IncidentID    string // the row's incident (an escalation step's), "" when none yet
	MonitorID     string
	ServiceID     string
	// SubjectName is the monitor or service as the alert SMS named it when SubjectAsSent — the row
	// recorded the name its coded SMS carried (§5.2 revision 12) — and otherwise its current name,
	// which the caller renders as the instance renders a name now.
	SubjectName   string
	SubjectAsSent bool
	IsService     bool
	CreatedAt     time.Time
	// ActsOnIncidentID is the incident a reply about this code would act on now — resolved by the
	// rule PhoneActionTarget resolves (R33), in the same read — "" when none; ActsOnIncidentOpen
	// whether that incident is not resolved (an acknowledged one is open). A bare ACK or SNOOZE acts
	// when every open code points at one open incident (§5.2, §5.3, revision 12).
	ActsOnIncidentID   string
	ActsOnIncidentOpen bool
}

// PhoneActionTarget is what an ACK or a snooze acts on, as resolved at reply time (§5.2, §5.3, R33):
// the delivery, its project and organization, the person, the incident (with its reference) and how
// to name it in the reply. UserBound is false for a `number` channel's row; NumberCurrent is whether
// the number the row went to is still that person's verified number; KeysOffered whether the call
// offered keypresses at all (R31).
type PhoneActionTarget struct {
	DeliveryID    string
	ProjectID     string
	ProviderScope string // the row's `provider_scope` (TelephonyRoute.Covers)
	OrgID         string
	UserID        string
	ChannelKind   string
	AlertKind     string
	SubjectName   string // as PhoneOpenCode.SubjectName: the name as sent when SubjectAsSent
	SubjectAsSent bool
	IncidentID    string
	IncidentRef   string
	Language      string
	IsService     bool
	UserBound     bool
	NumberCurrent bool
	KeysOffered   bool
}

// PhoneCallback is one provider status callback as `/status` reads it (§5.1, R22): the status as the
// provider spelled it, its error code ("" when none) and a call's duration (nil when not reported).
type PhoneCallback struct {
	Status    string
	ErrorCode string
	DurationS *int
}

// PhoneCallbackResult is what storing a callback did: whether `d` named a row, whether this callback
// wrote `duration_s` (only the first does — the FR-041c quota seam), and whether it scheduled the
// voice retry.
type PhoneCallbackResult struct {
	Found           bool
	DurationWritten bool
	RetryScheduled  bool
}

// PhoneRetryDue is a first call whose retry is due (§5.4): the parent row and its channel, whose
// target is read before the claim (R23).
type PhoneRetryDue struct {
	ParentID  string
	ChannelID string
	// ProjectID is the parent's project, whose effective configuration the retry goes through
	// (FR-041c §6.5) — known even when the channel is no longer listed.
	ProjectID string
}

// PhoneRetryClaimStatus is what a retry claim decided.
type PhoneRetryClaimStatus string

const (
	// PhoneRetryProceed: the child row is `sending` and committed; place the call, then finish it.
	PhoneRetryProceed PhoneRetryClaimStatus = "proceed"
	// PhoneRetryClosed: a check of §5.4 failed; the child row was written closed with Reason, and no
	// call is placed.
	PhoneRetryClosed PhoneRetryClaimStatus = "closed"
	// PhoneRetryNotClaimed: another claimer took the parent first, or it is no longer due.
	PhoneRetryNotClaimed PhoneRetryClaimStatus = "not_claimed"
	// PhoneRetryNoIncident: the retry fell due with no incident: no child row, `retry_at` cleared (R38).
	PhoneRetryNoIncident PhoneRetryClaimStatus = "no_incident"
	// PhoneRetryAbandoned: the retry was not placed within PhoneVoiceRetryAbandonAfter of its
	// retry_at, whatever held it: no child row, `retry_at` cleared and the parent marked claimed, no
	// call (§5.4 "Not later than 10 minutes").
	PhoneRetryAbandoned PhoneRetryClaimStatus = "abandoned"
)

// PhoneRetryClaim is a claimed retry (§5.4, R23, R24): the child row and what its call says — the
// parent's alert, spoken again as part (a) speaks it — and the inbound path for its callbacks.
type PhoneRetryClaim struct {
	Status       PhoneRetryClaimStatus
	ChildID      string
	Reason       string
	Notes        []string
	AlertKind    string
	ServiceState string
	SubjectName  string
	ProjectName  string
	IncidentRef  string
	IsService    bool
	Step         int
	HasLadder    bool
	UserBound    bool
	Inbound      PhoneInboundRoute
}
