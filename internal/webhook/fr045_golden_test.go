package webhook

// FR-045 I3 (spec §6, "a golden of the sends of a clean first attempt for every topic"): the webhook
// half of incident_event, at an attempt where every webhook accepts, makes the sends recorded in
// testdata/fr045_golden_webhook.json — the same requests, in the same order, with the same method,
// URL, headers and body bytes. Captured with -update-fr045 from the tree BEFORE FR-045's first change
// (the spec's cac7f5a plus documents); never edited by hand.
//
// Order: ListEnabledWebhooksForProject is ORDER BY created_at DESC, so the sends are compared in
// order, and each run must post in the order the store listed the webhooks.
//
// fr045GoldenRun is the seam for the record half of I3: it takes the context Deliver runs on and
// returns every case's sends.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var updateFR045 = flag.Bool("update-fr045", false,
	"rewrite testdata/fr045_golden_webhook.json (the capture on the tree before FR-045 only)")

// fr045Send is one request as it left the process.
type fr045Send struct {
	Target string            `json:"target"` // the webhook id the request was made for
	Method string            `json:"method"`
	URL    string            `json:"url"`
	Header map[string]string `json:"header"` // every header the code set on the request
	Body   string            `json:"body"`
}

type fr045Result struct {
	Ordered bool        `json:"ordered"`
	Sends   []fr045Send `json:"sends"`
	Given   []string    `json:"-"` // the order of the webhook ids the store returned
}

type fr045Store struct {
	hooks []domain.Webhook
	given []string
}

func (f *fr045Store) ListEnabledWebhooksForProject(_ context.Context, _ string) ([]domain.Webhook, error) {
	f.given = nil
	for _, h := range f.hooks {
		f.given = append(f.given, h.ID)
	}
	return f.hooks, nil
}

// fr045Hooks: two webhooks of the project and, between them, an organisation-wide one.
func fr045Hooks() []domain.Webhook {
	return []domain.Webhook{
		{ID: "wh-project-a", OrgID: "o1", ProjectID: "p1", URL: "https://a.example.test/hooks/cerbix", Secret: "secret-a", Enabled: true},
		{ID: "wh-org", OrgID: "o1", URL: "https://org.example.test/incidents?src=cerbix", Secret: "secret-org", Enabled: true},
		{ID: "wh-project-b", OrgID: "o1", ProjectID: "p1", URL: "https://b.example.test/in", Secret: "secret-b", Enabled: true},
	}
}

type fr045RoundTrip func(*http.Request) (*http.Response, error)

func (f fr045RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fr045Events is one event of each kind incident_event carries.
func fr045Events() []struct {
	key string
	ev  domain.IncidentEvent
} {
	at := time.Date(2026, 11, 25, 10, 4, 5, 0, time.UTC)
	inc := domain.Incident{ID: "i1", ProjectID: "p1", Title: `Payments "EU" API & <db> is down`,
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, StartedAt: at}
	upd := &domain.IncidentUpdate{ID: "u1", IncidentID: "i1", Body: "We are looking into it.\nSecond line.",
		Status: domain.IncidentInvestigating, CreatedAt: at}
	resolved := inc
	resolved.Status = domain.IncidentResolved
	return []struct {
		key string
		ev  domain.IncidentEvent
	}{
		{"opened", domain.IncidentEvent{Type: domain.EventIncidentOpened, Incident: inc, Update: upd, Seq: 1}},
		{"updated", domain.IncidentEvent{Type: domain.EventIncidentUpdated, Incident: inc, Update: upd, Seq: 2}},
		{"raised_major", domain.IncidentEvent{Type: domain.EventIncidentUpdated, Incident: inc, Seq: 3,
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMinor, To: domain.ImpactMajor}}},
		{"raised_critical", domain.IncidentEvent{Type: domain.EventIncidentUpdated, Incident: inc, Update: upd, Seq: 4,
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMajor, To: domain.ImpactCritical}}},
		{"resolved", domain.IncidentEvent{Type: domain.EventIncidentResolved, Incident: resolved, Seq: 5}},
		{"legacy_no_seq", domain.IncidentEvent{Type: domain.EventIncidentOpened, Incident: inc}},
	}
}

// fr045GoldenRun delivers every event once on ctx, every webhook accepting, the store listing the
// webhooks forward or reversed, and returns each event's sends.
func fr045GoldenRun(t *testing.T, ctx context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	return fr045GoldenRunEach(t, func(string) context.Context { return ctx }, reversed)
}

// fr045GoldenRunEach is fr045GoldenRun with a context of its own for each case, keyed as the golden is.
func fr045GoldenRunEach(t *testing.T, ctxFor func(key string) context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	hooks := fr045Hooks()
	if reversed {
		for i, j := 0, len(hooks)-1; i < j; i, j = i+1, j-1 {
			hooks[i], hooks[j] = hooks[j], hooks[i]
		}
	}
	byURL := map[string]string{}
	for _, h := range hooks {
		byURL[h.URL] = h.ID
	}
	var sends []fr045Send
	client := &http.Client{Transport: fr045RoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		h := map[string]string{}
		for k, v := range r.Header {
			h[k] = strings.Join(v, ", ")
		}
		u := r.URL.String()
		target, ok := byURL[u]
		if !ok {
			t.Errorf("a request to an unknown URL %q", u)
		}
		sends = append(sends, fr045Send{Target: target, Method: r.Method, URL: u, Header: h, Body: string(b)})
		return &http.Response{StatusCode: 204, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	st := &fr045Store{hooks: hooks}
	d := New(st, client)
	out := map[string]fr045Result{}
	for _, e := range fr045Events() {
		sends = nil
		if err := d.Deliver(ctxFor("incident_event/"+e.key), e.ev); err != nil {
			t.Fatalf("%s: a clean attempt failed: %v", e.key, err)
		}
		for _, s := range sends {
			if !utf8.ValidString(s.Body) {
				t.Fatalf("%s: a body is not UTF-8", e.key)
			}
		}
		out["incident_event/"+e.key] = fr045Result{Ordered: true, Sends: sends, Given: append([]string(nil), st.given...)}
	}
	return out
}

func fr045GoldenPath() string { return filepath.Join("testdata", "fr045_golden_webhook.json") }

// TestFR045I3WebhookCleanAttemptGolden — FR-045 I3 for incident_event's webhooks: a project's and
// its organisation's.
func TestFR045I3WebhookCleanAttemptGolden(t *testing.T) {
	got := fr045GoldenRun(t, context.Background(), false)
	if *updateFR045 {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(got); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fr045GoldenPath(), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d cases)", fr045GoldenPath(), len(got))
		return
	}
	raw, err := os.ReadFile(fr045GoldenPath())
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]fr045Result
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Errorf("ran %d cases, the golden holds %d", len(got), len(want))
	}
	reversed := fr045GoldenRun(t, context.Background(), true)
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			t.Errorf("%s: no longer run", key)
			continue
		}
		if !reflect.DeepEqual(g.Sends, w.Sends) {
			t.Errorf("%s: the sends changed (in order):\n got: %+v\nwant: %+v", key, g.Sends, w.Sends)
		}
		for _, r := range []fr045Result{g, reversed[key]} {
			var targets []string
			for _, s := range r.Sends {
				targets = append(targets, s.Target)
			}
			if !reflect.DeepEqual(targets, r.Given) {
				t.Errorf("%s: posted to %v, want the order the store gave %v", key, targets, r.Given)
			}
		}
		// The reversed run posts the same requests, in the reversed order.
		rev := append([]fr045Send(nil), reversed[key].Sends...)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		if !reflect.DeepEqual(rev, w.Sends) {
			t.Errorf("%s: the reversed run's requests differ from the golden's", key)
		}
	}
}
