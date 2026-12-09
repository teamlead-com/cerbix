package outbox

// FR-048 / NFR-041, invariant I16 (docs/specs/func-incident-order-per-target.md §5): what an incident
// whose earlier events are all delivered produces, frozen as a golden BEFORE the feature changes
// anything. Every later change must leave these bytes as they are; a difference is a violation to fix
// in the code, never in the golden. `go test ./internal/outbox -run TestIncidentDeliveriesMatchTheGoldenOfBeforeFR048
// -update-fr048` rewrites the golden and exists for the capture on the unmodified tree only.
//
// The rig is the real thing end to end: the real store on a database of its own (newPhoneDB), the real
// worker, the real incident fan-out with webhook.Dispatcher and subscribe.Notifier, httptest receivers
// for the webhooks and a recording mailer. An incident's five events (opened, an update, an impact rise
// below critical, a rise to critical, resolved) are enqueued ONE AT A TIME, each only after the one
// before it was delivered, so the claim rule about earlier events is not what the run exercises: every
// claim finds exactly one due row and nothing undelivered before it. The incident has two project
// webhooks, one organisation-wide webhook and three confirmed subscribers.
//
// What the golden holds, per event: the claims the worker made (attempts and lease span), every request
// each webhook received in arrival order (method, path, Content-Type, X-Cerbix-Event, body, and whether
// X-Cerbix-Signature is the HMAC of that very body under the webhook's secret), the mails sent to the
// subscribers (compared as a SET: sorted by address) and the row's final status, attempts and
// last_error. Then one case per other topic that goes through the same worker here — monitor_transition
// and service_alert — with the claim, the final status, attempts and last_error and the requests its
// channels received, and finally that nothing is left to claim.
//
// Normalised, and only because it differs from run to run:
//   - the project's UUID, in the request bodies, becomes "<project>" (the database is created anew by
//     every run); the webhook signature is a function of that body, so it is not recorded as bytes but
//     checked against webhook.Sign over the body as it was received and recorded as "valid";
//   - webhook UUIDs and event UUIDs become names ("project-a", "event-1"…): the receivers' paths and
//     the claims are named by the test, never by the generated ids;
//   - nothing else. The timestamps in the payloads are fixed by the test, so they are compared as they
//     are; the lease span is database time between two values written by one statement, exact.
//
// Storage mode does not reach any of these bytes, so the golden holds in hypertable and
// declarative-partition mode alike.

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/incidentfanout"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

var updateFR048 = flag.Bool("update-fr048", false,
	"rewrite testdata/fr048_incident_deliveries.golden.json and testdata/fr048_incident_retry.golden.json (the capture on the tree before FR-048 only)")

const fr048GoldenPath = "testdata/fr048_incident_deliveries.golden.json"

// fr048Claim is one claim the worker made: the row it took, its attempt count and its lease.
type fr048Claim struct {
	Event        string `json:"event"`
	Attempts     int    `json:"attempts"`
	LeaseSeconds int    `json:"lease_seconds"`
}

// fr048Tap is outbox.Store: the real store, with every claim noted.
type fr048Tap struct {
	*store.Store
	mu     sync.Mutex
	claims []domain.OutboxEvent
}

func (t *fr048Tap) ClaimDueOutbox(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	evs, err := t.Store.ClaimDueOutbox(ctx, limit)
	t.mu.Lock()
	t.claims = append(t.claims, evs...)
	t.mu.Unlock()
	return evs, err
}

func (t *fr048Tap) take() []domain.OutboxEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.claims
	t.claims = nil
	return out
}

type fr048Request struct {
	Webhook     string `json:"webhook"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Event       string `json:"x_cerbix_event"`
	Signature   string `json:"x_cerbix_signature"`
	Body        string `json:"body"`
}

type fr048Mail struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

type fr048Case struct {
	Event    string         `json:"event"`
	Topic    string         `json:"topic"`
	Claims   []fr048Claim   `json:"claims"`
	Requests []fr048Request `json:"requests,omitempty"`
	Mails    []fr048Mail    `json:"mails,omitempty"`
	Hits     map[string]int `json:"channel_requests,omitempty"`
	Status   string         `json:"status"`
	Attempts int            `json:"attempts"`
	LastErr  string         `json:"last_error"`
}

type fr048Golden struct {
	Incident   []fr048Case `json:"incident_events"`
	OtherTopic []fr048Case `json:"other_topics"`
	Unclaimed  int         `json:"claimable_after_everything"`
}

// fr048Mailer is subscribe.Sender and records every mail.
type fr048Mailer struct {
	mu    sync.Mutex
	mails []fr048Mail
}

func (m *fr048Mailer) Send(to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mails = append(m.mails, fr048Mail{To: to, Subject: subject, Body: body})
	return nil
}
func (m *fr048Mailer) BaseURL() string { return "https://status.example.test" }

func (m *fr048Mailer) take() []fr048Mail {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.mails
	m.mails = nil
	sort.Slice(out, func(i, j int) bool { return out[i].To < out[j].To })
	return out
}

// fr048Edge is one httptest server whose every request is kept whole, in arrival order.
type fr048Edge struct {
	mu   sync.Mutex
	reqs []fr048Raw
}

type fr048Raw struct {
	method, path, ctype, event, sig string
	body                            []byte
}

func newFR048Edge(t *testing.T) (*fr048Edge, *httptest.Server) {
	e := &fr048Edge{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.reqs = append(e.reqs, fr048Raw{r.Method, r.URL.Path, r.Header.Get("Content-Type"),
			r.Header.Get(webhook.EventHeader), r.Header.Get(webhook.SignatureHeader), raw})
		e.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return e, srv
}

func (e *fr048Edge) take() []fr048Raw {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.reqs
	e.reqs = nil
	return out
}

func TestIncidentDeliveriesMatchTheGoldenOfBeforeFR048(t *testing.T) {
	p := newPhoneDB(t)
	edge, srv := newFR048Edge(t)
	proj, err := p.st.GetProject(p.ctx, p.project)
	if err != nil {
		t.Fatal(err)
	}
	tap := &fr048Tap{Store: p.st}
	mailer := &fr048Mailer{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p.w = New(tap, incidentfanout.New(webhook.New(p.st, nil), subscribe.New(p.st, mailer), logger), p.d, &fakeMetrics{}, logger)

	// Targets. The webhooks are created in this order, so the store lists them newest first.
	secrets := map[string]string{} // path name → secret
	for _, h := range []struct {
		name string
		org  bool
	}{{"project-a", false}, {"org-wide", true}, {"project-b", false}} {
		w := domain.Webhook{OrgID: proj.OrgID, ProjectID: p.project, URL: srv.URL + "/" + h.name, Secret: "secret-" + h.name, Enabled: true}
		if h.org {
			w.ProjectID = ""
		}
		_, err := p.st.CreateWebhook(p.ctx, w, fixtureAuditActor)
		if err != nil {
			t.Fatal(err)
		}
		secrets[h.name] = w.Secret
	}
	page, err := p.st.CreateStatusPage(p.ctx, domain.StatusPage{OrgID: proj.OrgID, ProjectID: p.project, Slug: "fr048",
		Title: "Status", Visibility: domain.VisibilityPublic}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	for i, addr := range []string{"alice@example.org", "bob@example.org", "carol@example.net"} {
		token := "fr048-confirm-" + string(rune('a'+i))
		if _, err := p.st.CreateSubscriber(p.ctx, domain.Subscriber{StatusPageID: page.ID, Email: addr, ConfirmToken: token}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.st.ConfirmSubscriber(p.ctx, token); err != nil {
			t.Fatal(err)
		}
	}

	eventNames := map[string]string{} // event id → name
	claimsOf := func() []fr048Claim {
		var out []fr048Claim
		for _, c := range tap.take() {
			name := eventNames[c.ID]
			out = append(out, fr048Claim{Event: name, Attempts: c.Attempts, LeaseSeconds: int(c.LeaseUntil.Sub(c.ClaimedAt) / time.Second)})
		}
		return out
	}
	row := func(id string) (status string, attempts int, lastErr string) {
		t.Helper()
		if err := p.conn.QueryRow(p.ctx, `SELECT status, attempts, last_error FROM outbox_events WHERE id = $1`, id).
			Scan(&status, &attempts, &lastErr); err != nil {
			t.Fatal(err)
		}
		return
	}
	requests := func() []fr048Request {
		var out []fr048Request
		for _, r := range edge.take() {
			if !strings.HasPrefix(r.path, "/project-") && r.path != "/org-wide" {
				// Not dropped: an incident's event reaches the three webhooks and nothing else, so a
				// request anywhere else is a difference the golden would otherwise never see.
				t.Fatalf("an incident event's request reached %s; want only /project-a, /project-b and /org-wide", r.path)
			}
			name := strings.TrimPrefix(r.path, "/")
			sig := "INVALID"
			if r.sig == webhook.Sign(secrets[name], r.body) {
				sig = "valid"
			}
			out = append(out, fr048Request{Webhook: name, Method: r.method, Path: r.path, ContentType: r.ctype, Event: r.event,
				Signature: sig, Body: strings.ReplaceAll(string(r.body), p.project, "<project>")})
		}
		return out
	}

	const incidentID = "00000000-0000-0000-0000-0000000f0480"
	at := func(min int) time.Time { return time.Date(2026, 12, 1, 9, min, 0, 0, time.UTC) }
	inc := func(status domain.IncidentStatus, impact domain.IncidentImpact, min int) domain.Incident {
		return domain.Incident{ID: incidentID, ProjectID: p.project, Title: "Payments API is degraded", Status: status,
			Impact: impact, Source: domain.SourceManual, StartedAt: at(0), CreatedAt: at(0), UpdatedAt: at(min)}
	}
	note := func(id, body string, status domain.IncidentStatus, min int) *domain.IncidentUpdate {
		return &domain.IncidentUpdate{ID: id, IncidentID: incidentID, Status: status, Body: body, Author: "ops", CreatedAt: at(min)}
	}
	resolved := inc(domain.IncidentResolved, domain.ImpactCritical, 40)
	resolvedAt := at(40)
	resolved.ResolvedAt = &resolvedAt
	events := []domain.IncidentEvent{
		{Type: domain.EventIncidentOpened, Seq: 1, Incident: inc(domain.IncidentInvestigating, domain.ImpactMinor, 0)},
		{Type: domain.EventIncidentUpdated, Seq: 2, Incident: inc(domain.IncidentIdentified, domain.ImpactMinor, 10),
			Update: note("00000000-0000-0000-0000-0000000f0491", "The cause is a slow replica.", domain.IncidentIdentified, 10)},
		{Type: domain.EventIncidentUpdated, Seq: 3, Incident: inc(domain.IncidentIdentified, domain.ImpactMajor, 20),
			Update:       note("00000000-0000-0000-0000-0000000f0492", "Impact raised: minor to major.", domain.IncidentIdentified, 20),
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMinor, To: domain.ImpactMajor}},
		{Type: domain.EventIncidentUpdated, Seq: 4, Incident: inc(domain.IncidentIdentified, domain.ImpactCritical, 30),
			Update:       note("00000000-0000-0000-0000-0000000f0493", "Impact raised: major to critical.", domain.IncidentIdentified, 30),
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMajor, To: domain.ImpactCritical}},
		{Type: domain.EventIncidentResolved, Seq: 5, Incident: resolved,
			Update: note("00000000-0000-0000-0000-0000000f0494", "Fixed.", domain.IncidentResolved, 40)},
	}
	var got fr048Golden
	for i, ev := range events {
		name := "event-" + string(rune('1'+i))
		id := p.enqueue(domain.TopicIncidentEvent, ev, 0)
		eventNames[id] = name
		p.deliver(id)
		status, attempts, lastErr := row(id)
		if status != "delivered" {
			// The next event is enqueued only after this one is delivered.
			t.Fatalf("%s: %s after %d attempts (%q); the golden needs it delivered before the next is enqueued", name, status, attempts, lastErr)
		}
		got.Incident = append(got.Incident, fr048Case{Event: name, Topic: domain.TopicIncidentEvent, Claims: claimsOf(),
			Requests: requests(), Mails: mailer.take(), Status: status, Attempts: attempts, LastErr: lastErr})
	}

	// The other topics through the same worker.
	ch := p.webhookChannel("chan-monitor", srv.URL+"/chan-monitor")
	m := p.monitor("api", false, 1, ch)
	svc, err := p.st.CreateService(p.ctx, domain.Service{ProjectID: p.project, Slug: "checkout", Name: "Checkout"})
	if err != nil {
		t.Fatal(err)
	}
	p.exec(`INSERT INTO service_alert_state
		  (service_id, project_id, observed_state, candidate_state, streak, live_firing,
		   emitted_state, emitted_seq, emitted_at, config_generation, evaluated_at, lease_until)
		SELECT id, project_id, 'down', 'down', 3, true, 'down', 1, now(), alert_config_generation,
		       now(), now() + interval '90 seconds'
		  FROM services WHERE id = $1`, svc.ID)
	sch := p.webhookChannel("chan-service", srv.URL+"/chan-service")
	other := []struct {
		name, topic string
		payload     any
	}{
		{"monitor-transition", domain.TopicMonitorTransition,
			domain.MonitorTransition{MonitorID: m.ID, Prev: domain.StatusUp, Cur: domain.StatusDown, At: at(0), Seq: 1}},
		{"service-alert", domain.TopicServiceAlert,
			domain.ServiceAlert{ServiceID: svc.ID, ProjectID: p.project, ServiceName: svc.Name, ServiceSlug: svc.Slug,
				Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, Seq: 1, Recipients: []string{sch}}},
	}
	for _, o := range other {
		id := p.enqueue(o.topic, o.payload, 0)
		eventNames[id] = o.name
		p.deliver(id)
		status, attempts, lastErr := row(id)
		hits := map[string]int{}
		for _, r := range edge.take() {
			hits[r.path]++
		}
		got.OtherTopic = append(got.OtherTopic, fr048Case{Event: o.name, Topic: o.topic, Claims: claimsOf(), Hits: hits,
			Status: status, Attempts: attempts, LastErr: lastErr})
	}
	if err := p.conn.QueryRow(p.ctx, `SELECT count(*) FROM outbox_events WHERE status NOT IN ('delivered', 'dead')`).Scan(&got.Unclaimed); err != nil {
		t.Fatal(err)
	}

	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if *updateFR048 {
		if err := os.WriteFile(fr048GoldenPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewrote %s", fr048GoldenPath)
		return
	}
	want, err := os.ReadFile(fr048GoldenPath)
	if err != nil {
		t.Fatalf("%v (capture it with -update-fr048 on the tree before FR-048)", err)
	}
	if string(want) != string(raw) {
		t.Fatalf("the incident's deliveries differ from the golden of before FR-048 (I16).\n--- golden\n%s\n--- run\n%s", want, raw)
	}
}
