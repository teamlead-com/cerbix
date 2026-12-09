package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// iter-0232 round 2 (D-0297): the API halves of the round-2 items 12, 14 and 15 — the defects 9,
// 11 and 22 that round 1 found outside its task.

// ── item 15: a preview out of its budget before its first service ─────────────────────────────

// TestAPreviewOutOfBudgetIs503: a maintenance preview that cannot take the project's membership
// lock within its budget is answered 503 with a fixed sentence, as FR-048's replay answers a replay
// ended by its bound — never a 500, and never the database's text.
func TestAPreviewOutOfBudgetIs503(t *testing.T) {
	d := newBoundsDB(t)
	blocker, err := d.conn.Begin(d.ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	defer blocker.Rollback(d.ctx) //nolint:errcheck // released below
	if _, err := blocker.Exec(d.ctx,
		`SELECT pg_advisory_xact_lock(hashtext('service_membership'), hashtext($1))`, d.projID); err != nil {
		t.Fatalf("hold the membership lock: %v", err)
	}
	from := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/maintenance/preview",
		`{"mutation":"create","starts_at":"`+from.Format(time.RFC3339)+`","ends_at":"`+from.Add(10*time.Minute).Format(time.RFC3339)+`"}`)
	_ = blocker.Rollback(d.ctx)
	wantError(t, "preview blocked on the membership lock", rec, http.StatusServiceUnavailable, "the preview timed out; try again")
	if strings.Contains(rec.Body.String(), "SQLSTATE") || strings.Contains(rec.Body.String(), "store:") {
		t.Fatalf("the 503 carries database text: %s", rec.Body.String())
	}
	// Released, the same preview answers — on a host too slow for the 2 s budget, after a retry,
	// which is what the 503 asks for.
	for try := 0; try < 5; try++ {
		rec = d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/maintenance/preview",
			`{"mutation":"create","starts_at":"`+from.Format(time.RFC3339)+`","ends_at":"`+from.Add(10*time.Minute).Format(time.RFC3339)+`"}`)
		if rec.Code != http.StatusServiceUnavailable {
			break
		}
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("preview after the lock was released = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
}

// ── item 12: one answer for a file-managed monitor ─────────────────────────────────────────────

// ownByFile records monitorID as owned by the file provider "platform", as an apply would.
func (d *boundsDB) ownByFile(monitorID, uid string) {
	d.t.Helper()
	if _, err := d.conn.Exec(d.ctx, `
		INSERT INTO managed_monitors (monitor_id, provider_id, org_id, project_id, source_uid, source_path)
		VALUES ($1, 'platform', $2, $3, $4, 'acme/prod.yaml')`, monitorID, d.orgID, d.projID, uid); err != nil {
		d.t.Fatalf("own monitor %s by a file: %v", monitorID, err)
	}
}

// wantManagedByFile asserts the monitor routes' refusal of a file-managed monitor: 409, the code
// `managed_by_file`, and the monitor's own provenance, without `via`.
func wantManagedByFile(t *testing.T, label string, rec *httptest.ResponseRecorder, uid string) {
	t.Helper()
	wantManagement(t, label, rec, map[string]any{
		"source": "file", "provider": "platform", "uid": uid, "path": "acme/prod.yaml", "read_only": true})
}

// wantManagement asserts a 409 `managed_by_file` whose `management` is exactly want.
func wantManagement(t *testing.T, label string, rec *httptest.ResponseRecorder, want map[string]any) {
	t.Helper()
	var body struct {
		Error      string         `json:"error"`
		Management map[string]any `json:"management"`
	}
	var raw map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if rec.Code != http.StatusConflict || body.Error != "managed_by_file" {
		t.Errorf("%s = %d %s, want 409 managed_by_file", label, rec.Code, truncate(strings.TrimSpace(rec.Body.String())))
		return
	}
	if len(raw) != 2 || len(body.Management) != len(want) {
		t.Errorf("%s: body %s, want the code and the provenance %v", label, rec.Body.String(), want)
		return
	}
	for k, v := range want {
		if body.Management[k] != v {
			t.Errorf("%s: management.%s = %v, want %v (body %s)", label, k, body.Management[k], v, rec.Body.String())
		}
	}
}

// TestEveryRouteRefusingAFileManagedMonitorAnswersAlike: the monitor routes refused a file-managed
// monitor with the code `managed_by_file` and its provenance, the lifecycle routes (retire,
// reactivate, convert to a service) with the sentence "monitor is managed by a file provider". Every
// one answers as the monitor routes now. A delete refused because a file-owned SERVICE declares the
// monitor was a 500; it is 409 `managed_by_file`, the services routes' answer for a file-owned
// service.
func TestEveryRouteRefusingAFileManagedMonitorAnswersAlike(t *testing.T) {
	d := newBoundsDB(t)
	composite := func(name string, children ...string) string {
		return d.createdID("create composite "+name, d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(name)+`,"type":"composite","interval_seconds":60,"config":{"children":`+js(strings.Join(children, ","))+`,"mode":"all"}}`))
	}
	c1, c2 := d.newMonitor(), d.newMonitor()
	live := composite("group", c1, c2)
	retired := composite("old-group", c1, c2)
	d.created("retire before the file owns it", d.do(http.MethodPost, "/api/v1/monitors/"+retired+"/retire", ""))
	// The dependencies the file-managed monitor has before the refused PATCH (round 3, P1-3).
	p1, p2 := d.newMonitor(), d.newMonitor()
	d.created("depend on p1 before the file owns it", d.do(http.MethodPatch, "/api/v1/monitors/"+live, `{"depends_on":[`+js(p1)+`]}`))
	d.ownByFile(live, "group")
	d.ownByFile(retired, "old-group")
	auditBefore := d.count(`SELECT count(*) FROM audit_logs`)

	for _, tc := range []struct {
		label, method, path, body, uid string
	}{
		{"PATCH a file-managed monitor", http.MethodPatch, "/api/v1/monitors/" + live, `{"name":"x"}`, "group"},
		{"PATCH a file-managed monitor's depends_on", http.MethodPatch, "/api/v1/monitors/" + live,
			`{"depends_on":[` + js(p2) + `]}`, "group"},
		{"PATCH a file-managed monitor's depends_on to none", http.MethodPatch, "/api/v1/monitors/" + live,
			`{"depends_on":[]}`, "group"},
		{"DELETE a file-managed monitor", http.MethodDelete, "/api/v1/monitors/" + live, "", "group"},
		{"retire a file-managed composite", http.MethodPost, "/api/v1/monitors/" + live + "/retire", "", "group"},
		{"reactivate a file-managed composite", http.MethodPost, "/api/v1/monitors/" + retired + "/reactivate", "", "old-group"},
		{"convert a file-managed composite", http.MethodPost, "/api/v1/monitors/" + live + "/convert-to-service",
			`{"sli":[` + js(c1) + `]}`, "group"},
	} {
		wantManagedByFile(t, tc.label, d.do(tc.method, tc.path, tc.body), tc.uid)
	}
	// Every refusal left everything as it was: the dependencies, the name, and the audit trail.
	if got := d.dependsOn(live); len(got) != 1 || got[0] != p1 {
		t.Errorf("the refused PATCHes left the file-managed monitor depending on %v, want [%s]", got, p1)
	}
	if name := d.stored("monitors", "name", live); name != "group" {
		t.Errorf("the refused PATCH renamed the monitor to %q", name)
	}
	if n := d.count(`SELECT count(*) FROM audit_logs`); n != auditBefore {
		t.Errorf("the refusals wrote %d audit rows", n-auditBefore)
	}

	// A UI monitor that a file-owned service declares: its delete would rewrite the provider's
	// declaration, and is refused.
	c3, c4 := d.newMonitor(), d.newMonitor()
	conv := d.created("convert a UI composite", d.do(http.MethodPost, "/api/v1/monitors/"+composite("pair", c3, c4)+"/convert-to-service",
		`{"sli":[`+js(c3)+`]}`))
	svc, _ := conv["service"].(map[string]any)
	svcID, _ := svc["id"].(string)
	if svcID == "" {
		t.Fatalf("the conversion answered no service: %v", conv)
	}
	if _, err := d.conn.Exec(d.ctx, `
		INSERT INTO managed_services (service_id, provider_id, org_id, project_id, source_uid, source_path)
		VALUES ($1, 'platform', $2, $3, 'pair', 'acme/services.yaml')`, svcID, d.orgID, d.projID); err != nil {
		t.Fatalf("own the service by a file: %v", err)
	}
	// The answer names where the refusal comes from (round 3, item 4): the SERVICE's file, marked
	// `via: service`, since the monitor has no provenance of its own.
	wantManagement(t, "DELETE a monitor a file-owned service declares", d.do(http.MethodDelete, "/api/v1/monitors/"+c3, ""),
		map[string]any{"source": "file", "provider": "platform", "uid": "pair", "path": "acme/services.yaml",
			"read_only": true, "via": "service"})
	var n int
	if err := d.conn.QueryRow(d.ctx, `SELECT count(*) FROM monitors WHERE id = $1`, c3).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the refused delete removed the monitor (count %d, %v)", n, err)
	}
}

// count runs a count(*) query.
func (d *boundsDB) count(q string, args ...any) int {
	d.t.Helper()
	var n int
	if err := d.conn.QueryRow(d.ctx, q, args...).Scan(&n); err != nil {
		d.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// dependsOn reads a monitor's dependency parents, in id order.
func (d *boundsDB) dependsOn(monitorID string) []string {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx,
		`SELECT depends_on_id::text FROM monitor_dependencies WHERE monitor_id = $1 ORDER BY 1`, monitorID)
	if err != nil {
		d.t.Fatalf("read dependencies: %v", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		d.t.Fatalf("read dependencies: %v", err)
	}
	return ids
}

// ── item 14: two creates of one name racing for one derived slug ───────────────────────────────

// TestTwoCreatesOfOneNameRacingBothAnswer201: two POSTs of a monitor named alike, held at their
// INSERT by a SHARE lock on monitors until both have resolved the same free slug, used to end one in
// 500 (the unique index's 23505). Both answer 201, with two different slugs.
func TestTwoCreatesOfOneNameRacingBothAnswer201(t *testing.T) {
	d := newBoundsDB(t)
	var holder int
	if err := d.conn.QueryRow(d.ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatalf("holder pid: %v", err)
	}
	tx, err := d.conn.Begin(d.ctx)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	defer tx.Rollback(d.ctx) //nolint:errcheck // committed below
	if _, err := tx.Exec(d.ctx, `LOCK TABLE monitors IN SHARE MODE`); err != nil {
		t.Fatalf("hold monitors: %v", err)
	}
	recs := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			recs <- d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("Web"))
		}()
	}
	// Both wait at the INSERT, which the SHARE lock blocks — after the slug read, which it does not.
	// Polled from a connection of its own: inside the holder's transaction pg_stat_activity would be
	// the snapshot its first read took.
	probe, err := pgx.ConnectConfig(d.ctx, d.conn.Config().Copy())
	if err != nil {
		t.Fatalf("connect the probe: %v", err)
	}
	defer probe.Close(d.ctx) //nolint:errcheck // test connection
	waitUntil := time.Now().Add(30 * time.Second)
	for {
		var n int
		if err := probe.QueryRow(d.ctx, `
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND $1::int = ANY (pg_blocking_pids(pid)) AND strpos(query, 'INSERT INTO monitors') > 0`, holder).Scan(&n); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if n == 2 {
			break
		}
		if time.Now().After(waitUntil) {
			t.Fatalf("only %d of the two creates waited at their INSERT", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(d.ctx); err != nil {
		t.Fatalf("release monitors: %v", err)
	}
	slugs := map[string]bool{}
	for range 2 {
		rec := <-recs
		slug, _ := d.created("a create racing for one derived slug", rec)["slug"].(string)
		slugs[slug] = true
	}
	if !slugs["web"] || !slugs["web-1"] {
		t.Fatalf("the two creates got the slugs %v, want web and web-1", slugs)
	}
}
