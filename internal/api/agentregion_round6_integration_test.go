package api_test

// iter-0232 round 6 (the owner's word on round 5's default 24, open defect 1): /api/v1/agent/backfill
// no longer refuses a whole batch for a result of a monitor outside the agent's region. Such a result
// is skipped alone, counted in `skipped`, with one WARN agent_result_dropped reason=foreign_region per
// result; a batch of only such results answers 200. /api/v1/agent/results keeps its 403 for the whole
// batch: a live result of another region's monitor is still a forgery to refuse, and the agent does not
// buffer a live result the server refused.
//
// A monitor that does not exist (deleted, or never created) is answered alike on both routes, as
// before: neither refuses the batch for it. /results publishes it and the results consumer finds no
// monitor; /backfill counts it in `skipped` (the store's filter of the live monitor set).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestABackfillSkipsAResultOfAMonitorOfAnotherRegionAlone(t *testing.T) {
	a := newAgentDoor(t)
	moved, stayed, deleted := a.newMonitor(), a.newMonitor(), a.newMonitor()
	movedResults := []any{a.result(moved), a.result(moved)}
	stayedResult, deletedResult := a.result(stayed), a.result(deleted)
	if rec := a.do(http.MethodDelete, "/api/v1/monitors/"+deleted, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete the monitor = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	if _, err := a.conn.Exec(a.ctx, `UPDATE monitors SET region = 'geo2' WHERE id = $1`, moved); err != nil {
		t.Fatal(err)
	}
	answer := func(label, path string, results []any, inserted, skipped int) {
		t.Helper()
		rec := a.post(path, map[string]any{"results": results})
		var out map[string]int
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusOK || len(out) != 3 || out["inserted"] != inserted || out["skipped"] != skipped ||
			out["received"] != len(results) {
			t.Errorf("%s = %d %s, want 200 {\"inserted\":%d,\"received\":%d,\"skipped\":%d}", label, rec.Code,
				truncate(strings.TrimSpace(rec.Body.String())), inserted, len(results), skipped)
		}
	}

	answer("a backfill with two results of a monitor now in geo2, one of a deleted monitor and one to take",
		"/api/v1/agent/backfill", append(append([]any{}, movedResults...), stayedResult, deletedResult), 1, 3)
	stored := func(id string) int {
		return a.count(`SELECT count(*) FROM heartbeats WHERE monitor_id = $1`, id)
	}
	if n := stored(stayed); n != 1 {
		t.Errorf("the monitor of the agent's region: %d results stored, want 1", n)
	}
	if n := stored(moved); n != 0 {
		t.Errorf("the monitor now in geo2: %d results stored from region core, want 0", n)
	}
	logs := a.logs.take()
	want := "level=WARN msg=agent_result_dropped reason=foreign_region monitor_id=" + moved + " region=core monitor_region=geo2\n"
	if n := strings.Count(logs, "agent_result_dropped"); n != 2 || strings.Count(logs, want) != 2 {
		t.Errorf("want two WARN %q, one per skipped result, got %d in:\n%s", strings.TrimSpace(want), n, logs)
	}
	if strings.Contains(logs, "agent_result_dropped reason=foreign_region monitor_id="+deleted) {
		t.Errorf("a deleted monitor's result was called a result of another region:\n%s", logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("an ERROR was logged:\n%s", logs)
	}
	var exposition strings.Builder
	a.reg.WritePrometheus(&exposition)
	if !strings.Contains(exposition.String(), `cerbix_result_rejected_total{reason="foreign_region"} 2`) {
		t.Errorf("the skipped results are not counted:\n%s",
			strings.Join(grepLines(exposition.String(), "cerbix_result_rejected_total"), "\n"))
	}

	answer("a backfill of only results of a monitor now in geo2", "/api/v1/agent/backfill", movedResults, 0, 2)
	if n := stored(moved); n != 0 {
		t.Errorf("the monitor now in geo2: %d results stored from region core, want 0", n)
	}

	// /results refuses the whole batch for one result of another region's monitor, and publishes nothing.
	before := len(a.published())
	wantError(t, "results with one result of a monitor now in geo2", a.post("/api/v1/agent/results",
		map[string]any{"results": []any{a.result(stayed), movedResults[0]}}), http.StatusForbidden,
		"result for monitor "+moved+" is outside region core")
	if n := len(a.published()) - before; n != 0 {
		t.Errorf("%d result(s) published from a batch refused 403", n)
	}
	// A deleted monitor's result does not refuse /results either.
	if rec := a.post("/api/v1/agent/results", map[string]any{"results": []any{deletedResult}}); rec.Code != http.StatusOK {
		t.Errorf("results with a deleted monitor's result = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
}
