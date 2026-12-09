package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// failingMembershipStore is the real store whose CreateMembership fails as a database outage does,
// once fail is set.
type failingMembershipStore struct {
	*store.Store
	fail error
}

func (s *failingMembershipStore) CreateMembership(ctx context.Context, m domain.Membership, actor store.AuditActor) (domain.Membership, error) {
	if s.fail != nil {
		return domain.Membership{}, s.fail
	}
	return s.Store.CreateMembership(ctx, m, actor)
}

// iter-0232 round 7, step 12 (round 6's open defect 2): POST …/members answered 400 "could not create
// membership" for EVERY error of CreateMembership, a database outage included. The request's own
// refusals — the memberships table's constraints: a grant the person already holds, a person who
// does not exist, a project not of the organization — keep that 400; a failure of the server is 500
// through serverError, so the general nets apply.
func TestAddingAMemberAnswers500ForAServerFailureAnd400ForTheRequestsRefusals(t *testing.T) {
	d := newBoundsDB(t)
	fs := &failingMembershipStore{Store: d.st}
	h := quietHandler(fs).Router()
	member, err := d.st.CreateLocalUser(d.ctx, "member@example.com", "Member", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.st.CreateOrganization(d.ctx, "other", "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := d.st.CreateProject(d.ctx, other.ID, "foreign", "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/organizations/" + d.orgID + "/members"

	if rec := do(h, d.admin, http.MethodPost, path, `{"user_id":`+js(member.ID)+`,"role":"viewer"}`); rec.Code != http.StatusCreated {
		t.Fatalf("first grant = %d %s, want 201", rec.Code, rec.Body.String())
	}
	for _, c := range []struct{ label, body string }{
		{"a grant the person already holds", `{"user_id":` + js(member.ID) + `,"role":"editor"}`},
		{"a person who does not exist", `{"user_id":"6f1c1b8e-0d7a-4f7e-9c55-3c1f6a2b9d10","role":"viewer"}`},
		{"a project of another organization", `{"user_id":` + js(member.ID) + `,"project_id":` + js(foreign.ID) + `,"role":"viewer"}`},
	} {
		wantRefusal(t, c.label, do(h, d.admin, http.MethodPost, path, c.body), http.StatusBadRequest, "could not create membership")
	}

	fs.fail = fmt.Errorf("store: create membership: %w", errors.New("store: begin: dial tcp 127.0.0.1:5432: connect: connection refused"))
	wantRefusal(t, "a grant while the database is down",
		do(h, d.admin, http.MethodPost, path, `{"user_id":`+js(member.ID)+`,"project_id":`+js(d.projID)+`,"role":"viewer"}`),
		http.StatusInternalServerError, "internal error")
}
