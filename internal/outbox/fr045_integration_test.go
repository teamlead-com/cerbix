package outbox

// FR-045 on PostgreSQL, through the real worker on the real store (spec §6, the last row): the claim,
// the settling, the dead letter, both replays and outbox_deliveries itself — in whichever storage mode
// the test database runs. Each test runs in a database of its own (newPhoneDB), created from
// CERBIX_TEST_DATABASE_DSN and dropped at cleanup.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/incidentfanout"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

// fr045Edge counts the requests each path of one httptest server received, and refuses those
// asked to.
type fr045Edge struct {
	srv    *httptest.Server
	mu     sync.Mutex
	hits   map[string]int
	refuse map[string]bool
}

func newFR045Edge(t *testing.T) *fr045Edge {
	e := &fr045Edge{hits: map[string]int{}, refuse: map[string]bool{}}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/")
		e.mu.Lock()
		e.hits[id]++
		refuse := e.refuse[id]
		e.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *fr045Edge) url(id string) string { return e.srv.URL + "/" + id }

func (e *fr045Edge) count(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hits[id]
}

func (e *fr045Edge) setRefuse(id string, on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refuse[id] = on
}

// fr045DBRecords is the event's outbox_deliveries rows, "kind|key".
func fr045DBRecords(p *phoneDB, eventID string) []string {
	p.t.Helper()
	rows, err := p.conn.Query(p.ctx, `SELECT target_kind || '|' || target_key FROM outbox_deliveries
		WHERE outbox_event_id = $1 ORDER BY 1`, eventID)
	if err != nil {
		p.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			p.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// fr045UntilSettled delivers the event (made due each time) until it is delivered or dead.
func fr045UntilSettled(p *phoneDB, eventID string) (string, int) {
	p.t.Helper()
	for i := 0; i < 3*maxAttempts; i++ {
		status, attempts := p.status(eventID)
		if status == "delivered" || status == "dead" {
			return status, attempts
		}
		p.deliver(eventID)
	}
	status, attempts := p.status(eventID)
	p.t.Fatalf("event %s never settled: %s after %d", eventID, status, attempts)
	return status, attempts
}

// TestFR045I1I9OnPostgresChannelsAndWebhooks — I1 and I9 on the real store: a monitor DOWN to three
// channels and an incident event to three webhooks (a project's, the failing one, the
// organisation's), the second failing until the event is dead. The others received it once; the dead
// events keep their records; ReplayDeadOutbox sends the DOWN and ReplayAllDeadOutbox the incident event
// only to the target without a record.
func TestFR045I1I9OnPostgresChannelsAndWebhooks(t *testing.T) {
	p := newPhoneDB(t)
	edge := newFR045Edge(t)
	proj, err := p.st.GetProject(p.ctx, p.project)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hooks := webhook.New(p.st, nil)
	p.w = New(p.st, incidentfanout.New(hooks, nil, logger), p.d, &fr045Metrics{}, logger)

	var chans []string
	for _, name := range []string{"ch-a", "ch-b", "ch-c"} {
		chans = append(chans, p.webhookChannel(name, edge.url(name)))
	}
	m := p.monitor("api", false, 0, chans...)
	var hookIDs []string
	for i, name := range []string{"wh-a", "wh-b", "wh-org"} {
		h := domain.Webhook{OrgID: proj.OrgID, ProjectID: p.project, URL: edge.url(name), Secret: "s" + name, Enabled: true}
		if i == 2 {
			h.ProjectID = ""
		}
		created, err := p.st.CreateWebhook(p.ctx, h, fixtureAuditActor)
		if err != nil {
			t.Fatal(err)
		}
		hookIDs = append(hookIDs, created.ID)
	}
	edge.setRefuse("ch-b", true)
	edge.setRefuse("wh-b", true)
	down := p.enqueue(domain.TopicMonitorTransition, domain.MonitorTransition{MonitorID: m.ID, Prev: domain.StatusUp, Cur: domain.StatusDown}, 0)
	inc := p.enqueue(domain.TopicIncidentEvent, domain.IncidentEvent{Type: domain.EventIncidentUpdated,
		Incident: domain.Incident{ID: "00000000-0000-0000-0000-0000000f0450", ProjectID: p.project, Title: "db"}}, 0)

	for _, id := range []string{down, inc} {
		if status, attempts := fr045UntilSettled(p, id); status != "dead" || attempts != maxAttempts {
			t.Fatalf("event %s: %s after %d; want dead after %d", id, status, attempts, maxAttempts)
		}
	}
	for _, c := range []struct {
		id   string
		want int
	}{{"ch-a", 1}, {"ch-b", maxAttempts}, {"ch-c", 1}, {"wh-a", 1}, {"wh-b", maxAttempts}, {"wh-org", 1}} {
		if n := edge.count(c.id); n != c.want {
			t.Fatalf("%s received %d over %d attempts; want %d", c.id, n, maxAttempts, c.want)
		}
	}
	if got := fr045DBRecords(p, down); strings.Join(got, ",") != strings.Join(sortedKinds("channel", chans[0], chans[2]), ",") {
		t.Fatalf("the dead DOWN's records %v; want a's and c's, kept while it is dead", got)
	}
	dead, err := p.st.ListDeadOutbox(p.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range dead {
		if e.DeliveredTargets != 2 {
			t.Fatalf("dead event %s counts %d delivered targets; want 2", e.ID, e.DeliveredTargets)
		}
	}

	edge.setRefuse("ch-b", false)
	edge.setRefuse("wh-b", false)
	if _, err := p.st.ReplayDeadOutbox(p.ctx, down, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	if status, _ := fr045UntilSettled(p, down); status != "delivered" {
		t.Fatalf("replayed DOWN: %s", status)
	}
	if n, err := p.st.ReplayAllDeadOutbox(p.ctx, fixtureAuditActor); err != nil || n != 1 {
		t.Fatalf("replay all: %d, %v; want the incident event", n, err)
	}
	if status, _ := fr045UntilSettled(p, inc); status != "delivered" {
		t.Fatalf("replayed incident event: %s", status)
	}
	for _, c := range []struct {
		id   string
		want int
	}{{"ch-a", 1}, {"ch-b", maxAttempts + 1}, {"ch-c", 1}, {"wh-a", 1}, {"wh-b", maxAttempts + 1}, {"wh-org", 1}} {
		if n := edge.count(c.id); n != c.want {
			t.Fatalf("after the replays %s received %d; want %d", c.id, n, c.want)
		}
	}
	if got := fr045DBRecords(p, inc); strings.Join(got, ",") != strings.Join(sortedKinds("webhook", hookIDs...), ",") {
		t.Fatalf("the incident event's records %v; want its three webhooks", got)
	}
}

func sortedKinds(kind string, keys ...string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, kind+"|"+k)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// TestFR045I4I5OnPostgresIncidentEvent — I4 and I5 on the real store and the real incident fan-out: a
// webhook that fails once, four confirmed subscribers — two of them one mailbox spelled with different
// case — one of whose mail fails at the first attempt. At the retry the webhook and that address are
// sent to again, nobody else; outbox_deliveries holds the hash of each address and no address.
func TestFR045I4I5OnPostgresIncidentEvent(t *testing.T) {
	p := newPhoneDB(t)
	edge := newFR045Edge(t)
	proj, err := p.st.GetProject(p.ctx, p.project)
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mailer := &fr045Mailer{}
	p.w = New(p.st, incidentfanout.New(webhook.New(p.st, nil), subscribe.New(p.st, mailer), logger), p.d, &fr045Metrics{}, logger)

	if _, err := p.st.CreateWebhook(p.ctx, domain.Webhook{OrgID: proj.OrgID, ProjectID: p.project, URL: edge.url("wh"),
		Secret: "s", Enabled: true}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	page, err := p.st.CreateStatusPage(p.ctx, domain.StatusPage{OrgID: proj.OrgID, ProjectID: p.project, Slug: "fr045",
		Title: "Status", Visibility: domain.VisibilityPublic}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	emails := []string{"first@example.org", "Case.Sensitive@Example.org", "case.sensitive@example.org", "flaky@example.net"}
	for i, addr := range emails {
		token := "fr045-confirm-" + string(rune('a'+i))
		if _, err := p.st.CreateSubscriber(p.ctx, domain.Subscriber{StatusPageID: page.ID, Email: addr, ConfirmToken: token}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.st.ConfirmSubscriber(p.ctx, token); err != nil {
			t.Fatal(err)
		}
	}
	edge.setRefuse("wh", true)
	mailer.setRefuse("flaky@example.net", true)
	ev := p.enqueue(domain.TopicIncidentEvent, domain.IncidentEvent{Type: domain.EventIncidentUpdated,
		Incident: domain.Incident{ID: "00000000-0000-0000-0000-0000000f0451", ProjectID: p.project, Title: "db"}}, 0)
	p.deliver(ev)
	if status, _ := p.status(ev); !strings.HasPrefix(status, "pending") {
		t.Fatalf("after attempt 1: %s; want retried for the webhook", status)
	}
	edge.setRefuse("wh", false)
	mailer.setRefuse("flaky@example.net", false)
	p.deliver(ev)
	if status, attempts := p.status(ev); status != "delivered" || attempts != 2 {
		t.Fatalf("event %s/%d; want delivered at 2", status, attempts)
	}
	if n := edge.count("wh"); n != 2 {
		t.Fatalf("webhook received %d; want 2", n)
	}
	for _, addr := range emails {
		want := 1
		if addr == "flaky@example.net" {
			want = 2
		}
		if n := mailer.count(addr); n != want {
			t.Fatalf("%s mailed %d; want %d", addr, n, want)
		}
	}
	got := fr045DBRecords(p, ev)
	var keys []string
	for _, addr := range emails {
		keys = append(keys, domain.SubscriberTargetKey(addr))
	}
	if len(got) != len(emails)+1 {
		t.Fatalf("records %v; want the webhook and four subscribers", got)
	}
	var raw string
	if err := p.conn.QueryRow(p.ctx, `SELECT string_agg(target_kind || ' ' || target_key, ' ') FROM outbox_deliveries`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for i, addr := range emails {
		if !strings.Contains(raw, "subscriber "+keys[i]) {
			t.Fatalf("no record keyed by the hash of %q: %s", addr, raw)
		}
		if strings.Contains(strings.ToLower(raw), strings.ToLower(addr)) || strings.Contains(raw, "@") {
			t.Fatalf("outbox_deliveries holds an address: %s", raw)
		}
		if strings.Contains(strings.ToLower(logs.String()), strings.ToLower(addr)) {
			t.Fatalf("an address is in the log:\n%s", logs.String())
		}
	}
}

// TestFR045I1ServiceAlertOnPostgres — the snapshot fan-out on the real store, with D6: a real service
// whose health latch is firing at emitted_seq 1, and its onset (Firing, Seq 1) to three recipients.
// Two accept at the first attempt, the third fails; the first is deleted before the retry. At the
// retry only the third is sent to, and the ending attempt credits the alert on the latch
// (delivered_seq) without a missing recipient and without condemning it (undelivered_seq).
func TestFR045I1ServiceAlertOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	edge := newFR045Edge(t)
	m := &fr045Metrics{}
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p.w = New(p.st, nil, p.d, m, logger)
	svc, err := p.st.CreateService(p.ctx, domain.Service{ProjectID: p.project, Slug: "checkout", Name: "Checkout"})
	if err != nil {
		t.Fatal(err)
	}
	// The latch as the evaluator leaves it after emitting a DOWN onset at sequence 1: firing,
	// announced, not yet delivered.
	p.exec(`INSERT INTO service_alert_state
		  (service_id, project_id, observed_state, candidate_state, streak, live_firing,
		   emitted_state, emitted_seq, emitted_at, config_generation, evaluated_at, lease_until)
		SELECT id, project_id, 'down', 'down', 3, true, 'down', 1, now(), alert_config_generation,
		       now(), now() + interval '90 seconds'
		  FROM services WHERE id = $1`, svc.ID)
	latch := func() (delivered, undelivered int64) {
		t.Helper()
		if err := p.conn.QueryRow(p.ctx, `SELECT delivered_seq, undelivered_seq FROM service_alert_state
			WHERE service_id = $1`, svc.ID).Scan(&delivered, &undelivered); err != nil {
			t.Fatal(err)
		}
		return delivered, undelivered
	}
	var ids []string
	for _, name := range []string{"ch-a", "ch-b", "ch-c"} {
		ids = append(ids, p.webhookChannel(name, edge.url(name)))
	}
	alert := domain.ServiceAlert{ServiceID: svc.ID, ProjectID: p.project, ServiceName: svc.Name, ServiceSlug: svc.Slug,
		Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, Seq: 1, Recipients: ids}
	edge.setRefuse("ch-c", true)
	ev := p.enqueue(domain.TopicServiceAlert, alert, 0)
	p.deliver(ev)
	if status, _ := p.status(ev); !strings.HasPrefix(status, "pending") {
		t.Fatalf("after attempt 1: %s; want retried for the third channel", status)
	}
	// A partial delivery is an announcement people received, and it is credited at once.
	if d, u := latch(); d != 1 || u != 0 {
		t.Fatalf("after attempt 1: delivered_seq %d, undelivered_seq %d; want 1 and 0", d, u)
	}
	// Take the first attempt's credit back — as if its write had been lost — so the ending attempt's
	// own credit is what the assertion below reads.
	p.exec(`UPDATE service_alert_state SET delivered_seq = 0 WHERE service_id = $1`, svc.ID)
	if err := p.st.DeleteNotificationChannel(context.Background(), ids[0]); err != nil {
		t.Fatal(err)
	}
	edge.setRefuse("ch-c", false)
	p.deliver(ev)
	if status, _ := p.status(ev); status != "delivered" {
		t.Fatalf("event %s; want delivered", status)
	}
	if a, b, c := edge.count("ch-a"), edge.count("ch-b"), edge.count("ch-c"); a != 1 || b != 1 || c != 2 {
		t.Fatalf("a=%d b=%d c=%d; want a and b once, c twice", a, b, c)
	}
	if d, u := latch(); d != 1 || u != 0 {
		t.Fatalf("after the ending attempt: delivered_seq %d, undelivered_seq %d; want the alert credited (1) and not condemned (0)", d, u)
	}
	if m.recipientMissing != 0 || len(m.undeliverable) != 0 {
		t.Fatalf("recipient_missing %d, undeliverable %v; want neither — the deleted channel received this announcement (D6)",
			m.recipientMissing, m.undeliverable)
	}
	for _, msg := range []string{"service_alert_recipient_missing", "service_alert_undeliverable", "service_alert_delivery_unrecorded",
		"service_alert_superseded"} {
		if lines := logs.lines(msg); len(lines) != 0 {
			t.Fatalf("%s logged: %v", msg, lines)
		}
	}
}
