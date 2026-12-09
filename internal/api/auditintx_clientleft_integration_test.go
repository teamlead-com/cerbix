package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/store"
)

// The client leaves right after the act committed (P3-R2-1, iter-0228): its audit row stands. Since
// iter-0232 round 7 (step 13) the row is written in the act's own transaction, so the act and its row
// commit together, before the client's leaving can reach either. Over the real store; the store
// wrapper cancels the request's context the moment the act's store method returns.

type leavingClientStore struct {
	*store.Store
	leave context.CancelFunc
}

func (s *leavingClientStore) ReplayDeadOutbox(ctx context.Context, id string, actor store.AuditActor) (int, error) {
	defer s.leave()
	return s.Store.ReplayDeadOutbox(ctx, id, actor)
}

func (s *leavingClientStore) ReplayAllDeadOutbox(ctx context.Context, actor store.AuditActor) (int, error) {
	defer s.leave()
	return s.Store.ReplayAllDeadOutbox(ctx, actor)
}

func (s *leavingClientStore) RevokeAgentToken(ctx context.Context, id string, actor store.AuditActor) (bool, error) {
	defer s.leave()
	return s.Store.RevokeAgentToken(ctx, id, actor)
}

// leaveAfterTheAct sends one request of the admin whose context the store cancels after the act.
func leaveAfterTheAct(t *testing.T, d *boundsDB, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), d.admin))
	t.Cleanup(cancel)
	h := quietHandler(&leavingClientStore{Store: d.st, leave: cancel}).Router()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil).WithContext(ctx))
	return rec
}

// wantOneRow asserts exactly one instance-level row of action naming the admin, with target.
func wantOneRow(t *testing.T, d *boundsDB, action, target string) {
	t.Helper()
	rows, err := d.conn.Query(d.ctx, `SELECT COALESCE(org_id::text, ''), COALESCE(actor_user_id::text, ''), target
		  FROM audit_logs WHERE action = $1`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var org, actor, tgt string
		if err := rows.Scan(&org, &actor, &tgt); err != nil {
			t.Fatal(err)
		}
		got = append(got, "org="+org+" actor="+actor+" target="+tgt)
	}
	if want := "org= actor=" + d.admin.UserID + " target=" + target; len(got) != 1 || got[0] != want {
		t.Fatalf("%s rows %q, want exactly [%q]", action, got, want)
	}
}

func deadOutboxEvent(t *testing.T, d *boundsDB) string {
	t.Helper()
	var id string
	if err := d.conn.QueryRow(d.ctx, `INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
		VALUES ('monitor_transition', '{}', 'dead', 10, 'boom') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAReplayCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	d := newBoundsDB(t)
	id := deadOutboxEvent(t, d)
	if rec := leaveAfterTheAct(t, d, http.MethodPost, "/api/v1/admin/outbox/dead/"+id+"/replay"); rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d %s, want 204", rec.Code, rec.Body.String())
	}
	wantOneRow(t, d, "outbox.replay", "event "+id)
}

func TestAReplayOfAllCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	d := newBoundsDB(t)
	deadOutboxEvent(t, d)
	deadOutboxEvent(t, d)
	if rec := leaveAfterTheAct(t, d, http.MethodPost, "/api/v1/admin/outbox/dead/replay-all"); rec.Code != http.StatusOK {
		t.Fatalf("replay all = %d %s, want 200", rec.Code, rec.Body.String())
	}
	wantOneRow(t, d, "outbox.replay_all", strconv.Itoa(2)+" events")
}

func TestAnActOutsideTheOutboxCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	d := newBoundsDB(t)
	tok, err := d.st.CreateAgentToken(d.ctx, "edge", "eu-1", store.HashToken("an-agent-secret"), fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	if rec := leaveAfterTheAct(t, d, http.MethodDelete, "/api/v1/agent-tokens/"+tok.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s, want 204", rec.Code, rec.Body.String())
	}
	wantOneRow(t, d, "agenttoken.revoke", "edge · region eu-1 · token "+tok.ID)
}
