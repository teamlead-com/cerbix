package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/authz"
)

// iter-0232 round 3 (D-0297): an id in a request body is checked before anything the request would
// change. TestRequestValuesAreNeverServerErrors holds every body id of every route to that with a
// malformed value; these hold the two places where a refused request used to leave something behind.

// TestACreateMonitorRefusedForItsDependenciesWritesNothing: a monitor whose depends_on names no
// monitor of its project — one of another project, one that does not exist, one that is not a UUID —
// is refused before it is created, so the refusal leaves no monitor and no audit record (the create
// and the rollback's delete were both audited).
func TestACreateMonitorRefusedForItsDependenciesWritesNothing(t *testing.T) {
	e := newSweepEnv(t)
	e.startRoute()
	other := e.projID
	foreign := e.monitor()
	e.startRoute()
	if e.projID == other {
		t.Fatal("startRoute gave the same project")
	}
	for _, tc := range []struct{ name, parent, want string }{
		{"another project's monitor", foreign, "dependencies must be other monitors of the same project"},
		{"no monitor", sweepAbsentID, "dependencies must be other monitors of the same project"},
		{"not a UUID", "not-a-uuid", malformedIDSentenceWant},
		{"a NUL", "a\x00b", nulSentenceWant},
	} {
		body, _ := json.Marshal(map[string]any{"name": e.uniq("m"), "type": "http", "target": "https://example.com/health",
			"interval_seconds": 60, "depends_on": []string{tc.parent}})
		before := e.fingerprint()
		rec := e.serve(e.admin, http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors", body)
		var got struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusBadRequest || got.Error != tc.want {
			t.Errorf("%s: = %d %s, want 400 %q", tc.name, rec.Code, strings.TrimSpace(rec.Body.String()), tc.want)
		}
		if after := e.fingerprint(); after != before {
			t.Errorf("%s: the refused create changed the database (a monitor or an audit record was written)", tc.name)
		}
	}
	// The same request naming a monitor of its own project is created with its dependency.
	parent := e.monitor()
	body, _ := json.Marshal(map[string]any{"name": e.uniq("m"), "type": "http", "target": "https://example.com/health",
		"interval_seconds": 60, "depends_on": []string{parent}})
	rec := e.serve(e.admin, http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors", body)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), parent) {
		t.Fatalf("a dependency in the project = %d %s, want 201 naming it", rec.Code, rec.Body.String())
	}
}

// TestAMalformedAgentIDPublishesNoResult: an agent's results and the claim tokens they ack are one
// request, checked whole before the first result is published — a malformed ack used to be refused
// by the database after the results were published, so the agent's retry published them again.
func TestAMalformedAgentIDPublishesNoResult(t *testing.T) {
	e := newSweepEnv(t)
	e.startRoute()
	m := e.monitor()
	result := map[string]any{"monitor_id": m, "ts": time.Now().UTC().Format(time.RFC3339), "up": true, "msg": "ok"}
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"ack not a UUID", map[string]any{"results": []any{result}, "ack": []string{"not-a-uuid"}}, malformedIDSentenceWant},
		{"ack with a NUL", map[string]any{"results": []any{result}, "ack": []string{"a\x00b"}}, nulSentenceWant},
		{"a later result's job not a UUID", map[string]any{"results": []any{result,
			map[string]any{"monitor_id": m, "up": true, "job_id": "not-a-uuid"}}}, malformedIDSentenceWant},
	} {
		raw, _ := json.Marshal(tc.body)
		rec := e.serve(authz.Principal{}, http.MethodPost, "/api/v1/agent/results?"+agentQuery, raw)
		var got struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusBadRequest || got.Error != tc.want {
			t.Errorf("%s: = %d %s, want 400 %q", tc.name, rec.Code, strings.TrimSpace(rec.Body.String()), tc.want)
		}
		e.sink.mu.Lock()
		published := len(e.sink.hbs)
		e.sink.mu.Unlock()
		if published != 0 {
			t.Errorf("%s: %d results were published by a request answered 400", tc.name, published)
		}
	}
}
