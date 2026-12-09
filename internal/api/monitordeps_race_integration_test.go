package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// iter-0232 round 4, item 10 (P1-1), over the REAL store and handler: a PATCH replacing a monitor's
// dependencies and the DELETE of its parent, forced into the interleaving that used to deadlock. A
// holder transaction locks the parent; the DELETE queues behind it, the PATCH behind the DELETE; the
// holder lets go. Before, the PATCH answered 500 (40P01 from the store). Now the DELETE answers 204
// and the PATCH 400 with the dependency sentence, the parent gone in the race.
func TestPatchDependsOnRacingTheParentsDeleteIsA400(t *testing.T) {
	d := newBoundsDB(t)
	create := func(name string) string {
		return d.createdID("create "+name, d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody(name)))
	}
	parent, child, other := create("db"), create("web"), create("cache")
	if rec := d.do(http.MethodPatch, "/api/v1/monitors/"+child, `{"depends_on":[`+js(parent)+`]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed the edge: %d %s", rec.Code, rec.Body.String())
	}

	holder, err := pgx.Connect(d.ctx, d.conn.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close(context.Background()) }()
	tx, err := holder.Begin(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var pid, one int
	if err := tx.QueryRow(d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(d.ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, parent).Scan(&one); err != nil {
		t.Fatal(err)
	}

	deleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { deleted <- d.do(http.MethodDelete, "/api/v1/monitors/"+parent, "") }()
	waitQueuedBehind(t, d, pid, 1, deleted)
	patched := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		patched <- d.do(http.MethodPatch, "/api/v1/monitors/"+child, `{"depends_on":[`+js(parent)+`,`+js(other)+`]}`)
	}()
	waitQueuedBehind(t, d, pid, 2, patched)
	if err := tx.Rollback(d.ctx); err != nil {
		t.Fatal(err)
	}

	del, pat := <-deleted, <-patched
	if del.Code != http.StatusNoContent {
		t.Fatalf("DELETE of the parent = %d %s, want 204", del.Code, del.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(pat.Body.Bytes(), &body)
	if want := "dependencies must be other monitors of the same project"; pat.Code != http.StatusBadRequest ||
		body["error"] != want || len(body) != 1 {
		t.Fatalf("PATCH after the parent's DELETE = %d %s, want 400 {\"error\":%q}", pat.Code, pat.Body.String(), want)
	}
}

// waitQueuedBehind polls until n backends wait, directly or through one another, on the holder's
// backend, for as long as the test's context lives (a slow machine is no failure). A request that
// answered without queueing (done) means the interleaving was not forced.
func waitQueuedBehind(t *testing.T, d *boundsDB, holderPID, n int, done <-chan *httptest.ResponseRecorder) {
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
		if got >= n {
			return
		}
		if len(done) > 0 {
			rec := <-done
			t.Fatalf("the interleaving was not forced: a request answered %d %s without queueing", rec.Code, rec.Body.String())
		}
		select {
		case <-d.ctx.Done():
			t.Fatalf("the interleaving was not forced: %d of %d requests queued", got, n)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
