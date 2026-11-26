package subscribe

// FR-045 I3 (spec §6, "a golden of the sends of a clean first attempt for every topic"): the
// subscriber half of incident_event, at an attempt where every mail is accepted, makes the mails
// recorded in testdata/fr045_golden_subscribe.json — the same recipients, subjects and bodies, byte
// for byte. Captured with -update-fr045 from the tree BEFORE FR-045's first change (the spec's
// cac7f5a plus documents); never edited by hand.
//
// Order: ConfirmedSubscriberEmailsForProject is SELECT DISTINCT with no ORDER BY, so the mails are
// compared with the golden as a set — and each run, forward and reversed, must mail in the order the
// store listed the addresses. Two of the addresses differ only by case: two subscribers, two mails.
//
// fr045GoldenRun is the seam for the record half of I3: it takes the context Deliver runs on and
// returns every case's mails.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var updateFR045 = flag.Bool("update-fr045", false,
	"rewrite testdata/fr045_golden_subscribe.json (the capture on the tree before FR-045 only)")

// fr045Send is one Sender.Send call.
type fr045Send struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

type fr045Result struct {
	Ordered bool        `json:"ordered"`
	Sends   []fr045Send `json:"sends"`
	Given   []string    `json:"-"` // the order of the addresses the store returned
}

type fr045Store struct {
	emails []string
	given  []string
}

func (f *fr045Store) ConfirmedSubscriberEmailsForProject(_ context.Context, _ string) ([]string, error) {
	f.given = append([]string(nil), f.emails...)
	return f.emails, nil
}

type fr045Sender struct{ sent []fr045Send }

func (s *fr045Sender) Send(to, subject, body string) error {
	s.sent = append(s.sent, fr045Send{To: to, Subject: subject, Body: body})
	return nil
}
func (s *fr045Sender) BaseURL() string { return "https://status.example.test" }

// fr045Emails: four subscribers, two of them one mailbox spelled with different case.
func fr045Emails() []string {
	return []string{"first@example.org", "Case.Sensitive@Example.org", "case.sensitive@example.org", "third@example.net"}
}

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
		// A rise below critical goes to webhooks only (FR-042 §4.5): no mail.
		{"raised_major", domain.IncidentEvent{Type: domain.EventIncidentUpdated, Incident: inc, Seq: 3,
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMinor, To: domain.ImpactMajor}}},
		{"raised_critical", domain.IncidentEvent{Type: domain.EventIncidentUpdated, Incident: inc, Update: upd, Seq: 4,
			ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMajor, To: domain.ImpactCritical}}},
		{"resolved", domain.IncidentEvent{Type: domain.EventIncidentResolved, Incident: resolved, Seq: 5}},
	}
}

// fr045GoldenRun delivers every event once on ctx, every mail accepted, the store listing the
// addresses forward or reversed, and returns each event's mails.
func fr045GoldenRun(t *testing.T, ctx context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	return fr045GoldenRunEach(t, func(string) context.Context { return ctx }, reversed)
}

// fr045GoldenRunEach is fr045GoldenRun with a context of its own for each case, keyed as the golden is.
func fr045GoldenRunEach(t *testing.T, ctxFor func(key string) context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	emails := fr045Emails()
	if reversed {
		for i, j := 0, len(emails)-1; i < j; i, j = i+1, j-1 {
			emails[i], emails[j] = emails[j], emails[i]
		}
	}
	st := &fr045Store{emails: emails}
	sender := &fr045Sender{}
	n := New(st, sender)
	out := map[string]fr045Result{}
	for _, e := range fr045Events() {
		sender.sent, st.given = nil, nil
		if err := n.Deliver(ctxFor("incident_event/"+e.key), e.ev); err != nil {
			t.Fatalf("%s: a clean attempt failed: %v", e.key, err)
		}
		out["incident_event/"+e.key] = fr045Result{Sends: sender.sent, Given: st.given}
	}
	return out
}

func fr045GoldenPath() string { return filepath.Join("testdata", "fr045_golden_subscribe.json") }

func fr045SortedSends(in []fr045Send) []fr045Send {
	out := append([]fr045Send(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].To != out[j].To {
			return out[i].To < out[j].To
		}
		if out[i].Subject != out[j].Subject {
			return out[i].Subject < out[j].Subject
		}
		return out[i].Body < out[j].Body
	})
	return out
}

// TestFR045I3SubscriberCleanAttemptGolden — FR-045 I3 for incident_event's subscriber mail.
func TestFR045I3SubscriberCleanAttemptGolden(t *testing.T) {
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
		for _, run := range []struct {
			name string
			r    fr045Result
		}{{"forward", got[key]}, {"reversed", reversed[key]}} {
			if !reflect.DeepEqual(fr045SortedSends(run.r.Sends), fr045SortedSends(w.Sends)) {
				t.Errorf("%s (%s): the mails changed (as a set):\n got: %+v\nwant: %+v", key, run.name, run.r.Sends, w.Sends)
			}
			if len(run.r.Sends) == 0 {
				continue // an event that is not mailed lists nobody
			}
			var to []string
			for _, s := range run.r.Sends {
				to = append(to, s.To)
			}
			if !reflect.DeepEqual(to, run.r.Given) {
				t.Errorf("%s (%s): mailed %v, want the order the store gave %v", key, run.name, to, run.r.Given)
			}
		}
	}
}
