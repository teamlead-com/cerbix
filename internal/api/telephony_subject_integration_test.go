package api_test

// §5.2 revision 12 on PostgreSQL, end to end: the alert SMS rendered and sent by the dispatcher through
// the REAL provider client (its HTTP transport captured), its ACK code answered through the
// TelephonyRouter over the REAL store. A reply names the subject exactly as that SMS named it —
// shortened as it was shortened — and on a `unicode` instance a name that is not ASCII is left out.

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// smsCapture answers every provider request 201 and keeps each SMS's text, in order.
type smsCapture struct {
	mu    sync.Mutex
	texts []string
}

func (c *smsCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	sid := "CA" + strings.Repeat("0e", 16)
	if strings.HasSuffix(r.URL.Path, "/Messages.json") {
		sid = "SM" + strings.Repeat("0e", 16)
		form, err := url.ParseQuery(string(body))
		if err == nil {
			c.mu.Lock()
			c.texts = append(c.texts, form.Get("Body"))
			c.mu.Unlock()
		}
	}
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"sid":"` + sid + `"}`)), Request: r}, nil
}

func (c *smsCapture) last(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.texts) == 0 {
		t.Fatal("no SMS was sent")
	}
	return c.texts[len(c.texts)-1]
}

// subjectRig is newInDB with the instance's SMS encoding and segments set, and a dispatcher that sends
// through the captured provider.
type subjectRig struct {
	*inDB
	cap  *smsCapture
	disp *notify.Dispatcher
}

func newSubjectRig(t *testing.T, encoding string, segments int) *subjectRig {
	t.Helper()
	d := newInDB(t)
	ts := inSettings()
	ts.Storm = domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	ts.SMSEncoding, ts.SMSMaxSegments = encoding, segments
	ts.Normalize()
	if err := d.st.SaveTelephonySettings(d.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatalf("save telephony settings: %v", err)
	}
	c := &smsCapture{}
	svc := telephony.NewService(storeSettings{d.st}, &http.Client{Transport: c}).WithProjects(d.st)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d.h = api.New(d.st, logger, 8).WithMetrics(d.m).WithTelephony(svc).TelephonyRouter()
	d.key = d.routeKey()
	return &subjectRig{inDB: d, cap: c, disp: notify.New(d.st, nil).WithPhone(d.st, svc, nil, logger)}
}

// namedMonitor is an auto-incident monitor named name (any text: its target does not derive from it).
func (r *subjectRig) namedMonitor(name string) string {
	r.t.Helper()
	m := domain.Monitor{RecoveryThreshold: 1, ProjectID: r.project, Name: name, Type: domain.MonitorHTTP,
		Target: "https://m" + r.uuid()[:8] + ".example.com/", IntervalSeconds: 30, Region: "core", Enabled: true, AutoIncident: true}
	out, err := r.st.CreateMonitorWithLinksByPrincipal(r.ctx, m, store.MonitorLinks{}, r.actor)
	if err != nil {
		r.t.Fatalf("monitor: %v", err)
	}
	// In its first outage: the sequence downSMS carries (MonitorSeq 1), D32 revision 14.
	r.exec(`UPDATE monitors SET state_sequence = 1 WHERE id = $1`, out.ID)
	return out.ID
}

// downSMS sends p the monitor's DOWN SMS through the dispatcher and returns its text and code.
func (r *subjectRig) downSMS(p inPerson, monitorID, name, project, ref string) (string, string) {
	r.t.Helper()
	alert := telephony.PhoneAlert{Kind: telephony.KindMonitorDown, SubjectName: name, ProjectName: project,
		IncidentRef: ref, PublicBaseURL: inBase}
	ev := domain.PhoneEventRef{OutboxEventID: r.uuid(), MonitorID: monitorID, MonitorSeq: 1}
	if res, err := r.disp.DeliverPhone(r.ctx, []string{p.sms}, alert, ev); err != nil || res.Delivered != 1 {
		r.t.Fatalf("deliver: %+v %v", res, err)
	}
	text := r.cap.last(r.t)
	i := strings.LastIndex(text, " ")
	code := text[i+1:]
	if !domain.ValidPhoneAckCode(code) {
		r.t.Fatalf("the SMS carries no code: %q", text)
	}
	return text, code
}

func TestRepliesNameTheSubjectAsTheAlertSMSNamedIt(t *testing.T) {
	t.Run("unicode: a name that is not ASCII is left out", func(t *testing.T) {
		r := newSubjectRig(t, domain.TelephonySMSUnicode, 2)
		ada := r.person("ada.subject@example.com", "Ada Subject")
		gate := r.namedMonitor("Платёжный шлюз")
		gateInc, gateRef := r.incident(gate, "")
		text, gateCode := r.downSMS(ada, gate, "Платёжный шлюз", "прод", gateRef)
		if !strings.Contains(text, "DOWN Платёжный шлюз (прод)") {
			t.Fatalf("the alert SMS = %q; want the name as written", text)
		}
		chk := r.namedMonitor("checkout-api")
		_, chkRef := r.incident(chk, "")
		_, chkCode := r.downSMS(ada, chk, "checkout-api", "прод", chkRef)

		// Two codes of two incidents: the list names the ASCII one, and the other by its code alone.
		if got, want := r.send(ada.number, "ACK"), "2 open: ACK "+chkCode+" checkout-api, ACK "+gateCode; got != want {
			t.Fatalf("bare ACK answered %q; want %q", got, want)
		}
		if got, want := r.send(ada.number, "SNOOZE"), "2 open: SNOOZE "+chkCode+" checkout-api, SNOOZE "+gateCode; got != want {
			t.Fatalf("bare SNOOZE answered %q; want %q", got, want)
		}
		// Bo's DOWN of the same incident, reserved while it is still open: an incident acknowledged
		// first issues no code (§5.2 revision 13).
		bo := r.person("bo.subject@example.com", "Bo Subject")
		boRow, boCode := r.down(bo, gate)

		// The act names the reference alone.
		if got, want := r.send(ada.number, "ACK "+gateCode), "Acknowledged: incident "+gateRef+"."; got != want {
			t.Fatalf("ACK answered %q; want %q", got, want)
		}
		if acts := r.actions(gateInc); len(acts) != 1 || !strings.HasPrefix(acts[0], "ack sms 0 ") {
			t.Fatalf("phone actions = %v; want one acknowledgement", acts)
		}
		// The acknowledgement closed Bo's code; it stands here for a code the close did not reach (a
		// reservation that committed after the close, until the leader's catch-up), whose reply is
		// told by the incident's state.
		r.exec(`UPDATE phone_deliveries SET ack_open = true WHERE id = $1`, boRow)

		// A row that recorded no name (it never finished, or it predates the record) falls back to the
		// current name rendered as the instance renders one now: here, as written — so left out too.
		chk2 := r.namedMonitor("Склад")
		_, boCode2 := r.down(bo, chk2)
		if got, want := r.send(bo.number, "ACK"), "2 open: ACK "+boCode2+", ACK "+boCode; got != want {
			t.Fatalf("the fallback list answered %q; want %q", got, want)
		}
		if got, want := r.send(bo.number, "ACK "+boCode2), "Nothing to acknowledge: no open incident."; got != want {
			t.Fatalf("no incident answered %q; want %q", got, want)
		}
		if got, want := r.send(bo.number, "ACK "+boCode), "Already acknowledged by Ada Subject: incident "+gateRef+"."; got != want {
			t.Fatalf("already acknowledged answered %q; want %q", got, want)
		}
	})

	t.Run("transliterate: a shortened name is shortened as the SMS shortened it", func(t *testing.T) {
		r := newSubjectRig(t, domain.TelephonySMSTransliterate, 1)
		ada := r.person("ada.short@example.com", "Ada Short")
		const long = "payments-api-eu-central-1-primary-card-authorisation-gateway"
		mon := r.namedMonitor(long)
		_, ref := r.incident(mon, "")
		text, code := r.downSMS(ada, mon, long, "production-europe-central-cluster-tenant-acme-retail-division-b", ref)
		head, rest, ok := strings.Cut(text, "] DOWN ")
		name, _, ok2 := strings.Cut(rest, " (")
		if !ok || !ok2 || head != "[cerbix" || !strings.HasSuffix(name, "...") || len(name) >= len(long) ||
			!strings.HasPrefix(long, strings.TrimSuffix(name, "...")) {
			t.Fatalf("the alert SMS = %q; want the name shortened", text)
		}
		// A rename after the alert changes nothing: the person holds the SMS that was sent.
		r.exec(`UPDATE monitors SET name = 'renamed-since' WHERE id = $1`, mon)
		if got, want := r.send(ada.number, "ACK "+code), "Acknowledged: incident "+ref+" "+name+"."; got != want {
			t.Fatalf("ACK answered %q; want %q", got, want)
		}

		// A row that recorded no name falls back to the current name as this instance renders one:
		// transliterated, whole.
		bo := r.person("bo.short@example.com", "Bo Short")
		store := r.namedMonitor("Склад")
		_, boCode := r.down(bo, store)
		if got, want := r.send(bo.number, "ACK "+boCode), "Nothing to acknowledge: Sklad has no open incident."; got != want {
			t.Fatalf("the fallback answered %q; want %q", got, want)
		}
	})
}
