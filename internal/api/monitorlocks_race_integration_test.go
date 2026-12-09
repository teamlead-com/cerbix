package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/api"
)

// iter-0232 round 5, item 7 (P1-1), over the REAL store and handlers: a PATCH replacing a monitor's
// dependencies against a secret's rotation, its rename, and a composite's conversion into a service,
// each forced into the interleaving that used to close a cycle (the store's
// TestMonitorRowWritersDoNotDeadlockWithEachOther runs every pair of the paths; this is the API's
// answer for the pairs the owner named). A holder transaction locks a monitor row the first request
// takes in the middle of its row locks; the first request queues behind it, the PATCH behind the first
// or on its own; the holder lets go. Before, one of the two answered 500 (40P01 from the store). Now
// neither does: both succeed.
func TestPatchDependsOnRacingASecretOrAConversionIsNeverA500(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first is the request that queues first; want its status.
		first func(w lockWorld) (method, path, body string)
		want  int
		// hold is the row the holder takes: in the middle of the first request's row locks.
		hold func(w lockWorld) string
	}{
		{"the secret's rotation first", func(w lockWorld) (string, string, string) {
			return http.MethodPatch, "/api/v1/projects/" + w.d.projID + "/secrets/app-db", `{"value":"rotated"}`
		}, http.StatusNoContent, func(w lockWorld) string { return w.refs[1] }},
		{"the secret's rename first", func(w lockWorld) (string, string, string) {
			return http.MethodPatch, "/api/v1/projects/" + w.d.projID + "/secrets/app-db", `{"name":"app-db-renamed"}`
		}, http.StatusNoContent, func(w lockWorld) string { return w.refs[1] }},
		{"the composite's conversion first", func(w lockWorld) (string, string, string) {
			return http.MethodPost, "/api/v1/monitors/" + w.composite + "/convert-to-service",
				`{"sli":[` + js(w.refs[1]) + `,` + js(w.refs[3]) + `]}`
		}, http.StatusCreated, func(w lockWorld) string { return w.refs[1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLockWorld(t)
			holder, err := pgx.Connect(w.d.ctx, w.d.conn.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Close(context.Background()) }()
			tx, err := holder.Begin(w.d.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var pid, one int
			if err := tx.QueryRow(w.d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRow(w.d.ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, tc.hold(w)).Scan(&one); err != nil {
				t.Fatal(err)
			}

			method, path, body := tc.first(w)
			firstDone := make(chan *httptest.ResponseRecorder, 1)
			go func() { firstDone <- w.d.do(method, path, body) }()
			waitQueuedBehind(t, w.d, pid, 1, firstDone)
			// The edit of refs[3]: it depends on the spacer, refs[0] and the composite.
			patched := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				patched <- w.d.do(http.MethodPatch, "/api/v1/monitors/"+w.refs[3],
					`{"depends_on":[`+js(w.spacer)+`,`+js(w.refs[0])+`,`+js(w.composite)+`]}`)
			}()
			waitQueuedOrAnswered(t, w.d, pid, 2, patched)
			if err := tx.Rollback(w.d.ctx); err != nil {
				t.Fatal(err)
			}
			first, pat := <-firstDone, <-patched
			if first.Code != tc.want {
				t.Errorf("%s %s = %d %s, want %d", method, path, first.Code, first.Body.String(), tc.want)
			}
			if pat.Code != http.StatusOK {
				t.Errorf("PATCH depends_on = %d %s, want 200", pat.Code, pat.Body.String())
			}
		})
	}
}

// lockWorld is a project with a secret, four monitors that reference it (refs, in ascending id
// order), a spacer monitor and a composite over refs[1] and refs[3].
type lockWorld struct {
	d         *boundsDB
	refs      [4]string
	spacer    string
	composite string
}

func newLockWorld(t *testing.T) lockWorld {
	t.Helper()
	d := newBoundsDB(t)
	d.st.WithSecretsEnabled(true)
	d.h = api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithSecretsEnabled(true).Router()
	if rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/secrets", `{"name":"app-db","value":"s3cret"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create the secret = %d %s", rec.Code, rec.Body.String())
	}
	w := lockWorld{d: d}
	refs := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		refs = append(refs, d.createdID("create a ref monitor", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(d.uniq("ref"))+`,"type":"postgres","target":"db:5432","interval_seconds":60,"timeout_seconds":5,`+
				`"config":{"username":"cerbix","database":"app","password_ref":"app-db"}}`)))
	}
	sort.Strings(refs)
	copy(w.refs[:], refs)
	w.spacer = d.createdID("create the spacer", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("spacer")))
	w.composite = d.createdID("create the composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"edge","type":"composite","interval_seconds":60,"config":{"children":`+js(w.refs[1]+","+w.refs[3])+`,"mode":"all"}}`))
	return w
}

// waitQueuedOrAnswered is waitQueuedBehind for a request that may also answer without queueing — in
// the one lock order, the second request may take nothing the first holds.
func waitQueuedOrAnswered(t *testing.T, d *boundsDB, holderPID, n int, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	for {
		var got int
		if err := d.conn.QueryRow(d.ctx, `WITH RECURSIVE chain(pid) AS (
			     SELECT a.pid FROM pg_stat_activity a WHERE $1 = ANY (pg_blocking_pids(a.pid))
			     UNION
			     SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY (pg_blocking_pids(a.pid)))
			 SELECT count(*) FROM chain`, holderPID).Scan(&got); err != nil {
			t.Fatalf("waiting for %d queued requests: %v", n, err)
		}
		if got >= n || len(done) > 0 {
			return
		}
		select {
		case <-d.ctx.Done():
			t.Fatalf("%d of %d requests queued and none answered", got, n)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A conversion whose composite's children an edit changes between its read and its lock pass runs
// again (store.ConvertCompositeToService); when that happens in every one of its runs, it is refused
// with 409 and a fixed sentence — never a 500 (iter-0232 round 5). Each gap is forced: a holder takes
// the lowest child the run will lock, the run queues there, an edit adds a child below it and a new
// holder takes that child, the old holder lets go. Three edits, three runs, then the refusal; nothing
// is converted.
func TestAConversionWhoseChildrenKeepChangingIsA409(t *testing.T) {
	d := newBoundsDB(t)
	pool := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		pool = append(pool, d.createdID("create a child", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody(d.uniq("kid")))))
	}
	sort.Strings(pool)
	children := func(ids ...string) string {
		b, _ := json.Marshal(map[string]any{"config": map[string]string{"children": strings.Join(ids, ","), "mode": "all"}})
		return string(b)
	}
	// The composite above every child it will have (pool[0]..pool[4]): created again until its id is.
	var composite string
	for i := 0; ; i++ {
		composite = d.createdID("create the composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(d.uniq("edge"))+`,"type":"composite","interval_seconds":60,"config":{"children":`+js(pool[3]+","+pool[4])+`,"mode":"all"}}`))
		if composite > pool[4] {
			break
		}
		if i == 50 {
			t.Fatal("no composite above its children in 50 tries")
		}
	}
	hold := func(id string) (pgx.Tx, int) {
		c, err := pgx.Connect(d.ctx, d.conn.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		tx, err := c.Begin(d.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		var pid, one int
		if err := tx.QueryRow(d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(d.ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, id).Scan(&one); err != nil {
			t.Fatal(err)
		}
		return tx, pid
	}

	h, pid := hold(pool[3])
	converted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		converted <- d.do(http.MethodPost, "/api/v1/monitors/"+composite+"/convert-to-service", `{"sli":[`+js(pool[3])+`]}`)
	}()
	set := []string{pool[3], pool[4]}
	for _, added := range []string{pool[2], pool[1], pool[0]} {
		waitQueuedBehind(t, d, pid, 1, converted)
		set = append([]string{added}, set...)
		if rec := d.do(http.MethodPatch, "/api/v1/monitors/"+composite, children(set...)); rec.Code != http.StatusOK {
			t.Fatalf("the edit adding a child = %d %s", rec.Code, rec.Body.String())
		}
		next, nextPID := hold(added)
		if err := h.Rollback(d.ctx); err != nil {
			t.Fatal(err)
		}
		h, pid = next, nextPID
	}
	// The third run read two children and found three: refused without a fourth run.
	rec := <-converted
	_ = h.Rollback(d.ctx)
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if want := "the composite's children changed while it was being converted; try again"; rec.Code != http.StatusConflict ||
		body["error"] != want || len(body) != 1 {
		t.Fatalf("convert = %d %s, want 409 {\"error\":%q}", rec.Code, rec.Body.String(), want)
	}
	var services int
	if err := d.conn.QueryRow(d.ctx, `SELECT count(*) FROM services WHERE project_id = $1`, d.projID).Scan(&services); err != nil {
		t.Fatal(err)
	}
	if services != 0 {
		t.Fatalf("%d services after a refused conversion, want none", services)
	}
}

// A multi-region set whose members name parents out of id order, against a secret's rotation that
// locks those parents in id order (iter-0232 round 5): the rotation queues first at refs[1], holding
// refs[0]; the set comes second. Taken member after member, the set held refs[2] and waited for refs[0]
// while the rotation, let go, waited for refs[2]: 40P01, a 500. Now the set takes every parent in one
// pass in id order, and both succeed.
func TestASetCreateRacingASecretRotationIsNeverA500(t *testing.T) {
	w := newLockWorld(t)
	holder, err := pgx.Connect(w.d.ctx, w.d.conn.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close(context.Background()) }()
	tx, err := holder.Begin(w.d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var pid, one int
	if err := tx.QueryRow(w.d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(w.d.ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, w.refs[1]).Scan(&one); err != nil {
		t.Fatal(err)
	}
	rotated := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rotated <- w.d.do(http.MethodPatch, "/api/v1/projects/"+w.d.projID+"/secrets/app-db", `{"value":"rotated"}`)
	}()
	waitQueuedBehind(t, w.d, pid, 1, rotated)
	body := setBody(func(members []map[string]any, composite map[string]any, _ map[string]any) {
		members[0]["depends_on"] = []string{w.refs[2]}
		members[1]["depends_on"] = []string{w.refs[0]}
		composite["depends_on"] = []string{w.refs[3]}
	})
	created := make(chan *httptest.ResponseRecorder, 1)
	go func() { created <- w.d.do(http.MethodPost, fmt.Sprintf(setsPath, w.d.projID), body) }()
	waitQueuedOrAnswered(t, w.d, pid, 2, created)
	if err := tx.Rollback(w.d.ctx); err != nil {
		t.Fatal(err)
	}
	rot, set := <-rotated, <-created
	if rot.Code != http.StatusNoContent {
		t.Errorf("PATCH the secret = %d %s, want 204", rot.Code, rot.Body.String())
	}
	if set.Code != http.StatusCreated {
		t.Errorf("POST the set = %d %s, want 201", set.Code, set.Body.String())
	}
}
