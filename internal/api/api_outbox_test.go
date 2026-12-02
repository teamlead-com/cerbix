package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

func TestDeadOutboxAdminOnly(t *testing.T) {
	fs := seededStore()
	fs.deadOutbox["e1"] = domain.OutboxEventView{ID: "e1", Topic: domain.TopicIncidentEvent, Status: "dead", Attempts: 10}
	fs.deadOutbox["e2"] = domain.OutboxEventView{ID: "e2", Topic: domain.TopicMonitorTransition, Status: "dead", Attempts: 10}
	h := newHandler(fs)

	// A non-global-admin is forbidden on every endpoint.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/admin/outbox/dead"},
		{http.MethodPost, "/api/v1/admin/outbox/dead/e1/replay"},
		{http.MethodPost, "/api/v1/admin/outbox/dead/replay-all"},
	} {
		if rec := do(h, o1Admin, tc.method, tc.path, ""); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s as org-admin = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Global admin lists the dead events.
	rec := do(h, globalAdmin, http.MethodGet, "/api/v1/admin/outbox/dead", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list dead = %d, want 200", rec.Code)
	}
	var listed []domain.OutboxEventView
	_ = json.Unmarshal(rec.Body.Bytes(), &listed)
	if len(listed) != 2 {
		t.Fatalf("listed %d dead events, want 2", len(listed))
	}
}

func TestDeadOutboxReplay(t *testing.T) {
	fs := seededStore()
	fs.deadOutbox["e1"] = domain.OutboxEventView{ID: "e1", Topic: domain.TopicIncidentEvent, Status: "dead"}
	h := newHandler(fs)

	// Replaying an unknown id → 404.
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/nope/replay", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("replay unknown = %d, want 404", rec.Code)
	}
	// Replaying a real dead event → 204 and it's requeued (gone from dead).
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/e1/replay", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d, want 204", rec.Code)
	}
	if _, ok := fs.deadOutbox["e1"]; ok {
		t.Fatal("event should have been requeued out of the dead set")
	}

	// Replay-all returns the count and empties the dead set.
	fs.deadOutbox["a"] = domain.OutboxEventView{ID: "a", Status: "dead"}
	fs.deadOutbox["b"] = domain.OutboxEventView{ID: "b", Status: "dead"}
	rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/replay-all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("replay-all = %d, want 200", rec.Code)
	}
	var got struct {
		Replayed int `json:"replayed"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Replayed != 2 || len(fs.deadOutbox) != 0 {
		t.Fatalf("replay-all count = %d, remaining = %d, want 2/0", got.Replayed, len(fs.deadOutbox))
	}
}

// TestAReplayThatTimedOutAnswers503AndWritesNoAuditRow: FR-048, D-0293 — a replay the store ended by
// its time bound (store.ErrOutboxReplayTimeout) answers 503 with the documented sentence on both
// routes, changes nothing and writes no audit row; any other store failure stays a 500.
func TestAReplayThatTimedOutAnswers503AndWritesNoAuditRow(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"one event", "/api/v1/admin/outbox/dead/e1/replay"},
		{"every event", "/api/v1/admin/outbox/dead/replay-all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := seededStore()
			fs.deadOutbox["e1"] = domain.OutboxEventView{ID: "e1", Topic: domain.TopicIncidentEvent, Status: "dead"}
			fs.replayDeadErr = fmt.Errorf("store: replay dead outbox: %w: lock timeout", store.ErrOutboxReplayTimeout)
			h := newHandler(fs)
			n := len(fs.audit)
			rec := do(h, globalAdmin, http.MethodPost, tc.path, "")
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("replay that timed out = %d %s, want 503", rec.Code, rec.Body.String())
			}
			if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"the replay timed out; nothing was replayed"}`; got != want {
				t.Fatalf("replay that timed out body = %s, want %s", got, want)
			}
			if len(fs.audit) != n {
				t.Fatalf("a replay that timed out wrote an audit row: %+v", fs.audit[0])
			}
			if _, still := fs.deadOutbox["e1"]; !still {
				t.Fatal("a replay that timed out requeued the event")
			}

			fs.replayDeadErr = errors.New("store: replay dead outbox: boom")
			if rec := do(h, globalAdmin, http.MethodPost, tc.path, ""); rec.Code != http.StatusInternalServerError {
				t.Fatalf("replay that failed otherwise = %d %s, want 500", rec.Code, rec.Body.String())
			}
			if len(fs.audit) != n {
				t.Fatalf("a failed replay wrote an audit row: %+v", fs.audit[0])
			}
		})
	}
}

// FR-045 §4.4: every dead event carries delivered_targets — the number of its records in
// outbox_deliveries — present on every event, 0 included (no omitempty), and the response is what
// openapi.yaml's OutboxEvent declares: every key a declared property, every required one present,
// delivered_targets a required integer with minimum 0, and the topic and status enums the binary's.
func TestDeadOutboxListsDeliveredTargetsAsTheContractSays(t *testing.T) {
	fs := seededStore()
	fs.deadOutbox["e1"] = domain.OutboxEventView{ID: "e1", Topic: domain.TopicIncidentEvent, Status: "dead", Attempts: 10,
		Payload: json.RawMessage(`{}`), DeliveredTargets: 3}
	fs.deadOutbox["e2"] = domain.OutboxEventView{ID: "e2", Topic: domain.TopicMonitorTransition, Status: "dead", Attempts: 10,
		Payload: json.RawMessage(`{}`)}
	h := newHandler(fs)

	rec := do(h, globalAdmin, http.MethodGet, "/api/v1/admin/outbox/dead", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list dead = %d, want 200", rec.Code)
	}
	var listed []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed) != 2 {
		t.Fatalf("listed %d events (%v), want 2: %s", len(listed), err, rec.Body.String())
	}
	want := map[string]float64{"e1": 3, "e2": 0}
	for _, e := range listed {
		id, _ := e["id"].(string)
		v, ok := e["delivered_targets"]
		if !ok {
			t.Fatalf("event %s has no delivered_targets: %v", id, e)
		}
		if n, _ := v.(float64); n != want[id] {
			t.Fatalf("event %s: delivered_targets %v, want %v", id, v, want[id])
		}
	}

	data, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string                  `yaml:"required"`
				Properties map[string]map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	schema, ok := doc.Components.Schemas["OutboxEvent"]
	if !ok {
		t.Fatal("openapi.yaml has no OutboxEvent schema")
	}
	for _, e := range listed {
		for k := range e {
			if _, ok := schema.Properties[k]; !ok {
				t.Errorf("the response carries %q, which OutboxEvent does not declare", k)
			}
		}
		for _, r := range schema.Required {
			if _, ok := e[r]; !ok {
				t.Errorf("event %v lacks the required %q", e["id"], r)
			}
		}
	}
	dt := schema.Properties["delivered_targets"]
	if !slices.Contains(schema.Required, "delivered_targets") || dt["type"] != "integer" || dt["minimum"] != 0 {
		t.Errorf("delivered_targets is %v (required %v), want a required integer with minimum 0", dt, schema.Required)
	}
	desc, _ := dt["description"].(string)
	if !strings.Contains(desc, "outbox_deliveries") || !strings.Contains(desc, "phone") {
		t.Errorf("delivered_targets' description must name outbox_deliveries and say phone deliveries are not counted: %q", desc)
	}
	enum := func(prop string) []string {
		var out []string
		raw, _ := schema.Properties[prop]["enum"].([]any)
		for _, v := range raw {
			s, _ := v.(string)
			out = append(out, s)
		}
		sort.Strings(out)
		return out
	}
	topics := domain.AllTopics()
	sort.Strings(topics)
	if got := enum("topic"); !slices.Equal(got, topics) {
		t.Errorf("OutboxEvent.topic enum %v, want the binary's %v", got, topics)
	}
	if got := enum("status"); !slices.Equal(got, []string{"dead", "delivered", "pending", "pending_fenced"}) {
		t.Errorf("OutboxEvent.status enum %v, want pending, pending_fenced, delivered, dead", got)
	}
}
