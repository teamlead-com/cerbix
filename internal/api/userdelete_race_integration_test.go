package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/totp"
)

// iter-0232 round 6, item 10, over the REAL store and handlers: a request about a person — or BY a
// person — racing that person's deletion. A holder transaction locks one of the person's memberships;
// the admin's DELETE of the person queues behind it inside its cascade, holding the user's row FOR
// UPDATE; the request queues behind the DELETE at the user's row (a lock of its own, or a foreign key);
// the holder lets go and the DELETE commits. Whatever the request answers, it is never a 500.

// userDeleteRace holds the membership, sends the admin's DELETE of userID, then the request, lets go,
// and returns both answers.
func userDeleteRace(t *testing.T, d *boundsDB, membershipID, userID string, request func() *httptest.ResponseRecorder) (del, req *httptest.ResponseRecorder) {
	t.Helper()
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
	if err := tx.QueryRow(d.ctx, `SELECT 1 FROM memberships WHERE id = $1 FOR UPDATE`, membershipID).Scan(&one); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { deleted <- d.do(http.MethodDelete, "/api/v1/admin/users/"+userID, "") }()
	waitQueuedBehind(t, d, pid, 1, deleted)
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- request() }()
	waitQueuedBehind(t, d, pid, 2, answered)
	if err := tx.Rollback(d.ctx); err != nil {
		t.Fatal(err)
	}
	del, req = <-deleted, <-answered
	if del.Code != http.StatusNoContent {
		t.Fatalf("DELETE of the person = %d %s, want 204", del.Code, del.Body.String())
	}
	return del, req
}

// leavingPerson is a person with a membership in an organization of their own — the row the holder
// locks — and that membership's id.
func leavingPerson(t *testing.T, d *boundsDB, email string) (userID, membershipID string) {
	t.Helper()
	u, err := d.st.CreateLocalUser(d.ctx, email, "Leaving "+email, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	org, err := d.st.CreateOrganization(d.ctx, d.uniq("elsewhere"), "Elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.st.CreateMembership(d.ctx, domain.Membership{UserID: u.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID, m.ID
}

func TestRequestsRacingAPersonsDeletionAreNever500(t *testing.T) {
	// EnableTOTP: the handler reads the pending secret, the store then finds the user gone. That is the
	// route's own answer for a person with nothing to confirm, not a server failure.
	t.Run("two-factor enable by the person", func(t *testing.T) {
		d := newBoundsDB(t)
		u, m := leavingPerson(t, d, "totp@example.com")
		secret, err := totp.GenerateSecret()
		if err != nil {
			t.Fatal(err)
		}
		if err := d.st.SetTOTPSecret(d.ctx, u, secret); err != nil {
			t.Fatal(err)
		}
		code, err := totp.Code(secret, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, rec := userDeleteRace(t, d, m, u, func() *httptest.ResponseRecorder {
			return do(d.h, authz.Principal{UserID: u}, http.MethodPost, "/api/v1/me/totp/enable", `{"code":`+js(code)+`}`)
		})
		wantRefusal(t, "two-factor enable after the person's DELETE", rec, http.StatusBadRequest, "start enrollment first")
	})
	// CreateMembership: the user's foreign key meets the person gone (23503); the route answers every
	// refusal of the store with one 400.
	t.Run("organization membership of the person", func(t *testing.T) {
		d := newBoundsDB(t)
		u, m := leavingPerson(t, d, "member@example.com")
		_, rec := userDeleteRace(t, d, m, u, func() *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/members", `{"user_id":`+js(u)+`,"role":"org_admin"}`)
		})
		wantRefusal(t, "membership after the person's DELETE", rec, http.StatusBadRequest, "could not create membership")
	})
	// CreateProjectMembership: the same foreign key, already mapped to the unknown user's 400.
	t.Run("project membership of the person", func(t *testing.T) {
		d := newBoundsDB(t)
		u, m := leavingPerson(t, d, "project-member@example.com")
		_, rec := userDeleteRace(t, d, m, u, func() *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/members", `{"user_id":`+js(u)+`,"role":"viewer"}`)
		})
		wantRefusal(t, "project membership after the person's DELETE", rec, http.StatusBadRequest, "unknown user")
	})
	// An audited write BY the person: its audit row names them (audit_logs.actor_user_id), and that
	// foreign key meets them gone (23503). The person no longer exists: the answer a request of theirs
	// gets from here on, 401, and nothing of the write is kept.
	t.Run("audited write by the person", func(t *testing.T) {
		d := newBoundsDB(t)
		mon := d.newMonitor()
		u, m := leavingPerson(t, d, "actor@example.com")
		_, rec := userDeleteRace(t, d, m, u, func() *httptest.ResponseRecorder {
			return do(d.h, authz.Principal{UserID: u, IsGlobalAdmin: true}, http.MethodPatch, "/api/v1/monitors/"+mon,
				`{"name":"renamed by a person being deleted"}`)
		})
		wantRefusal(t, "audited write after the person's DELETE", rec, http.StatusUnauthorized, "unauthorized")
		if got := d.stored("monitors", "name", mon); got == "renamed by a person being deleted" {
			t.Fatal("the write of a person deleted while it ran was kept")
		}
	})
}
