package api_test

// FR-041b §5.1–§5.3, P10, P11 — the TelephonyRouter on the fakes: the security boundary (one 403
// for every refusal, the signed URL rebuilt from the configured base, the body and the rate
// limits) and the SMS grammar's decisions that need no database (lists, guessing, help,
// withdrawn permission). The outcomes the store decides run on PostgreSQL in
// telephony_inbound_integration_test.go.
//
// No fixture holds a secret-shaped string: the auth token, the account SID and the route key are
// built from parts at runtime, and every signature is computed here.

import (
	"bytes"
	"context"
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

const (
	inBase   = "https://cerbix.example.com"
	inNumber = "+14155550101"
	inTwiML  = "text/xml; charset=utf-8"
	inEmpty  = "<Response/>"
)

func inToken() string    { return strings.Repeat("t0", 16) }
func inAccount() string  { return "AC" + strings.Repeat("a1", 16) }
func inRouteKey() string { return "Rk" + strings.Repeat("a1B2", 5) }

// inSettings is an active inbound configuration: Twilio, enabled, its own public base URL.
func inSettings() domain.TelephonySettings {
	return domain.TelephonySettings{Configured: true, Enabled: true, Provider: domain.TelephonyProviderTwilio,
		Twilio:        domain.TelephonyTwilio{AccountSID: inAccount(), AuthToken: inToken(), From: "+15005550006"},
		PublicBaseURL: inBase, VoiceLanguage: "en-US"}
}

// inboundSettings is telephony.SettingsSource with a settable group: the snapshot and the current read
// answer the same value, so a test that changes it changes what CurrentInbound reads.
type inboundSettings struct {
	mu sync.Mutex
	ts domain.TelephonySettings
}

func (s *inboundSettings) Telephony() domain.TelephonySettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ts
}

func (s *inboundSettings) CurrentTelephony(context.Context) (domain.TelephonySettings, error) {
	return s.Telephony(), nil
}

func (s *inboundSettings) set(ts domain.TelephonySettings) {
	s.mu.Lock()
	s.ts = ts
	s.mu.Unlock()
}

// inboundCounter is the handler's Metrics with the inbound counter: every (kind, result) in order.
type inboundCounter struct {
	mu  sync.Mutex
	got []string
}

func (c *inboundCounter) RecordIncidentOpened()                {}
func (c *inboundCounter) RecordStatusPageUnreadableComponent() {}
func (c *inboundCounter) RecordPhoneInbound(kind, result string) {
	c.mu.Lock()
	c.got = append(c.got, kind+"/"+result)
	c.mu.Unlock()
}

func (c *inboundCounter) last() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.got) == 0 {
		return ""
	}
	return c.got[len(c.got)-1]
}

// fakeInbound is the inbound half of the fakeStore: who a number is, the codes open for a person, what a
// delivery acts on, the doors' scripted outcomes, and every read and write the handlers made.
type fakeInbound struct {
	senders map[string]domain.PhoneSender       // number → sender
	codes   map[string][]domain.PhoneOpenCode   // user id → open codes, newest first
	targets map[string]domain.PhoneActionTarget // delivery id → target
	ack     map[string]store.IncidentAckResult  // incident id → outcome (default: acknowledged)
	snooze  map[string]store.IncidentSnoozeResult
	actErr  error // when set, what the acknowledge and snooze doors answer
	reads   []string
	writes  []string
}

func (f *fakeStore) inbound() *fakeInbound {
	if f.inb == nil {
		f.inb = &fakeInbound{senders: map[string]domain.PhoneSender{}, codes: map[string][]domain.PhoneOpenCode{},
			targets: map[string]domain.PhoneActionTarget{}, ack: map[string]store.IncidentAckResult{},
			snooze: map[string]store.IncidentSnoozeResult{}}
	}
	return f.inb
}

func (f *fakeStore) TelephonyRouteByKey(_ context.Context, key string) (domain.TelephonyRoute, error) {
	f.inbound().reads = append(f.inbound().reads, "route")
	if key == "" || key != f.telephonyRouteKey {
		return domain.TelephonyRoute{}, store.ErrNotFound
	}
	return domain.TelephonyRoute{Key: key, Scope: domain.TelephonyRouteScopeInstance}, nil
}

func (f *fakeStore) ListMembershipsForUser(_ context.Context, userID string) ([]domain.Membership, error) {
	var out []domain.Membership
	for _, ms := range f.members {
		for _, m := range ms {
			if m.UserID == userID {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func (f *fakeStore) VerifiedPhoneSender(_ context.Context, number string) (domain.PhoneSender, bool, error) {
	in := f.inbound()
	in.reads = append(in.reads, "sender")
	s, ok := in.senders[number]
	return s, ok, nil
}

func (f *fakeStore) OpenPhoneAckCodes(_ context.Context, sender domain.PhoneSender) ([]domain.PhoneOpenCode, error) {
	in := f.inbound()
	in.reads = append(in.reads, "codes")
	return append([]domain.PhoneOpenCode(nil), in.codes[sender.UserID]...), nil
}

func (f *fakeStore) PhoneActionTarget(_ context.Context, id string) (domain.PhoneActionTarget, error) {
	in := f.inbound()
	in.reads = append(in.reads, "target")
	t, ok := in.targets[id]
	if !ok {
		return domain.PhoneActionTarget{}, store.ErrNotFound
	}
	return t, nil
}

func (f *fakeStore) AcknowledgeIncidentByPrincipalViaPhone(_ context.Context, incidentID, userID string,
	actor store.AuditActor, ref store.PhoneActionRef) (store.IncidentAckResult, error) {
	in := f.inbound()
	in.writes = append(in.writes, "ack|"+incidentID+"|"+userID+"|"+actor.Label+"|"+ref.Via+"|"+ref.DeliveryID)
	if in.actErr != nil {
		return store.IncidentAckResult{}, in.actErr
	}
	if r, ok := in.ack[incidentID]; ok {
		return r, nil
	}
	return store.IncidentAckResult{Outcome: store.IncidentAckAcknowledged}, nil
}

func (f *fakeStore) SnoozeIncidentByPrincipal(_ context.Context, incidentID string, minutes int, actor store.AuditActor,
	ref store.PhoneActionRef) (store.IncidentSnoozeResult, error) {
	in := f.inbound()
	in.writes = append(in.writes, "snooze|"+incidentID+"|"+itoa(minutes)+"|"+actor.Label+"|"+ref.Via+"|"+ref.DeliveryID)
	if in.actErr != nil {
		return store.IncidentSnoozeResult{}, in.actErr
	}
	if r, ok := in.snooze[incidentID]; ok {
		return r, nil
	}
	return store.IncidentSnoozeResult{Outcome: store.IncidentSnoozed, GrantedMinutes: minutes}, nil
}

func (f *fakeStore) RecordPhoneCallback(_ context.Context, id string, route domain.TelephonyRoute, cb domain.PhoneCallback) (domain.PhoneCallbackResult, error) {
	in := f.inbound()
	d := "nil"
	if cb.DurationS != nil {
		d = itoa(*cb.DurationS)
	}
	in.writes = append(in.writes, "callback|"+id+"|"+cb.Status+"|"+cb.ErrorCode+"|"+d)
	t, ok := in.targets[id]
	if ok && !route.Covers(t.ProjectID, t.ProviderScope) {
		ok = false // the store records nothing on a row the route does not cover (FR-041c)
	}
	return domain.PhoneCallbackResult{Found: ok}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// inRig is the TelephonyRouter over the fakes, with a clock the test moves.
type inRig struct {
	t    *testing.T
	fs   *fakeStore
	src  *inboundSettings
	m    *inboundCounter
	logs *bytes.Buffer
	h    http.Handler
	mu   sync.Mutex
	now  time.Time
}

func newInRig(t *testing.T) *inRig {
	t.Helper()
	fs := seededStore()
	fs.telephonyRouteKey = inRouteKey()
	r := &inRig{t: t, fs: fs, src: &inboundSettings{ts: inSettings()}, m: &inboundCounter{}, logs: &bytes.Buffer{},
		now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	r.h = api.New(fs, slog.New(slog.NewTextHandler(r.logs, nil)), 8).WithMetrics(r.m).
		WithTelephony(telephony.NewService(r.src, nil)).
		WithInboundClock(r.clock).TelephonyRouter()
	return r
}

func (r *inRig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *inRig) advance(d time.Duration) {
	r.mu.Lock()
	r.now = r.now.Add(d)
	r.mu.Unlock()
}

// person makes u1 the sender of inNumber, an editor of o1 (project write on p1).
func (r *inRig) person() {
	r.fs.inbound().senders[inNumber] = domain.PhoneSender{UserID: "u1", Hashes: []string{"h-primary"}}
	r.fs.users["u1"] = domain.User{ID: "u1", Email: "ada@example.com", DisplayName: "Ada Park"}
	r.fs.members["o1"] = append(r.fs.members["o1"], domain.Membership{ID: "m-u1", UserID: "u1", OrgID: "o1", Role: domain.RoleEditor})
}

// openCode gives u1 an open code on delivery id about subject (newest last added = newest first).
func (r *inRig) openCode(id, code, subject string, isService bool, age time.Duration) {
	in := r.fs.inbound()
	c := domain.PhoneOpenCode{DeliveryID: id, Code: code, ProjectID: "p1", AlertKind: domain.PhoneAlertMonitorDown,
		MonitorID: "mon1", SubjectName: subject, IsService: isService, CreatedAt: r.now.Add(-age)}
	in.codes["u1"] = append([]domain.PhoneOpenCode{c}, in.codes["u1"]...)
	in.targets[id] = domain.PhoneActionTarget{DeliveryID: id, ProjectID: "p1", OrgID: "o1", UserID: "u1",
		ChannelKind: string(domain.ChannelSMS), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: subject,
		IsService: isService, IncidentID: "inc-" + id, IncidentRef: "X7K2P9QM", UserBound: true, NumberCurrent: true}
}

// inReq is one request to the router; the zero value is a signed /sms with an empty form.
type inReq struct {
	key      string // "" → the route key
	route    string // "/sms", "/voice/gather?d=…", "/status?d=…"
	form     url.Values
	body     *string // a raw body instead of the encoded form
	ct       *string // the Content-Type ("" removes it); nil → the form type
	signURL  string  // the URL the signature is computed over; "" → inBase + path
	signWith string  // the token; "" → inToken()
	noSig    bool
	headers  map[string]string
	remote   string
	host     string
}

func (r *inRig) do(q inReq) *httptest.ResponseRecorder {
	r.t.Helper()
	return sendInbound(r.h, q, inRouteKey())
}

func sendInbound(h http.Handler, q inReq, defaultKey string) *httptest.ResponseRecorder {
	key := q.key
	if key == "" {
		key = defaultKey
	}
	route := q.route
	if route == "" {
		route = "/sms"
	}
	path := "/api/v1/telephony/" + key + route
	body := q.form.Encode()
	if q.body != nil {
		body = *q.body
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	ct := "application/x-www-form-urlencoded"
	if q.ct != nil {
		ct = *q.ct
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if !q.noSig {
		signURL := q.signURL
		if signURL == "" {
			signURL = inBase + path
		}
		tok := q.signWith
		if tok == "" {
			tok = inToken()
		}
		req.Header.Set("X-Twilio-Signature", telephony.TwilioSignature(tok, signURL, q.form))
	}
	for k, v := range q.headers {
		req.Header.Set(k, v)
	}
	if q.remote != "" {
		req.RemoteAddr = q.remote
	}
	if q.host != "" {
		req.Host = q.host
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sms(from, text string) url.Values {
	return url.Values{"From": {from}, "To": {"+15005550006"}, "Body": {text}, "MessageSid": {"SM" + strings.Repeat("0f", 16)}}
}

func strp(s string) *string { return &s }

// smsReply is the text of the reply a response carries, "" for the empty response.
func smsReply(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != inTwiML {
		t.Fatalf("answer = %d %q %s, want 200 TwiML", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	b := rec.Body.String()
	if b == inEmpty {
		return ""
	}
	const open, closing = "<Response><Message>", "</Message></Response>"
	if !strings.HasPrefix(b, open) || !strings.HasSuffix(b, closing) {
		t.Fatalf("not an SMS reply: %s", b)
	}
	var doc struct {
		Message string `xml:"Message"`
	}
	if err := xml.Unmarshal([]byte(b), &doc); err != nil {
		t.Fatalf("not XML: %s: %v", b, err)
	}
	return doc.Message
}

func (r *inRig) reply(text string) string {
	r.t.Helper()
	return smsReply(r.t, r.do(inReq{form: sms(inNumber, text)}))
}

func (r *inRig) writes() []string { return append([]string(nil), r.fs.inbound().writes...) }

// P10: an unknown key, an inactive configuration (disabled, generic_http, no public URL of its own),
// a bad signature, an oversized body and a JSON body get the SAME 403 — status, body, content type —
// and no store call past the route lookup, on all three routes.
func TestInboundRefusalsAreIndistinguishable(t *testing.T) {
	big := "Body=" + strings.Repeat("x", 64<<10)
	jsonCT := "application/json"
	cases := []struct {
		name  string
		setup func(*inRig)
		q     inReq
	}{
		{"unknown key", nil, inReq{key: "Zz" + strings.Repeat("x9Y8", 5)}},
		{"key differing in case", nil, inReq{key: strings.ToLower(inRouteKey())}},
		{"disabled", func(r *inRig) { ts := inSettings(); ts.Enabled = false; r.src.set(ts) }, inReq{}},
		{"generic_http", func(r *inRig) {
			ts := inSettings()
			ts.Provider = domain.TelephonyProviderGenericHTTP
			ts.GenericHTTP = domain.TelephonyGenericHTTP{Method: "POST", URL: "https://sms.example/send",
				ContentType: "application/x-www-form-urlencoded", BodyTemplate: "To={{to}}&Body={{text}}"}
			r.src.set(ts)
		}, inReq{}},
		{"no public URL of its own", func(r *inRig) { ts := inSettings(); ts.PublicBaseURL = ""; r.src.set(ts) }, inReq{}},
		{"no route key at all", func(r *inRig) { r.fs.telephonyRouteKey = "" }, inReq{}},
		{"bad signature", nil, inReq{signWith: strings.Repeat("x1", 16)}},
		{"no signature", nil, inReq{noSig: true}},
		{"signature over another path", nil, inReq{signURL: inBase + "/api/v1/telephony/" + inRouteKey() + "/status"}},
		{"oversized body", nil, inReq{body: &big}},
		{"JSON body", nil, inReq{body: strp(`{"From":"+14155550101","Body":"ACK"}`), ct: &jsonCT}},
	}
	for _, route := range []string{"/sms", "/voice/gather?d=d1", "/status?d=d1"} {
		var first *httptest.ResponseRecorder
		for _, c := range cases {
			r := newInRig(t)
			r.person()
			r.openCode("d1", "482193", "payments-api", false, time.Minute)
			if c.setup != nil {
				c.setup(r)
			}
			q := c.q
			q.route = route
			q.form = sms(inNumber, "ACK")
			q.form.Set("Digits", "1")
			q.form.Set("CallStatus", "no-answer")
			rec := r.do(q)
			if rec.Code != http.StatusForbidden || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
				t.Errorf("%s %s = %d %q %s, want 403 %q %s", route, c.name, rec.Code,
					rec.Header().Get("Content-Type"), rec.Body.String(), inTwiML, inEmpty)
			}
			if first == nil {
				first = rec
			} else if len(rec.Header()) != len(first.Header()) {
				t.Errorf("%s %s: headers %v differ from the first refusal's %v", route, c.name, rec.Header(), first.Header())
			}
			in := r.fs.inbound()
			if len(in.writes) != 0 {
				t.Errorf("%s %s wrote %v", route, c.name, in.writes)
			}
			for _, read := range in.reads {
				if read != "route" {
					t.Errorf("%s %s read %q before verification", route, c.name, read)
				}
			}
			if !strings.HasSuffix(r.m.last(), "/forbidden") {
				t.Errorf("%s %s metric = %q, want forbidden", route, c.name, r.m.last())
			}
			if strings.Contains(r.logs.String(), inRouteKey()) || strings.Contains(r.logs.String(), inToken()) {
				t.Errorf("%s %s logged the route key or the token: %s", route, c.name, r.logs.String())
			}
		}
	}
}

// §5.1, R19: the signed URL is the configured base (trailing slashes trimmed) + the escaped path +
// the query — never Host or X-Forwarded-*. A signature over the URL the headers describe is refused.
func TestInboundSignedURLIgnoresHostAndForwardedHeaders(t *testing.T) {
	r := newInRig(t)
	r.person()
	forwarded := map[string]string{"X-Forwarded-Host": "evil.example.net", "X-Forwarded-Proto": "http",
		"X-Forwarded-Port": "8443", "Forwarded": "host=evil.example.net;proto=http"}
	path := "/api/v1/telephony/" + inRouteKey() + "/sms"

	rec := r.do(inReq{form: sms(inNumber, "hello"), host: "evil.example.net", headers: forwarded})
	if rec.Code != http.StatusOK {
		t.Fatalf("signed over the configured base, hostile Host and X-Forwarded-*: %d %s, want 200", rec.Code, rec.Body.String())
	}
	for _, signed := range []string{"http://evil.example.net" + path, "https://evil.example.net" + path,
		"http://evil.example.net:8443" + path, "http://example.com" + path} {
		rec := r.do(inReq{form: sms(inNumber, "hello"), host: "evil.example.net", headers: forwarded, signURL: signed})
		if rec.Code != http.StatusForbidden {
			t.Errorf("signed over %s (the headers' URL) = %d, want 403", signed, rec.Code)
		}
	}

	// A base stored with trailing slashes signs exactly as the callback URLs are built.
	ts := inSettings()
	ts.PublicBaseURL = inBase + "//"
	r.src.set(ts)
	if rec := r.do(inReq{form: sms(inNumber, "hello")}); rec.Code != http.StatusOK {
		t.Errorf("base with trailing slashes: %d, want 200", rec.Code)
	}
	if rec := r.do(inReq{form: sms(inNumber, "hello"), signURL: inBase + "//" + path}); rec.Code != http.StatusForbidden {
		t.Errorf("signature over the untrimmed base: %d, want 403", rec.Code)
	}

	// A base with a path prefix (a proxy that strips it): the prefix is part of the signed URL.
	ts.PublicBaseURL = inBase + "/cerbix/"
	r.src.set(ts)
	if rec := r.do(inReq{form: sms(inNumber, "hello"), signURL: inBase + "/cerbix" + path}); rec.Code != http.StatusOK {
		t.Errorf("base with a path: %d, want 200", rec.Code)
	}

	// The query is signed as received: d cannot be altered.
	r.src.set(inSettings())
	statusPath := "/api/v1/telephony/" + inRouteKey() + "/status"
	q := inReq{route: "/status?d=d2", form: url.Values{"CallStatus": {"completed"}}, signURL: inBase + statusPath + "?d=d1"}
	if rec := r.do(q); rec.Code != http.StatusForbidden {
		t.Errorf("signature over d=d1 presented with d=d2: %d, want 403", rec.Code)
	}
}

// §5.1 step 1, R18: the body is form-encoded and at most 64 KiB; anything else is the 403.
func TestInboundFormAndSizeLimit(t *testing.T) {
	r := newInRig(t)
	r.person()
	under := url.Values{"From": {inNumber}, "Body": {"hello"}, "Pad": {strings.Repeat("p", 64<<10-200)}}
	if rec := r.do(inReq{form: under}); rec.Code != http.StatusOK {
		t.Errorf("a body under 64 KiB: %d, want 200", rec.Code)
	}
	over := url.Values{"From": {inNumber}, "Body": {"hello"}, "Pad": {strings.Repeat("p", 64<<10)}}
	if rec := r.do(inReq{form: over}); rec.Code != http.StatusForbidden || rec.Body.String() != inEmpty {
		t.Errorf("a body over 64 KiB: %d %s, want the 403", rec.Code, rec.Body.String())
	}
	withCharset := "application/x-www-form-urlencoded; charset=utf-8"
	if rec := r.do(inReq{form: sms(inNumber, "hello"), ct: &withCharset}); rec.Code != http.StatusOK {
		t.Errorf("form type with a charset: %d, want 200", rec.Code)
	}
	for name, ct := range map[string]string{"none": "", "text/plain": "text/plain", "multipart": "multipart/form-data; boundary=x"} {
		ct := ct
		if rec := r.do(inReq{form: sms(inNumber, "hello"), ct: &ct}); rec.Code != http.StatusForbidden {
			t.Errorf("content type %s: %d, want 403", name, rec.Code)
		}
	}
	bad := "From=%zz&Body=x"
	if rec := r.do(inReq{form: url.Values{}, body: &bad}); rec.Code != http.StatusForbidden {
		t.Errorf("an unparseable form: %d, want 403", rec.Code)
	}
	if rec := sendInbound(r.h, inReq{form: sms(inNumber, "x")}, inRouteKey()); rec.Code != http.StatusOK {
		t.Fatalf("control: %d", rec.Code)
	}
	// Only POST: any other method or an unknown route under the prefix is the same 403.
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v1/telephony/"+inRouteKey()+"/sms", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/telephony/"+inRouteKey()+"/voice/answer", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/telephony/"+inRouteKey(), nil),
	} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
			t.Errorf("%s %s = %d %q %s, want the 403", req.Method, req.URL.Path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
}

// §5.1 "Responses", R18: every answer is text/xml TwiML, never JSON.
func TestInboundAnswersAreTwiML(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	r.fs.inbound().targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
		ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
		IncidentID: "inc-c1", IncidentRef: "X7K2P9QM", UserBound: true, NumberCurrent: true, KeysOffered: true, Language: "de-DE"}

	rec := r.do(inReq{form: sms("+14155550199", "ACK")})
	if rec.Code != http.StatusOK || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
		t.Errorf("no reply due: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	rec = r.do(inReq{form: sms(inNumber, "ACK")})
	if got := rec.Body.String(); got != "<Response><Message>Acknowledged: incident X7K2P9QM payments-api.</Message></Response>" {
		t.Errorf("SMS reply = %s", got)
	}
	rec = r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}})
	if got := rec.Body.String(); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != inTwiML ||
		got != `<Response><Say language="de-DE">Acknowledged.</Say></Response>` {
		t.Errorf("keypress answer = %d %s, want the person's language", rec.Code, got)
	}
	rec = r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"delivered"}}})
	if rec.Code != http.StatusOK || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
		t.Errorf("status = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}

// §5.1, R17: requests that FAIL verification are limited per client address (30 a minute); verified
// requests per route key (600 a minute). Both answer 429 with <Response/>. The address limit refuses
// only what fails verification: a provider's shared egress pool that someone else burns (a webhook of
// another account pointed at a made-up key) still gets its genuine callbacks through. Over the budget
// every refusal is the same 429 — unknown key, bad signature, unknown path — as below it every refusal
// is the same 403 (P10).
func TestInboundRateLimits(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	const pool, other = "198.51.100.7:4000", "203.0.113.9:5000"
	for i := 0; i < 30; i++ {
		if rec := r.do(inReq{form: sms(inNumber, "hi"), key: "Zz" + strings.Repeat("x9Y8", 5), remote: pool}); rec.Code != http.StatusForbidden {
			t.Fatalf("failure %d: %d, want 403", i+1, rec.Code)
		}
	}
	refusals := map[string]inReq{
		"unknown key":   {form: sms(inNumber, "hi"), key: "Zz" + strings.Repeat("x9Y8", 5), remote: pool},
		"malformed key": {form: sms(inNumber, "hi"), key: "short", remote: pool},
		"bad signature": {form: sms(inNumber, "hi"), signWith: strings.Repeat("x1", 16), remote: pool},
		"no signature":  {form: sms(inNumber, "hi"), noSig: true, remote: pool},
		"disabled":      {form: sms(inNumber, "hi"), remote: pool}, // the configuration is switched off below
	}
	for _, name := range []string{"unknown key", "malformed key", "bad signature", "no signature", "disabled"} {
		if name == "disabled" {
			ts := inSettings()
			ts.Enabled = false
			r.src.set(ts)
		}
		rec := r.do(refusals[name])
		if rec.Code != http.StatusTooManyRequests || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
			t.Errorf("over budget, %s = %d %q %s, want 429 <Response/>", name, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		if r.m.last() != "sms/rate_limited" {
			t.Errorf("over budget, %s metric = %q, want sms/rate_limited", name, r.m.last())
		}
	}
	r.src.set(inSettings())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/telephony/"+inRouteKey()+"/voice/answer", nil)
	req.RemoteAddr = pool
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Body.String() != inEmpty {
		t.Errorf("over budget, unknown path = %d %s, want 429", rec.Code, rec.Body.String())
	}
	// A genuine request from the same address goes through, on every route.
	if got := smsReply(t, r.do(inReq{form: sms(inNumber, "ACK"), remote: pool})); got != "Acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("over budget, a correctly signed SMS = %q, want it acted on", got)
	}
	if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"delivered"}}, remote: pool}); rec.Code != http.StatusOK {
		t.Errorf("over budget, a correctly signed status = %d, want 200", rec.Code)
	}
	if rec := r.do(inReq{form: sms(inNumber, "hi"), noSig: true, remote: other}); rec.Code != http.StatusForbidden {
		t.Errorf("another address is not limited by the first: %d, want 403", rec.Code)
	}
	r.advance(61 * time.Second)
	if rec := r.do(inReq{form: sms(inNumber, "hi"), noSig: true, remote: pool}); rec.Code != http.StatusForbidden {
		t.Errorf("after a minute the address is under budget again: %d, want 403", rec.Code)
	}

	// Verified requests: 600 a minute per route key, whatever the address.
	r = newInRig(t)
	r.person()
	for i := 0; i < 600; i++ {
		remote := "203.0.113." + itoa(i%200) + ":5000"
		if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"sent"}}, remote: remote}); rec.Code != http.StatusOK {
			t.Fatalf("verified request %d: %d", i+1, rec.Code)
		}
	}
	before := len(r.writes())
	rec = r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"sent"}}, remote: "203.0.113.250:5000"})
	if rec.Code != http.StatusTooManyRequests || rec.Body.String() != inEmpty {
		t.Errorf("the 601st verified request of the minute = %d %s, want 429", rec.Code, rec.Body.String())
	}
	if len(r.writes()) != before {
		t.Error("a rate-limited request wrote")
	}
	if r.m.last() != "status/rate_limited" {
		t.Errorf("metric = %q, want status/rate_limited", r.m.last())
	}
	r.advance(61 * time.Second)
	if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"sent"}}}); rec.Code != http.StatusOK {
		t.Errorf("after a minute: %d", rec.Code)
	}
}

// §5.2, §5.3: ACK or SNOOZE without a code acts only with exactly one code open; with several the reply
// lists at most three, newest first, then "and N more", and nothing is written. A code open twice
// during a rolling key change counts once.
func TestSMSSeveralOpenCodes(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, 3*time.Minute)
	r.openCode("d2", "551020", "checkout", true, 2*time.Minute)
	for text, want := range map[string]string{
		"ACK":       "2 open: ACK 551020 service checkout, ACK 482193 payments-api",
		" ack ":     "2 open: ACK 551020 service checkout, ACK 482193 payments-api",
		"SNOOZE 45": "2 open: SNOOZE 551020 service checkout, SNOOZE 482193 payments-api",
		"snooze":    "2 open: SNOOZE 551020 service checkout, SNOOZE 482193 payments-api",
	} {
		if got := r.reply(text); got != want {
			t.Errorf("%q with two open = %q, want %q", text, got, want)
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("a list reply wrote %v", w)
	}
	if r.m.last() != "sms/several_open" {
		t.Errorf("metric = %q", r.m.last())
	}

	r.openCode("d3", "610447", "search", false, time.Minute)
	r.openCode("d4", "700001", "billing", false, 4*time.Minute)
	r.openCode("d5", "700002", "ledger", false, 5*time.Minute)
	// The fake lists in insertion order; the store's order is newest first, so restore it here.
	in := r.fs.inbound()
	in.codes["u1"] = []domain.PhoneOpenCode{in.codes["u1"][2], in.codes["u1"][3], in.codes["u1"][4], in.codes["u1"][1], in.codes["u1"][0]}
	if got, want := r.reply("ACK"), "5 open: ACK 610447 search, ACK 551020 service checkout, ACK 482193 payments-api and 2 more"; got != want {
		t.Errorf("five open = %q, want %q", got, want)
	}

	// One open — twice, under the old and the new key's hash — acts on it.
	r = newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	dup := r.fs.inbound().codes["u1"][0]
	dup.DeliveryID = "d1-old-key"
	r.fs.inbound().codes["u1"] = append(r.fs.inbound().codes["u1"], dup)
	if got, want := r.reply("ACK"), "Acknowledged: incident X7K2P9QM payments-api."; got != want {
		t.Errorf("one open (listed twice) = %q, want %q", got, want)
	}
	if got := r.reply("SNOOZE"); got != "Snoozed for 30 minutes: incident X7K2P9QM payments-api." {
		t.Errorf("SNOOZE alone = %q", got)
	}
	if got := r.reply("SNOOZE 45"); got != "Snoozed for 45 minutes: incident X7K2P9QM payments-api." {
		t.Errorf("SNOOZE 45 = %q", got)
	}
	want := []string{"ack|inc-d1|u1|ada@example.com|sms|d1", "snooze|inc-d1|30|ada@example.com|sms|d1", "snooze|inc-d1|45|ada@example.com|sms|d1"}
	if got := r.writes(); strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("writes = %v, want %v", got, want)
	}
}

// §5.2, P11: a person whose permission was withdrawn is told only that — no project name — and nothing
// is written.
func TestSMSPermissionWithdrawnNamesNoProject(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.fs.members["o1"] = nil // the membership is gone
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	for text, want := range map[string]string{
		"ACK 482193":       "Not acknowledged: you may no longer acknowledge incident X7K2P9QM payments-api.",
		"ACK":              "Not acknowledged: you may no longer acknowledge incident X7K2P9QM payments-api.",
		"SNOOZE 482193 30": "Not snoozed: you may no longer snooze incident X7K2P9QM payments-api.",
		"SNOOZE":           "Not snoozed: you may no longer snooze incident X7K2P9QM payments-api.",
	} {
		got := r.reply(text)
		if got != want {
			t.Errorf("%q = %q, want %q", text, got, want)
		}
		for _, leak := range []string{"API", "Acme", "p1", "o1"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q names %q: %q", text, leak, got)
			}
		}
		if r.m.last() != "sms/permission_gone" {
			t.Errorf("%q metric = %q", text, r.m.last())
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("a refused reply wrote %v", w)
	}
	// A project-scoped grant on another project is no grant here; one on this project is.
	r.fs.members["o1"] = []domain.Membership{{ID: "m2", UserID: "u1", OrgID: "o1", ProjectID: "p2", Role: domain.RoleEditor}}
	if got := r.reply("ACK"); !strings.HasPrefix(got, "Not acknowledged") {
		t.Errorf("grant on another project: %q", got)
	}
	r.fs.members["o1"] = []domain.Membership{{ID: "m3", UserID: "u1", OrgID: "o1", ProjectID: "p1", Role: domain.RoleViewer}}
	if got := r.reply("ACK"); !strings.HasPrefix(got, "Not acknowledged") {
		t.Errorf("a viewer: %q", got)
	}
	r.fs.members["o1"] = []domain.Membership{{ID: "m4", UserID: "u1", OrgID: "o1", ProjectID: "p1", Role: domain.RoleEditor}}
	if got := r.reply("ACK"); got != "Acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("an editor of the project: %q", got)
	}
}

// §5.2 "Guessing": ten wrong codes from one number in 10 minutes, and its ACK and SNOOZE are ignored for
// 10 minutes — with a metric, and nothing else; other text still gets help.
func TestSMSTenWrongCodes(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	for i := 0; i < 9; i++ {
		if got, want := r.reply("ACK 100000"), "ACK 100000: no open alert has this code."; got != want {
			t.Fatalf("wrong code %d = %q, want %q", i+1, got, want)
		}
		if r.m.last() != "sms/wrong_code" {
			t.Fatalf("metric = %q", r.m.last())
		}
		r.advance(time.Second)
	}
	if got, want := r.reply("SNOOZE 100001 30"), "SNOOZE 100001: no open alert has this code."; got != want {
		t.Fatalf("10th wrong code = %q, want %q", got, want)
	}
	if r.m.last() != "sms/guess_limit_reached" {
		t.Errorf("10th metric = %q", r.m.last())
	}
	for _, text := range []string{"ACK 482193", "ACK", "SNOOZE 482193 30", "snooze"} {
		if got := r.reply(text); got != "" {
			t.Errorf("locked, %q answered %q", text, got)
		}
		if r.m.last() != "sms/guessing_locked" {
			t.Errorf("locked metric = %q", r.m.last())
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("a locked number wrote %v", w)
	}
	if got := r.reply("hello"); got != telephony.ReplyHelp() {
		t.Errorf("other text while locked = %q, want help", got)
	}
	r.advance(10 * time.Minute)
	if got := r.reply("ACK 482193"); got != "Acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("after 10 minutes = %q", got)
	}
	// Wrong codes spread over more than 10 minutes never lock.
	r = newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	for i := 0; i < 15; i++ {
		r.reply("ACK 100000")
		r.advance(70 * time.Second)
	}
	if got := r.reply("ACK 482193"); got != "Acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("slow guesses locked the number: %q", got)
	}
}

// §5.2: anything unrecognised — malformed commands included — gets one help reply per number per 10
// minutes; within that the answer is empty.
func TestSMSHelpOncePerTenMinutes(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	if got := r.reply("hello"); got != telephony.ReplyHelp() {
		t.Fatalf("first unrecognised = %q", got)
	}
	if r.m.last() != "sms/help" {
		t.Errorf("metric = %q", r.m.last())
	}
	for _, text := range []string{"thanks", "ACK 12345", "ACK 482193 extra", "SNOOZE 482193 45 more", "", "STOP?"} {
		if got := r.reply(text); got != "" {
			t.Errorf("within 10 minutes %q answered %q", text, got)
		}
		if r.m.last() != "sms/help_suppressed" {
			t.Errorf("%q metric = %q", text, r.m.last())
		}
	}
	for _, text := range []string{"ACK 12345", "ACK 482193 extra", "ok"} {
		r.advance(10*time.Minute + time.Second)
		if got := r.reply(text); got != telephony.ReplyHelp() {
			t.Errorf("after 10 minutes %q = %q, want help", text, got)
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("help wrote %v", w)
	}
	// The limit is per number: another person's number gets its own.
	r.fs.inbound().senders["+14155550102"] = domain.PhoneSender{UserID: "u2", Hashes: []string{"h-other"}}
	if got := smsReply(t, r.do(inReq{form: sms("+14155550102", "what")})); got != telephony.ReplyHelp() {
		t.Errorf("another number = %q, want help", got)
	}
}

// actsOn points u1's open code on delivery id at incident (open or resolved), in the code's list
// entry and in the target the act re-reads, as the store resolves both by one rule.
func (r *inRig) actsOn(id, incident string, open bool) {
	in := r.fs.inbound()
	for i := range in.codes["u1"] {
		if in.codes["u1"][i].DeliveryID == id {
			in.codes["u1"][i].ActsOnIncidentID, in.codes["u1"][i].ActsOnIncidentOpen = incident, open
		}
	}
	t := in.targets[id]
	t.IncidentID = incident
	in.targets[id] = t
}

// §5.2 (revision 12): minutes out of range with several codes open state the range and the form of
// the command and name no code; the code is judged before the minutes — one that is not open is a
// wrong code and counts towards the guessing limit, whatever the minutes say. One code open: the
// example names it; none: the "no open alert" reply. Nothing is written.
func TestSMSBadMinutesWithSeveralCodes(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, 2*time.Minute)
	r.openCode("d2", "551020", "checkout", true, time.Minute)
	const noCode = "Minutes must be 1-120. Reply SNOOZE <code> <minutes>."
	for _, text := range []string{"SNOOZE 240", "SNOOZE 0", "snooze abc", "SNOOZE 482193 abc", "SNOOZE 551020 121"} {
		got := r.reply(text)
		if got != noCode {
			t.Errorf("%q with two open = %q, want %q", text, got, noCode)
		}
		for _, code := range []string{"482193", "551020"} {
			if strings.Contains(got, code) {
				t.Errorf("%q names the code %s: %q", text, code, got)
			}
		}
		if r.m.last() != "sms/minutes_invalid" {
			t.Errorf("%q metric = %q", text, r.m.last())
		}
	}
	// Several codes of ONE incident: still the sentence — the bad-minutes rule names no code.
	r.actsOn("d1", "inc-1", true)
	r.actsOn("d2", "inc-1", true)
	if got := r.reply("SNOOZE 240"); got != noCode {
		t.Errorf("two codes of one incident, bad minutes = %q, want %q", got, noCode)
	}

	// A wrong code with bad minutes is a wrong code: its reply, and it counts — nine of them and a
	// tenth plain wrong code reach the limit.
	for i := 0; i < 9; i++ {
		if got, want := r.reply("SNOOZE 100000 abc"), "SNOOZE 100000: no open alert has this code."; got != want {
			t.Fatalf("wrong code with bad minutes %d = %q, want %q", i+1, got, want)
		}
		if r.m.last() != "sms/wrong_code" {
			t.Fatalf("wrong code with bad minutes %d metric = %q", i+1, r.m.last())
		}
	}
	if got, want := r.reply("SNOOZE 100001 30"), "SNOOZE 100001: no open alert has this code."; got != want {
		t.Fatalf("10th wrong code = %q, want %q", got, want)
	}
	if r.m.last() != "sms/guess_limit_reached" {
		t.Errorf("10th metric = %q, want the guessing limit reached", r.m.last())
	}
	if got := r.reply("SNOOZE 482193 30"); got != "" || r.m.last() != "sms/guessing_locked" {
		t.Errorf("locked: %q %q", got, r.m.last())
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("bad minutes wrote %v", w)
	}

	// One code open: a wrong code with bad minutes is a wrong code too (and the guess limit reached
	// on the tenth), the right one or none gets the example naming it.
	r = newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	if got, want := r.reply("SNOOZE 100000 240"), "SNOOZE 100000: no open alert has this code."; got != want || r.m.last() != "sms/wrong_code" {
		t.Errorf("one open, wrong code with bad minutes = %q (%s), want %q", got, r.m.last(), want)
	}
	for _, text := range []string{"SNOOZE 240", "SNOOZE 482193 0"} {
		if got, want := r.reply(text), "SNOOZE takes 1 to 120 minutes, e.g. SNOOZE 482193 45"; got != want {
			t.Errorf("one open, %q = %q, want %q", text, got, want)
		}
	}
	// None open: the "no open alert" reply, code or not, and no guess counted.
	r = newInRig(t)
	r.person()
	for i := 0; i < 12; i++ {
		if got := r.reply("SNOOZE 100000 abc"); got != "No open alert for this number." {
			t.Fatalf("none open = %q", got)
		}
	}
	if r.m.last() != "sms/no_open_code" {
		t.Errorf("none open metric = %q", r.m.last())
	}
}

// §5.2 (revision 12): a person whose permission was withdrawn, replying about an alert that has no
// open incident, gets the reply a person with the permission gets — nothing to acknowledge or to
// snooze, the subject alone, no project name — and nothing is written. A keypress follows the same
// rule with the spoken sentences.
func TestSMSPermissionWithdrawnAndNoIncident(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	r.actsOn("d1", "", false)
	permitted := map[string]string{}
	texts := []string{"ACK 482193", "ACK", "SNOOZE 482193 30", "SNOOZE"}
	for _, text := range texts {
		permitted[text] = r.reply(text)
	}
	r.fs.members["o1"] = nil // the membership is gone
	for text, want := range map[string]string{
		"ACK 482193":       "Nothing to acknowledge: payments-api has no open incident.",
		"ACK":              "Nothing to acknowledge: payments-api has no open incident.",
		"SNOOZE 482193 30": "Nothing to snooze: payments-api has no open incident.",
		"SNOOZE":           "Nothing to snooze: payments-api has no open incident.",
	} {
		got := r.reply(text)
		if got != want || got != permitted[text] {
			t.Errorf("%q without the permission = %q, want %q (the permitted reply %q)", text, got, want, permitted[text])
		}
		for _, leak := range []string{"API", "Acme", "p1", "o1"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q names %q: %q", text, leak, got)
			}
		}
		if r.m.last() != "sms/no_incident" {
			t.Errorf("%q metric = %q, want sms/no_incident", text, r.m.last())
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("wrote %v", w)
	}

	r.fs.inbound().targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
		ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
		UserBound: true, NumberCurrent: true, KeysOffered: true}
	for digits, want := range map[string]string{"1": telephony.VoiceNothingToAck, "2": telephony.VoiceNothingToSnooze} {
		rec := r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {digits}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}})
		if got := rec.Body.String(); got != `<Response><Say language="en-US">`+want+`</Say></Response>` {
			t.Errorf("key %s without the permission, no incident = %s, want %q", digits, got, want)
		}
		if r.m.last() != "gather/no_incident" {
			t.Errorf("key %s metric = %q", digits, r.m.last())
		}
	}
	if w := r.writes(); len(w) != 0 {
		t.Errorf("a keypress wrote %v", w)
	}
}

// §5.2, §5.3 (revision 12): a bare ACK, SNOOZE or SNOOZE 45 acts when every open code points at one
// open incident — on the newest delivery; codes of two incidents, or one pointing at none or at a
// resolved incident, are listed and nothing is written.
func TestSMSBareCommandOnCodesOfOneIncident(t *testing.T) {
	setup := func() *inRig {
		r := newInRig(t)
		r.person()
		r.openCode("d1", "482193", "payments-api", false, 3*time.Minute)
		r.openCode("d2", "551020", "payments-api", false, 2*time.Minute)
		r.openCode("d3", "610447", "payments-api", false, time.Minute) // the newest
		for _, id := range []string{"d1", "d2", "d3"} {
			r.actsOn(id, "inc-1", true)
		}
		return r
	}
	for text, want := range map[string]struct{ reply, write string }{
		"ACK":       {"Acknowledged: incident X7K2P9QM payments-api.", "ack|inc-1|u1|ada@example.com|sms|d3"},
		"SNOOZE":    {"Snoozed for 30 minutes: incident X7K2P9QM payments-api.", "snooze|inc-1|30|ada@example.com|sms|d3"},
		"SNOOZE 45": {"Snoozed for 45 minutes: incident X7K2P9QM payments-api.", "snooze|inc-1|45|ada@example.com|sms|d3"},
	} {
		r := setup()
		if got := r.reply(text); got != want.reply {
			t.Errorf("%q with three codes of one incident = %q, want %q", text, got, want.reply)
		}
		if got := r.writes(); len(got) != 1 || got[0] != want.write {
			t.Errorf("%q writes = %v, want [%s]", text, got, want.write)
		}
	}
	// Not one open incident: listed, nothing written.
	for name, change := range map[string]func(*inRig){
		"two incidents":      func(r *inRig) { r.actsOn("d2", "inc-2", true) },
		"one points at none": func(r *inRig) { r.actsOn("d1", "", false) },
		"a resolved incident": func(r *inRig) {
			r.actsOn("d1", "inc-1", false)
			r.actsOn("d2", "inc-1", false)
			r.actsOn("d3", "inc-1", false)
		},
	} {
		r := setup()
		change(r)
		for _, text := range []string{"ACK", "SNOOZE", "SNOOZE 45"} {
			verb := strings.Fields(text)[0]
			want := "3 open: " + verb + " 610447 payments-api, " + verb + " 551020 payments-api, " + verb + " 482193 payments-api"
			if got := r.reply(text); got != want {
				t.Errorf("%s, %q = %q, want %q", name, text, got, want)
			}
			if r.m.last() != "sms/several_open" {
				t.Errorf("%s, %q metric = %q", name, text, r.m.last())
			}
		}
		if w := r.writes(); len(w) != 0 {
			t.Errorf("%s: a list reply wrote %v", name, w)
		}
	}
}
