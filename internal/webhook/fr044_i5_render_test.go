package webhook

// FR-044 I5 / I6: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_test.go): a project webhook's incident event as posted.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var fr044I5Names = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

type fr044RoundTrip func(*http.Request) (*http.Response, error)

func (f fr044RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fr044I5Render(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	var rec string
	client := &http.Client{Transport: fr044RoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		rec = r.Header.Get(EventHeader) + " " + r.Header.Get(SignatureHeader) + "\n" + string(b)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	d := New(&fakeStore{hooks: []domain.Webhook{{ID: "wh1", URL: "https://hooks.example.test/i", Secret: "s3cret", Enabled: true}}}, client)
	for _, nc := range fr044I5Names {
		k, n := nc.key, nc.name
		ev := domain.IncidentEvent{Type: domain.EventIncidentOpened, Seq: 1,
			Incident: domain.Incident{ID: "i1", ProjectID: "p1", Title: n + " is down", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor},
			Update:   &domain.IncidentUpdate{ID: "u1", IncidentID: "i1", Body: "Automatically opened: " + n, Status: domain.IncidentInvestigating}}
		if err := d.Deliver(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		out[k+"/incident_opened"] = rec
	}
	return out
}
