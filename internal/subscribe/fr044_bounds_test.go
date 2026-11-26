package subscribe

// FR-044 D4 (docs/specs/func-alert-text-bounds.md §4.2): a subscriber mail writes the incident's title
// through alerttext.Name, cut at 200; the update's body is the mail's body and is neither cleaned nor
// cut.

import (
	"context"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

func fr044Events(title, body string) map[string]domain.IncidentEvent {
	inc := domain.Incident{ID: "i1", ProjectID: "p1", Title: title, Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor}
	upd := &domain.IncidentUpdate{ID: "u1", IncidentID: "i1", Body: body}
	return map[string]domain.IncidentEvent{
		"opened":   {Type: domain.EventIncidentOpened, Incident: inc, Update: upd},
		"resolved": {Type: domain.EventIncidentResolved, Incident: inc, Update: upd},
		"raised":   {Type: domain.EventIncidentUpdated, Incident: inc, Update: upd, ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMajor, To: domain.ImpactCritical}},
	}
}

// TestFR044I3SubscriberMailTitle (I3): a title of 100,000 characters is its first 199 and "…" in the
// subject and the body; the update's body of 100,000 characters is in the body whole.
func TestFR044I3SubscriberMailTitle(t *testing.T) {
	title := strings.Repeat("ж", 100000)
	body := strings.Repeat("б", 100000) + "\nline two\r\n\tindented"
	cut := strings.Repeat("ж", 199) + "…"
	for k, ev := range fr044Events(title, body) {
		s := &capturingSender{}
		if err := New(fakeStore{emails: []string{"a@x"}}, s).Deliver(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		m := s.sent[0]
		if !strings.HasSuffix(m.subject, "] "+cut) || strings.Count(m.body, "ж") != 199 || !strings.Contains(m.body, ": "+cut+"\n") {
			t.Errorf("%s: subject of %d bytes, %d title characters in the body", k, len(m.subject), strings.Count(m.body, "ж"))
		}
		if !strings.Contains(m.body, "\n"+body+"\n") {
			t.Errorf("%s: the update's body is not in the mail whole", k)
		}
	}
}

// TestFR044I7SubscriberMailOneLine (I7): a title with a line feed, a carriage return, a tab, U+2028 and
// a zero-width space is one line in the subject and the body; a joined emoji stays whole.
func TestFR044I7SubscriberMailOneLine(t *testing.T) {
	const family = "👨\u200D👩\u200D👧"
	title := "edge\nrouter\rwest\tside\u2028x\u200By " + family
	const cleaned = "edge router west side xy " + family
	for k, ev := range fr044Events(title, "Looking.") {
		s := &capturingSender{}
		if err := New(fakeStore{emails: []string{"a@x"}}, s).Deliver(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		m := s.sent[0]
		if !strings.HasSuffix(m.subject, "] "+cleaned) || !strings.Contains(m.body, ": "+cleaned+"\n") ||
			strings.ContainsAny(m.subject+m.body, "\r\t\u2028\u200B") {
			t.Errorf("%s: %q / %q", k, m.subject, m.body)
		}
	}
}
