package api_test

// iter-0232 round 5 — a result is taken the same way whichever way it came:
//
//   - its text is cleaned in one place for every transport, the results consumer, so an AMQP
//     worker's or an in-process prober's result whose message holds a NUL is stored, not lost
//     (open defect 2);
//   - a probe error whose reason is outside the closed vocabulary is recorded with the vocabulary's
//     reason for an unknown one, and one WARN names the reason sent (open defect 3);
//   - /api/v1/agent/backfill takes each result as /api/v1/agent/results does: its text is cleaned
//     and a result whose canary_run_key cannot be held is dropped alone (open defect 4).

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
)

// heartbeat is one well-formed result of the monitor as a prober hands it to its transport.
func (a *agentDoor) heartbeat(monitorID, msg string) domain.Heartbeat {
	var rev int64
	if err := a.conn.QueryRow(a.ctx, `SELECT execution_revision FROM monitors WHERE id = $1`, monitorID).Scan(&rev); err != nil {
		a.t.Fatal(err)
	}
	return domain.Heartbeat{MonitorID: monitorID, Ts: time.Now().UTC(), Up: true, Msg: msg, ExecutionRevision: rev}
}

// consume runs the results consumer over the database's store and the door's metrics registry, on an
// in-process dispatcher — the transport role=all runs, and the one consumer the AMQP worker's and the
// agent door's results reach too — hands it hbs in order, and returns its log once it has handled every one. It is bound
// to an event, not to a time: a last result of a monitor of its own follows hbs, and the consumer
// takes results one at a time in order, so that result's row means every earlier one was handled.
func (a *agentDoor) consume(hbs ...domain.Heartbeat) string {
	a.t.Helper()
	sentinel := a.newMonitor()
	disp := dispatch.NewInProc(len(hbs) + 1)
	logs := &sweepLogBuffer{}
	c := ingest.New(a.st, disp, a.reg, slog.New(slog.NewTextHandler(logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for _, hb := range append(hbs, a.heartbeat(sentinel, "last")) {
		if err := disp.PublishResult(ctx, hb); err != nil {
			a.t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Minute)
	for a.count(`SELECT count(*) FROM heartbeats WHERE monitor_id = $1`, sentinel) == 0 {
		if time.Now().After(deadline) {
			a.t.Fatalf("the consumer did not handle the results within two minutes; its log:\n%s", logs.take())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return logs.take()
}

// storedMsg is the message of the monitor's one heartbeat, or "<none>" without one.
func (a *agentDoor) storedMsg(monitorID string) string {
	a.t.Helper()
	var msg string
	if err := a.conn.QueryRow(a.ctx, `SELECT coalesce(max(msg), '<none>') FROM heartbeats WHERE monitor_id = $1`,
		monitorID).Scan(&msg); err != nil {
		a.t.Fatal(err)
	}
	return msg
}

// Open defect 2: a worker's result (AMQP or in-process) whose message holds a NUL or bytes that are
// not UTF-8 was handed to the store as it was and lost on the insert (ERROR record_result_failed);
// only the agent door cleaned. The consumer cleans now, for every transport, the agent door's
// results included.
func TestAResultsTextIsStoredCleanedWhateverItsTransport(t *testing.T) {
	a := newAgentDoor(t)
	worker, inproc, agent := a.newMonitor(), a.newMonitor(), a.newMonitor()
	viaDoor := a.result(agent)
	viaDoor["msg"] = "agent says\x00 reset"
	if rec := a.post("/api/v1/agent/results", map[string]any{"results": []any{viaDoor}}); rec.Code != http.StatusOK {
		t.Fatalf("the agent's batch = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	logs := a.consume(append([]domain.Heartbeat{
		a.heartbeat(worker, "rpc error: code = Unavailable desc = reset\x00 by peer"),
		a.heartbeat(inproc, "redis: bad \xff\xfe reply"),
	}, a.published()...)...)
	for _, c := range []struct{ name, monitor, want string }{
		{"the worker's NUL", worker, "rpc error: code = Unavailable desc = reset� by peer"},
		{"the prober's bytes that are not UTF-8", inproc, "redis: bad � reply"},
		{"the agent's NUL", agent, "agent says� reset"},
	} {
		if got := a.storedMsg(c.monitor); got != c.want {
			t.Errorf("%s: stored message %q, want %q", c.name, got, c.want)
		}
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("the consumer logged an ERROR:\n%s", logs)
	}
}

// Open defect 3: POST /api/v1/agent/results with probe_error {"reason":"foo"} answered 200 and
// recorded nothing — the store refuses a reason outside the vocabulary (ERROR
// record_probe_error_failed). It is recorded as "unknown" now, with one WARN naming "foo".
func TestAnAgentsProbeErrorOutsideTheVocabularyIsRecordedAsUnknown(t *testing.T) {
	a := newAgentDoor(t)
	m := a.newMonitor()
	probe := a.result(m)
	probe["probe_error"] = map[string]any{"reason": "foo"}
	if rec := a.post("/api/v1/agent/results", map[string]any{"results": []any{probe}}); rec.Code != http.StatusOK {
		t.Fatalf("the agent's batch = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	logs := a.consume(a.published()...)
	var reason string
	if err := a.conn.QueryRow(a.ctx, `SELECT coalesce(last_probe_error_reason, '<none>') FROM monitors WHERE id = $1`,
		m).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != domain.ProbeErrorUnknown {
		t.Errorf("last_probe_error_reason = %q, want %q", reason, domain.ProbeErrorUnknown)
	}
	if n := strings.Count(logs, "probe_error_reason_unknown"); n != 1 ||
		!strings.Contains(logs, "level=WARN msg=probe_error_reason_unknown monitor_id="+m+" sent_reason=foo\n") {
		t.Errorf("want one WARN probe_error_reason_unknown naming foo, got %d in:\n%s", n, logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("the consumer logged an ERROR:\n%s", logs)
	}
}

// Open defect 4: one result whose message held a NUL made the whole backfill 400 (the insert's
// SQLSTATE 22021 answered as the request's value), and the agent then kept and re-sent the batch. A
// backfill takes each result as /results does now: the text is cleaned, and a result whose
// canary_run_key cannot be held is dropped alone, with the WARN and the count /results gives it.
func TestABackfillTakesEachResultAsResultsDoes(t *testing.T) {
	a := newAgentDoor(t)
	m1, m2, m3 := a.newMonitor(), a.newMonitor(), a.newMonitor()
	nul := a.result(m1)
	nul["msg"] = "connection reset\x00 after 3 bytes"
	badKey := a.result(m2)
	badKey["canary_run_key"] = "run\x00key"
	kept := a.result(m3)
	rec := a.post("/api/v1/agent/backfill", map[string]any{"results": []any{nul, badKey, kept}})
	if rec.Code != http.StatusOK {
		t.Fatalf("the backfill = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	var out struct{ Inserted, Skipped, Received int }
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Inserted != 2 || out.Skipped != 1 || out.Received != 3 {
		t.Errorf("answered %+v, want inserted 2, skipped 1 (the dropped result), received 3", out)
	}
	if got := a.storedMsg(m1); got != "connection reset� after 3 bytes" {
		t.Errorf("stored message %q, want the NUL replaced by U+FFFD", got)
	}
	if got := a.storedMsg(m2); got != "<none>" {
		t.Errorf("the result whose canary_run_key holds a NUL was stored: %q", got)
	}
	if got := a.storedMsg(m3); got != "ok" {
		t.Errorf("the batch's other result: stored message %q, want ok", got)
	}
	logs := a.logs.take()
	if n := strings.Count(logs, "agent_result_dropped"); n != 1 ||
		!strings.Contains(logs, "level=WARN msg=agent_result_dropped reason=unstorable_canary_run_key monitor_id="+m2+" region=core") {
		t.Errorf("want one WARN agent_result_dropped for %s, got %d in:\n%s", m2, n, logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("an ERROR was logged:\n%s", logs)
	}
	var exposition strings.Builder
	a.reg.WritePrometheus(&exposition)
	if !strings.Contains(exposition.String(), `cerbix_result_rejected_total{reason="unstorable_canary_run_key"} 1`) {
		t.Errorf("the dropped result is not counted:\n%s", strings.Join(grepLines(exposition.String(), "cerbix_result_rejected_total"), "\n"))
	}
}

// The coordinator's addition to open defect 2: a worker's (AMQP or in-process) result whose
// canary_run_key holds a NUL reached the store's canary release and failed (ERROR
// record_result_failed). The consumer drops it alone now, with the rule the agent door applies — one
// WARN result_dropped, one count of cerbix_result_rejected_total{reason="unstorable_canary_run_key"} —
// and the results around it are stored.
func TestAWorkersResultWhoseRunKeyCannotBeHeldIsDroppedAlone(t *testing.T) {
	a := newAgentDoor(t)
	before, bad, after := a.newMonitor(), a.newMonitor(), a.newMonitor()
	badKey := a.heartbeat(bad, "ok")
	badKey.CanaryRunKey = "run\x00key"
	logs := a.consume(a.heartbeat(before, "ok"), badKey, a.heartbeat(after, "ok"))
	for _, c := range []struct{ name, monitor, want string }{
		{"the result before", before, "ok"},
		{"the dropped result", bad, "<none>"},
		{"the result after", after, "ok"},
	} {
		if got := a.storedMsg(c.monitor); got != c.want {
			t.Errorf("%s: stored message %q, want %q", c.name, got, c.want)
		}
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("the consumer logged an ERROR:\n%s", logs)
	}
	if n := strings.Count(logs, "result_dropped"); n != 1 ||
		!strings.Contains(logs, "level=WARN msg=result_dropped reason=unstorable_canary_run_key monitor_id="+bad+"\n") {
		t.Errorf("want one WARN result_dropped for %s, got %d in:\n%s", bad, n, logs)
	}
	var exposition strings.Builder
	a.reg.WritePrometheus(&exposition)
	if !strings.Contains(exposition.String(), `cerbix_result_rejected_total{reason="unstorable_canary_run_key"} 1`) {
		t.Errorf("the dropped result is not counted:\n%s", strings.Join(grepLines(exposition.String(), "cerbix_result_rejected_total"), "\n"))
	}
}
