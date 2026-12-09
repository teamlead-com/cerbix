package api_test

// iter-0232 round 4 — ids and request texts at the API's boundary:
//
//   - an id is spelled in lower case where it enters (item 24): the places that compare an id as
//     text, or two ids in Go, meet one spelling, so an id in upper case names the same entity and
//     one id in two cases is one id;
//   - a composite's config.children is held to the rule for ids (item 23);
//   - an empty required id of an agent's results is refused before anything is published (item 12);
//   - an agent's result text PostgreSQL cannot hold is cleaned, or the one result dropped, instead
//     of the result being lost after the 200 (item 9);
//   - an Alertmanager batch with such a text writes nothing (item 18).

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
)

// ── item 24: one spelling of an id ──────────────────────────────────────────────────────────────

// internal/store/escalation.go:858 and internal/store/servicealerteval.go:679 compare a participant
// with `id::text = $1`. A participant written in upper case was refused as no channel of the project
// (858), and, had one been stored, the on-call resolution (679) would never have found its channel.
// Now the API spells it in lower case before either runs: the schedule is created and updated, the
// participant and an override's channel are stored as the channel's id::text, so 679's comparison
// finds the channel.
func TestAnOnCallParticipantInUpperCaseIsTheChannel(t *testing.T) {
	d := newBoundsDB(t)
	ch := d.newTextChannel()
	rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/oncall-schedules", d.scheduleBody(ptr("rota"), strings.ToUpper(ch)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create a schedule whose participant is a channel's id in upper case = %d %s, want 201",
			rec.Code, truncate(rec.Body.String()))
	}
	sc := d.createdID("create schedule", rec)
	if got := d.scheduleChannel(sc); got != ch {
		t.Fatalf("stored participant = %q, want the channel's id as it spells it %q", got, ch)
	}
	ch2 := d.newTextChannel()
	ok2xx(t, "update the schedule with a participant in upper case",
		d.do(http.MethodPut, "/api/v1/oncall-schedules/"+sc, d.scheduleBody(ptr("rota"), strings.ToUpper(ch2))))
	ok2xx(t, "add an override whose channel is in upper case",
		d.do(http.MethodPost, "/api/v1/oncall-schedules/"+sc+"/overrides",
			`{"channel_id":`+js(strings.ToUpper(ch))+`,"starts_at":"2030-01-01T00:00:00Z","ends_at":"2030-01-02T00:00:00Z"}`))
	// 679's comparison, against what is stored: the participant and the override name the channel.
	if n := d.count(`SELECT count(*) FROM oncall_schedules s JOIN notification_channels c
		ON c.id::text = s.participants->>0 AND c.project_id = s.project_id WHERE s.id = $1`, sc); n != 1 {
		t.Errorf("the stored participant is not found by its channel's id::text (%d rows)", n)
	}
	if n := d.count(`SELECT count(*) FROM oncall_overrides o JOIN notification_channels c
		ON c.id::text = o.channel_id::text WHERE o.schedule_id = $1`, sc); n != 1 {
		t.Errorf("the stored override is not found by its channel's id::text (%d rows)", n)
	}
	var current struct {
		ChannelID string `json:"channel_id"`
	}
	rec = d.do(http.MethodGet, "/api/v1/oncall-schedules/"+strings.ToUpper(sc)+"/current", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &current); err != nil || rec.Code != http.StatusOK || current.ChannelID != ch2 {
		t.Errorf("on call now (schedule named in upper case) = %d %s, want 200 naming %s", rec.Code, truncate(rec.Body.String()), ch2)
	}
}

// internal/store/escalation.go:887 compares an escalation target with `id::text = $1` too: a target
// in upper case was refused as not in the project.
func TestAnEscalationTargetInUpperCaseIsTheChannel(t *testing.T) {
	d := newBoundsDB(t)
	ch := d.newTextChannel()
	rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/escalation-policies", d.policyBody(ptr("ladder"), strings.ToUpper(ch)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create a policy whose target is a channel's id in upper case = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
	}
	if got := d.policyChannel(d.createdID("create policy", rec)); got != ch {
		t.Errorf("stored target = %q, want %q", got, ch)
	}
}

// internal/store/services.go:450-460 dedupes a declaration's members and checks the SLI against
// them as text: a member named in two cases was two members, and an SLI in upper case over members
// in lower case was "not in context".
func TestADeclarationMemberInTwoCasesIsOneMember(t *testing.T) {
	d := newBoundsDB(t)
	m := d.newMonitor()
	declare := func(svc, body string) *httptest.ResponseRecorder {
		return d.do(http.MethodPut, "/api/v1/projects/"+d.projID+"/services/"+svc+"/declaration", body)
	}
	newService := func() string {
		return d.createdID("create service", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/services",
			`{"slug":`+js(d.uniq("svc"))+`,"name":"svc"}`))
	}
	for _, c := range []struct{ name, monitors, sli string }{
		{"an SLI in upper case over a member in lower case", `[` + js(m) + `]`, `[` + js(strings.ToUpper(m)) + `]`},
		{"one member in two cases", `[` + js(m) + `,` + js(strings.ToUpper(m)) + `]`, `[` + js(strings.ToUpper(m)) + `]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := declare(newService(), `{"expected_revision":0,"monitors":`+c.monitors+`,"sli":`+c.sli+`}`)
			var out struct {
				Declaration struct {
					Monitors []string `json:"monitors"`
					SLI      []string `json:"sli"`
				} `json:"declaration"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("declare = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
			}
			if len(out.Declaration.Monitors) != 1 || out.Declaration.Monitors[0] != m ||
				len(out.Declaration.SLI) != 1 || out.Declaration.SLI[0] != m {
				t.Errorf("declaration = monitors %v sli %v, want the one member %s in both", out.Declaration.Monitors,
					out.Declaration.SLI, m)
			}
		})
	}
}

// internal/store/compositeconvert.go:174-182 checks a conversion's SLI against the composite's live
// children as text: a child named in upper case was "not a child".
func TestAConversionSLIInUpperCaseIsAChild(t *testing.T) {
	d := newBoundsDB(t)
	a, b := d.newMonitor(), d.newMonitor()
	c := d.createdID("create composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"edge","type":"composite","config":{"children":"`+a+","+b+`","mode":"all"}}`))
	rec := d.do(http.MethodPost, "/api/v1/monitors/"+c+"/convert-to-service",
		`{"sli":[`+js(strings.ToUpper(a))+`,`+js(strings.ToUpper(b))+`]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("convert with the SLI in upper case = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
	}
}

// internal/store/dependencies.go:76-82 counts a monitor's parents by uuid and compares the count
// with the parents deduped as text: one parent named in two cases counted once against two, and the
// dependency was refused as foreign. It is one edge now, on create and on update.
func TestOneParentInTwoCasesIsOneEdge(t *testing.T) {
	d := newBoundsDB(t)
	parent := d.newMonitor()
	both := `[` + js(parent) + `,` + js(strings.ToUpper(parent)) + `]`
	rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"child","type":"http","target":"https://example.com/health","depends_on":`+both+`}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with one parent in two cases = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
	}
	child := d.createdID("create child", rec)
	if got := d.dependsOn(child); len(got) != 1 || got[0] != parent {
		t.Errorf("created edges = %v, want the one edge to %s", got, parent)
	}
	other := d.newMonitor()
	ok2xx(t, "update with one parent in two cases",
		d.do(http.MethodPatch, "/api/v1/monitors/"+child, `{"depends_on":[`+js(strings.ToUpper(other))+`,`+js(other)+`]}`))
	if got := d.dependsOn(child); len(got) != 1 || got[0] != other {
		t.Errorf("updated edges = %v, want the one edge to %s", got, other)
	}
}

// ── item 23: a composite's children under the rule for ids ─────────────────────────────────────

// A composite's config.children is a list of ids in a free config map, which openapi.yaml does not
// type, so the rule's census did not see it: a malformed child was looked up after the defaults and
// validation and answered as "not a monitor in this project". It is the rule's 400 now, before both
// — a body that validation would also refuse still answers the id's sentence — on create and on
// update, and the children are stored canonically.
func TestACompositesChildrenAreHeldToTheIDRule(t *testing.T) {
	d := newBoundsDB(t)
	a, b := d.newMonitor(), d.newMonitor()
	create := func(children, extra string) *httptest.ResponseRecorder {
		return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(d.uniq("edge"))+`,"type":"composite","config":{"children":`+js(children)+`,"mode":"all"}`+extra+`}`)
	}
	for _, c := range []struct{ name, children, sentence string }{
		{"not a uuid", a + ",not-a-uuid", malformedIDSentenceWant},
		{"an empty child between commas", a + ",," + b, malformedIDSentenceWant},
		{"a trailing comma", a + "," + b + ",", malformedIDSentenceWant},
		{"a NUL", a + ",a\x00b", nulSentenceWant},
	} {
		t.Run("create/"+c.name, func(t *testing.T) {
			wantError(t, "create", create(c.children, ""), http.StatusBadRequest, c.sentence)
			// Validation would refuse this body too (a composite's region is core; its recovery
			// threshold is 1): the id's sentence comes first.
			wantError(t, "create, invalid otherwise", create(c.children, `,"recovery_threshold":2`), http.StatusBadRequest, c.sentence)
		})
	}
	rec := create(" "+strings.ToUpper(a)+" , "+b, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with a child in upper case and spaces = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
	}
	comp := d.createdID("create composite", rec)
	if got := d.stored("monitors", "config->>'children'", comp); got != a+","+b {
		t.Errorf("stored children = %q, want %q", got, a+","+b)
	}
	for _, c := range []struct{ name, children, sentence string }{
		{"not a uuid", "not-a-uuid," + b, malformedIDSentenceWant},
		{"an empty child", ",", malformedIDSentenceWant},
		{"a NUL", "\x00", nulSentenceWant},
	} {
		t.Run("update/"+c.name, func(t *testing.T) {
			wantError(t, "update", d.do(http.MethodPatch, "/api/v1/monitors/"+comp,
				`{"config":{"children":`+js(c.children)+`,"mode":"all"},"recovery_threshold":2}`), http.StatusBadRequest, c.sentence)
		})
	}
	ok2xx(t, "update with children in upper case", d.do(http.MethodPatch, "/api/v1/monitors/"+comp,
		`{"config":{"children":`+js(strings.ToUpper(b)+","+strings.ToUpper(a))+`,"mode":"any"}}`))
	if got := d.stored("monitors", "config->>'children'", comp); got != b+","+a {
		t.Errorf("stored children after the update = %q, want %q", got, b+","+a)
	}
}

// ── items 12 and 9: the agent's results ─────────────────────────────────────────────────────────

const agentDoorToken = "agent-door-token-0123456789"

// agentDoor is the agent router over the database's store, with a result sink that records what it
// was given, a metrics registry and the handler's log.
type agentDoor struct {
	*boundsDB
	agent http.Handler
	sink  *fakeResultSink
	reg   *metrics.Registry
	logs  *sweepLogBuffer
}

func newAgentDoor(t *testing.T) *agentDoor {
	d := newBoundsDB(t)
	a := &agentDoor{boundsDB: d, sink: &fakeResultSink{}, reg: metrics.New(buildinfo.Info{}, "all"), logs: &sweepLogBuffer{}}
	h := api.New(d.st, slog.New(slog.NewTextHandler(a.logs, nil)), 8).WithAgentToken(agentDoorToken).
		WithResultSink(a.sink).WithMetrics(a.reg)
	a.agent = h.AgentRouter()
	return a
}

func (a *agentDoor) post(path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path+"?region=core&agent_id=door", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+agentDoorToken)
	rec := httptest.NewRecorder()
	a.agent.ServeHTTP(rec, req)
	return rec
}

func (a *agentDoor) published() []domain.Heartbeat {
	a.sink.mu.Lock()
	defer a.sink.mu.Unlock()
	return append([]domain.Heartbeat(nil), a.sink.hbs...)
}

// result is one well-formed result of the monitor, under its current configuration.
func (a *agentDoor) result(monitorID string) map[string]any {
	var rev int64
	if monitorID != "" {
		if err := a.conn.QueryRow(a.ctx, `SELECT execution_revision FROM monitors WHERE id = $1`, monitorID).Scan(&rev); err != nil {
			a.t.Fatal(err)
		}
	}
	return map[string]any{"monitor_id": monitorID, "ts": time.Now().UTC().Format(time.RFC3339Nano), "up": true, "msg": "ok",
		"execution_revision": rev}
}

// iter-0232 round 4 (item 12): a result names its monitor and an ack names a job, so neither may be
// empty. The empty one was taken as left out: the results were published (and, with an empty ack,
// published before the ack failed), and a result without a monitor was lost by the consumer after
// the 200. It is 400 now, before anything is published.
func TestAnAgentBatchWithAnEmptyRequiredIDPublishesNothing(t *testing.T) {
	a := newAgentDoor(t)
	m := a.newMonitor()
	for _, c := range []struct {
		name string
		body map[string]any
	}{
		{"a result without its monitor", map[string]any{"results": []any{a.result(m), a.result("")}}},
		{"an empty ack", map[string]any{"results": []any{a.result(m)}, "ack": []string{""}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(a.published())
			wantError(t, c.name, a.post("/api/v1/agent/results", c.body), http.StatusBadRequest, malformedIDSentenceWant)
			if n := len(a.published()) - before; n != 0 {
				t.Errorf("%d result(s) published before the batch was refused", n)
			}
		})
	}
	wantError(t, "backfill without a monitor", a.post("/api/v1/agent/backfill",
		map[string]any{"results": []any{a.result("")}}), http.StatusBadRequest, malformedIDSentenceWant)
}

// iter-0232 round 4 (item 9, the owner's word on default 26): a NUL or bytes that are not UTF-8 in a
// result's msg or probe_error.reason are replaced by U+FFFD and the result is kept (by the results
// consumer since round 5); a result whose
// canary_run_key holds one is dropped alone, with one WARN and one count, and the rest of the batch
// is taken, 200. Before, every such result was published and then failed the consumer's insert
// (ERROR record_result_failed): lost after the 200. What the consumer stores is shown by its own
// call, store.RecordScheduledResult, on what was published.
func TestAnAgentResultsTextIsKeptAndABadRunKeyDropsItsResultAlone(t *testing.T) {
	a := newAgentDoor(t)
	m1, m2, m3 := a.newMonitor(), a.newMonitor(), a.newMonitor()
	nul := a.result(m1)
	nul["msg"] = "connection reset\x00 after 3 bytes"
	badKey := a.result(m2)
	badKey["canary_run_key"] = "run\x00key"
	kept := a.result(m3)
	probe := a.result(m3)
	probe["probe_error"] = map[string]any{"reason": "decrypt\x00auth"}
	rec := a.post("/api/v1/agent/results", map[string]any{"results": []any{nul, badKey, kept, probe}})
	if rec.Code != http.StatusOK {
		t.Fatalf("the batch = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	var out struct {
		Accepted int `json:"accepted"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	got := a.published()
	if len(got) != 3 || out.Accepted != 3 {
		t.Errorf("published %d, accepted %d, want 3 and 3: the result with the bad run key alone is dropped", len(got), out.Accepted)
	}
	var withMsg domain.Heartbeat
	var withProbe *domain.ProbeError
	for _, hb := range got {
		switch {
		case hb.MonitorID == m2:
			t.Errorf("the result whose canary_run_key holds a NUL was published: %+v", hb)
		case hb.MonitorID == m1:
			withMsg = hb
		case hb.ProbeError != nil:
			withProbe = hb.ProbeError
		}
	}
	// Round 5 (open defect 2): the text is published as sent, and the results consumer — the one
	// place for every transport — makes it storable. What the consumer stores is shown by running
	// it on what was published.
	if withMsg.Msg != "connection reset\x00 after 3 bytes" {
		t.Errorf("msg = %q, want it published as sent", withMsg.Msg)
	}
	if withProbe == nil || withProbe.Reason != "decrypt\x00auth" {
		t.Errorf("probe_error = %+v, want the reason published as sent", withProbe)
	}
	if consumed := a.consume(got...); strings.Contains(consumed, "level=ERROR") {
		t.Errorf("the consumer logged an ERROR:\n%s", consumed)
	}
	if msg := a.count(`SELECT count(*) FROM heartbeats WHERE monitor_id = $1 AND msg = $2`, m1, "connection reset\uFFFD after 3 bytes"); msg != 1 {
		t.Errorf("stored %d heartbeat(s) with the cleaned message, want 1", msg)
	}
	// The cleaned reason "decrypt\uFFFDauth" is outside the vocabulary: recorded as unknown (round 5,
	// open defect 3).
	if n := a.count(`SELECT count(*) FROM monitors WHERE id = $1 AND last_probe_error_reason = $2`, m3, domain.ProbeErrorUnknown); n != 1 {
		t.Errorf("the probe error was not recorded as %q", domain.ProbeErrorUnknown)
	}
	logs := a.logs.take()
	if n := strings.Count(logs, "agent_result_dropped"); n != 1 || !strings.Contains(logs, "level=WARN msg=agent_result_dropped") {
		t.Errorf("want one WARN agent_result_dropped, got %d in:\n%s", n, logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("an ERROR was logged:\n%s", logs)
	}
	var exposition bytes.Buffer
	a.reg.WritePrometheus(&exposition)
	if !strings.Contains(exposition.String(), `cerbix_result_rejected_total{reason="unstorable_canary_run_key"} 1`) {
		t.Errorf("the dropped result is not counted:\n%s", strings.Join(grepLines(exposition.String(), "cerbix_result_rejected_total"), "\n"))
	}
}

// ── item 18: an Alertmanager batch with a text PostgreSQL cannot hold ──────────────────────────

// Every text of the batch is checked before the first alert is acted on. The alerts were acted on
// one by one: the first opened its incident and committed, the second's annotation failed its
// insert, and the 400 the request then got said nothing of the incident it had opened.
func TestAnAlertmanagerBatchWithANulWritesNothing(t *testing.T) {
	d := newBoundsDB(t)
	// A firing alert of a fingerprint of its own: it opens an incident whenever it is acted on.
	newGood := func() map[string]any {
		return map[string]any{"status": "firing", "fingerprint": d.uniq("fp-good"),
			"labels":      map[string]string{"alertname": "HighLatency", "severity": "critical"},
			"annotations": map[string]string{"summary": "latency is high"}}
	}
	for _, c := range []struct {
		name string
		bad  map[string]any
	}{
		{"an annotation's value", map[string]any{"status": "firing", "fingerprint": "fp-1",
			"labels": map[string]string{"alertname": "Down"}, "annotations": map[string]string{"description": "a\x00b"}}},
		{"an annotation's key", map[string]any{"status": "firing", "fingerprint": "fp-2",
			"labels": map[string]string{"alertname": "Down"}, "annotations": map[string]string{"x\x00y": "v"}}},
		{"a label's key", map[string]any{"status": "firing", "fingerprint": "fp-3",
			"labels": map[string]string{"alertname": "Down", "k\x00": "v"}}},
		{"a label's value", map[string]any{"status": "firing", "fingerprint": "fp-4",
			"labels": map[string]string{"alertname": "Down", "team": "a\x00b"}}},
		{"the fingerprint", map[string]any{"status": "firing", "fingerprint": "fp\x00",
			"labels": map[string]string{"alertname": "Down"}}},
		{"the status", map[string]any{"status": "firing\x00", "fingerprint": "fp-5",
			"labels": map[string]string{"alertname": "Down"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"alerts": []any{newGood(), c.bad}})
			before := d.count(`SELECT count(*) FROM incidents WHERE project_id = $1`, d.projID)
			audits := d.count(`SELECT count(*) FROM audit_logs`)
			rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/alerts/alertmanager", string(raw))
			wantError(t, "the batch", rec, http.StatusBadRequest, nulSentenceWant)
			if n := d.count(`SELECT count(*) FROM incidents WHERE project_id = $1`, d.projID) - before; n != 0 {
				t.Errorf("the refused batch opened %d incident(s)", n)
			}
			if n := d.count(`SELECT count(*) FROM audit_logs`) - audits; n != 0 {
				t.Errorf("the refused batch wrote %d audit record(s)", n)
			}
		})
	}
	// The same batch without the bad alert is acted on.
	before := d.count(`SELECT count(*) FROM incidents WHERE project_id = $1`, d.projID)
	raw, _ := json.Marshal(map[string]any{"alerts": []any{newGood()}})
	ok2xx(t, "the good alert alone", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/alerts/alertmanager", string(raw)))
	if n := d.count(`SELECT count(*) FROM incidents WHERE project_id = $1`, d.projID) - before; n != 1 {
		t.Errorf("the good alert alone opened %d incident(s), want 1", n)
	}
}
