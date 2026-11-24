package api_test

// FR-041b P3 and §4.5 on PostgreSQL: across an alert delivered with a retry, a status callback and the
// voice retry, a wrong code, a snooze, a keypress, an acknowledgement, the two replies revision 12
// worded (bad minutes with several codes open; permission gone with no open incident), a help
// reply, a stranger and a regeneration of the route key — no ACK code, no full number and no route key
// reaches a log line (the handler's, the access log's, the dispatcher's), the /metrics exposition or an
// audit target; and no code or number reaches an answer of the operator's reads.
//
// Everything runs over the REAL store, the REAL provider built from the stored settings (its HTTP
// transport scripted) and the REAL metrics registry. No fixture holds a secret-shaped string.

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/logging"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// syncBuffer is a log sink safe for the dispatcher's concurrent channels.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// scriptedTransport answers the provider's API: the next `failSMS` messages 503, everything else 201.
type scriptedTransport struct {
	mu      sync.Mutex
	failSMS int
	sms     int
	calls   int
}

func (s *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	status, sid := http.StatusCreated, "SM"+strings.Repeat("0e", 16)
	if strings.HasSuffix(r.URL.Path, "/Calls.json") {
		s.calls++
		sid = "CA" + strings.Repeat("0e", 16)
	} else {
		s.sms++
		if s.failSMS > 0 {
			s.failSMS--
			status = http.StatusServiceUnavailable
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"sid":"` + sid + `"}`)), Request: r}, nil
}

// TestNoCodeOrNumberInLogsAuditOrMetrics (P3, §4.5, §9): the phone path end to end, every log line
// captured at debug level, the registry exposed, every audit target read.
func TestNoCodeOrNumberInLogsAuditOrMetrics(t *testing.T) {
	d := newInDB(t)
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := metrics.New(buildinfo.Info{}, "all")
	tr := &scriptedTransport{}
	svc := telephony.NewService(storeSettings{d.st}, &http.Client{Transport: tr}).WithProjects(d.st)
	h := api.New(d.st, logger, 8).WithMetrics(reg).WithTelephony(svc).
		WithSettings(settings.New(d.st, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600}, logger))
	d.h, d.app = logging.AccessLog(logger, h.TelephonyRouter()), logging.AccessLog(logger, h.Router())
	dispatcher := notify.New(d.st, nil).WithPhone(d.st, svc, reg, logger)
	oldKey := d.key

	ada := d.person("ada.leak@example.com", "Ada Leak")
	mon := d.monitor("payments-api", true)
	incID, ref := d.incident(mon, "")

	// The ladder's first step to Ada by SMS and by a call, through the dispatcher; the SMS meets a 503
	// on the first attempt and the event is delivered again — the same row, the same code.
	tr.mu.Lock()
	tr.failSMS = 1
	tr.mu.Unlock()
	alert := telephony.PhoneAlert{Kind: telephony.KindEscalationStep, Step: 1, SubjectName: "payments-api",
		ProjectName: "Hidden Project Name", IncidentRef: ref, PublicBaseURL: inBase}
	ev := domain.PhoneEventRef{OutboxEventID: d.uuid(), IncidentID: incID, MonitorID: mon, EscalationStep: 1}
	if _, err := dispatcher.DeliverPhone(d.ctx, []string{ada.sms, ada.voice}, alert, ev); err == nil {
		t.Fatal("the first attempt met a 503 and reported no error: the outbox would not retry it")
	}
	if _, err := dispatcher.DeliverPhone(d.ctx, []string{ada.sms, ada.voice}, alert, ev); err != nil {
		t.Fatalf("the retried attempt: %v", err)
	}
	var smsRow, code, voiceRow string
	if err := d.conn.QueryRow(d.ctx, `SELECT id::text, COALESCE(ack_code, '') FROM phone_deliveries
		WHERE channel_id = $1 AND reason = 'sent' AND attempts = 2`, ada.sms).Scan(&smsRow, &code); err != nil || !domain.ValidPhoneAckCode(code) {
		t.Fatalf("the retried SMS row: %q %q %v", smsRow, code, err)
	}
	if err := d.conn.QueryRow(d.ctx, `SELECT id::text FROM phone_deliveries WHERE channel_id = $1 AND reason = 'sent'`,
		ada.voice).Scan(&voiceRow); err != nil {
		t.Fatalf("the call row: %v", err)
	}

	// The call was not answered: the status callback schedules the retry, and the leader places it.
	if rec := sendInbound(d.h, inReq{route: "/status?d=" + voiceRow, form: url.Values{"CallStatus": {"no-answer"},
		"CallDuration": {"0"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}}, d.key); rec.Code != http.StatusOK {
		t.Fatalf("status callback: %d", rec.Code)
	}
	d.exec(`UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, voiceRow)
	if n, err := dispatcher.RetryDuePhoneCalls(d.ctx); err != nil || n != 1 {
		t.Fatalf("voice retry: %d %v; want one child row", n, err)
	}

	// A wrong code, a snooze, a keypress 2 and the acknowledgement; a help reply and a stranger.
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if got := d.send(ada.number, "ACK "+wrong); !strings.Contains(got, wrong) {
		t.Fatalf("wrong code reply: %q", got)
	}
	if got := d.send(ada.number, "SNOOZE "+code+" 45"); !strings.HasPrefix(got, "Snoozed for 45 minutes") {
		t.Fatalf("snooze reply: %q", got)
	}
	if got := d.press(voiceRow, "2"); !strings.Contains(got, "Snoozed") {
		t.Fatalf("keypress answer: %q", got)
	}
	if got := d.send(ada.number, "ACK "+code); !strings.HasPrefix(got, "Acknowledged") {
		t.Fatalf("acknowledge reply: %q", got)
	}
	if got := d.send(ada.number, "hello"); got == "" {
		t.Fatal("no help reply")
	}
	if got := d.send("+14155559999", "ACK "+code); got != "" {
		t.Fatalf("a stranger was answered: %q", got)
	}

	// Bad minutes with several codes open (§5.2, revision 12): the range and the form, no code named;
	// nothing written.
	// Two monitors with no incident: a DOWN of payments-api, acknowledged above, would carry no code
	// (§5.2 revision 13).
	bo := d.person("bo.leak@example.com", "Bo Leak")
	mon1 := d.monitor("orders-api", false)
	mon2 := d.monitor("checkout-api", false)
	_, boCode1 := d.down(bo, mon1)
	_, boCode2 := d.down(bo, mon2)
	writes := d.totalWrites()
	if got, want := d.send(bo.number, "SNOOZE 240"), "Minutes must be 1-120. Reply SNOOZE <code> <minutes>."; got != want {
		t.Fatalf("several codes and bad minutes answered %q; want %q", got, want)
	}
	// Permission gone with no open incident (§5.2, revision 12): the permitted person's reply, nothing
	// written.
	cy := d.person("cy.leak@example.com", "Cy Leak")
	mon3 := d.monitor("ledger-api", false)
	_, cyCode := d.down(cy, mon3)
	d.exec(`DELETE FROM memberships WHERE user_id = $1 AND project_id = $2`, cy.id, d.project)
	if got, want := d.send(cy.number, "ACK"), "Nothing to acknowledge: ledger-api has no open incident."; got != want {
		t.Fatalf("permission gone, no incident, answered %q; want %q", got, want)
	}
	if w := d.totalWrites(); w != writes {
		t.Fatalf("the two replies wrote: %d → %d", writes, w)
	}

	// The route key regenerated by an administrator; the old key is refused.
	if rec := do(d.app, d.admin, http.MethodPost, "/api/v1/settings/telephony/regenerate-routes", ""); rec.Code != http.StatusOK {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body.String())
	}
	d.key = d.routeKey()
	if rec := sendInbound(d.h, inReq{form: sms(ada.number, "ACK "+code)}, oldKey); rec.Code != http.StatusForbidden {
		t.Fatalf("the old key after regenerate: %d", rec.Code)
	}

	// Everything that must stay inside: every code ever issued, every full number this test gave out
	// (the people's and the ladders' duty numbers, the stranger's), both route keys, the credential.
	codesAndNumbers := d.list(`SELECT DISTINCT ack_code FROM phone_deliveries WHERE ack_code IS NOT NULL`)
	for _, c := range []string{code, boCode1, boCode2, cyCode} {
		if !inList(codesAndNumbers, c) {
			t.Fatalf("code %q is not among the issued codes %v", c, codesAndNumbers)
		}
	}
	numbers := []string{"+14155559999"}
	for i := 1; i <= d.numbers; i++ {
		numbers = append(numbers, fmt.Sprintf("+141555501%02d", 10+i))
	}
	for _, n := range []string{ada.number, bo.number, cy.number} {
		if !inList(numbers, n) {
			t.Fatalf("number %s is not among the numbers given out", n)
		}
	}
	for _, n := range numbers {
		codesAndNumbers = append(codesAndNumbers, n, strings.TrimPrefix(n, "+"))
	}
	forbidden := append([]string{oldKey, d.key, inToken()}, codesAndNumbers...)

	log := logs.String()
	if !strings.Contains(log, "/api/v1/telephony/") || !strings.Contains(log, "/sms") {
		t.Fatalf("the access log captured no inbound request — the check would prove nothing:\n%s", log)
	}
	if !strings.Contains(log, "msg=incident_acknowledged") || !strings.Contains(log, "via=sms") {
		t.Fatalf("the log captured no phone acknowledgement event — the check would prove nothing:\n%s", log)
	}
	if l := leaks(log, forbidden); len(l) > 0 {
		t.Errorf("a log line carries %q:\n%s", l, log)
	}

	var exposition bytes.Buffer
	reg.WritePrometheus(&exposition)
	for _, want := range []string{`cerbix_phone_inbound_total{kind="sms",result="acknowledged"}`, `cerbix_phone_deliveries_total`} {
		if !strings.Contains(exposition.String(), want) {
			t.Fatalf("/metrics lacks %s — the check would prove nothing", want)
		}
	}
	if l := leaks(exposition.String(), forbidden); len(l) > 0 {
		t.Errorf("/metrics carries %q", l)
	}

	targets := d.list(`SELECT action || ' ' || target FROM audit_logs ORDER BY created_at, id`)
	joined := strings.Join(targets, "\n")
	for _, want := range []string{"via=sms", "snoozed 45m · via=sms", "snoozed", "telephony routes · instance"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("audit targets lack %q — the check would prove nothing:\n%s", want, joined)
		}
	}
	if l := leaks(joined, forbidden); len(l) > 0 {
		t.Errorf("an audit target carries %q:\n%s", l, joined)
	}

	// The operator's reads of the same deliveries: masked numbers, `ack` only, never a code.
	for _, path := range []string{"/api/v1/incidents/" + incID + "/phone-activity",
		"/api/v1/notification-channels/" + ada.sms + "/phone-deliveries",
		"/api/v1/notification-channels/" + ada.voice + "/phone-deliveries",
		"/api/v1/notification-channels/" + bo.sms + "/phone-deliveries"} {
		rec := do(d.app, d.admin, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		if l := leaks(rec.Body.String(), codesAndNumbers); len(l) > 0 {
			t.Errorf("GET %s carries %q: %s", path, l, rec.Body.String())
		}
	}
}

func (d *inDB) list(sql string, args ...any) []string {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx, sql, args...)
	if err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func inList(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// leaks names which of the forbidden strings body holds. A six-digit ACK code is matched only as a
// leak would carry it — `ACK <c>`, `SNOOZE <c>`, `"<c>"`, `=<c>`, any code not adjacent to a letter,
// a digit or a preceding `.` — because six digits occur by chance in an RFC 3339 timestamp's
// microsecond fraction (".482193Z") and inside a UUID or a hash. Every other forbidden string
// (numbers, route keys, the token) is matched anywhere.
func leaks(body string, forbidden []string) []string {
	var out []string
	for _, f := range forbidden {
		if f == "" {
			continue
		}
		if domain.ValidPhoneAckCode(f) {
			if codeLeakRE(f).MatchString(body) {
				out = append(out, f)
			}
			continue
		}
		if strings.Contains(body, f) {
			out = append(out, f)
		}
	}
	return out
}

// codeLeakRE matches code c bounded by neither an alphanumeric nor, before it, a `.`.
func codeLeakRE(c string) *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^0-9A-Za-z.])` + regexp.QuoteMeta(c) + `(?:[^0-9A-Za-z]|$)`)
}
