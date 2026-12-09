package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 round 4, item 7 (P2-7, open defect 4 of round 3), over the REAL store: creating a monitor
// writes the monitor, its dependency edges and its notification-channel links in ONE transaction.
// POST /api/v1/projects/{projectID}/monitors takes the optional `notification_channel_ids`; a refusal
// of any of them, or of a parent, leaves no monitor, no edge, no link and no audit record — and no
// monitor.create + monitor.delete pair, since the handler no longer rolls a created monitor back with a
// DELETE.

// linkWorld is a project with two channels and a parent monitor, plus another project's channel and
// monitor.
type linkWorld struct {
	*boundsDB
	ch1, ch2, parent          string
	foreignCh, foreignMonitor string
	foreignProject            string
}

func newLinkWorld(t *testing.T) *linkWorld {
	t.Helper()
	d := newBoundsDB(t)
	w := &linkWorld{boundsDB: d}
	w.ch1 = d.createdID("channel 1", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.textChannelBody("hook-1")))
	w.ch2 = d.createdID("channel 2", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.textChannelBody("hook-2")))
	w.parent = d.createdID("parent", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("db")))
	other, err := d.st.CreateProject(d.ctx, d.orgID, "staging", "Staging")
	if err != nil {
		t.Fatal(err)
	}
	w.foreignProject = other.ID
	w.foreignCh = d.createdID("foreign channel", d.do(http.MethodPost, "/api/v1/projects/"+other.ID+"/notification-channels", d.textChannelBody("hook-x")))
	w.foreignMonitor = d.createdID("foreign monitor", d.do(http.MethodPost, "/api/v1/projects/"+other.ID+"/monitors", d.monitorBody("x")))
	return w
}

// footprint is what a create can leave behind: monitors of the project with the name, edges and
// links of any monitor of that name, and the monitor audit records.
type footprint struct {
	monitors, edges, links, creates, deletes int
}

func (w *linkWorld) footprint(name string) footprint {
	w.t.Helper()
	var f footprint
	byName := []any{w.projID, name}
	for _, q := range []struct {
		dst  *int
		sql  string
		args []any
	}{
		{&f.monitors, `SELECT count(*) FROM monitors WHERE project_id = $1 AND name = $2`, byName},
		{&f.edges, `SELECT count(*) FROM monitor_dependencies d JOIN monitors m ON m.id = d.monitor_id WHERE m.project_id = $1 AND m.name = $2`, byName},
		{&f.links, `SELECT count(*) FROM monitor_notifications n JOIN monitors m ON m.id = n.monitor_id WHERE m.project_id = $1 AND m.name = $2`, byName},
		{&f.creates, `SELECT count(*) FROM audit_logs WHERE action = 'monitor.create'`, nil},
		{&f.deletes, `SELECT count(*) FROM audit_logs WHERE action = 'monitor.delete'`, nil},
	} {
		if err := w.conn.QueryRow(w.ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			w.t.Fatalf("footprint: %v", err)
		}
	}
	return f
}

func createBody(name string, dependsOn, channels []string) string {
	body := map[string]any{"name": name, "type": "http", "target": "https://example.com/health"}
	if dependsOn != nil {
		body["depends_on"] = dependsOn
	}
	if channels != nil {
		body["notification_channel_ids"] = channels
	}
	b, _ := json.Marshal(body)
	return string(b)
}

func TestCreateMonitorLinksItsChannelsAndDependencies(t *testing.T) {
	w := newLinkWorld(t)
	before := w.footprint("web")
	// One channel named twice — once in upper case — is one link.
	rec := w.do(http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors",
		createBody("web", []string{w.parent}, []string{w.ch1, strings.ToUpper(w.ch2), w.ch1}))
	out := w.created("create with channels", rec)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201", rec.Code)
	}
	id, _ := out["id"].(string)
	if deps, _ := out["depends_on"].([]any); len(deps) != 1 || deps[0] != w.parent {
		t.Fatalf("the answer's depends_on = %v, want [%s]", out["depends_on"], w.parent)
	}
	got := w.do(http.MethodGet, "/api/v1/monitors/"+id+"/notifications", "")
	var chans []domain.NotificationChannel
	if err := json.Unmarshal(got.Body.Bytes(), &chans); err != nil || got.Code != http.StatusOK {
		t.Fatalf("list the links = %d %s", got.Code, got.Body.String())
	}
	ids := make([]string, 0, len(chans))
	for _, c := range chans {
		ids = append(ids, c.ID)
	}
	sort.Strings(ids)
	want := []string{w.ch1, w.ch2}
	sort.Strings(want)
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("linked channels = %v, want %v", ids, want)
	}
	after := w.footprint("web")
	if after.monitors != 1 || after.edges != 1 || after.links != 2 || after.creates != before.creates+1 || after.deletes != before.deletes {
		t.Fatalf("footprint after the create = %+v (before %+v), want one monitor, one edge, two links, one monitor.create", after, before)
	}

	// Omitted and [] link none.
	for _, body := range []string{createBody("none-omitted", nil, nil), createBody("none-empty", nil, []string{})} {
		rec := w.do(http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", body)
		id := w.createdID("create without channels", rec)
		var n int
		if err := w.conn.QueryRow(w.ctx, `SELECT count(*) FROM monitor_notifications WHERE monitor_id = $1`, id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d links (%v), want none", body, n, err)
		}
	}
}

func TestCreateMonitorRefusedLeavesNothing(t *testing.T) {
	w := newLinkWorld(t)
	for _, tc := range []struct {
		name      string
		dependsOn []string
		channels  []string
		wantErr   string
	}{
		{"a channel of another project", []string{w.parent}, []string{w.ch1, w.foreignCh}, "routing reference is not in this project"},
		{"a channel that does not exist", []string{w.parent}, []string{w.ch1, "00000000-0000-4000-8000-000000000001"}, "routing reference is not in this project"},
		{"a channel id that is not a uuid", []string{w.parent}, []string{w.ch1, "nope"}, "an id in the request is not a UUID"},
		{"an empty channel id", []string{w.parent}, []string{w.ch1, ""}, "an id in the request is not a UUID"},
		{"a parent of another project", []string{w.foreignMonitor}, []string{w.ch1}, "dependencies must be other monitors of the same project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := w.footprint("refused")
			rec := w.do(http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", createBody("refused", tc.dependsOn, tc.channels))
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusBadRequest || body["error"] != tc.wantErr || len(body) != 1 {
				t.Fatalf("create = %d %s, want 400 {\"error\":%q}", rec.Code, rec.Body.String(), tc.wantErr)
			}
			if after := w.footprint("refused"); after != (footprint{creates: before.creates, deletes: before.deletes}) {
				t.Fatalf("a refused create left %+v (before %+v): want no monitor, edge, link or audit record", after, before)
			}
		})
	}
}

// staleParentStore answers GetMonitor for one monitor that is already deleted as if it were still
// there: a parent deleted after the handler looked at it.
type staleParentStore struct {
	*store.Store
	parent domain.Monitor
}

func (s staleParentStore) GetMonitor(ctx context.Context, id string) (domain.Monitor, error) {
	if id == s.parent.ID {
		return s.parent, nil
	}
	return s.Store.GetMonitor(ctx, id)
}

// A parent deleted between the handler's reads and the store's write is refused in the store, inside
// the create's transaction: 400, and nothing was created. Before, the monitor was committed first, the
// edges failed in a second transaction, and the handler deleted the monitor again — leaving a
// monitor.create and a monitor.delete in the audit trail for a create that answered 400.
func TestCreateMonitorWithAParentDeletedMeanwhileLeavesNothing(t *testing.T) {
	w := newLinkWorld(t)
	parent, err := w.st.GetMonitor(w.ctx, w.parent)
	if err != nil {
		t.Fatal(err)
	}
	if rec := w.do(http.MethodDelete, "/api/v1/monitors/"+w.parent, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete the parent = %d %s", rec.Code, rec.Body.String())
	}
	h := api.New(staleParentStore{Store: w.st, parent: parent}, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).Router()
	before := w.footprint("orphan")
	rec := do(h, w.admin, http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors",
		createBody("orphan", []string{w.parent}, nil))
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if want := "dependencies must be other monitors of the same project"; rec.Code != http.StatusBadRequest || body["error"] != want {
		t.Fatalf("create = %d %s, want 400 {\"error\":%q}", rec.Code, rec.Body.String(), want)
	}
	if after := w.footprint("orphan"); after != (footprint{creates: before.creates, deletes: before.deletes}) {
		t.Fatalf("the refused create left %+v (before %+v): want no monitor, edge, link or audit record", after, before)
	}
}
