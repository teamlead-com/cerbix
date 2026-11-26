package webhook

// FR-044 I6 (docs/specs/func-alert-text-bounds.md D4): a project webhook of incident events sends the
// stored incident and update as they are — no cleaning, no cut — whatever their length.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

func TestFR044I6IncidentEventIsTheStoredBytes(t *testing.T) {
	var got []byte
	client := &http.Client{Transport: fr044RoundTrip(func(r *http.Request) (*http.Response, error) {
		got, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	d := New(&fakeStore{hooks: []domain.Webhook{{ID: "wh1", URL: "https://hooks.example.test/i", Secret: "s", Enabled: true}}}, client)
	for k, c := range map[string]struct{ title, body string }{
		"long":     {strings.Repeat("ж", 100000), strings.Repeat("б", 100000)},
		"controls": {"edge\nrouter\rwest\tside\u2028x\u200By 👨\u200D👩\u200D👧", "line\r\nline\u2029end\u200B"},
		"spaces":   {"  padded  ", "   "},
	} {
		ev := domain.IncidentEvent{Type: domain.EventIncidentOpened, Seq: 1,
			Incident: domain.Incident{ID: "i1", ProjectID: "p1", Title: c.title},
			Update:   &domain.IncidentUpdate{ID: "u1", IncidentID: "i1", Body: c.body}}
		if err := d.Deliver(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(ev)
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the posted event is not the stored one", k)
		}
		var back domain.IncidentEvent
		if err := json.Unmarshal(got, &back); err != nil || back.Incident.Title != c.title || back.Update.Body != c.body {
			t.Errorf("%s: title or body changed", k)
		}
	}
}
