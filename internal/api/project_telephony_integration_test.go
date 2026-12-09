package api_test

// FR-041c §6.5, §5.1, §5.2, §9 (c rows) on PostgreSQL: the project telephony API, a channel's code and
// the inbound routes over the REAL store and the REAL providers telephony.Service builds — the
// instance's group, and a project's own block through WithProjects — with an HTTP transport that
// answers every outbound request itself and records the account each went through. Each test runs in
// a database of its own (newInDB). No fixture holds a secret-shaped string: the accounts are "AC" and
// one repeated pair of hex digits.

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

func blkToken() string   { return strings.Repeat("b0", 16) }
func blkAccount() string { return "AC" + strings.Repeat("b1", 16) }

// acctRequest is one outbound provider request: the account in its path, the resource, the form.
type acctRequest struct {
	account, resource string
	form              url.Values
}

type acctTransport struct {
	mu   sync.Mutex
	reqs []acctRequest
}

func (rt *acctTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	form, _ := url.ParseQuery(string(body))
	parts := strings.Split(r.URL.Path, "/")
	req := acctRequest{resource: parts[len(parts)-1], form: form}
	for i, p := range parts {
		if p == "Accounts" && i+1 < len(parts) {
			req.account = parts[i+1]
		}
	}
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, req)
	rt.mu.Unlock()
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"sid":"SM` + strings.Repeat("0f", 16) + `"}`)), Request: r}, nil
}

func (rt *acctTransport) take() []acctRequest {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := rt.reqs
	rt.reqs = nil
	return out
}

type ptDB struct {
	*inDB
	out *acctTransport
}

// newPTDB is newInDB — the instance's Twilio group with inbound active under its key — with the
// handlers rebuilt over a telephony service that reads the projects' blocks and sends through the
// recording transport.
func newPTDB(t *testing.T) *ptDB {
	t.Helper()
	d := &ptDB{inDB: newInDB(t), out: &acctTransport{}}
	svc := telephony.NewService(storeSettings{d.st}, &http.Client{Transport: d.out}).WithProjects(d.st)
	handler := api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithMetrics(d.m).WithTelephony(svc)
	d.h, d.app = handler.TelephonyRouter(), handler.Router()
	return d
}

func (d *ptDB) path() string { return "/api/v1/projects/" + d.project + "/telephony" }

// putBlock saves the project's block through the API as the global admin; extra JSON is spliced in.
func (d *ptDB) putBlock(enabled bool, extra string) ptReadJSON {
	d.t.Helper()
	body := `{"enabled":` + map[bool]string{true: "true", false: "false"}[enabled] +
		`,"provider":"twilio","twilio":{"account_sid":"` + blkAccount() + `","auth_token":"` + blkToken() +
		`","from":"+15005550007"},"voice_language":"de-DE","confirm_unroutable":true`
	if extra != "" {
		body += "," + extra
	}
	rec := do(d.app, d.admin, http.MethodPut, d.path(), body+"}")
	if rec.Code != http.StatusOK {
		d.t.Fatalf("PUT block = %d %s", rec.Code, rec.Body.String())
	}
	return decodePT(d.t, rec.Body.String())
}

// projectKey is the project's route key, read from the block's inbound URLs as its admin reads them.
func (d *ptDB) projectKey() string {
	d.t.Helper()
	in, err := d.st.ProjectTelephonyInbound(d.ctx, d.project)
	if err != nil || in.SMSURL == nil {
		d.t.Fatalf("project inbound: %+v %v", in, err)
	}
	return strings.TrimSuffix(strings.TrimPrefix(*in.SMSURL, inBase+"/api/v1/telephony/"), "/sms")
}

// reserveCode reserves and finishes a user-bound DOWN SMS to p about monitorID through the project's
// effective configuration now, and returns the row and its code.
func (d *ptDB) reserveCode(p inPerson, monitorID string) (string, string) {
	d.t.Helper()
	eff, err := d.st.ProjectTelephonyEffective(d.ctx, d.project)
	if err != nil {
		d.t.Fatal(err)
	}
	r, err := d.st.ReservePhoneDelivery(d.ctx, domain.PhoneReserveInput{ProjectID: d.project, ChannelID: p.sms,
		OutboxEventID: d.uuid(), Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertMonitorDown, MonitorID: monitorID,
		MonitorSeq: 1, UserID: p.id, Number: p.number, AckEligible: true, Provider: eff.Used()})
	if err != nil || r.Status != domain.PhoneReservationProceed || r.AckCode == "" {
		d.t.Fatalf("reserve: %+v %v", r, err)
	}
	if err := d.st.FinishPhoneDelivery(d.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		d.t.Fatal(err)
	}
	return r.ID, r.AckCode
}

// reply sends an SMS from `from` on key, signed with token; it returns the answer.
func (d *ptDB) reply(key, token, from, text string) (int, string) {
	d.t.Helper()
	rec := sendInbound(d.h, inReq{form: sms(from, text), signWith: token}, key)
	return rec.Code, rec.Body.String()
}

func (d *ptDB) acknowledged(incidentID string) bool {
	d.t.Helper()
	return d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_at IS NOT NULL`, incidentID) == 1
}

// §6.5, §9: the project's block through the API — saved and read back with its own route key, its quota
// keys (absent keeps, null clears, 0 refused), its test SMS through its own account to the caller's
// verified number, its route key regenerated (the old one a 403), its removal — every write audited
// with the project's name, never a key or a secret.
func TestProjectTelephonyAPIOnPostgres(t *testing.T) {
	d := newPTDB(t)
	var projName string
	if err := d.conn.QueryRow(d.ctx, `SELECT name FROM projects WHERE id = $1`, d.project).Scan(&projName); err != nil {
		t.Fatal(err)
	}

	// No block yet: no test SMS of the project's own, no key to regenerate.
	assertReason(t, "test SMS without a block", do(d.app, d.admin, http.MethodPost, d.path()+"/test-sms", ""),
		http.StatusConflict, "telephony_not_configured")
	assertReason(t, "regenerate without a block", do(d.app, d.admin, http.MethodPost, d.path()+"/regenerate-routes", ""),
		http.StatusConflict, "telephony_not_configured")

	v := d.putBlock(true, `"quota_sms_segments":10`)
	if v.Own == nil || !v.Effective.OwnBlock || !v.Effective.Enabled || !v.Effective.CanCall ||
		v.Own.Inbound.State != domain.TelephonyInboundActive || v.Own.QuotaSMSSegments == nil || *v.Own.QuotaSMSSegments != 10 {
		t.Fatalf("saved block read = %+v / %+v", v.Own, v.Effective)
	}
	key := d.projectKey()
	if key == d.key || !strings.Contains(*v.Own.Inbound.SMSURL, "/api/v1/telephony/"+key+"/sms") {
		t.Fatalf("the block's inbound URL %q; want its own key, not the instance's", *v.Own.Inbound.SMSURL)
	}
	if v := d.putBlock(true, ""); v.Own.QuotaSMSSegments == nil || *v.Own.QuotaSMSSegments != 10 {
		t.Fatalf("a write without the quota key dropped it: %+v", v.Own)
	}
	if v := d.putBlock(true, `"quota_sms_segments":null`); v.Own.QuotaSMSSegments != nil {
		t.Fatalf("null did not clear the limit: %v", *v.Own.QuotaSMSSegments)
	}
	if rec := do(d.app, d.admin, http.MethodPut, d.path(), `{"enabled":true,"provider":"twilio","quota_call_minutes":0}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("a 0 limit = %d %s", rec.Code, rec.Body.String())
	}

	// The test SMS goes through the block's account to the caller's own verified number.
	assertReason(t, "test SMS without a verified number", do(d.app, d.admin, http.MethodPost, d.path()+"/test-sms", ""),
		http.StatusConflict, "no_verified_number")
	mine := d.nextNumber()
	d.verify(d.admin.UserID, mine)
	rec := do(d.app, d.admin, http.MethodPost, d.path()+"/test-sms", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"sent"`) {
		t.Fatalf("test SMS = %d %s", rec.Code, rec.Body.String())
	}
	if reqs := d.out.take(); len(reqs) != 1 || reqs[0].account != blkAccount() || reqs[0].form.Get("To") != mine ||
		reqs[0].form.Get("From") != "+15005550007" || reqs[0].form.Get("Body") != telephony.TestMessageText {
		t.Fatalf("test SMS requests = %+v; want one through the block's account to the caller", reqs)
	}
	if n := d.count(`SELECT count(*)::int FROM phone_deliveries`); n != 0 {
		t.Fatalf("the test SMS wrote %d delivery rows", n)
	}

	// Regenerate: a new key, the old one selects nothing (P10's 403).
	rec = do(d.app, d.admin, http.MethodPost, d.path()+"/regenerate-routes", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), key) {
		t.Fatalf("regenerate = %d %s", rec.Code, rec.Body.String())
	}
	if code, _ := d.reply(key, blkToken(), mine, "ACK"); code != http.StatusForbidden {
		t.Fatalf("the old project key = %d, want 403", code)
	}
	newKey := d.projectKey()
	if code, _ := d.reply(newKey, blkToken(), mine, "ACK"); code != http.StatusOK {
		t.Fatalf("the new project key signed by the block = %d", code)
	}

	// The master switch (PLAN L7): with the instance off the project's test SMS is refused.
	inst := inSettings()
	inst.Enabled = false
	if err := d.st.SaveTelephonySettings(d.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	assertReason(t, "test SMS under the instance's switch off", do(d.app, d.admin, http.MethodPost, d.path()+"/test-sms", ""),
		http.StatusConflict, "telephony_disabled")
	if reqs := d.out.take(); len(reqs) != 0 {
		t.Fatalf("a refused test SMS made %d requests", len(reqs))
	}

	if rec := do(d.app, d.admin, http.MethodDelete, d.path(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	if code, _ := d.reply(newKey, blkToken(), mine, "ACK"); code != http.StatusForbidden {
		t.Fatalf("the removed block's key = %d, want 403", code)
	}
	if rec := do(d.app, d.admin, http.MethodDelete, d.path(), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE without a block = %d", rec.Code)
	}

	var got []string
	rows, err := d.conn.Query(d.ctx, `SELECT action || ' | ' || target || ' | ' || COALESCE(org_id::text, '') FROM audit_logs
		 WHERE action LIKE 'project.telephony.%' ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	var org string
	if err := d.conn.QueryRow(d.ctx, `SELECT org_id::text FROM projects WHERE id = $1`, d.project).Scan(&org); err != nil {
		t.Fatal(err)
	}
	upd := "project.telephony.update | telephony · project " + projName + " | " + org
	want := []string{upd, upd, upd, "project.telephony.routes.regenerate | telephony routes · project " + projName + " | " + org,
		"project.telephony.delete | telephony · project " + projName + " | " + org}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range got {
		if strings.Contains(s, key) || strings.Contains(s, newKey) || strings.Contains(s, blkToken()) {
			t.Fatalf("an audit row carries a key or a secret: %s", s)
		}
	}
}

// §6.5: a fixed number's code goes through the project's EFFECTIVE configuration — its block's account,
// spoken in its block's voice_language — and is refused under the master switch (PLAN L7) and under
// the block's own switch, in the project's words; a person's own number stays the instance's.
func TestChannelCodeThroughTheProjectsBlockOnPostgres(t *testing.T) {
	d := newPTDB(t)
	d.putBlock(true, "")
	duty, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: domain.ChannelVoice,
		Name: "duty", Recipient: domain.PhoneRecipientNumber}, "+15550100077", d.actor)
	if err != nil {
		t.Fatal(err)
	}
	send := "/api/v1/notification-channels/" + duty.ID + "/verify/send"
	if rec := do(d.app, d.admin, http.MethodPost, send, `{"via":"voice"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("send = %d %s", rec.Code, rec.Body.String())
	}
	reqs := d.out.take()
	if len(reqs) != 1 || reqs[0].account != blkAccount() || reqs[0].resource != "Calls.json" ||
		reqs[0].form.Get("To") != "+15550100077" || !strings.Contains(reqs[0].form.Get("Twiml"), `language="de-DE"`) {
		t.Fatalf("the channel's code = %+v; want one call through the block's account, in de-DE", reqs)
	}
	m := spokenDigits.FindStringSubmatch(reqs[0].form.Get("Twiml"))
	if m == nil {
		t.Fatalf("no spoken code: %s", reqs[0].form.Get("Twiml"))
	}
	rec := do(d.app, d.admin, http.MethodPost, "/api/v1/notification-channels/"+duty.ID+"/verify", `{"code":"`+strings.Join(m[1:], "")+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify the spoken code = %d %s", rec.Code, rec.Body.String())
	}

	// A person's own number is verified through the instance's provider (§6.5).
	pat := d.user("pat@example.com", "Pat")
	if rec := do(d.app, authz.Principal{UserID: pat}, http.MethodPut, mePhonePath, `{"number":"+15550100078"}`); rec.Code != http.StatusOK {
		t.Fatalf("own number = %d %s", rec.Code, rec.Body.String())
	}
	if reqs := d.out.take(); len(reqs) != 1 || reqs[0].account != inAccount() {
		t.Fatalf("a person's own code = %+v; want the instance's account", reqs)
	}

	// The block switched off: refused in the project's words, nothing sent.
	other, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: domain.ChannelSMS,
		Name: "duty 2", Recipient: domain.PhoneRecipientNumber}, "+15550100079", d.actor)
	if err != nil {
		t.Fatal(err)
	}
	send = "/api/v1/notification-channels/" + other.ID + "/verify/send"
	d.putBlock(false, "")
	rec = do(d.app, d.admin, http.MethodPost, send, "")
	assertReason(t, "block off", rec, http.StatusConflict, "telephony_disabled")
	if !strings.Contains(rec.Body.String(), "for this project") {
		t.Fatalf("block off answers %s; want the project's words", rec.Body.String())
	}
	// The instance off, the block on: the master switch refuses, in the instance's words.
	d.putBlock(true, "")
	inst := inSettings()
	inst.Enabled = false
	if err := d.st.SaveTelephonySettings(d.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	rec = do(d.app, d.admin, http.MethodPost, send, "")
	assertReason(t, "instance off", rec, http.StatusConflict, "telephony_disabled")
	if strings.Contains(rec.Body.String(), "for this project") {
		t.Fatalf("instance off answers %s; the instance's switch is not the project's", rec.Body.String())
	}
	if reqs := d.out.take(); len(reqs) != 0 {
		t.Fatalf("refused codes made requests: %+v", reqs)
	}
	if n := d.count(`SELECT count(*)::int FROM phone_verifications WHERE subject_id = $1`, other.ID); n != 0 {
		t.Fatalf("refused codes stored %d codes", n)
	}
}

// §5.1, §5.2, P10, PLAN L1: a project's key is verified with its block's credentials and answers only
// the codes issued through its block; the instance's key keeps answering the instance's codes — those
// the project got before it had a block included; a status callback is recorded only on the key of the
// row's account; a block switched off makes its key the same 403 as an unknown one.
func TestInboundOnAProjectsKeyOnPostgres(t *testing.T) {
	d := newPTDB(t)
	p := d.person("ann@example.com", "Ann")
	m1, m2 := d.monitor("alpha", false), d.monitor("beta", false)
	inc1, _ := d.incident(m1, "")
	inc2, _ := d.incident(m2, "")

	instRow, instCode := d.reserveCode(p, m1) // issued through the instance's account
	d.putBlock(true, "")
	key := d.projectKey()
	blkRow, blkCode := d.reserveCode(p, m2) // issued through the block
	if n := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND provider_scope = 'project'`, blkRow); n != 1 {
		t.Fatal("the block's row is not the project's account's")
	}

	// The project's key, signed by the instance's token: the same 403 as anything unverified.
	if code, _ := d.reply(key, inToken(), p.number, "ACK "+blkCode); code != http.StatusForbidden {
		t.Fatalf("project key, instance signature = %d", code)
	}
	// The instance's key does not answer the block's code, nor the block's key the instance's code.
	if code, body := d.reply(d.key, inToken(), p.number, "ACK "+blkCode); code != http.StatusOK || d.acknowledged(inc2) {
		t.Fatalf("the block's code on the instance's key = %d %s (acknowledged %v)", code, body, d.acknowledged(inc2))
	}
	if code, body := d.reply(key, blkToken(), p.number, "ACK "+instCode); code != http.StatusOK || d.acknowledged(inc1) {
		t.Fatalf("the instance's code on the block's key = %d %s", code, body)
	}
	// Each on its own key.
	if code, body := d.reply(key, blkToken(), p.number, "ACK "+blkCode); code != http.StatusOK ||
		!strings.Contains(body, "Acknowledged") || !d.acknowledged(inc2) {
		t.Fatalf("the block's code on its key = %d %s", code, body)
	}
	if code, body := d.reply(d.key, inToken(), p.number, "ACK "+instCode); code != http.StatusOK ||
		!strings.Contains(body, "Acknowledged") || !d.acknowledged(inc1) {
		t.Fatalf("the instance's earlier code on the instance's key = %d %s", code, body)
	}

	// Status callbacks: recorded on the key of the row's account only.
	status := func(key, token, id string) int {
		rec := sendInbound(d.h, inReq{route: "/status?d=" + id, signWith: token,
			form: url.Values{"MessageStatus": {"delivered"}, "MessageSid": {"SM" + strings.Repeat("0f", 16)}}}, key)
		return rec.Code
	}
	cb := func(id string) string {
		var s *string
		if err := d.conn.QueryRow(d.ctx, `SELECT callback_status FROM phone_deliveries WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s == nil {
			return ""
		}
		return *s
	}
	if code := status(d.key, inToken(), blkRow); code != http.StatusOK || cb(blkRow) != "" {
		t.Fatalf("the block's row's callback on the instance's key = %d, status %q", code, cb(blkRow))
	}
	if code := status(key, blkToken(), instRow); code != http.StatusOK || cb(instRow) != "" {
		t.Fatalf("the instance's row's callback on the block's key = %d, status %q", code, cb(instRow))
	}
	if code := status(key, blkToken(), blkRow); code != http.StatusOK || cb(blkRow) != "delivered" {
		t.Fatalf("the block's row's callback on its key = %d, status %q", code, cb(blkRow))
	}

	// The block switched off: its key selects nothing (P10).
	d.putBlock(false, "")
	if code, _ := d.reply(key, blkToken(), p.number, "ACK"); code != http.StatusForbidden {
		t.Fatalf("a disabled block's key = %d, want 403", code)
	}
	// The instance's switch off: the block's key selects nothing either (the master switch).
	d.putBlock(true, "")
	inst := inSettings()
	inst.Enabled = false
	if err := d.st.SaveTelephonySettings(d.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	if code, _ := d.reply(key, blkToken(), p.number, "ACK"); code != http.StatusForbidden {
		t.Fatalf("a block's key under the instance's switch off = %d, want 403", code)
	}
}
