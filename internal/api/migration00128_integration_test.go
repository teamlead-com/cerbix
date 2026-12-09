package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/store"
)

// runMigration00128 runs migration 00128 again over the rows the test wrote by SQL: rows as a release
// before iter-0232 round 4 stored them, which the migration's first run (on an empty table, when the
// database was created) could not see. It runs as an upgrade runs it: 00128's version row is removed
// and store.Migrate applies what is pending, which is 00128 alone — a Go migration since round 7.
func (d *boundsDB) runMigration00128() {
	d.t.Helper()
	if _, err := d.conn.Exec(d.ctx, `DELETE FROM goose_db_version WHERE version_id = 128`); err != nil {
		d.t.Fatalf("forget 00128: %v", err)
	}
	if err := store.Migrate(d.ctx, d.dsn); err != nil {
		d.t.Fatalf("run 00128: %v", err)
	}
}

// iter-0232 round 6 (P1-1): a composite stored before round 4 with one child in two cases and a
// quorum of 3. Migration 00128 collapses its children to two; with the quorum left at 3 the composite
// was one no request without a config could change — PATCH {"enabled": false} and convert-to-service
// both met the quorum over two children. After the migration both pass. A composite with no child left
// is paused by the migration, and is put right by a PATCH with a config or deleted (docs/runbook.md).
func TestMigration00128LeavesAQuorumCompositeEditable(t *testing.T) {
	d := newBoundsDB(t)
	a, b := d.newMonitor(), d.newMonitor()
	// A composite as the API creates it today, then its config as a release before round 4 stored it.
	stale := func(config string) string {
		t.Helper()
		id := d.createdID("create composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(d.uniq("set"))+`,"type":"composite","config":{"children":`+js(a+","+b)+`,"mode":"quorum","quorum":"2"}}`))
		if _, err := d.conn.Exec(d.ctx, `UPDATE monitors SET config = $2::jsonb WHERE id = $1`, id, config); err != nil {
			t.Fatalf("store the old config: %v", err)
		}
		return id
	}
	twoCases := `{"children":` + js(a+","+b+","+strings.ToUpper(a)) + `,"mode":"quorum","quorum":"3"}`
	pausing, converting := stale(twoCases), stale(twoCases)
	empty := `{"children":" , ","mode":"quorum","quorum":"2"}`
	fixing, removing := stale(empty), stale(empty)
	d.runMigration00128()

	t.Run("PATCH enabled false without a config", func(t *testing.T) {
		rec := d.do(http.MethodPatch, "/api/v1/monitors/"+pausing, `{"enabled":false}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH {\"enabled\": false} after 00128 = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
		}
		if got := d.stored("monitors", "config->>'quorum'", pausing); got != "2" {
			t.Errorf("stored quorum = %q, want \"2\"", got)
		}
	})

	t.Run("convert-to-service", func(t *testing.T) {
		rec := d.do(http.MethodPost, "/api/v1/monitors/"+converting+"/convert-to-service", `{"sli":[`+js(a)+`,`+js(b)+`]}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("convert-to-service after 00128 = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
		}
	})

	t.Run("no child left: paused, then a PATCH with a config or a delete", func(t *testing.T) {
		for _, id := range []string{fixing, removing} {
			if got := d.stored("monitors", "enabled::text", id); got != "false" {
				t.Errorf("enabled = %s after 00128, want false: a composite with no child left is paused", got)
			}
			if got := d.stored("monitors", "config::text", id); got != `{"mode": "quorum", "quorum": "2", "children": ""}` {
				t.Errorf("stored config = %s, want only the collapse's change", got)
			}
		}
		// Round 7: a pause is a revision, as a PATCH pausing it is (created at 1, the migration's 2).
		if got := d.stored("monitors", "execution_revision::text", fixing); got != "2" {
			t.Errorf("execution_revision = %s after the pause, want 2", got)
		}
		schedules := func() string {
			return d.stored("monitors", "(SELECT count(*) FROM monitor_schedule s WHERE s.monitor_id = monitors.id)::text", fixing)
		}
		if got := schedules(); got != "0" {
			t.Errorf("%s schedule rows for the paused composite, want 0: a paused monitor expects no run", got)
		}
		// Without a config the composite is still one with no children: the request is refused.
		const sentence = "monitor: a composite needs at least one child monitor"
		if rec := d.do(http.MethodPatch, "/api/v1/monitors/"+fixing, `{"enabled":true}`); rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), sentence) {
			t.Errorf("PATCH {\"enabled\": true} without a config = %d %s, want 400 %q", rec.Code, truncate(rec.Body.String()), sentence)
		}
		ok2xx(t, "PATCH with a config", d.do(http.MethodPatch, "/api/v1/monitors/"+fixing,
			`{"enabled":true,"config":{"children":`+js(a+","+b)+`,"mode":"quorum","quorum":"2"}}`))
		if got := d.stored("monitors", "enabled::text", fixing); got != "true" {
			t.Errorf("enabled = %s after the PATCH with a config, want true", got)
		}
		if got := schedules(); got != "1" {
			t.Errorf("%s schedule rows once enabled again, want 1: the run ledger starts again from the enable", got)
		}
		ok2xx(t, "delete", d.do(http.MethodDelete, "/api/v1/monitors/"+removing, ""))
	})
}
