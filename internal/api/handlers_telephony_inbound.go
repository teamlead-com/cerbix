package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041b §5.1–§5.4 — the TelephonyRouter: what the provider calls back. No session: a request is
// authenticated by the provider's signature, computed with the credentials of the ONE configuration its
// route key selects, over the URL rebuilt from that configuration's own public_base_url plus the
// request's path and query (R19) — never from Host or X-Forwarded-*, which a client controls.
//
// Nothing before the signature is trusted. Every refusal up to it — a body that is not a form of at most
// 64 KiB, a key that selects nothing, a configuration that is disabled or has no inbound, a bad
// signature — is the SAME 403 `<Response/>`, and touches no row (P10). After it, a reply that is
// refused writes nothing either; the guessing and help limits are in memory (R17).
//
// What is never written anywhere by this file — log line, metric label, error text, non-reply
// response: an ACK code, a phone number, the auth token, the route key. A code leaves only in the SMS
// reply to the number it was issued to.

// TelephonyInboundSource is the inbound configuration as stored NOW (R20): the provider that verifies
// and the telephony group it was built from (its public_base_url and voice language). Any error is a
// refusal. *telephony.Service implements it; the router reads it from the TelephonyProviders wired with
// WithTelephony, so no other wiring is needed — and without telephony wiring every request is the 403.
type TelephonyInboundSource interface {
	CurrentInbound(ctx context.Context) (telephony.Provider, domain.TelephonySettings, error)
}

// TelephonyProjectInboundSource is a project's own inbound configuration as stored NOW (FR-041c §6.5):
// the provider of its block — its credentials, the instance's public_base_url — while the effective
// switch is on, the block's provider has inbound and the instance has its own public_base_url. Any
// error is a refusal. *telephony.Service implements it.
type TelephonyProjectInboundSource interface {
	CurrentProjectInbound(ctx context.Context, projectID string) (telephony.Provider, domain.EffectiveTelephony, error)
}

// PhoneInboundMetrics counts inbound telephony requests (R30): cerbix_phone_inbound_total{kind,result}.
// *metrics.Registry implements it; the router reads it from the Metrics wired with WithMetrics.
type PhoneInboundMetrics interface {
	RecordPhoneInbound(kind, result string)
}

// The kinds and results of cerbix_phone_inbound_total (R30), a closed set.
const (
	inboundSMS    = "sms"
	inboundGather = "gather"
	inboundStatus = "status"

	inAcknowledged        = "acknowledged"
	inAlreadyAcknowledged = "already_acknowledged"
	inAlreadyResolved     = "already_resolved"
	inNoIncident          = "no_incident"
	inSeveralOpen         = "several_open"
	inWrongCode           = "wrong_code"
	inNoOpenCode          = "no_open_code"
	inPermissionGone      = "permission_gone"
	inSnoozed             = "snoozed"
	inSnoozeShortened     = "snooze_shortened"
	inSnoozeLimit         = "snooze_limit"
	inSnoozeNoLadder      = "snooze_no_ladder"
	inMinutesInvalid      = "minutes_invalid"
	inHelp                = "help"
	inHelpSuppressed      = "help_suppressed"
	inStranger            = "stranger"
	inGuessingLocked      = "guessing_locked"
	inGuessLimitReached   = "guess_limit_reached"
	inNumberNotCurrent    = "number_not_current"
	inGoodbye             = "goodbye"
	inRecorded            = "recorded"
	inForbidden           = "forbidden"
	inRateLimited         = "rate_limited"
)

// twimlContentType is every answer's (R18): TwiML, never JSON.
const twimlContentType = "text/xml; charset=utf-8"

// routeKeyShape is a route key's shape (R2): a request whose key could not be one is refused without a
// database read — with the same 403 as any other refusal.
var routeKeyShape = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

// WithInboundClock replaces the telephony router's in-memory limits (R17) with fresh ones on the clock
// now. A test seam: the limits run on windows of one and ten minutes.
func (h *Handler) WithInboundClock(now func() time.Time) *Handler {
	h.inboundLimits = newInboundLimiter(now)
	return h
}

// WithInboundClientAddress sets how the telephony router resolves a request's client address for the
// failed-verification limit (§5.1: "as the existing limiter resolves it behind a proxy"); the direct
// peer when unset.
func (h *Handler) WithInboundClientAddress(resolve func(*http.Request) string) *Handler {
	h.inboundAddr = resolve
	return h
}

// TelephonyRouter serves the three inbound routes (§5.1) under /api/v1/telephony/: anything else under
// the prefix — another method, another path — is the same 403.
func (h *Handler) TelephonyRouter() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/telephony/{route_key}/sms", h.inbound(inboundSMS, h.inboundSMS))
	mux.Handle("POST /api/v1/telephony/{route_key}/voice/gather", h.inbound(inboundGather, h.inboundGather))
	mux.Handle("POST /api/v1/telephony/{route_key}/status", h.inbound(inboundStatus, h.inboundStatus))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { h.refuseInbound(w, r, "") })
	return maxBytes(mux, publicMaxBody)
}

// refuseInbound answers a request that failed verification (kind "" for a path that is no route):
// 403 while its client address is under its failure budget (the failure counted), 429 over it.
func (h *Handler) refuseInbound(w http.ResponseWriter, r *http.Request, kind string) {
	addr := h.inboundAddress(r)
	if h.inboundLimits.failedBlocked(addr) {
		h.recordInbound(kind, inRateLimited)
		writeTwiML(w, http.StatusTooManyRequests, telephony.EmptyTwiML)
		return
	}
	h.inboundLimits.recordFailure(addr)
	h.recordInbound(kind, inForbidden)
	writeTwiML(w, http.StatusForbidden, telephony.EmptyTwiML)
}

// inboundRequest is a verified request: the route its key selected, the configuration that verified
// it, and its form.
type inboundRequest struct {
	route    domain.TelephonyRoute
	settings domain.TelephonySettings
	form     url.Values
}

// inbound is the pipeline of §5.1 in front of every route: (1) the body, a form of at most 64 KiB; (2)
// key → configuration → signature; (3) the key's budget of verified requests → 429; (4) the route.
//
// The per-address limit refuses only requests that FAIL verification (§5.1): every request is verified,
// whatever its address — a provider's shared egress pool whose budget someone else burnt (another
// account's webhook pointed at a made-up key) still gets its genuine callbacks through. A failure is the
// one 403 while its address is under budget, counted; over budget it is the one 429, not counted (the
// address stays refused while the failures go on). Unknown key, inactive configuration and bad
// signature answer alike on either side of the budget (P10).
func (h *Handler) inbound(kind string, next func(http.ResponseWriter, *http.Request, inboundRequest)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, ok := h.verifyInbound(r)
		if !ok {
			h.refuseInbound(w, r, kind)
			return
		}
		class := inboundBudgetReplies
		if kind == inboundStatus {
			class = inboundBudgetStatus
		}
		if !h.inboundLimits.allowVerified(class, req.route.Key) {
			h.recordInbound(kind, inRateLimited)
			writeTwiML(w, http.StatusTooManyRequests, telephony.EmptyTwiML)
			return
		}
		next(w, r, req)
	})
}

// verifyInbound is steps 2 and 3 of §5.1. It reports only whether the request is authentic: the reason
// of a refusal is not told to the caller, nor logged with the key.
func (h *Handler) verifyInbound(r *http.Request) (inboundRequest, bool) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		return inboundRequest{}, false
	}
	body, err := io.ReadAll(r.Body) // bounded by maxBytes: an oversized body is an error here
	if err != nil {
		return inboundRequest{}, false
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return inboundRequest{}, false
	}
	key := r.PathValue("route_key")
	if !routeKeyShape.MatchString(key) {
		return inboundRequest{}, false
	}
	route, err := h.store.TelephonyRouteByKey(r.Context(), key)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.logger.Error("telephony_inbound_route_failed", "error", err.Error())
		}
		return inboundRequest{}, false
	}
	provider, ts, err := h.inboundConfiguration(r.Context(), route)
	if err != nil {
		return inboundRequest{}, false
	}
	if !provider.VerifyInbound(signedInboundURL(ts.PublicBaseURL, r), form, r.Header) {
		return inboundRequest{}, false
	}
	return inboundRequest{route: route, settings: ts, form: form}, true
}

// inboundConfiguration is the configuration a route selects: the instance's for the instance's key, and
// a project's own block for its key (FR-041c §6.5) — that block's credentials verify the request, under
// the instance's public_base_url. A block switched off, whose provider has no inbound, or under the
// instance's switch off, selects nothing: the same 403 as an unknown key (P10).
func (h *Handler) inboundConfiguration(ctx context.Context, route domain.TelephonyRoute) (telephony.Provider, domain.TelephonySettings, error) {
	switch route.Scope {
	case domain.TelephonyRouteScopeInstance:
		src, ok := h.phones.(TelephonyInboundSource)
		if !ok {
			return nil, domain.TelephonySettings{}, errors.New("telephony: inbound is not wired")
		}
		return src.CurrentInbound(ctx)
	case domain.TelephonyRouteScopeProject:
		src, ok := h.phones.(TelephonyProjectInboundSource)
		if !ok || route.ProjectID == "" {
			return nil, domain.TelephonySettings{}, errors.New("telephony: project inbound is not wired")
		}
		p, eff, err := src.CurrentProjectInbound(ctx, route.ProjectID)
		if err != nil {
			return nil, domain.TelephonySettings{}, err
		}
		return p, eff.Settings, nil
	}
	return nil, domain.TelephonySettings{}, errors.New("telephony: a route of no known scope")
}

// signedInboundURL is the URL the provider signed (R19): the configuration's public base URL without
// its trailing slashes — exactly as domain.PhoneInboundRoute builds the callback URLs — plus the
// request's escaped path and its query as received.
func signedInboundURL(base string, r *http.Request) string {
	u := strings.TrimRight(strings.TrimSpace(base), "/") + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	return u
}

// routeCoversDelivery is R21 as FR-041c narrows it (domain.TelephonyRoute.Covers): whether a route may
// act on a delivery of projectID sent through the account providerScope names — the instance's route
// on the instance's rows, a project's route on its own project's rows sent through its block.
func routeCoversDelivery(route domain.TelephonyRoute, projectID, providerScope string) bool {
	return route.Covers(projectID, providerScope)
}

func (h *Handler) inboundAddress(r *http.Request) string {
	if h.inboundAddr != nil {
		return h.inboundAddr(r)
	}
	return peerAddress(r)
}

func (h *Handler) recordInbound(kind, result string) {
	if kind == "" {
		return // a path that is no route has no kind in the closed set
	}
	if m, ok := h.metrics.(PhoneInboundMetrics); ok {
		m.RecordPhoneInbound(kind, result)
	}
}

func writeTwiML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", twimlContentType)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// inboundFailed answers a verified request the server could not serve: 500 `<Response/>`, and a log
// line with the operation and the error — never the number, the code or the key, which no store error
// carries. A deadlock victim or a reference deleted meanwhile is answered as on every route (iter-0232
// round 7, auth.StoreConflictOf), in the provider's form: 503 `<Response/>` with Retry-After: 1, or 409
// `<Response/>`, with the WARN line api_deadlock or api_reference_gone instead of the ERROR.
func (h *Handler) inboundFailed(w http.ResponseWriter, kind, op string, err error) {
	if c, ok := auth.StoreConflictOf(err); ok {
		c.Log(h.logger, op)
		c.SetHeaders(w.Header())
		writeTwiML(w, c.Status, telephony.EmptyTwiML)
		return
	}
	if !errors.Is(err, context.Canceled) {
		h.logger.Error("telephony_inbound_failed", "kind", kind, "op", op, "error", err.Error())
	}
	writeTwiML(w, http.StatusInternalServerError, telephony.EmptyTwiML)
}

// ── SMS (§5.2, §5.3) ──────────────────────────────────────────────────────────────────────────────

// phoneCommand is an SMS reply as R36 reads it: trimmed, case-insensitive, white-space tokens.
type phoneCommand struct {
	verb       string // "ACK" or "SNOOZE"; "" for anything else
	code       string // the 6-digit code, "" when left out
	minutes    int    // SNOOZE: the minutes asked, 30 when left out
	badMinutes bool   // SNOOZE: a minutes token that is not an integer in 1–120
	malformed  bool   // anything unrecognised — an unknown verb, ACK 12345, ACK 482193 extra
}

const (
	verbACK    = "ACK"
	verbSNOOZE = "SNOOZE"
)

// parsePhoneCommand is R36: `ACK` or `ACK <6 digits>`; `SNOOZE`, then optionally a 6-digit code, then
// optionally ONE minutes token — any other first token is the minutes token, so `SNOOZE 12345` is a
// minutes error and not help. Any other shape is malformed.
func parsePhoneCommand(body string) phoneCommand {
	f := strings.Fields(body)
	if len(f) == 0 {
		return phoneCommand{malformed: true}
	}
	args := f[1:]
	switch strings.ToUpper(f[0]) {
	case verbACK:
		c := phoneCommand{verb: verbACK}
		switch {
		case len(args) == 0:
		case len(args) == 1 && domain.ValidPhoneAckCode(args[0]):
			c.code = args[0]
		default:
			c.malformed = true
		}
		return c
	case verbSNOOZE:
		c := phoneCommand{verb: verbSNOOZE, minutes: domain.SnoozeDefaultMinutes}
		if len(args) > 0 && domain.ValidPhoneAckCode(args[0]) {
			c.code, args = args[0], args[1:]
		}
		switch len(args) {
		case 0:
		case 1:
			if n, ok := snoozeMinutes(args[0]); ok {
				c.minutes = n
			} else {
				c.badMinutes = true
			}
		default:
			c.malformed = true
		}
		return c
	}
	return phoneCommand{malformed: true}
}

// snoozeMinutes reads a minutes token: ASCII digits only, an integer in 1–120.
func snoozeMinutes(tok string) (int, bool) {
	if tok == "" || len(tok) > 9 {
		return 0, false
	}
	for _, c := range tok {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(tok)
	if err != nil || n < domain.SnoozeMinMinutes || n > domain.SnoozeMaxMinutes {
		return 0, false
	}
	return n, true
}

// inboundSMS answers one inbound SMS (§5.2): nothing at all to a number that is nobody's current
// verified number; then the guessing lock, the grammar, the codes open for the sender, and the act.
func (h *Handler) inboundSMS(w http.ResponseWriter, r *http.Request, req inboundRequest) {
	ctx := r.Context()
	reply := func(result, text string) {
		h.recordInbound(inboundSMS, result)
		// FR-044 D4: a reply is at most one provider message (1,600 characters), bounded before it is
		// charged, so the segments counted are those of the text sent.
		text = telephony.BoundReply(text)
		// FR-041c §6.1: a reply is a message the instance — or the project's own account — pays for,
		// counted in its route key's scope after the act it confirms committed; one that does not fit
		// is not sent, and the act stands.
		if text == "" || !h.replyFits(r, req.route, text) {
			writeTwiML(w, http.StatusOK, telephony.EmptyTwiML)
			return
		}
		writeTwiML(w, http.StatusOK, telephony.SMSReplyTwiML(text))
	}

	sender, ok, err := h.store.VerifiedPhoneSender(ctx, req.form.Get("From"))
	if err != nil {
		h.inboundFailed(w, inboundSMS, "phone_sender", err)
		return
	}
	if !ok {
		reply(inStranger, "")
		return
	}
	number := senderKey(sender)
	cmd := parsePhoneCommand(req.form.Get("Body"))
	if cmd.verb != "" && h.inboundLimits.guessLocked(number) {
		reply(inGuessingLocked, "")
		return
	}
	if cmd.malformed {
		if h.inboundLimits.allowHelp(number) {
			reply(inHelp, telephony.ReplyHelp())
		} else {
			reply(inHelpSuppressed, "")
		}
		return
	}

	all, err := h.store.OpenPhoneAckCodes(ctx, sender)
	if err != nil {
		h.inboundFailed(w, inboundSMS, "open_phone_ack_codes", err)
		return
	}
	codes := openCodesFor(req.route, all)

	if len(codes) == 0 {
		reply(inNoOpenCode, telephony.ReplyNoOpenCode())
		return
	}
	// The code is judged before the minutes (§5.2, revision 12): one that is not open for the number is a
	// wrong code and counts towards the guessing limit, whatever the minutes say.
	given := -1
	if cmd.code != "" {
		if given = indexOfCode(codes, cmd.code); given < 0 {
			result := inWrongCode
			if h.inboundLimits.wrongGuess(number) {
				result = inGuessLimitReached
			}
			reply(result, telephony.ReplyWrongCode(cmd.verb, cmd.code))
			return
		}
	}
	if cmd.badMinutes {
		// One code open: the example names it. Several: the range and the form, no code named — even
		// when they all point at one incident, and even with an open code given.
		if len(codes) == 1 {
			reply(inMinutesInvalid, telephony.ReplyMinutesOutOfRange(codes[0].Code))
		} else {
			reply(inMinutesInvalid, telephony.ReplyMinutesOutOfRangeNoCode())
		}
		return
	}
	var chosen domain.PhoneOpenCode
	switch {
	case given >= 0:
		chosen = codes[given]
	case len(codes) > 1 && !oneOpenIncident(codes):
		labels := make([]telephony.OpenCodeLabel, len(codes))
		for i, c := range codes {
			labels[i] = telephony.OpenCodeLabel{Code: c.Code, Name: replyName(c.SubjectName, c.SubjectAsSent, req.settings), IsService: c.IsService}
		}
		reply(inSeveralOpen, telephony.ReplySeveralOpen(cmd.verb, len(codes), labels))
		return
	default:
		// One code, or several that all point at one open incident (§5.2, §5.3, revision 12): the
		// newest delivery — the first, in the store's order — is the one the action is recorded on.
		chosen = codes[0]
	}

	t, err := h.store.PhoneActionTarget(ctx, chosen.DeliveryID)
	if errors.Is(err, store.ErrNotFound) {
		reply(inNoOpenCode, telephony.ReplyNoOpenCode()) // the row went between the two reads
		return
	}
	if err != nil {
		h.inboundFailed(w, inboundSMS, "phone_action_target", err)
		return
	}
	// The code was looked up for this sender on this number; the row is read again now. It must still
	// be the sender's, to the number they hold now (P11), of a project the route covers.
	if !t.UserBound || t.UserID != sender.UserID || !t.NumberCurrent || !routeCoversDelivery(req.route, t.ProjectID, t.ProviderScope) {
		reply(inStranger, "")
		return
	}
	result, text, err := h.smsAct(ctx, cmd, t, replySubject(t.SubjectName, t.SubjectAsSent, t.IsService, req.settings))
	if err != nil {
		h.inboundFailed(w, inboundSMS, "phone_act", err)
		return
	}
	reply(result, text)
}

// replySubject is how a reply names a delivery's subject (§5.2 revision 12): exactly as the alert SMS
// carrying the code named it when the row recorded that name (asSent) — shortened as it was shortened —
// and otherwise the current name rendered as the instance renders a name now (ts), cut to 60 characters
// (FR-044 D4). A name that is not ASCII has no label: the reply names the incident's reference alone.
func replySubject(name string, asSent, isService bool, ts domain.TelephonySettings) string {
	return telephony.SubjectLabel(replyName(name, asSent, ts), isService)
}

// replyName is the subject's name before its label: the recorded one as it was sent, or the current one
// rendered by telephony.ReplySubjectName. A list reply labels it itself, cutting each name to 60.
func replyName(name string, asSent bool, ts domain.TelephonySettings) string {
	if !asSent {
		name = telephony.ReplySubjectName(name, telephony.EncodingOf(ts))
	}
	return name
}

// logPhoneAcknowledged writes the API's `incident_acknowledged` event for an acknowledgement by phone
// (final review M6): the ids and `via` only — never a code, a number or a route key.
func (h *Handler) logPhoneAcknowledged(userID string, t domain.PhoneActionTarget, via string) {
	h.logger.Info("incident_acknowledged", "user_id", userID, "incident_id", t.IncidentID,
		"delivery_id", t.DeliveryID, "via", via)
}

// smsAct is R14's order for a reply that names its delivery: no incident (resolved now) is nothing to act
// on, whoever asks; then the permission on the delivery's project; then the door's own outcome.
//
// A person whose permission was withdrawn, replying about an alert with no open incident, gets the
// reply a person with the permission gets (§5.2, revision 12): it names nothing beyond the alert they
// hold — the subject, never the project — and the metric counts it as no_incident, as it does theirs.
//
// subj is the subject's label (replySubject), "" when the reply names the incident's reference alone.
func (h *Handler) smsAct(ctx context.Context, cmd phoneCommand, t domain.PhoneActionTarget, subj string) (string, string, error) {
	if t.IncidentID == "" {
		if cmd.verb == verbACK {
			return inNoIncident, telephony.ReplyNothingToAck(subj), nil
		}
		return inNoIncident, telephony.ReplyNothingToSnooze(subj), nil
	}
	p, allowed, err := h.phonePrincipal(ctx, t)
	if err != nil {
		return "", "", err
	}
	if !allowed {
		if cmd.verb == verbACK {
			return inPermissionGone, telephony.ReplyAckPermissionGone(t.IncidentRef, subj), nil
		}
		return inPermissionGone, telephony.ReplySnoozePermissionGone(t.IncidentRef, subj), nil
	}
	ref := store.PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: t.DeliveryID}
	if cmd.verb == verbACK {
		res, err := h.store.AcknowledgeIncidentByPrincipalViaPhone(ctx, t.IncidentID, p.UserID, auditActor(p), ref)
		if errors.Is(err, store.ErrNotFound) {
			return inNoIncident, telephony.ReplyNothingToAck(subj), nil
		}
		if store.ActingUserGone(err) { // the person was deleted while acting: phonePrincipal's own answer
			return inPermissionGone, telephony.ReplyAckPermissionGone(t.IncidentRef, subj), nil
		}
		if err != nil {
			return "", "", err
		}
		switch res.Outcome {
		case store.IncidentAckAcknowledged:
			h.logPhoneAcknowledged(p.UserID, t, domain.PhoneViaSMS)
			return inAcknowledged, telephony.ReplyAcknowledged(t.IncidentRef, subj), nil
		case store.IncidentAckAlreadyAcknowledged:
			return inAlreadyAcknowledged, telephony.ReplyAlreadyAcknowledged(res.AcknowledgedByName, t.IncidentRef, subj), nil
		default:
			return inAlreadyResolved, telephony.ReplyAlreadyResolved(t.IncidentRef, subj), nil
		}
	}
	res, err := h.store.SnoozeIncidentByPrincipal(ctx, t.IncidentID, cmd.minutes, auditActor(p), ref)
	if errors.Is(err, store.ErrNotFound) {
		return inNoIncident, telephony.ReplyNothingToSnooze(subj), nil
	}
	if store.ActingUserGone(err) {
		return inPermissionGone, telephony.ReplySnoozePermissionGone(t.IncidentRef, subj), nil
	}
	if err != nil {
		return "", "", err
	}
	switch res.Outcome {
	case store.IncidentSnoozed:
		return inSnoozed, telephony.ReplySnoozed(res.GrantedMinutes, t.IncidentRef, subj), nil
	case store.IncidentSnoozeShortened:
		return inSnoozeShortened, telephony.ReplySnoozeShortened(res.GrantedMinutes, t.IncidentRef, subj), nil
	case store.IncidentSnoozeLimitReached:
		return inSnoozeLimit, telephony.ReplySnoozeLimit(t.IncidentRef), nil
	case store.IncidentSnoozeNoLadder:
		return inSnoozeNoLadder, telephony.ReplySnoozeNoLadder(t.IncidentRef), nil
	case store.IncidentSnoozeAlreadyAcknowledged:
		return inAlreadyAcknowledged, telephony.ReplySnoozeAlreadyAcknowledged(t.IncidentRef, res.AcknowledgedByName), nil
	default:
		return inAlreadyResolved, telephony.ReplySnoozeAlreadyResolved(t.IncidentRef), nil
	}
}

// phonePrincipal is the principal of the delivery's person, built as the auth layer builds a session's
// (the user and their memberships, the audit label their email else their display name), and whether
// it holds the acknowledge endpoint's permission on the delivery's project NOW (P11). A person who no
// longer exists holds none.
func (h *Handler) phonePrincipal(ctx context.Context, t domain.PhoneActionTarget) (authz.Principal, bool, error) {
	u, err := h.store.GetUser(ctx, t.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return authz.Principal{}, false, nil
	}
	if err != nil {
		return authz.Principal{}, false, err
	}
	ms, err := h.store.ListMembershipsForUser(ctx, u.ID)
	if err != nil {
		return authz.Principal{}, false, err
	}
	label := u.Email
	if label == "" {
		label = u.DisplayName
	}
	p := authz.Principal{UserID: u.ID, IsGlobalAdmin: u.IsGlobalAdmin, Memberships: ms, AuditLabel: label}
	return p, p.Can(authz.ActionProjectWrite, t.OrgID, t.ProjectID), nil
}

// senderKey keys a number's in-memory limits: its keyed hash under the primary key — never the number.
func senderKey(s domain.PhoneSender) string {
	if len(s.Hashes) > 0 {
		return s.Hashes[0]
	}
	return "user:" + s.UserID
}

// openCodesFor is the open codes a reply on route may name: those of projects the route covers, each
// code once. During a rolling key change one code may be open on two rows (old and new key's hash); the
// first, newest, row stands for it — the store's order is deterministic, so the answer is too.
func openCodesFor(route domain.TelephonyRoute, all []domain.PhoneOpenCode) []domain.PhoneOpenCode {
	seen := map[string]bool{}
	out := make([]domain.PhoneOpenCode, 0, len(all))
	for _, c := range all {
		if seen[c.Code] || !routeCoversDelivery(route, c.ProjectID, c.ProviderScope) {
			continue
		}
		seen[c.Code] = true
		out = append(out, c)
	}
	return out
}

// oneOpenIncident is whether a bare ACK or SNOOZE leaves no doubt what is meant with several codes open
// (§5.2, §5.3, revision 12): every one of them points at the SAME incident, resolved now by the act's
// own rule (domain.PhoneOpenCode.ActsOnIncidentID), and that incident is not resolved — an acknowledged
// one counts as open, and the reply then says who acknowledged it. Codes that point at no incident, at
// a resolved one, or at two incidents are listed.
func oneOpenIncident(codes []domain.PhoneOpenCode) bool {
	if len(codes) == 0 || codes[0].ActsOnIncidentID == "" {
		return false
	}
	for _, c := range codes {
		if c.ActsOnIncidentID != codes[0].ActsOnIncidentID || !c.ActsOnIncidentOpen {
			return false
		}
	}
	return true
}

func indexOfCode(codes []domain.PhoneOpenCode, code string) int {
	for i, c := range codes {
		if c.Code == code {
			return i
		}
	}
	return -1
}

// ── Keypress (§5.1, §5.2, mock 6q) ────────────────────────────────────────────────────────────────

// inboundGather answers a key pressed during an alert call: R14's keypress order — `d`, keys offered
// (R31), the number still the person's (else "Goodbye.", nothing written), the key, then as an SMS.
// The answer is spoken in the person's language, else the instance's.
func (h *Handler) inboundGather(w http.ResponseWriter, r *http.Request, req inboundRequest) {
	ctx := r.Context()
	t, err := h.store.PhoneActionTarget(ctx, canonicalID(r.URL.Query().Get("d")))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.inboundFailed(w, inboundGather, "phone_action_target", err)
		return
	}
	lang := inboundLanguage(t, req.settings)
	answer := func(result, text string) {
		h.recordInbound(inboundGather, result)
		writeTwiML(w, http.StatusOK, telephony.GatherAnswer(text, lang))
	}
	if err != nil || !t.KeysOffered || !routeCoversDelivery(req.route, t.ProjectID, t.ProviderScope) {
		answer(inGoodbye, telephony.VoiceGoodbye)
		return
	}
	if !t.NumberCurrent {
		answer(inNumberNotCurrent, telephony.VoiceGoodbye)
		return
	}
	digits := strings.TrimSpace(req.form.Get("Digits"))
	if digits != "1" && digits != "2" {
		answer(inGoodbye, telephony.VoiceGoodbye)
		return
	}
	result, text, err := h.voiceAct(ctx, digits == "1", t)
	if err != nil {
		h.inboundFailed(w, inboundGather, "phone_act", err)
		return
	}
	answer(result, text)
}

// voiceAct is smsAct for a key: 1 acknowledges, 2 snoozes 30 minutes; the sentences of mock 6q. A key
// follows the same rules (§5.2): with no open incident the answer is the one a person with the
// permission hears, whether or not this person still holds it.
func (h *Handler) voiceAct(ctx context.Context, ack bool, t domain.PhoneActionTarget) (string, string, error) {
	switch {
	case t.IncidentID == "" && ack:
		return inNoIncident, telephony.VoiceNothingToAck, nil
	case t.IncidentID == "":
		return inNoIncident, telephony.VoiceNothingToSnooze, nil
	}
	p, allowed, err := h.phonePrincipal(ctx, t)
	if err != nil {
		return "", "", err
	}
	switch {
	case !allowed && ack:
		return inPermissionGone, telephony.VoiceAckPermissionGone, nil
	case !allowed:
		return inPermissionGone, telephony.VoiceSnoozePermissionGone, nil
	}
	ref := store.PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: t.DeliveryID}
	if ack {
		res, err := h.store.AcknowledgeIncidentByPrincipalViaPhone(ctx, t.IncidentID, p.UserID, auditActor(p), ref)
		if errors.Is(err, store.ErrNotFound) {
			return inNoIncident, telephony.VoiceNothingToAck, nil
		}
		if store.ActingUserGone(err) { // the person was deleted while acting: phonePrincipal's own answer
			return inPermissionGone, telephony.VoiceAckPermissionGone, nil
		}
		if err != nil {
			return "", "", err
		}
		switch res.Outcome {
		case store.IncidentAckAcknowledged:
			h.logPhoneAcknowledged(p.UserID, t, domain.PhoneViaVoice)
			return inAcknowledged, telephony.VoiceAcknowledged, nil
		case store.IncidentAckAlreadyAcknowledged:
			return inAlreadyAcknowledged, telephony.VoiceAlreadyAcknowledged(res.AcknowledgedByName), nil
		default:
			return inAlreadyResolved, telephony.VoiceAlreadyResolved, nil
		}
	}
	res, err := h.store.SnoozeIncidentByPrincipal(ctx, t.IncidentID, domain.SnoozeDefaultMinutes, auditActor(p), ref)
	if errors.Is(err, store.ErrNotFound) {
		return inNoIncident, telephony.VoiceNothingToSnooze, nil
	}
	if store.ActingUserGone(err) {
		return inPermissionGone, telephony.VoiceSnoozePermissionGone, nil
	}
	if err != nil {
		return "", "", err
	}
	switch res.Outcome {
	case store.IncidentSnoozed:
		return inSnoozed, telephony.VoiceSnoozed(res.GrantedMinutes), nil
	case store.IncidentSnoozeShortened:
		return inSnoozeShortened, telephony.VoiceSnoozeShortened(res.GrantedMinutes), nil
	case store.IncidentSnoozeLimitReached:
		return inSnoozeLimit, telephony.VoiceSnoozeLimit, nil
	case store.IncidentSnoozeNoLadder:
		return inSnoozeNoLadder, telephony.VoiceSnoozeNoLadder, nil
	case store.IncidentSnoozeAlreadyAcknowledged:
		return inAlreadyAcknowledged, telephony.VoiceSnoozeAlreadyAcknowledged(res.AcknowledgedByName), nil
	default:
		return inAlreadyResolved, telephony.VoiceSnoozeAlreadyResolved, nil
	}
}

// inboundLanguage is the person's voice language, else the instance's, else §4.1's default — the
// order the call itself was spoken in (internal/notify/phone.go).
func inboundLanguage(t domain.PhoneActionTarget, ts domain.TelephonySettings) string {
	switch {
	case t.Language != "":
		return t.Language
	case ts.VoiceLanguage != "":
		return ts.VoiceLanguage
	default:
		return "en-US"
	}
}

// ── Status (§5.1, §5.4) ───────────────────────────────────────────────────────────────────────────

// inboundStatus stores a message's or a call's status on the row `d` names (R22) and answers an empty
// response; it never changes the row's reason. A `d` that names no row writes nothing (R31), and
// neither does one the route does not cover (FR-041c: the store checks the row's project and account
// against req.route under the row's lock, domain.TelephonyRoute.Covers).
func (h *Handler) inboundStatus(w http.ResponseWriter, r *http.Request, req inboundRequest) {
	status := req.form.Get("MessageStatus")
	if status == "" {
		status = req.form.Get("CallStatus")
	}
	cb := domain.PhoneCallback{Status: status, ErrorCode: req.form.Get("ErrorCode")}
	if v := req.form.Get("CallDuration"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cb.DurationS = &n
		}
	}
	res, err := h.store.RecordPhoneCallback(r.Context(), canonicalID(r.URL.Query().Get("d")), req.route, cb)
	if err != nil {
		h.inboundFailed(w, inboundStatus, "record_phone_callback", err)
		return
	}
	if res.Found {
		h.recordInbound(inboundStatus, inRecorded)
	}
	writeTwiML(w, http.StatusOK, telephony.EmptyTwiML)
}
