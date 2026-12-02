package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-048 §4.2 (D1): the webhook loop asks Held after Skip and before sending. A held webhook is not
// sent to and the recorder is told neither an acceptance nor a failure of it; a skipped one is not
// asked whether it is held; every other webhook is sent to as before.
func TestAHeldWebhookIsNotSentToAndNotToldAsAcceptedOrFailed(t *testing.T) {
	var mu sync.Mutex
	posted := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		posted[strings.TrimPrefix(r.URL.Path, "/")]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	var hooks []domain.Webhook
	for _, id := range []string{"w-recorded", "w-held", "w-free"} {
		hooks = append(hooks, domain.Webhook{ID: id, URL: srv.URL + "/" + id, Secret: "s", Enabled: true})
	}
	rec := newFR045TestRecorder("webhook|w-recorded")
	rec.hold("webhook|w-held")
	ev := domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 2, Incident: domain.Incident{ID: "i1", ProjectID: "p1"}}
	if err := New(&fakeStore{hooks: hooks}, srv.Client()).Deliver(domain.WithDeliveryRecorder(context.Background(), rec), ev); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posted["w-held"] != 0 || posted["w-recorded"] != 0 || posted["w-free"] != 1 {
		t.Fatalf("posted %v; want w-free alone: a held webhook is not sent to (D1)", posted)
	}
	if strings.Join(rec.heldAsked, ",") != "webhook|w-held,webhook|w-free" {
		t.Fatalf("Held asked of %v; want of every webhook Skip let through, in order", rec.heldAsked)
	}
	if strings.Join(rec.accepted, ",") != "webhook|w-free" || len(rec.failed) != 0 {
		t.Fatalf("accepted %v, failed %v; want w-free accepted and nothing failed", rec.accepted, rec.failed)
	}
}
