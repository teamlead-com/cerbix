package outbox

// FR-048 / NFR-041, invariant I16, the retry case (docs/specs/func-incident-order-per-target.md §5):
// TestIncidentDeliveriesMatchTheGoldenOfBeforeFR048 freezes first-attempt deliveries only; this test
// freezes an event that one webhook refuses once and accepts at the retry — for an incident whose
// earlier events are all delivered — and was CAPTURED ON THE TREE BEFORE FR-048 (efd79ce0) with
// `-update-fr048`, then brought unchanged to the branch. A difference is a violation to fix in the
// code, never in the golden.
//
// The rig is TestIncidentDeliveriesMatchTheGoldenOfBeforeFR048's: the real store on a database of its
// own, the real worker, the real incident fan-out, two project webhooks, one organisation-wide webhook
// and three confirmed subscribers. Three events are enqueued ONE AT A TIME, each only after the one
// before it was delivered: the opening (accepted everywhere at its first attempt), an update that
// project-a answers 500 at its first attempt and 200 at the retry, and the resolution (accepted
// everywhere at its first attempt).
//
// What the golden holds, per attempt of each event: the claim (attempts, lease span), every request
// each webhook received in arrival order with the status it was answered, the mails sent (as a SET),
// the event's delivery records after the attempt (FR-045: webhook by name, subscriber by address), and
// the row's status, attempts and last_error. The retry's requests show FR-045's skips: only the webhook
// that refused is sent the event again, and no subscriber is mailed twice.
//
// Normalised, and only because it differs from run to run: the project's UUID in the bodies becomes
// "<project>"; a webhook's UUID — in last_error and in the records — becomes its name; a subscriber's
// record key (the SHA-256 hex of the address) becomes the address; the signature is checked against
// webhook.Sign over the body received and recorded as "valid". Storage mode reaches none of it.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

const fr048RetryGoldenPath = "testdata/fr048_incident_retry.golden.json"

// fr048RetryRequest is one request a webhook received, with the status it was answered.
type fr048RetryRequest struct {
	fr048Request
	Answered int `json:"answered"`
}

// fr048RetryAttempt is one attempt of an event: what it claimed, sent and recorded, and the row after.
type fr048RetryAttempt struct {
	Claims   []fr048Claim        `json:"claims"`
	Requests []fr048RetryRequest `json:"requests,omitempty"`
	Mails    []fr048Mail         `json:"mails,omitempty"`
	Records  []string            `json:"records"`
	Status   string              `json:"status"`
	Attempts int                 `json:"attempts"`
	LastErr  string              `json:"last_error"`
}

type fr048RetryCase struct {
	Event    string              `json:"event"`
	Topic    string              `json:"topic"`
	Attempts []fr048RetryAttempt `json:"attempts"`
}

type fr048RetryGolden struct {
	Incident  []fr048RetryCase `json:"incident_events"`
	Unclaimed int              `json:"claimable_after_everything"`
}

// fr048RetryEdge is one httptest server that keeps every request whole, in arrival order, and answers
// 500 to the next n requests on a path armed with refuse.
type fr048RetryEdge struct {
	mu     sync.Mutex
	reqs   []fr048Raw
	status []int
	refuse map[string]int
}

func newFR048RetryEdge(t *testing.T) (*fr048RetryEdge, *httptest.Server) {
	e := &fr048RetryEdge{refuse: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		code := http.StatusOK
		if e.refuse[r.URL.Path] > 0 {
			e.refuse[r.URL.Path]--
			code = http.StatusInternalServerError
		}
		e.reqs = append(e.reqs, fr048Raw{r.Method, r.URL.Path, r.Header.Get("Content-Type"),
			r.Header.Get(webhook.EventHeader), r.Header.Get(webhook.SignatureHeader), raw})
		e.status = append(e.status, code)
		e.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return e, srv
}

func (e *fr048RetryEdge) arm(path string, n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refuse[path] = n
}

func (e *fr048RetryEdge) take() ([]fr048Raw, []int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	reqs, status := e.reqs, e.status
	e.reqs, e.status = nil, nil
	return reqs, status
}

func TestAnIncidentRetryMatchesTheGoldenOfBeforeFR048(t *testing.T) {
	p := newPhoneDB(t)
	edge, srv := newFR048RetryEdge(t)
	proj, err := p.st.GetProject(p.ctx, p.project)
	if err != nil {
		t.Fatal(err)
	}
	tap := &fr048Tap{Store: p.st}
	mailer := &fr048Mailer{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p.w = New(tap, incidentfanout.New(webhook.New(p.st, nil), subscribe.New(p.st, mailer), logger), p.d, &fakeMetrics{}, logger)

	secrets := map[string]string{} // path name → secret
	names := map[string]string{}   // webhook id, subscriber hash → name
	for _, h := range []struct {
		name string
		org  bool
	}{{"project-a", false}, {"org-wide", true}, {"project-b", false}} {
		w := domain.Webhook{OrgID: proj.OrgID, ProjectID: p.project, URL: srv.URL + "/" + h.name, Secret: "secret-" + h.name, Enabled: true}
		if h.org {
			w.ProjectID = ""
		}
		created, err := p.st.CreateWebhook(p.ctx, w, fixtureAuditActor)
		if err != nil {
			t.Fatal(err)
		}
		secrets[h.name] = w.Secret
		names[created.ID] = h.name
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
		sum := sha256.Sum256([]byte(addr))
		names[hex.EncodeToString(sum[:])] = addr
	}
	name := func(s string) string {
		if n, ok := names[s]; ok {
			return n
		}
		return s
	}

	eventNames := map[string]string{} // event id → name
	claimsOf := func() []fr048Claim {
		var out []fr048Claim
		for _, c := range tap.take() {
			out = append(out, fr048Claim{Event: eventNames[c.ID], Attempts: c.Attempts, LeaseSeconds: int(c.LeaseUntil.Sub(c.ClaimedAt) / time.Second)})
		}
		return out
	}
	requests := func() []fr048RetryRequest {
		var out []fr048RetryRequest
		reqs, status := edge.take()
		for i, r := range reqs {
			if !strings.HasPrefix(r.path, "/project-") && r.path != "/org-wide" {
				t.Fatalf("an incident event's request reached %s; want only /project-a, /project-b and /org-wide", r.path)
			}
			hook := strings.TrimPrefix(r.path, "/")
			sig := "INVALID"
			if r.sig == webhook.Sign(secrets[hook], r.body) {
				sig = "valid"
			}
			out = append(out, fr048RetryRequest{fr048Request: fr048Request{Webhook: hook, Method: r.method, Path: r.path,
				ContentType: r.ctype, Event: r.event, Signature: sig, Body: strings.ReplaceAll(string(r.body), p.project, "<project>")},
				Answered: status[i]})
		}
		return out
	}
	records := func(id string) []string {
		t.Helper()
		rows, err := p.conn.Query(p.ctx, `SELECT target_kind, target_key FROM outbox_deliveries WHERE outbox_event_id = $1`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var kind, key string
			if err := rows.Scan(&kind, &key); err != nil {
				t.Fatal(err)
			}
			out = append(out, kind+" "+name(key))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(out)
		return out
	}
	row := func(id string) (status string, attempts int, lastErr string) {
		t.Helper()
		if err := p.conn.QueryRow(p.ctx, `SELECT status, attempts, last_error FROM outbox_events WHERE id = $1`, id).
			Scan(&status, &attempts, &lastErr); err != nil {
			t.Fatal(err)
		}
		for id, n := range names {
			lastErr = strings.ReplaceAll(lastErr, id, n)
		}
		return
	}

	const incidentID = "00000000-0000-0000-0000-0000000f0482"
	at := func(min int) time.Time { return time.Date(2026, 12, 1, 10, min, 0, 0, time.UTC) }
	inc := func(status domain.IncidentStatus, impact domain.IncidentImpact, min int) domain.Incident {
		return domain.Incident{ID: incidentID, ProjectID: p.project, Title: "Checkout is failing", Status: status,
			Impact: impact, Source: domain.SourceManual, StartedAt: at(0), CreatedAt: at(0), UpdatedAt: at(min)}
	}
	note := func(id, body string, status domain.IncidentStatus, min int) *domain.IncidentUpdate {
		return &domain.IncidentUpdate{ID: id, IncidentID: incidentID, Status: status, Body: body, Author: "ops", CreatedAt: at(min)}
	}
	resolved := inc(domain.IncidentResolved, domain.ImpactMajor, 30)
	resolvedAt := at(30)
	resolved.ResolvedAt = &resolvedAt
	events := []struct {
		ev     domain.IncidentEvent
		refuse string // the webhook that answers 500 at the event's first attempt
	}{
		{ev: domain.IncidentEvent{Type: domain.EventIncidentOpened, Seq: 1, Incident: inc(domain.IncidentInvestigating, domain.ImpactMajor, 0)}},
		{ev: domain.IncidentEvent{Type: domain.EventIncidentUpdated, Seq: 2, Incident: inc(domain.IncidentIdentified, domain.ImpactMajor, 10),
			Update: note("00000000-0000-0000-0000-0000000f04a1", "A bad deploy; rolling back.", domain.IncidentIdentified, 10)},
			refuse: "/project-a"},
		{ev: domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 3, Incident: resolved,
			Update: note("00000000-0000-0000-0000-0000000f04a2", "Rolled back.", domain.IncidentResolved, 30)}},
	}
	var got fr048RetryGolden
	for i, e := range events {
		evName := "event-" + string(rune('1'+i))
		id := p.enqueue(domain.TopicIncidentEvent, e.ev, 0)
		eventNames[id] = evName
		if e.refuse != "" {
			edge.arm(e.refuse, 1)
		}
		c := fr048RetryCase{Event: evName, Topic: domain.TopicIncidentEvent}
		for n := 0; ; n++ {
			if n == 3 {
				t.Fatalf("%s: not delivered after three attempts", evName)
			}
			p.deliver(id)
			status, attempts, lastErr := row(id)
			c.Attempts = append(c.Attempts, fr048RetryAttempt{Claims: claimsOf(), Requests: requests(), Mails: mailer.take(),
				Records: records(id), Status: status, Attempts: attempts, LastErr: lastErr})
			if status == "delivered" {
				break
			}
			if status != "pending" && status != "pending_fenced" {
				t.Fatalf("%s: %s after attempt %d (%q)", evName, status, attempts, lastErr)
			}
		}
		got.Incident = append(got.Incident, c)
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
		if err := os.WriteFile(fr048RetryGoldenPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewrote %s", fr048RetryGoldenPath)
		return
	}
	want, err := os.ReadFile(fr048RetryGoldenPath)
	if err != nil {
		t.Fatalf("%v (capture it with -update-fr048 on the tree before FR-048)", err)
	}
	if string(want) != string(raw) {
		t.Fatalf("the incident's retry differs from the golden of before FR-048 (I16).\n--- golden\n%s\n--- run\n%s", want, raw)
	}
}
