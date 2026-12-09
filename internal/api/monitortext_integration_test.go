package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// iter-0232 round 5 (a defect found by track "sets"): a text a monitor's type ignores was not held to
// the one rule for text. `method` is cleared for every type but http and `region` is forced to core
// for a composite (domain.Monitor.Normalize), so a NUL there was dropped before the database could
// refuse it: 201 or 200, while the same NUL in a stored field answered 400. And a NUL in `type` or in
// an http monitor's `region` was answered by validation's own sentence. Every text of a create, of a
// set's monitor and of an update is now held to the rule — 400 "a text value contains a NUL character
// or is not valid UTF-8", whatever the type, before anything else but the id rule, nothing written.

const nul = "a\x00b"

// textFields are the monitor body's text fields, each set to a NUL in a body of its own.
var textFields = []struct {
	name string
	set  func(b map[string]any)
}{
	{"name", func(b map[string]any) { b["name"] = nul }},
	{"description", func(b map[string]any) { b["description"] = nul }},
	{"target", func(b map[string]any) { b["target"] = nul }},
	{"method", func(b map[string]any) { b["method"] = nul }},
	{"region", func(b map[string]any) { b["region"] = nul }},
	{"conditions.0", func(b map[string]any) { b["conditions"] = []string{nul} }},
	{"tags.0", func(b map[string]any) { b["tags"] = []string{nul} }},
	{"a config value", func(b map[string]any) { cfg(b)["note"] = nul }},
	{"a config key", func(b map[string]any) { cfg(b)[nul] = "x" }},
}

func cfg(b map[string]any) map[string]any {
	c, _ := b["config"].(map[string]any)
	if c == nil {
		c = map[string]any{}
		b["config"] = c
	}
	return c
}

func TestEveryMonitorTextIsHeldToTheTextRule(t *testing.T) {
	w := newSetWorld(t)
	child := w.newMonitor()
	bodies := map[string]func() map[string]any{
		"http": func() map[string]any {
			return map[string]any{"name": "web", "type": "http", "target": "https://example.com/health"}
		},
		"push": func() map[string]any { return map[string]any{"name": "beat", "type": "push", "interval_seconds": 60} },
		"composite": func() map[string]any {
			return map[string]any{"name": "group", "type": "composite", "config": map[string]any{"children": child, "mode": "all"}}
		},
	}
	expect := func(t *testing.T, label string, method, path string, body any, wantMember any) {
		t.Helper()
		fp := w.env.fingerprint()
		rec := w.do(method, path, jsonOf(body))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusBadRequest || out["error"] != nulSentenceWant || out["member"] != wantMember {
			t.Errorf("%s = %d %s, want 400 {\"error\":%q} (member %v)", label, rec.Code, rec.Body.String(), nulSentenceWant, wantMember)
		}
		if got := w.env.fingerprint(); got != fp {
			t.Errorf("%s changed the database before it refused the text", label)
		}
	}
	for _, typ := range []string{"http", "push", "composite"} {
		for _, f := range textFields {
			b := bodies[typ]()
			f.set(b)
			expect(t, fmt.Sprintf("create a %s monitor, %s", typ, f.name), http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", b, nil)
		}
		b := bodies[typ]()
		b["type"] = nul
		expect(t, fmt.Sprintf("create a %s monitor, type", typ), http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", b, nil)

		id := w.createdID("create "+typ, w.do(http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", jsonOf(bodies[typ]())))
		for _, f := range textFields {
			patch := map[string]any{}
			if typ == "composite" {
				patch["config"] = map[string]any{"children": child, "mode": "all"}
			}
			f.set(patch)
			expect(t, fmt.Sprintf("update a %s monitor, %s", typ, f.name), http.MethodPatch, "/api/v1/monitors/"+id, patch, nil)
		}
	}
	// A set: each text of a member and of the composite, the member named.
	for _, f := range textFields {
		expect(t, "a set's member 1, "+f.name, http.MethodPost, fmt.Sprintf(setsPath, w.projID),
			json.RawMessage(setBody(func(m []map[string]any, _ map[string]any, _ map[string]any) { f.set(m[1]) })), float64(1))
		expect(t, "a set's composite, "+f.name, http.MethodPost, fmt.Sprintf(setsPath, w.projID),
			json.RawMessage(setBody(func(_ []map[string]any, c map[string]any, _ map[string]any) { f.set(c) })), "composite")
	}
}
