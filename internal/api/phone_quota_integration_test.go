package api_test

// FR-041c §6.1, §9, O3, O4, L10 on PostgreSQL: what the API counts and refuses in the monthly quotas —
// a person's code in the instance's scope (a spoken one as a call minute), a fixed-number channel's in
// its project's and the instance's, the test messages in theirs, a reply to an inbound SMS in its route
// key's scope — each refused with the server's sentence (409 quota_exceeded) and given back when the
// provider rejects it; a reply that does not fit is not sent while the act it confirms stands; and the
// two usage reads.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// rejectingTransport answers every provider request 201, or 400 with a provider code while reject is
// set, and counts the requests.
type rejectingTransport struct {
	reject atomic.Bool
	n      atomic.Int32
	// onSend, when set, runs inside the provider call — a client that goes away meanwhile.
	onSend atomic.Pointer[func()]
}

func (rt *rejectingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.ReadAll(r.Body)
	_ = r.Body.Close()
	rt.n.Add(1)
	if f := rt.onSend.Load(); f != nil {
		(*f)()
		return nil, context.Canceled
	}
	if rt.reject.Load() {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"code":21211}`)), Request: r}, nil
	}
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"sid":"SM` + strings.Repeat("0e", 16) + `"}`)), Request: r}, nil
}

// quotaMetrics records cerbix_phone_quota_events_total as "scope|kind|event".
type quotaMetrics struct {
	inboundCounter
	mu    sync.Mutex
	quota []string
}

func (m *quotaMetrics) RecordPhoneQuotaEvent(scope, kind, event string) {
	m.mu.Lock()
	m.quota = append(m.quota, scope+"|"+kind+"|"+event)
	m.mu.Unlock()
}

func (m *quotaMetrics) events() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.quota, ",")
}

type quotaAPI struct {
	*voiceCodeDB
	tr *rejectingTransport
	m  *quotaMetrics
}

func newQuotaAPI(t *testing.T) *quotaAPI {
	t.Helper()
	d := &quotaAPI{voiceCodeDB: newVoiceCodeDB(t), tr: &rejectingTransport{}, m: &quotaMetrics{}}
	svc := telephony.NewService(storeSettings{d.st}, &http.Client{Transport: d.tr}).WithProjects(d.st)
	d.h = api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithMetrics(d.m).WithTelephony(svc).Router()
	return d
}

// limits saves the instance's four limits on the stored group.
func (d *quotaAPI) limits(sms, minutes, projectSMS, projectMinutes *int) {
	d.t.Helper()
	ts, err := d.st.GetTelephonySettings(d.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	ts.QuotaSMSSegments, ts.QuotaCallMinutes, ts.ProjectQuotaSMSSegments, ts.ProjectQuotaCallMinutes = sms, minutes, projectSMS, projectMinutes
	if err := d.st.SaveTelephonySettings(d.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		d.t.Fatal(err)
	}
}

// used is this month's counter of a scope ("" for the instance).
func (d *quotaAPI) used(project, kind string) int {
	d.t.Helper()
	scope, id := "project", project
	if project == "" {
		scope, id = "instance", domain.PhoneQuotaInstanceScopeID
	}
	return d.count(`SELECT COALESCE(sum(used), 0)::int FROM phone_quota_usage WHERE scope_kind = $1 AND scope_id = $2
		   AND month = date_trunc('month', now() AT TIME ZONE 'UTC')::date AND kind = $3`, scope, id, kind)
}

func (d *quotaAPI) preset(project, kind string, used int) {
	d.t.Helper()
	scope, id := "project", project
	if project == "" {
		scope, id = "instance", domain.PhoneQuotaInstanceScopeID
	}
	if _, err := d.conn.Exec(d.ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		VALUES ($1, $2, date_trunc('month', now() AT TIME ZONE 'UTC')::date, $3, $4)
		ON CONFLICT (scope_kind, scope_id, month, kind) DO UPDATE SET used = EXCLUDED.used`, scope, id, kind, used); err != nil {
		d.t.Fatal(err)
	}
}

// months are this month's and the next's names and the reset's words, by the database's clock.
func (d *quotaAPI) months() (this, next string) {
	d.t.Helper()
	var m time.Time
	if err := d.conn.QueryRow(d.ctx, `SELECT date_trunc('month', now() AT TIME ZONE 'UTC')::date`).Scan(&m); err != nil {
		d.t.Fatal(err)
	}
	m = time.Date(m.Year(), m.Month(), 1, 0, 0, 0, 0, time.UTC)
	return m.Month().String(), "1 " + m.AddDate(0, 1, 0).Month().String() + ", 00:00 UTC"
}

func errorSentence(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	return e.Error
}

func qptr(v int) *int { return &v }

// §6.1, mock 2v: a person's code counts in the instance's SMS segments — a spoken one as a call
// minute — and on a spent quota is refused with the server's sentence, nothing stored and nothing sent;
// a code the provider rejects gives its unit back (L10).
func TestQuotaPersonsCodesOnPostgres(t *testing.T) {
	d := newQuotaAPI(t)
	_, reset := d.months()
	ann := d.person("ann@example.com")
	d.send(ann, http.MethodPut, mePhonePath, `{"number":"+905321116869"}`, http.StatusOK)
	if got := d.used("", domain.PhoneQuotaSMSSegments); got != 1 {
		t.Fatalf("a person's code: instance SMS %d, want 1", got)
	}
	d.send(ann, http.MethodPost, meVerifySendPath, `{"via":"voice"}`, http.StatusNoContent)
	if got := d.used("", domain.PhoneQuotaCallMinutes); got != 1 {
		t.Fatalf("a spoken code: instance minutes %d, want 1", got)
	}

	// Rejected by the provider: given back.
	d.tr.reject.Store(true)
	rec := do(d.h, ann, http.MethodPost, meVerifySendPath, ``)
	d.tr.reject.Store(false)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("a rejected code = %d %s", rec.Code, rec.Body.String())
	}
	if got := d.used("", domain.PhoneQuotaSMSSegments); got != 1 {
		t.Fatalf("a rejected code kept its unit: %d", got)
	}

	// Spent: refused with the sentence, nothing sent, nothing stored.
	d.limits(qptr(1), qptr(1), nil, nil)
	bob := d.person("bob@example.com")
	before, codes := d.tr.n.Load(), d.count(`SELECT count(*)::int FROM phone_verifications`)
	rec = do(d.h, bob, http.MethodPut, mePhonePath, `{"number":"+905321117000"}`)
	assertReason(t, "a code on a spent SMS quota", rec, http.StatusConflict, "quota_exceeded")
	if got, want := errorSentence(t, rec.Body.String()), "this instance's monthly SMS limit is reached. Codes can be texted again from "+
		reset+", or once an administrator raises the limit."; got != want {
		t.Fatalf("sentence = %q, want %q", got, want)
	}
	if d.tr.n.Load() != before || d.count(`SELECT count(*)::int FROM phone_verifications`) != codes ||
		d.count(`SELECT count(*)::int FROM user_phones WHERE user_id = $1`, bob.UserID) != 0 {
		t.Fatal("a refused code was sent or stored")
	}
	cid := d.person("cid@example.com") // ann's hour is spent: a person of their own
	rec = do(d.h, cid, http.MethodPut, mePhonePath, `{"number":"+905321117001","via":"voice"}`)
	assertReason(t, "a spoken code on spent minutes", rec, http.StatusConflict, "quota_exceeded")
	if got, want := errorSentence(t, rec.Body.String()), "this instance's monthly call-minute limit is reached. Codes can be spoken again from "+
		reset+", or once an administrator raises the limit."; got != want {
		t.Fatalf("sentence = %q, want %q", got, want)
	}
	if got := d.m.events(); got != "instance|sms|exceeded,instance|voice|exceeded" {
		t.Fatalf("quota metrics = %q", got)
	}
}

// §6.1, O3, mock 3q: a fixed-number channel's code of a project on the instance's provider counts in
// the project's scope and the instance's; the project's spent quota refuses it with the project's
// figures, the instance's without any.
func TestQuotaChannelCodeCountsInBothScopesOnPostgres(t *testing.T) {
	d := newQuotaAPI(t)
	this, reset := d.months()
	org, err := d.st.CreateOrganization(d.ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := d.st.CreateProject(d.ctx, org.ID, "prod", "Prod")
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelSMS,
		Name: "NOC duty phone", Recipient: domain.PhoneRecipientNumber, Enabled: true}, "+447700900199",
		storeActor(d.admin))
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/notification-channels/" + ch.ID + "/verify/send"
	d.send(d.admin, http.MethodPost, path, ``, http.StatusNoContent)
	if p, i := d.used(proj.ID, domain.PhoneQuotaSMSSegments), d.used("", domain.PhoneQuotaSMSSegments); p != 1 || i != 1 {
		t.Fatalf("a channel code: project %d, instance %d; want 1 and 1", p, i)
	}

	d.limits(nil, nil, qptr(200), nil)
	d.preset(proj.ID, domain.PhoneQuotaSMSSegments, 200)
	rec := do(d.h, d.admin, http.MethodPost, path, ``)
	assertReason(t, "the project's spent quota", rec, http.StatusConflict, "quota_exceeded")
	if got, want := errorSentence(t, rec.Body.String()), "this project's SMS limit for "+this+" is reached (200 of 200 segments). It resets on "+
		reset+"."; got != want {
		t.Fatalf("sentence = %q, want %q", got, want)
	}

	d.limits(qptr(1000), nil, qptr(1000), nil)
	d.preset("", domain.PhoneQuotaSMSSegments, 1000)
	rec = do(d.h, d.admin, http.MethodPost, path, ``)
	assertReason(t, "the instance's spent quota", rec, http.StatusConflict, "quota_exceeded")
	if got := errorSentence(t, rec.Body.String()); strings.Contains(got, "1,000") || !strings.HasPrefix(got, "this instance's monthly SMS limit is reached") {
		t.Fatalf("the instance's refusal of a channel code = %q: no figure of the instance's", got)
	}
	if p := d.used(proj.ID, domain.PhoneQuotaSMSSegments); p != 200 {
		t.Fatalf("the project's reservation was not given back: %d", p)
	}
}

// §6.1, mock 1w and 10i: the instance's test SMS counts in the instance's SMS quota and a project's
// own in the project's only; spent, each is refused with its figures; rejected, it gives its unit back.
func TestQuotaTestSMSOnPostgres(t *testing.T) {
	d := newQuotaAPI(t)
	this, reset := d.months()
	d.verifyOwn(d.admin.UserID, "+905321119999")
	const instPath = "/api/v1/settings/telephony/test-sms"
	d.send(d.admin, http.MethodPost, instPath, ``, http.StatusOK)
	if got := d.used("", domain.PhoneQuotaSMSSegments); got != 1 {
		t.Fatalf("the instance's test SMS: %d", got)
	}
	d.tr.reject.Store(true)
	d.send(d.admin, http.MethodPost, instPath, ``, http.StatusOK) // 200: the answer says rejected
	d.tr.reject.Store(false)
	if got := d.used("", domain.PhoneQuotaSMSSegments); got != 1 {
		t.Fatalf("a rejected test SMS kept its unit: %d", got)
	}
	d.limits(qptr(1000), nil, nil, nil)
	d.preset("", domain.PhoneQuotaSMSSegments, 1000)
	rec := do(d.h, d.admin, http.MethodPost, instPath, ``)
	assertReason(t, "the instance's test SMS on a spent quota", rec, http.StatusConflict, "quota_exceeded")
	if got, want := errorSentence(t, rec.Body.String()), "this instance's SMS limit for "+this+" is reached (1,000 of 1,000 segments). It resets on "+
		reset+"."; got != want {
		t.Fatalf("sentence = %q, want %q", got, want)
	}

	// A project's own test SMS: the project only — the instance's spent quota does not stop it.
	org, err := d.st.CreateOrganization(d.ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := d.st.CreateProject(d.ctx, org.ID, "edge", "Edge")
	if err != nil {
		t.Fatal(err)
	}
	blk := domain.ProjectTelephony{Enabled: true, Provider: domain.TelephonyProviderTwilio, QuotaSMSSegments: qptr(500),
		Twilio: domain.TelephonyTwilio{AccountSID: "AC" + strings.Repeat("c1", 16), AuthToken: "tok", From: "+15005550007"}}
	blk.Normalize()
	if err := d.st.SaveProjectTelephony(d.ctx, proj.ID, blk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, storeActor(d.admin)); err != nil {
		t.Fatal(err)
	}
	projPath := "/api/v1/projects/" + proj.ID + "/telephony/test-sms"
	d.send(d.admin, http.MethodPost, projPath, ``, http.StatusOK)
	if p, i := d.used(proj.ID, domain.PhoneQuotaSMSSegments), d.used("", domain.PhoneQuotaSMSSegments); p != 1 || i != 1000 {
		t.Fatalf("a project's test SMS: project %d, instance %d", p, i)
	}
	d.preset(proj.ID, domain.PhoneQuotaSMSSegments, 500)
	rec = do(d.h, d.admin, http.MethodPost, projPath, ``)
	assertReason(t, "a project's test SMS on its spent quota", rec, http.StatusConflict, "quota_exceeded")
	if got, want := errorSentence(t, rec.Body.String()), "this project's SMS limit for "+this+" is reached (500 of 500 segments). It resets on "+
		reset+"."; got != want {
		t.Fatalf("sentence = %q, want %q", got, want)
	}
}

// §6.1 "A spent quota refuses more than alerts": a reply to an inbound SMS counts in its route key's
// scope; on a spent quota it is not sent — the empty response — and the acknowledgement it would have
// confirmed is made all the same.
func TestQuotaReplyNotSentWhileTheAckIsMadeOnPostgres(t *testing.T) {
	d := newInDB(t)
	m := &quotaMetrics{}
	handler := api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithMetrics(m).
		WithTelephony(telephony.NewService(storeSettings{d.st}, nil))
	d.h = handler.TelephonyRouter()
	count := func() int {
		return d.count(`SELECT COALESCE(sum(used), 0)::int FROM phone_quota_usage WHERE scope_kind = 'instance'
			   AND month = date_trunc('month', now() AT TIME ZONE 'UTC')::date AND kind = 'sms_segments'`)
	}

	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	_, ref := d.incident(mon, "")
	_, code := d.down(ada, mon)
	base := count()
	if got := d.send(ada.number, "HELLO"); got == "" {
		t.Fatal("the help reply was not sent")
	}
	if got := count(); got != base+1 {
		t.Fatalf("a reply's segment: %d, want %d", got, base+1)
	}

	d.exec(`UPDATE instance_settings SET telephony = telephony || '{"quota_sms_segments": 1}'::jsonb WHERE id = true`)
	d.exec(`UPDATE phone_quota_usage SET used = 1 WHERE scope_kind = 'instance' AND kind = 'sms_segments'`)
	inc := d.count(`SELECT count(*)::int FROM incidents WHERE ref = $1 AND acknowledged_at IS NULL`, ref)
	if inc != 1 {
		t.Fatal("the incident is already acknowledged")
	}
	if got := d.send(ada.number, "ACK "+code); got != "" {
		t.Fatalf("a reply on a spent quota was sent: %q", got)
	}
	if d.count(`SELECT count(*)::int FROM incidents WHERE ref = $1 AND acknowledged_at IS NOT NULL`, ref) != 1 {
		t.Fatal("the acknowledgement was not made")
	}
	if got := m.events(); got != "instance|sms|exceeded" {
		t.Fatalf("quota metrics = %q", got)
	}
}

// §6.1 "The read-out", §9, PLAN L6: the instance's usage (global admin) with the projects on their own
// account, and a project's (project:read) against its limit — the instance's per-project one, or its
// block's.
func TestQuotaUsageReadsOnPostgres(t *testing.T) {
	d := newQuotaAPI(t)
	org, err := d.st.CreateOrganization(d.ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.st.CreateProject(d.ctx, org.ID, "prod", "Prod")
	if err != nil {
		t.Fatal(err)
	}
	own, err := d.st.CreateProject(d.ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatal(err)
	}
	blk := domain.ProjectTelephony{Enabled: true, Provider: domain.TelephonyProviderTwilio, QuotaSMSSegments: qptr(500),
		QuotaCallMinutes: qptr(60), Twilio: domain.TelephonyTwilio{AccountSID: "AC" + strings.Repeat("c1", 16), AuthToken: "tok", From: "+15005550007"}}
	blk.Normalize()
	if err := d.st.SaveProjectTelephony(d.ctx, own.ID, blk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, storeActor(d.admin)); err != nil {
		t.Fatal(err)
	}
	d.limits(qptr(1000), nil, qptr(200), nil)
	d.preset("", domain.PhoneQuotaSMSSegments, 830)
	d.preset(plain.ID, domain.PhoneQuotaSMSSegments, 172)
	d.preset(own.ID, domain.PhoneQuotaCallMinutes, 63)
	if _, err := d.conn.Exec(d.ctx, `UPDATE phone_quota_usage SET warned = 80 WHERE scope_kind = 'instance' AND kind = 'sms_segments'`); err != nil {
		t.Fatal(err)
	}

	var m time.Time
	if err := d.conn.QueryRow(d.ctx, `SELECT date_trunc('month', now() AT TIME ZONE 'UTC')::date`).Scan(&m); err != nil {
		t.Fatal(err)
	}
	month := m.Format("2006-01")
	resets := time.Date(m.Year(), m.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	rec := do(d.h, d.admin, http.MethodGet, "/api/v1/settings/telephony/usage", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("instance usage = %d %s", rec.Code, rec.Body.String())
	}
	want := `{"month":"` + month + `","resets_at":"` + resets + `",` +
		`"sms_segments":{"used":830,"limit":1000,"warned":80},"call_minutes":{"used":0,"limit":null,"warned":null},` +
		`"own_provider_projects":[{"project":"Payments","slug":"payments",` +
		`"sms_segments":{"used":0,"limit":500,"warned":null},"call_minutes":{"used":63,"limit":60,"warned":null}}]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("instance usage =\n%s\nwant\n%s", got, want)
	}
	viewer := d.person("viewer@example.com")
	if rec := do(d.h, viewer, http.MethodGet, "/api/v1/settings/telephony/usage", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("a non-admin read the instance's usage: %d", rec.Code)
	}

	if _, err := d.st.CreateProjectMembership(d.ctx, plain.ID, viewer.UserID, domain.RoleViewer, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	viewer.Memberships = []domain.Membership{{UserID: viewer.UserID, OrgID: org.ID, ProjectID: plain.ID, Role: domain.RoleViewer}}
	rec = do(d.h, viewer, http.MethodGet, "/api/v1/projects/"+plain.ID+"/telephony/usage", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("project usage = %d %s", rec.Code, rec.Body.String())
	}
	want = `{"month":"` + month + `","resets_at":"` + resets + `",` +
		`"sms_segments":{"used":172,"limit":200,"warned":null},"call_minutes":{"used":0,"limit":null,"warned":null}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("project usage =\n%s\nwant\n%s", got, want)
	}
	if rec := do(d.h, viewer, http.MethodGet, "/api/v1/projects/"+own.ID+"/telephony/usage", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a project the reader cannot see: %d", rec.Code)
	}
}

func storeActor(p authz.Principal) store.AuditActor {
	return store.AuditActor{ActorUserID: p.UserID, Label: "ga@example.com"}
}

// verifyOwn stores and verifies the person's own number.
func (d *quotaAPI) verifyOwn(userID, number string) {
	d.t.Helper()
	_, code, err := d.st.SetUserPhone(d.ctx, userID, number, fixtureAuditActor)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.st.VerifyUserPhone(d.ctx, userID, code, fixtureAuditActor); err != nil {
		d.t.Fatal(err)
	}
}

// §6.1: a reply that arrives on a project's own route key counts in that project's quota, not the
// instance's; on the project's spent quota it is not sent, and the acknowledgement is made.
func TestQuotaReplyOnAProjectsKeyCountsInTheProjectOnPostgres(t *testing.T) {
	d := newPTDB(t)
	p := d.person("ann@example.com", "Ann")
	m1, m2 := d.monitor("alpha", false), d.monitor("beta", false)
	inc1, _ := d.incident(m1, "")
	inc2, _ := d.incident(m2, "")
	d.putBlock(true, "")
	key := d.projectKey()
	_, code1 := d.reserveCode(p, m1)
	_, code2 := d.reserveCode(p, m2)
	sum := func(scope string) int {
		return d.count(`SELECT COALESCE(sum(used), 0)::int FROM phone_quota_usage WHERE scope_kind = $1 AND kind = 'sms_segments'
			   AND month = date_trunc('month', now() AT TIME ZONE 'UTC')::date`, scope)
	}
	proj, inst := sum("project"), sum("instance")
	if status, body := d.reply(key, blkToken(), p.number, "ACK "+code1); status != http.StatusOK || !strings.Contains(body, "<Message>") {
		t.Fatalf("the reply on the project's key = %d %s", status, body)
	}
	if sum("project") != proj+1 || sum("instance") != inst {
		t.Fatalf("a reply on the project's key: project %d → %d, instance %d → %d", proj, sum("project"), inst, sum("instance"))
	}
	if !d.acknowledged(inc1) {
		t.Fatal("the first incident is not acknowledged")
	}
	d.exec(`UPDATE project_telephony SET telephony = telephony || '{"quota_sms_segments": 1}'::jsonb WHERE project_id = $1`, d.project)
	d.exec(`UPDATE phone_quota_usage SET used = 1 WHERE scope_kind = 'project' AND kind = 'sms_segments'`)
	if status, body := d.reply(key, blkToken(), p.number, "ACK "+code2); status != http.StatusOK || body != inEmpty {
		t.Fatalf("a reply on the project's spent quota = %d %s; want the empty response", status, body)
	}
	if !d.acknowledged(inc2) {
		t.Fatal("the acknowledgement was not made on a spent quota")
	}
}

// T6 review, minor 2: a client that goes away while the provider is called does not keep the unit — the
// give-back of a send that did not go is made on a context of its own.
func TestQuotaGivenBackWhenTheClientLeavesDuringTheSendOnPostgres(t *testing.T) {
	d := newQuotaAPI(t)
	d.verifyOwn(d.admin.UserID, "+905321119998")
	before := d.used("", domain.PhoneQuotaSMSSegments)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leave := func() { cancel() }
	d.tr.onSend.Store(&leave)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/telephony/test-sms", nil)
	req = req.WithContext(auth.WithPrincipal(ctx, d.admin))
	d.h.ServeHTTP(httptest.NewRecorder(), req)
	d.tr.onSend.Store(nil)
	if d.tr.n.Load() == 0 {
		t.Fatal("the provider was not called; the case proves nothing")
	}
	if got := d.used("", domain.PhoneQuotaSMSSegments); got != before {
		t.Fatalf("instance SMS after a send the client left: %d, want %d (given back)", got, before)
	}
}
