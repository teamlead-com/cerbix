package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// iter-0232 round 5 (a defect found by track "sets"): a project or its organization deleted between a
// create's access check and its transaction. The create's tenant lock found nothing to lock, and the
// INSERT met the missing project — 23503, answered 500 "internal error", by the single create and the
// multi-region set alike. A tenant gone by then is the access check's answer: 404 "not found", and
// nothing written.
//
// RACE TEST. Each case forces its interleaving with a holder transaction: the holder takes the tenant's
// row FOR UPDATE, the deletion queues behind it, the create (its access check already passed — a plain
// read the holder does not block) queues behind the deletion at its tenant lock; then the holder lets
// go, the deletion commits first, and the create finds its tenant gone.

// blockedBehind waits until n backends wait, directly or through one another, on holderPID; false when
// one of the done channels has an answer first (that step never queued).
func blockedBehind(ctx context.Context, conn *pgx.Conn, holderPID, n int, done ...<-chan struct{}) (bool, error) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var got int
		if err := conn.QueryRow(ctx, `WITH RECURSIVE chain(pid) AS (
			     SELECT a.pid FROM pg_stat_activity a WHERE $1 = ANY (pg_blocking_pids(a.pid))
			     UNION
			     SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY (pg_blocking_pids(a.pid)))
			 SELECT count(*) FROM chain`, holderPID).Scan(&got); err != nil {
			return false, err
		}
		if got >= n {
			return true, nil
		}
		for _, d := range done {
			select {
			case <-d:
				return false, nil
			default:
			}
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
	}
}

func TestCreateWhoseTenantIsDeletedMeanwhileAnswers404(t *testing.T) {
	d := newBoundsDB(t)
	for _, tc := range []struct {
		name, tenant string // tenant: "project" or "organization"
		set          bool
	}{
		{"a single create, the project deleted", "project", false},
		{"a single create, the organization deleted", "organization", false},
		{"a set, the project deleted", "project", true},
		{"a set, the organization deleted", "organization", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			org, err := d.st.CreateOrganization(ctx, d.uniq("gone"), "Gone")
			if err != nil {
				t.Fatal(err)
			}
			proj, err := d.st.CreateProject(ctx, org.ID, d.uniq("gone"), "Gone")
			if err != nil {
				t.Fatal(err)
			}
			path, body := "/api/v1/projects/"+proj.ID+"/monitors", d.monitorBody("orphan")
			if tc.set {
				path = fmt.Sprintf(setsPath, proj.ID)
				body = setBody(func(m []map[string]any, c map[string]any, _ map[string]any) {
					for _, x := range m {
						x["name"] = "orphan @ " + x["region"].(string)
					}
					c["name"] = "orphan"
				})
			}

			holder, err := pgx.Connect(ctx, d.conn.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close(context.Background())
			tx, err := holder.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background()) //nolint:errcheck
			var pid, one int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			lock, id := `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, proj.ID
			if tc.tenant == "organization" {
				lock, id = `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, org.ID
			}
			if err := tx.QueryRow(ctx, lock, id).Scan(&one); err != nil {
				t.Fatal(err)
			}

			deleted, derr := make(chan struct{}), error(nil)
			go func() {
				defer close(deleted)
				if tc.tenant == "organization" {
					derr = d.st.DeleteOrganization(ctx, org.ID, fixtureAuditActor)
				} else {
					derr = d.st.DeleteProject(ctx, org.ID, proj.ID, fixtureAuditActor)
				}
			}()
			if ok, err := blockedBehind(ctx, d.conn, pid, 1, deleted); err != nil || !ok {
				t.Fatalf("the deletion never queued behind the holder (%v): the interleaving was not forced", err)
			}
			created := make(chan struct{})
			var rec *httptest.ResponseRecorder
			go func() { defer close(created); rec = do(d.h, d.admin, http.MethodPost, path, body) }()
			if ok, err := blockedBehind(ctx, d.conn, pid, 2, created); err != nil || !ok {
				_ = tx.Rollback(ctx)
				<-created
				<-deleted
				t.Fatalf("the create never queued behind the deletion (%v; it answered %d %s): the interleaving was not forced",
					err, rec.Code, rec.Body.String())
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			<-deleted
			<-created
			if derr != nil {
				t.Fatalf("the deletion answered %v", derr)
			}
			var got map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != http.StatusNotFound || got["error"] != "not found" || len(got) != 1 {
				t.Fatalf("create = %d %s, want 404 {\"error\":\"not found\"}", rec.Code, rec.Body.String())
			}
			var monitors, audits int
			if err := d.conn.QueryRow(ctx, `SELECT count(*) FROM monitors WHERE project_id = $1`, proj.ID).Scan(&monitors); err != nil {
				t.Fatal(err)
			}
			// The project's deletion writes its own project.delete row in the organization's trail
			// (iter-0232 round 7, step 13); the refused create writes none.
			if err := d.conn.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE org_id = $1 AND action <> 'project.delete'`, org.ID).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if monitors != 0 || audits != 0 {
				t.Fatalf("after the refused create: %d monitors, %d audit records of the deleted tenant, want none", monitors, audits)
			}
		})
	}
}
