package outbox

// FR-041b P19 (D22, §5.5) on PostgreSQL, end to end: an alert delivered by the outbox worker through the
// real dispatcher and store with inbound ACTIVE, answered from the phone through the real
// TelephonyRouter (signed as the provider signs), a status callback, the voice retry closed as
// incident_settled and a storm-limited delivery — and then every surface an outsider or an integration
// reads: incident_updates, the public status page, its history, its three feeds, every webhook body the
// instance POSTed and every outbox payload it enqueued (which is what subscriber mail is rendered from).
// None of them may carry a phone event (P19); the Phone panel is the only place that does (§5.5).
//
// Also here: a retried outbox event with inbound active reuses its row and sends the SAME code (D33,
// R7) — the SMS on the second attempt is the first one's text, code included.
//
// No fixture holds a secret-shaped string: the account and token are built from parts.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
	"github.com/teamlead-com/cerbix/internal/testdb"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

const (
	tlBase = "https://cerbix.example.com"
	tlFrom = "+15005550006"
)

func tlToken() string { return strings.Repeat("t0", 16) }

// tlSettings is telephony.SettingsSource over the store: the group as it is stored now.
type tlSettings struct{ st *store.Store }

func (s tlSettings) Telephony() domain.TelephonySettings {
	ts, _ := s.st.GetTelephonySettings(context.Background())
	return ts
}

func (s tlSettings) CurrentTelephony(ctx context.Context) (domain.TelephonySettings, error) {
	return s.st.GetTelephonySettings(ctx)
}

// bodyCapture records every body POSTed to it, by path.
type bodyCapture struct {
	mu     sync.Mutex
	bodies map[string][]string
}

func (c *bodyCapture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	if c.bodies == nil {
		c.bodies = map[string][]string{}
	}
	c.bodies[r.URL.Path] = append(c.bodies[r.URL.Path], string(b))
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (c *bodyCapture) get(path string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies[path]...)
}

// tlPerson is an editor of the project with a verified number and a user-bound sms and voice channel.
type tlPerson struct {
	id, name, email, number, sms, voice string
}

// tlRig is phoneDB with inbound active: the telephony group saved as an administrator saves it (a
// route key, a public base URL), the worker rebuilt with a project webhook deliverer, and the
// TelephonyRouter over the same store.
type tlRig struct {
	*phoneDB
	org      string
	key      string
	ts       domain.TelephonySettings
	notifier *notify.Dispatcher
	hooks    *bodyCapture
	hookURL  string
	inbound  http.Handler
}

func newTLRig(t *testing.T) *tlRig {
	t.Helper()
	r := &tlRig{phoneDB: newPhoneDB(t), hooks: &bodyCapture{}}
	if err := r.conn.QueryRow(r.ctx, `SELECT org_id::text FROM projects WHERE id = $1`, r.project).Scan(&r.org); err != nil {
		t.Fatal(err)
	}
	r.ts = domain.TelephonySettings{Configured: true, Enabled: true, Provider: domain.TelephonyProviderTwilio,
		Twilio:        domain.TelephonyTwilio{AccountSID: "AC" + strings.Repeat("a1", 16), AuthToken: tlToken(), From: tlFrom},
		PublicBaseURL: tlBase, VoiceLanguage: "en-US",
		Storm: domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}}
	r.ts.Normalize()
	if err := r.st.SaveTelephonySettings(r.ctx, r.ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatalf("save telephony settings: %v", err)
	}
	in, err := r.st.TelephonyInbound(r.ctx)
	if err != nil || in.SMSURL == nil {
		t.Fatalf("inbound: %+v %v; want it active", in, err)
	}
	r.key = strings.TrimSuffix(strings.TrimPrefix(*in.SMSURL, tlBase+"/api/v1/telephony/"), "/sms")

	srv := httptest.NewServer(r.hooks)
	t.Cleanup(srv.Close)
	r.hookURL = srv.URL

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.notifier = notify.New(r.st, nil).WithPhone(r.st, &rigTelephony{provider: r.provider, ts: r.ts}, r.metrics, logger)
	r.w = New(r.st, webhook.New(r.st, nil), r.notifier, &fakeMetrics{}, logger).
		WithPhoneLinks(func() string { return tlBase }, func() string { return "" })
	r.w.phone.refInterval = 10 * time.Millisecond
	r.inbound = api.New(r.st, logger, 8).WithTelephony(telephony.NewService(tlSettings{r.st}, nil)).TelephonyRouter()
	return r
}

func (r *tlRig) person(email, name, number string) tlPerson {
	r.t.Helper()
	u, err := r.st.CreateLocalUser(r.ctx, email, name, "x", false)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.st.CreateProjectMembership(r.ctx, r.project, u.ID, domain.RoleEditor, fixtureAuditActor); err != nil {
		r.t.Fatal(err)
	}
	_, code, err := r.st.SetUserPhone(r.ctx, u.ID, number, fixtureAuditActor)
	if err != nil {
		r.t.Fatalf("set phone: %v", err)
	}
	if _, err := r.st.VerifyUserPhone(r.ctx, u.ID, code, fixtureAuditActor); err != nil {
		r.t.Fatalf("verify phone: %v", err)
	}
	p := tlPerson{id: u.ID, name: name, email: email, number: number}
	for _, typ := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
		ch, err := r.st.CreatePhoneChannel(r.ctx, domain.NotificationChannel{ProjectID: r.project, Type: typ,
			Name: string(typ) + " " + name, Recipient: domain.PhoneRecipientUser, RecipientUserID: u.ID, Enabled: true}, "", r.actor)
		if err != nil {
			r.t.Fatalf("user channel: %v", err)
		}
		if typ == domain.ChannelSMS {
			p.sms = ch.ID
		} else {
			p.voice = ch.ID
		}
	}
	return p
}

// post sends one signed inbound request to the router and returns its answer.
func (r *tlRig) post(route string, form url.Values) string {
	r.t.Helper()
	path := "/api/v1/telephony/" + r.key + route
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", telephony.TwilioSignature(tlToken(), tlBase+path, form))
	rec := httptest.NewRecorder()
	r.inbound.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		r.t.Fatalf("POST %s = %d %s", route, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func (r *tlRig) sms(from, text string) string {
	r.t.Helper()
	return r.post("/sms", url.Values{"From": {from}, "To": {tlFrom}, "Body": {text}, "MessageSid": {"SM" + strings.Repeat("0f", 16)}})
}

// drainAll makes every pending event due and drains until none is left pending (or ten rounds).
func (r *tlRig) drainAll() {
	r.t.Helper()
	for i := 0; i < 10; i++ {
		r.exec(`UPDATE outbox_events SET next_attempt_at = now() WHERE status IN ('pending', 'pending_fenced')`)
		r.w.drain(r.ctx)
		var pending int
		if err := r.conn.QueryRow(r.ctx, `SELECT count(*)::int FROM outbox_events WHERE status IN ('pending', 'pending_fenced')`).
			Scan(&pending); err != nil {
			r.t.Fatal(err)
		}
		if pending == 0 {
			return
		}
	}
	var left []string
	rows, err := r.conn.Query(r.ctx, `SELECT topic || ': ' || COALESCE(last_error, '') FROM outbox_events WHERE status IN ('pending', 'pending_fenced')`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		left = append(left, s)
	}
	r.t.Fatalf("events left pending after ten drains: %v", left)
}

func (r *tlRig) list(sql string, args ...any) []string {
	r.t.Helper()
	rows, err := r.conn.Query(r.ctx, sql, args...)
	if err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (r *tlRig) one(sql string, args ...any) string {
	r.t.Helper()
	got := r.list(sql, args...)
	if len(got) != 1 {
		r.t.Fatalf("%s: %d rows; want one", sql, len(got))
	}
	return got[0]
}

var ackCodeInText = regexp.MustCompile(`\bACK(?: or SNOOZE)? ([0-9]{6})\b`)

// smsTexts are the texts of every SMS the provider was handed to number, in order.
func (r *tlRig) smsTexts(number string) []string {
	var out []string
	for _, c := range r.provider.Calls() {
		if c.Kind == "sms" && c.To == number {
			out = append(out, c.Body)
		}
	}
	return out
}

// leaks names which of the forbidden strings body holds, case-insensitively. A six-digit ACK code is
// matched only as a leak would carry it — not adjacent to a letter, a digit or a preceding `.` —
// because six digits occur by chance in an RFC 3339 timestamp's microsecond fraction (".482193Z")
// and inside a UUID; every other forbidden string is matched anywhere.
func leaks(body string, forbidden []string) []string {
	low := strings.ToLower(body)
	var out []string
	for _, f := range forbidden {
		if f == "" {
			continue
		}
		if domain.ValidPhoneAckCode(f) {
			if regexp.MustCompile(`(?:^|[^0-9a-z.])` + f + `(?:[^0-9a-z]|$)`).MatchString(low) {
				out = append(out, f)
			}
			continue
		}
		if strings.Contains(low, strings.ToLower(f)) {
			out = append(out, f)
		}
	}
	return out
}

// §11 (b) "Timeline" (P19, D22): an SMS SNOOZE, a keypress, a status callback, a storm-limited
// delivery, an SMS ACK and the voice retry closed as incident_settled on one incident leave
// incident_updates exactly as it was, and the public status page JSON, its history, its three feeds,
// every webhook body and every outbox payload carry none of it: no "via=", no snooze, not the mask,
// the number, the code or the person's name or address.
func TestPhoneActionsNeverReachTheTimeline(t *testing.T) {
	r := newTLRig(t)
	ada := r.person("ada.timeline@example.com", "Ada Timeline", "+447700900456")

	hookCh, err := r.st.CreateNotificationChannel(r.ctx, domain.NotificationChannel{ProjectID: r.project,
		Type: domain.ChannelWebhook, Name: "hook", Enabled: true, Config: map[string]string{"url": r.hookURL + "/channel"}})
	if err != nil {
		t.Fatalf("webhook channel: %v", err)
	}
	ch := func(id string) domain.EscalationTarget {
		return domain.EscalationTarget{Type: domain.EscalationTargetChannel, ID: id}
	}
	policy, err := r.st.CreateEscalationPolicy(r.ctx, domain.EscalationPolicy{ProjectID: r.project, Name: "ladder",
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{ch(ada.sms), ch(ada.voice), ch(hookCh.ID)}}}})
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	if _, err := r.st.CreateWebhook(r.ctx, domain.Webhook{OrgID: r.org, ProjectID: r.project, URL: r.hookURL + "/project",
		Secret: "whs-" + strings.Repeat("x", 8), Enabled: true}, fixtureAuditActor); err != nil {
		t.Fatalf("project webhook: %v", err)
	}
	if _, err := r.st.CreateStatusPage(r.ctx, domain.StatusPage{OrgID: r.org, ProjectID: r.project, Slug: "status",
		Title: "Status", Visibility: domain.VisibilityPublic}, fixtureAuditActor); err != nil {
		t.Fatalf("status page: %v", err)
	}
	m := r.monitor("payments-api", true, 3, ada.sms, ada.voice, hookCh.ID)
	r.exec(`UPDATE monitors SET escalation_policy_id = $2 WHERE id = $1`, m.ID, policy.ID)
	inc, err := testdb.OpenAutoIncident(r.ctx, r.conn, r.st, domain.Incident{ProjectID: r.project, MonitorID: m.ID,
		Title: "payments-api is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "payments-api is down", "system")
	if err != nil {
		t.Fatalf("open incident: %v", err)
	}

	// The alert: the monitor's flat DOWN (muted: the ladder pages), then the ladder's first step — one
	// SMS with a code, one call with keys, both rows on the incident, and the step's webhook.
	r.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	r.drainAll()
	if pass, err := r.st.AdvanceEscalations(r.ctx); err != nil {
		t.Fatalf("advance escalations: %+v %v", pass, err)
	}
	r.drainAll()
	texts := r.smsTexts(ada.number)
	if len(texts) != 1 || ackCodeInText.FindStringSubmatch(texts[0]) == nil {
		t.Fatalf("SMS to the person: %q; want one carrying an ACK code", texts)
	}
	code := ackCodeInText.FindStringSubmatch(texts[0])[1]
	voiceRow := r.one(`SELECT id::text FROM phone_deliveries WHERE channel_id = $1 AND incident_id = $2 AND reason = 'sent'`, ada.voice, inc.ID)
	if got := r.one(`SELECT COALESCE(ack_code, '') FROM phone_deliveries WHERE channel_id = $1 AND incident_id = $2`, ada.sms, inc.ID); got != code {
		t.Fatalf("the SMS row's code %q; the text's %q", got, code)
	}

	timeline := func() []string {
		return r.list(`SELECT id::text || '|' || status || '|' || body || '|' || author || '|' || created_at::text
			FROM incident_updates WHERE incident_id = $1 ORDER BY created_at, id`, inc.ID)
	}
	before := timeline()
	var outboxBefore int
	if err := r.conn.QueryRow(r.ctx, `SELECT count(*)::int FROM outbox_events`).Scan(&outboxBefore); err != nil {
		t.Fatal(err)
	}

	// An SMS SNOOZE, a keypress 2 (a replacing snooze, by voice), a status callback that schedules the
	// retry, a storm-limited delivery, an SMS ACK, and the retry closed as incident_settled.
	if reply := r.sms(ada.number, "SNOOZE "+code+" 45"); !strings.Contains(reply, "Snoozed") {
		t.Fatalf("SNOOZE reply: %s", reply)
	}
	if reply := r.post("/voice/gather?d="+voiceRow, url.Values{"Digits": {"2"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}); !strings.Contains(reply, "nooze") {
		t.Fatalf("keypress 2 answer: %s", reply)
	}
	r.post("/status?d="+voiceRow, url.Values{"CallStatus": {"no-answer"}, "CallDuration": {"0"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}})
	if got := r.one(`SELECT (retry_at IS NOT NULL)::text FROM phone_deliveries WHERE id = $1`, voiceRow); got != "true" {
		t.Fatalf("no-answer scheduled no retry")
	}
	r.storm(1)
	r.enqueue(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: inc.ID, MonitorID: m.ID, MonitorName: m.Name,
		Step: 0, Repeat: true, ChannelIDs: []string{ada.sms, ada.voice}}, 0)
	r.drainAll()
	if reply := r.sms(ada.number, "ACK "+code); !strings.Contains(reply, "Acknowledged") {
		t.Fatalf("ACK reply: %s", reply)
	}
	r.exec(`UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, voiceRow)
	if n, err := r.notifier.RetryDuePhoneCalls(r.ctx); err != nil || n != 1 {
		t.Fatalf("retry pass: %d %v; want one child row", n, err)
	}
	r.drainAll()

	// What the phone did is on record where operators read it — and only there.
	reasons := strings.Join(r.list(`SELECT reason FROM phone_deliveries WHERE incident_id = $1 ORDER BY reason`, inc.ID), ",")
	for _, want := range []string{domain.PhoneReasonStormLimited, domain.PhoneReasonIncidentSettled} {
		if !strings.Contains(reasons, want) {
			t.Fatalf("the incident's deliveries %s; want a %s row", reasons, want)
		}
	}
	if acts := r.list(`SELECT action || ' ' || via FROM phone_actions WHERE incident_id = $1 ORDER BY created_at, id`, inc.ID); strings.Join(acts, ",") != "snooze sms,snooze voice,ack sms" {
		t.Fatalf("phone_actions %v; want the two snoozes and the acknowledgement", acts)
	}

	// incident_updates: not one row added, changed or removed by any of it.
	if after := timeline(); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Errorf("incident_updates changed by phone actions:\nbefore %q\nafter  %q", before, after)
	}
	// Nothing was enqueued for an integration by a phone action either, apart from the repeated step.
	enqueued := r.list(`SELECT topic FROM outbox_events ORDER BY created_at, id OFFSET $1`, outboxBefore)
	if strings.Join(enqueued, ",") != domain.TopicEscalationStep {
		t.Errorf("events enqueued while the phone acted: %v; want only the repeated step", enqueued)
	}

	// An operator resolves it, so the history and every surface also show the settled incident.
	if _, err := r.st.AddIncidentUpdateByPrincipal(r.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: "Fixed.", Author: "operator"}, r.actor); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	r.drainAll()

	forbidden := []string{"via=", "snooz", domain.MaskPhone(ada.number), ada.number, strings.TrimPrefix(ada.number, "+"),
		code, ada.name, ada.email}
	public := api.New(r.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).PublicRouter()
	read := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	surfaces := map[string]string{
		"public page":  read("/api/v1/public/status-pages/status"),
		"history":      read("/api/v1/public/status-pages/status/history"),
		"feed rss":     read("/api/v1/public/status-pages/status/feed"),
		"feed atom":    read("/api/v1/public/status-pages/status/feed?format=atom"),
		"feed json":    read("/api/v1/public/status-pages/status/feed?format=json"),
		"updates rows": strings.Join(timeline(), "\n"),
	}
	for name, body := range surfaces {
		if name != "updates rows" && !strings.Contains(body, inc.Title) {
			t.Errorf("%s does not show the incident at all — the check would prove nothing: %s", name, body)
		}
		if l := leaks(body, forbidden); len(l) > 0 {
			t.Errorf("%s carries %q: %s", name, l, body)
		}
	}
	channelHooks, projectHooks := r.hooks.get("/channel"), r.hooks.get("/project")
	if len(channelHooks) == 0 || len(projectHooks) < 2 {
		t.Fatalf("captured webhooks: %d channel, %d project; want the alerts and the incident's open and resolve", len(channelHooks), len(projectHooks))
	}
	for i, body := range append(channelHooks, projectHooks...) {
		if l := leaks(body, forbidden); len(l) > 0 {
			t.Errorf("webhook body %d carries %q: %s", i, l, body)
		}
	}
	for _, payload := range r.list(`SELECT topic || ' ' || payload::text FROM outbox_events ORDER BY created_at, id`) {
		if l := leaks(payload, forbidden); len(l) > 0 {
			t.Errorf("an outbox payload carries %q: %s", l, payload)
		}
	}
}

// §11 (a→b) "Outbox — retries" with inbound ACTIVE (D33, R7, R8): an event whose SMS met
// provider_unreachable is retried on the SAME row, and the second attempt sends the SAME code — the
// text the person receives the second time is the first one's, so a reply to either works.
func TestPhoneDeliveryOnPostgresRetryKeepsTheAckCode(t *testing.T) {
	r := newTLRig(t)
	ada := r.person("ada.retry@example.com", "Ada Retry", "+447700900457")
	m := r.monitor("ledger-api", false, 3, ada.sms)

	r.provider.ScriptSMS(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
	e := r.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	r.deliver(e)
	first := r.rows(e)
	if status, _ := r.status(e); status != "pending" || len(first) != 1 || first[0].reason != domain.PhoneReasonProviderUnreachable {
		t.Fatalf("first attempt: event %s rows %+v; want pending with one provider_unreachable row", status, first)
	}
	var code string
	var open bool
	if err := r.conn.QueryRow(r.ctx, `SELECT COALESCE(ack_code, ''), ack_open FROM phone_deliveries WHERE id = $1`, first[0].id).
		Scan(&code, &open); err != nil {
		t.Fatal(err)
	}
	if !domain.ValidPhoneAckCode(code) || open {
		t.Fatalf("after provider_unreachable the row holds %q open=%v; want a code, closed (R8)", code, open)
	}

	r.deliver(e)
	again := r.rows(e)
	if status, _ := r.status(e); status != "delivered" || len(again) != 1 || again[0].id != first[0].id ||
		again[0].reason != domain.PhoneReasonSent || again[0].attempts != 2 {
		t.Fatalf("second attempt: event %s rows %+v; want the same row sent on its second attempt", status, again)
	}
	var code2 string
	if err := r.conn.QueryRow(r.ctx, `SELECT COALESCE(ack_code, ''), ack_open FROM phone_deliveries WHERE id = $1`, first[0].id).
		Scan(&code2, &open); err != nil {
		t.Fatal(err)
	}
	if code2 != code || !open {
		t.Fatalf("after the retry the row holds %q open=%v; want the first attempt's %q, open", code2, open, code)
	}
	texts := r.smsTexts(ada.number)
	if len(texts) != 2 {
		t.Fatalf("SMS handed to the provider: %d; want two attempts", len(texts))
	}
	for i, text := range texts {
		if got := ackCodeInText.FindStringSubmatch(text); got == nil || got[1] != code {
			t.Errorf("attempt %d sent %q; want it to carry ACK %s", i+1, text, code)
		}
	}
	if texts[0] != texts[1] {
		t.Errorf("the retried SMS differs from the first:\n%q\n%q", texts[0], texts[1])
	}
	// The code is the open one: a reply with it is answered for THIS alert (its monitor has no
	// incident), not as a wrong or unknown code.
	if reply := r.sms(ada.number, "ACK "+code); !strings.Contains(reply, "Nothing to acknowledge: ledger-api") {
		t.Errorf("a reply with the retried code: %s; want it recognised as this alert's", reply)
	}
}

// §5.2 revision 13 / §11 "Code review of the backend": an SMS for an acknowledged incident — a
// repeated DOWN of it — carries no code and no `ACK` suffix (P9), and its row holds none; so a bare
// `ACK` from that number afterwards acts on the one open code of another incident instead of
// answering with a list of two.
func TestPhoneDeliveryOnPostgresNoCodeForAnAcknowledgedIncident(t *testing.T) {
	r := newTLRig(t)
	ada := r.person("ada.settled@example.com", "Ada Settled", "+447700900458")
	open := func(m domain.Monitor) domain.Incident {
		t.Helper()
		inc, err := testdb.OpenAutoIncident(r.ctx, r.conn, r.st, domain.Incident{ProjectID: r.project, MonitorID: m.ID,
			Title: m.Name + " is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, m.Name+" is down", "system")
		if err != nil {
			t.Fatalf("open incident: %v", err)
		}
		return inc
	}
	acked := r.monitor("ledger-api", true, 3, ada.sms)
	ackedInc := open(acked)
	// A reference with ACK inside it, as a random draw can give (iter-0232 item 27): the SMS below
	// carries it, and the absence of the suffix must be read from the suffix, not from the letters.
	if _, err := r.conn.Exec(r.ctx, `UPDATE incidents SET ref = 'MYACKV7N' WHERE id = $1`, ackedInc.ID); err != nil {
		t.Fatalf("set the reference: %v", err)
	}
	if _, err := r.st.AcknowledgeIncidentByPrincipal(r.ctx, ackedInc.ID, ada.id, r.actor); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	other := r.monitor("payments-api", true, 5, ada.sms)
	otherInc := open(other)

	// The other incident's DOWN: an SMS with a code.
	r.deliver(r.enqueue(domain.TopicMonitorTransition, downEvent(other), 0))
	texts := r.smsTexts(ada.number)
	if len(texts) != 1 || ackCodeInText.FindStringSubmatch(texts[0]) == nil {
		t.Fatalf("SMS for the open incident: %q; want one carrying an ACK code", texts)
	}

	// A repeated DOWN of the acknowledged incident: sent, without a code and without the suffix.
	e := r.enqueue(domain.TopicMonitorTransition, downEvent(acked), 0)
	r.deliver(e)
	rows := r.rows(e)
	if len(rows) != 1 || rows[0].reason != domain.PhoneReasonSent || rows[0].incident != ackedInc.ID {
		t.Fatalf("the repeated DOWN's rows %+v; want one sent row on the acknowledged incident", rows)
	}
	if got := r.one(`SELECT (ack_code IS NULL AND NOT ack_open)::text FROM phone_deliveries WHERE id = $1`, rows[0].id); got != "true" {
		t.Fatal("the repeated DOWN's row holds a code")
	}
	texts = r.smsTexts(ada.number)
	if len(texts) != 2 {
		t.Fatalf("SMS handed to the provider: %q; want two", texts)
	}
	// The suffix itself (" ACK <code>" or " ACK or SNOOZE <code>"), as ackCodeInText reads it: the
	// letters ACK alone also occur inside a reference.
	if ackCodeInText.MatchString(texts[1]) {
		t.Fatalf("the SMS for the acknowledged incident = %q; want no ACK suffix", texts[1])
	}

	// A bare ACK: the one open code is the other incident's — acknowledged, no list.
	otherRef, err := r.st.IncidentRef(r.ctx, otherInc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reply := r.sms(ada.number, "ACK"); !strings.Contains(reply, "Acknowledged: incident "+otherRef) {
		t.Fatalf("bare ACK reply: %s; want the other incident acknowledged", reply)
	}
	got, err := r.st.GetIncident(r.ctx, otherInc.ID)
	if err != nil || got.AcknowledgedAt == nil {
		t.Fatalf("the other incident after a bare ACK: %+v %v; want it acknowledged", got, err)
	}
}
