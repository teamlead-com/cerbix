package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/prober"
	"github.com/teamlead-com/cerbix/internal/scheduler"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
	"github.com/teamlead-com/cerbix/internal/worker"
)

// storeFixtureActor is the principal these tests act as on the store's principal doors.
var storeFixtureActor = store.AuditActor{ViaToken: true, Label: "token:fixture"}

// These tests require a real Postgres. They are opt-in via CERBIX_TEST_DATABASE_DSN
// and skipped otherwise, so default `go test ./...` and CI stay hermetic.
// upsertHuman is the fixture form of the interactive OIDC provisioning (sec-hardening-2 H-1); the
// machine-turned-human report is irrelevant to the fixtures that use it.
func upsertHuman(ctx context.Context, st *store.Store, issuer, sub, email, name string) (domain.User, error) {
	u, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, issuer, sub, email, name)
	return u, err
}

func testStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run store integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return st, ctx
}

func TestOrgProjectUserMembershipRoundTrip(t *testing.T) {
	st, ctx := testStore(t)

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	got, err := st.GetOrganization(ctx, org.ID)
	if err != nil || got.Slug != "acme" {
		t.Fatalf("get org: %v %+v", err, got)
	}

	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := st.GetProject(ctx, proj.ID); err != nil {
		t.Fatalf("get project: %v", err)
	}

	// JIT upsert is idempotent by oidc_sub and refreshes mutable fields.
	u1, err := upsertHuman(ctx, st, "https://idp.test", "sub-1", "a@x.com", "A")
	if err != nil {
		t.Fatalf("upsert user: %v", err)
	}
	u2, err := upsertHuman(ctx, st, "https://idp.test", "sub-1", "a2@x.com", "A2")
	if err != nil {
		t.Fatalf("re-upsert user: %v", err)
	}
	if u1.ID != u2.ID {
		t.Fatalf("upsert changed id: %s != %s", u1.ID, u2.ID)
	}
	if u2.Email != "a2@x.com" || u2.DisplayName != "A2" {
		t.Fatalf("upsert did not refresh fields: %+v", u2)
	}

	m, err := st.CreateMembership(ctx, domain.Membership{
		UserID: u1.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create membership: %v", err)
	}
	if m.Scope() != domain.ScopeOrg {
		t.Fatalf("expected org scope, got %s", m.Scope())
	}
}

func TestUpsertUserByOIDCIdentity(t *testing.T) {
	st, ctx := testStore(t)

	// Same subject from two different issuers must map to DISTINCT accounts —
	// keying on the subject alone would let issuer B take over issuer A's user.
	a, err := upsertHuman(ctx, st, "https://idp-a", "shared-sub", "a@x", "A")
	if err != nil {
		t.Fatalf("upsert A: %v", err)
	}
	b, err := upsertHuman(ctx, st, "https://idp-b", "shared-sub", "b@x", "B")
	if err != nil {
		t.Fatalf("upsert B: %v", err)
	}
	if a.ID == b.ID {
		t.Fatalf("same sub from different issuers collided into one user: %s", a.ID)
	}
	// Re-upsert of the same identity is idempotent (updates in place).
	a2, err := upsertHuman(ctx, st, "https://idp-a", "shared-sub", "a2@x", "A2")
	if err != nil {
		t.Fatalf("re-upsert A: %v", err)
	}
	if a2.ID != a.ID || a2.Email != "a2@x" {
		t.Fatalf("re-upsert not idempotent/refreshing: %+v (want id %s)", a2, a.ID)
	}

	// Legacy claim: a row provisioned before the issuer column (issuer NULL) is
	// adopted by the current issuer on the owner's next login, preserving the id.
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("raw connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var legacyID string
	if err := conn.QueryRow(ctx,
		`INSERT INTO users (oidc_sub, email, display_name) VALUES ('legacy-sub', 'l@x', 'L') RETURNING id`,
	).Scan(&legacyID); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	claimed, err := upsertHuman(ctx, st, "https://idp-a", "legacy-sub", "l2@x", "L2")
	if err != nil {
		t.Fatalf("claim legacy: %v", err)
	}
	if claimed.ID != legacyID {
		t.Fatalf("legacy claim created a new user %s instead of adopting %s", claimed.ID, legacyID)
	}
	var issuer *string
	if err := conn.QueryRow(ctx, `SELECT oidc_issuer FROM users WHERE id = $1`, legacyID).Scan(&issuer); err != nil {
		t.Fatalf("read claimed issuer: %v", err)
	}
	if issuer == nil || *issuer != "https://idp-a" {
		t.Fatalf("legacy issuer not claimed: %v", issuer)
	}
}

func TestGetNotFound(t *testing.T) {
	st, ctx := testStore(t)
	if _, err := st.GetOrganization(ctx, "00000000-0000-0000-0000-000000000000"); err != store.ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestTenantIsolation(t *testing.T) {
	st, ctx := testStore(t)

	acme, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	globex, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	lApi, err := st.CreateProject(ctx, acme.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	lAuth, err := st.CreateProject(ctx, acme.ID, "orders", "Orders")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	_, err = st.CreateProject(ctx, globex.ID, "file-service", "File Service")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// alice: org-level member of Acme → sees Acme + all its projects only.
	alice, err := upsertHuman(ctx, st, "https://idp.test", "alice", "alice@x", "Alice")
	if err != nil {
		t.Fatalf("upsert user alice: %v", err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{
		UserID: alice.ID, OrgID: acme.ID, Role: domain.RoleViewer,
	}, storeFixtureActor); err != nil {
		t.Fatalf("alice membership: %v", err)
	}

	// bob: project-level member of Acme/api only → sees just that project.
	bob, err := upsertHuman(ctx, st, "https://idp.test", "bob", "bob@x", "Bob")
	if err != nil {
		t.Fatalf("upsert user bob: %v", err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{
		UserID: bob.ID, OrgID: acme.ID, ProjectID: lApi.ID, Role: domain.RoleProjectAdmin,
	}, storeFixtureActor); err != nil {
		t.Fatalf("bob membership: %v", err)
	}

	aliceOrgs, err := st.ListOrganizationsForUser(ctx, alice.ID)
	if err != nil {
		t.Fatalf("ListOrganizationsForUser: %v", err)
	}
	if len(aliceOrgs) != 1 || aliceOrgs[0].ID != acme.ID {
		t.Fatalf("alice orgs = %+v, want only Acme", aliceOrgs)
	}
	aliceProjects, err := st.ListProjectsForUser(ctx, alice.ID)
	if err != nil {
		t.Fatalf("ListProjectsForUser: %v", err)
	}
	if len(aliceProjects) != 2 {
		t.Fatalf("alice should see 2 Acme projects, got %d", len(aliceProjects))
	}

	bobProjects, err := st.ListProjectsForUser(ctx, bob.ID)
	if err != nil {
		t.Fatalf("ListProjectsForUser: %v", err)
	}
	if len(bobProjects) != 1 || bobProjects[0].ID != lApi.ID {
		t.Fatalf("bob projects = %+v, want only Acme/api", bobProjects)
	}
	bobOrgs, err := st.ListOrganizationsForUser(ctx, bob.ID)
	if err != nil {
		t.Fatalf("ListOrganizationsForUser: %v", err)
	}
	if len(bobOrgs) != 1 || bobOrgs[0].ID != acme.ID {
		t.Fatalf("bob orgs = %+v, want Acme", bobOrgs)
	}

	_ = lAuth // referenced for clarity above
}

func TestListAndAdminHelpers(t *testing.T) {
	st, ctx := testStore(t)

	acme, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	globex, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	_, err = st.CreateProject(ctx, acme.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	_, err = st.CreateProject(ctx, acme.ID, "webhook", "Webhook")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// ListOrganizations returns all (global-admin view).
	orgs, err := st.ListOrganizations(ctx)
	if err != nil || len(orgs) != 2 {
		t.Fatalf("list orgs = %+v (err %v), want 2", orgs, err)
	}

	// ListProjectsByOrg is org-scoped.
	limProjects, err := st.ListProjectsByOrg(ctx, acme.ID)
	if err != nil || len(limProjects) != 2 {
		t.Fatalf("acme projects = %+v (err %v), want 2", limProjects, err)
	}
	if p, err := st.ListProjectsByOrg(ctx, globex.ID); err != nil {
		t.Fatalf("ListProjectsByOrg: %v", err)
	} else if len(p) != 0 {
		t.Fatalf("globex projects = %+v, want 0", p)
	}

	// User lookups + global-admin toggle.
	u, err := upsertHuman(ctx, st, "https://idp.test", "carol", "carol@x", "Carol")
	if err != nil {
		t.Fatalf("upsert user u: %v", err)
	}
	bySub, err := st.GetUserByOIDCSub(ctx, "carol")
	if err != nil || bySub.ID != u.ID {
		t.Fatalf("get by sub = %+v (err %v)", bySub, err)
	}
	if _, err := st.GetUserByOIDCSub(ctx, "nobody"); err != store.ErrNotFound {
		t.Fatalf("expected ErrNotFound for missing sub, got %v", err)
	}
	if err := st.SetGlobalAdmin(ctx, u.ID, true); err != nil {
		t.Fatalf("set global admin: %v", err)
	}
	if got, err := st.GetUser(ctx, u.ID); err != nil {
		t.Fatalf("GetUser: %v", err)
	} else if !got.IsGlobalAdmin {
		t.Fatal("global admin flag not persisted")
	}
	if err := st.SetGlobalAdmin(ctx, "00000000-0000-0000-0000-000000000000", true); err != store.ErrNotFound {
		t.Fatalf("set global admin on missing user = %v, want store.ErrNotFound", err)
	}

	// Memberships listing (org- and project-level).
	proj := limProjects[0]
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: u.ID, OrgID: acme.ID, Role: domain.RoleEditor}, storeFixtureActor); err != nil {
		t.Fatalf("org membership: %v", err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: u.ID, OrgID: acme.ID, ProjectID: proj.ID, Role: domain.RoleViewer}, storeFixtureActor); err != nil {
		t.Fatalf("project membership: %v", err)
	}
	ms, err := st.ListMembershipsForUser(ctx, u.ID)
	if err != nil || len(ms) != 2 {
		t.Fatalf("memberships = %+v (err %v), want 2", ms, err)
	}

	if _, err := st.GetProject(ctx, "00000000-0000-0000-0000-000000000000"); err != store.ErrNotFound {
		t.Fatalf("get missing project = %v, want store.ErrNotFound", err)
	}
}

func TestCreateMembershipRejectsInvalidDomain(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	u, err := upsertHuman(ctx, st, "https://idp.test", "dave", "dave@x", "Dave")
	if err != nil {
		t.Fatalf("upsert user u: %v", err)
	}
	// project_admin at org scope is rejected by domain.Validate before any SQL.
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: u.ID, OrgID: org.ID, Role: domain.RoleProjectAdmin}, storeFixtureActor); err == nil {
		t.Fatal("expected domain validation error for project_admin at org scope")
	}
}

func TestSessionLifecycle(t *testing.T) {
	st, ctx := testStore(t)
	u, err := upsertHuman(ctx, st, "https://idp.test", "sess-user", "s@x", "S")
	if err != nil {
		t.Fatalf("upsert user u: %v", err)
	}

	sess, err := st.CreateSession(ctx, u.ID, "raw-token-1", time.Now().Add(time.Hour))
	if err != nil || sess.UserID != u.ID {
		t.Fatalf("create session: %v %+v", err, sess)
	}
	got, err := st.SessionByToken(ctx, "raw-token-1")
	if err != nil || got.ID != sess.ID {
		t.Fatalf("session by token: %v %+v", err, got)
	}
	// Wrong token → not found.
	if _, err := st.SessionByToken(ctx, "nope"); err != store.ErrNotFound {
		t.Fatalf("bad token = %v, want ErrNotFound", err)
	}
	// Expired session is not returned.
	if _, err := st.CreateSession(ctx, u.ID, "expired", time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("create expired: %v", err)
	}
	if _, err := st.SessionByToken(ctx, "expired"); err != store.ErrNotFound {
		t.Fatalf("expired token = %v, want ErrNotFound", err)
	}
	n, err := st.DeleteExpiredSessions(ctx)
	if err != nil || n < 1 {
		t.Fatalf("delete expired = %d (err %v)", n, err)
	}
	// Delete live session.
	if err := st.DeleteSession(ctx, "raw-token-1"); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := st.SessionByToken(ctx, "raw-token-1"); err != store.ErrNotFound {
		t.Fatal("session should be gone")
	}
}

func TestDeleteSessionsByUser(t *testing.T) {
	st, ctx := testStore(t)
	u, err := upsertHuman(ctx, st, "https://idp.test", "multi-sess", "m@x", "M")
	if err != nil {
		t.Fatalf("upsert user u: %v", err)
	}
	other, err := upsertHuman(ctx, st, "https://idp.test", "other-user", "o@x", "O")
	if err != nil {
		t.Fatalf("upsert user other: %v", err)
	}
	mk := func(uid, tok string) {
		if _, err := st.CreateSession(ctx, uid, tok, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("create session %s: %v", tok, err)
		}
	}
	mk(u.ID, "cur")   // the caller's current session
	mk(u.ID, "phone") // another device
	mk(u.ID, "old")   // a stale/stolen session
	mk(other.ID, "someone-else")

	// Password change: keep the current session, drop the user's others.
	n, err := st.DeleteSessionsByUser(ctx, u.ID, "cur")
	if err != nil || n != 2 {
		t.Fatalf("delete-except-current = %d (err %v), want 2", n, err)
	}
	if _, err := st.SessionByToken(ctx, "cur"); err != nil {
		t.Fatalf("current session must survive: %v", err)
	}
	for _, tok := range []string{"phone", "old"} {
		if _, err := st.SessionByToken(ctx, tok); err != store.ErrNotFound {
			t.Fatalf("session %q should be gone, got %v", tok, err)
		}
	}
	// Another user's session is untouched.
	if _, err := st.SessionByToken(ctx, "someone-else"); err != nil {
		t.Fatalf("other user's session must be untouched: %v", err)
	}
	// Blank exception drops all remaining sessions for the user.
	if n, err := st.DeleteSessionsByUser(ctx, u.ID, ""); err != nil || n != 1 {
		t.Fatalf("delete-all = %d (err %v), want 1 (the current one)", n, err)
	}
	if _, err := st.SessionByToken(ctx, "cur"); err != store.ErrNotFound {
		t.Fatal("delete-all should have removed the current session too")
	}
}

func TestAuthFlowConsumedOnce(t *testing.T) {
	st, ctx := testStore(t)
	flow := store.AuthFlow{State: "st-1", Nonce: "n", PKCEVerifier: "v", RedirectTo: "/x", ExpiresAt: time.Now().Add(time.Minute)}
	if err := st.CreateAuthFlow(ctx, flow); err != nil {
		t.Fatalf("create flow: %v", err)
	}
	got, err := st.TakeAuthFlow(ctx, "st-1")
	if err != nil || got.Nonce != "n" || got.RedirectTo != "/x" {
		t.Fatalf("take flow: %v %+v", err, got)
	}
	// Second take fails: single-use.
	if _, err := st.TakeAuthFlow(ctx, "st-1"); err != store.ErrNotFound {
		t.Fatalf("second take = %v, want ErrNotFound", err)
	}
	// Expired flow is not returned.
	if err := st.CreateAuthFlow(ctx, store.AuthFlow{State: "st-2", Nonce: "n", PKCEVerifier: "v", ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatalf("CreateAuthFlow: %v", err)
	}
	if _, err := st.TakeAuthFlow(ctx, "st-2"); err != store.ErrNotFound {
		t.Fatalf("expired take = %v, want ErrNotFound", err)
	}
	if _, err := st.DeleteExpiredAuthFlows(ctx); err != nil {
		t.Fatalf("delete expired flows: %v", err)
	}
}

func TestListMembershipsByOrg(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	ua, err := upsertHuman(ctx, st, "https://idp.test", "a", "a@x", "A")
	if err != nil {
		t.Fatalf("upsert user ua: %v", err)
	}
	ub, err := upsertHuman(ctx, st, "https://idp.test", "b", "b@x", "B")
	if err != nil {
		t.Fatalf("upsert user ub: %v", err)
	}
	_, err = st.CreateMembership(ctx, domain.Membership{UserID: ua.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateMembership: %v", err)
	}
	_, err = st.CreateMembership(ctx, domain.Membership{UserID: ub.ID, OrgID: org.ID, ProjectID: proj.ID, Role: domain.RoleViewer}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateMembership: %v", err)
	}

	members, err := st.ListMembershipsByOrg(ctx, org.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members = %+v (err %v), want 2", members, err)
	}
}

func TestMonitorCRUDAndHeartbeats(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "health", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 30, TimeoutSeconds: 5, Conditions: []string{"[STATUS] == 200"}, Enabled: true, AutoIncident: true,
		Tags: []string{"env:prod", "team:api"}, Region: "geo1",
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	if mon.Status != domain.StatusPending {
		t.Fatalf("new monitor status = %q, want pending", mon.Status)
	}
	if !mon.AutoIncident {
		t.Fatal("created monitor should keep AutoIncident=true")
	}
	if len(mon.Tags) != 2 || mon.Tags[0] != "env:prod" {
		t.Fatalf("tags should round-trip: %#v", mon.Tags)
	}
	if mon.Region != "geo1" {
		t.Fatalf("region should round-trip: %q", mon.Region)
	}
	// ListRegions includes core (always) plus any region in use.
	regions, err := st.ListRegions(ctx)
	if err != nil {
		t.Fatalf("list regions: %v", err)
	}
	if len(regions) != 2 || regions[0] != "core" || regions[1] != "geo1" {
		t.Fatalf("regions = %#v, want [core geo1]", regions)
	}
	got, err := st.GetMonitor(ctx, mon.ID)
	if err != nil || len(got.Conditions) != 1 || got.Conditions[0] != "[STATUS] == 200" {
		t.Fatalf("get monitor: %v %+v", err, got)
	}
	if !got.AutoIncident {
		t.Fatalf("AutoIncident should round-trip true: %+v", got)
	}
	// Toggle auto-incident off via UpdateMonitor.
	mon.AutoIncident = false
	if upd, err := st.UpdateMonitor(ctx, mon); err != nil || upd.AutoIncident {
		t.Fatalf("update AutoIncident=false: err=%v got=%+v", err, upd)
	}
	if reread, err := st.GetMonitor(ctx, mon.ID); err != nil {
		t.Fatalf("GetMonitor: %v", err)
	} else if reread.AutoIncident {
		t.Fatalf("AutoIncident should persist false: %+v", reread)
	}
	if list, err := st.ListMonitorsByProject(ctx, proj.ID); err != nil {
		t.Fatalf("ListMonitorsByProject: %v", err)
	} else if len(list) != 1 {
		t.Fatalf("list monitors = %d, want 1", len(list))
	}
	if enabled, err := st.ListEnabledMonitors(ctx); err != nil {
		t.Fatalf("ListEnabledMonitors: %v", err)
	} else if len(enabled) != 1 {
		t.Fatalf("enabled monitors = %d, want 1", len(enabled))
	}

	// Heartbeats.
	if _, err := st.LatestHeartbeat(ctx, mon.ID); err != store.ErrNotFound {
		t.Fatalf("no heartbeat yet should be ErrNotFound, got %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := st.InsertHeartbeat(ctx, domain.Heartbeat{MonitorID: mon.ID, Up: i%2 == 0, LatencyMS: int64(i), Code: 200}); err != nil {
			t.Fatalf("insert heartbeat: %v", err)
		}
	}
	recent, err := st.ListRecentHeartbeats(ctx, mon.ID, 10)
	if err != nil || len(recent) != 3 {
		t.Fatalf("recent heartbeats = %d (err %v), want 3", len(recent), err)
	}
	if _, err := st.LatestHeartbeat(ctx, mon.ID); err != nil {
		t.Fatalf("latest heartbeat: %v", err)
	}

	if _, err := st.SetMonitorStatus(ctx, mon.ID, domain.StatusUp); err != nil {
		t.Fatalf("set status: %v", err)
	}
	if got, err := st.GetMonitor(ctx, mon.ID); err != nil {
		t.Fatalf("GetMonitor: %v", err)
	} else if got.Status != domain.StatusUp {
		t.Fatalf("status not persisted: %q", got.Status)
	}
	if err := st.DeleteMonitor(ctx, mon.ID); err != nil {
		t.Fatalf("delete monitor: %v", err)
	}
	if _, err := st.GetMonitor(ctx, mon.ID); err != store.ErrNotFound {
		t.Fatal("monitor should be gone")
	}
}

func TestLeadershipMutualExclusion(t *testing.T) {
	st, ctx := testStore(t)
	key := testdb.LockKey()

	// Each won leadership is released in a Cleanup registered at once (iter-0229 F): a stop while
	// one is held would otherwise keep its connection out of the pool, and the store's Close would
	// wait for it until the package timeout.
	// FR-049: the scheduler's session constructor. Release is idempotent, so the Cleanup may run
	// after the test released early.
	s1, ok1, err := st.TryBecomeLongLivedLeader(ctx, key, store.LeaderHolderScheduler)
	if err != nil || !ok1 {
		t.Fatalf("first acquire: ok=%v err=%v", ok1, err)
	}
	t.Cleanup(s1.Release)
	// The leader's liveness check reports the lock is still held.
	if held, err := s1.Check(ctx); err != nil || !held {
		t.Fatalf("check while held: held=%v err=%v, want true", held, err)
	}
	// A second attempt on the same key must fail while held.
	s2, ok2, err := st.TryBecomeLongLivedLeader(ctx, key, store.LeaderHolderScheduler)
	if err != nil {
		t.Fatalf("second acquire err: %v", err)
	}
	if ok2 {
		s2.Release()
		t.Fatal("second acquire should fail while lock held")
	}
	s1.Release()
	// After release, it can be acquired again.
	s3, ok3, err := st.TryBecomeLongLivedLeader(ctx, key, store.LeaderHolderScheduler)
	if err != nil || !ok3 {
		t.Fatalf("re-acquire after release: ok=%v err=%v", ok3, err)
	}
	s3.Release()
}

func TestCheckingPipelineEndToEnd(t *testing.T) {
	st, _ := testStore(t)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK"))
	}))
	defer target.Close()

	setup, cancelSetup := context.WithTimeout(context.Background(), 10*time.Second)
	org, err := st.CreateOrganization(setup, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(setup, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(setup, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "health", Type: domain.MonitorHTTP, Target: target.URL,
		IntervalSeconds: 1, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	cancelSetup()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp := dispatch.NewInProc(16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go scheduler.New(scheduler.NewStoreAdapter(st), disp, logger).Run(ctx)
	go worker.New(disp, prober.NewRunner(), 2, logger).Run(ctx)
	go ingest.New(st, disp, nil, logger).Run(ctx)

	// Poll until a heartbeat is recorded and the monitor is marked up.
	deadline := time.Now().Add(6 * time.Second)
	for {
		poll, cancelPoll := context.WithTimeout(context.Background(), 2*time.Second)
		hb, err := st.LatestHeartbeat(poll, mon.ID)
		got, gerr := st.GetMonitor(poll, mon.ID)
		cancelPoll()
		if err == nil && gerr == nil && hb.Up && got.Status == domain.StatusUp {
			return // success
		}
		if time.Now().After(deadline) {
			t.Fatalf("pipeline did not produce an up heartbeat in time (hb=%+v err=%v status=%q, monitor read: %v)", hb, err, got.Status, gerr)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestLocalUsersCoexistWithOIDC(t *testing.T) {
	st, ctx := testStore(t)

	// OIDC user (oidc_sub set, no password).
	oidcUser, err := upsertHuman(ctx, st, "https://idp.test", "kc-1", "oidc@x", "OIDC")
	if err != nil {
		t.Fatalf("oidc user: %v", err)
	}
	if _, err := st.PasswordHashByID(ctx, oidcUser.ID); err != store.ErrNotFound {
		t.Fatalf("oidc user should have no password: %v", err)
	}

	// Local user (password, no oidc_sub).
	local, err := st.CreateLocalUser(ctx, "local@x", "Local", "hash-abc", true)
	if err != nil {
		t.Fatalf("local user: %v", err)
	}
	if local.OIDCSub != "" {
		t.Fatalf("local user should have empty oidc_sub, got %q", local.OIDCSub)
	}
	got, err := st.GetUser(ctx, local.ID)
	if err != nil || !got.IsGlobalAdmin {
		t.Fatalf("get local user: %v %+v", err, got)
	}

	// Credential lookup + password change.
	cred, err := st.LocalCredentialByEmail(ctx, "local@x")
	if err != nil || cred.UserID != local.ID || cred.PasswordHash != "hash-abc" {
		t.Fatalf("local credential: %v %+v", err, cred)
	}
	if _, err := st.LocalCredentialByEmail(ctx, "oidc@x"); err != store.ErrNotFound {
		t.Fatalf("oidc email should not resolve as local credential: %v", err)
	}
	if _, err := st.ChangePassword(ctx, local.ID, "hash-xyz", ""); err != nil {
		t.Fatalf("change password: %v", err)
	}
	if h, err := st.PasswordHashByID(ctx, local.ID); err != nil {
		t.Fatalf("PasswordHashByID: %v", err)
	} else if h != "hash-xyz" {
		t.Fatalf("password not updated: %q", h)
	}

	if n, err := st.CountUsers(ctx); err != nil {
		t.Fatalf("CountUsers: %v", err)
	} else if n != 2 {
		t.Fatalf("count users = %d, want 2", n)
	}
}

func TestSLAAndMaintenanceExclusion(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "health", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	// 4 heartbeats (~now): 3 up, 1 down.
	for _, up := range []bool{true, true, false, true} {
		if err := st.InsertHeartbeat(ctx, domain.Heartbeat{MonitorID: mon.ID, Up: up, LatencyMS: 10}); err != nil {
			t.Fatalf("insert heartbeat: %v", err)
		}
	}

	since := time.Now().Add(-24 * time.Hour)
	c, err := st.MonitorSLI(ctx, mon.ID, since)
	if err != nil || c.Total != 4 || c.Up != 3 {
		t.Fatalf("monitor sli = %+v (err %v), want total=4 up=3", c, err)
	}

	// A maintenance window covering "now" excludes all four heartbeats.
	now := time.Now()
	if _, err := st.SeedMaintenanceWindowForTest(ctx, domain.MaintenanceWindow{
		ProjectID: proj.ID, MonitorID: mon.ID,
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Reason: "upgrade",
	}); err != nil {
		t.Fatalf("create maintenance: %v", err)
	}
	c, err = st.MonitorSLI(ctx, mon.ID, since)
	if err != nil || c.Total != 0 {
		t.Fatalf("with maintenance sli = %+v (err %v), want total=0 (all excluded)", c, err)
	}

	// Project-level SLI sees the same exclusion.
	pc, err := st.ProjectSLI(ctx, proj.ID, since)
	if err != nil || pc.Total != 0 {
		t.Fatalf("project sli = %+v (err %v), want total=0", pc, err)
	}
}

func TestSLATargetUpsert(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "h", Type: domain.MonitorHTTP, Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	if _, err := st.GetMonitorSLATarget(ctx, mon.ID, "30d"); err != store.ErrNotFound {
		t.Fatalf("no target yet → ErrNotFound, got %v", err)
	}
	t1, err := st.UpsertMonitorSLATarget(ctx, mon.ID, "30d", 99.9, false, nil)
	if err != nil || t1.Objective != 99.9 {
		t.Fatalf("upsert: %v %+v", err, t1)
	}
	// Upsert again updates objective + burn flag in place (unique monitor+window).
	t2, err := st.UpsertMonitorSLATarget(ctx, mon.ID, "30d", 99.95, true, nil)
	if err != nil || t2.ID != t1.ID || t2.Objective != 99.95 || !t2.BurnAlertEnabled {
		t.Fatalf("re-upsert: %v %+v", err, t2)
	}
	got, err := st.GetMonitorSLATarget(ctx, mon.ID, "30d")
	if err != nil || got.Objective != 99.95 {
		t.Fatalf("get target: %v %+v", err, got)
	}
}

func TestMaintenanceWindowLifecycleIsArchiveNotDelete(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	now := time.Now()
	mw, err := st.SeedMaintenanceWindowForTest(ctx, domain.MaintenanceWindow{
		ProjectID: proj.ID, StartsAt: now, EndsAt: now.Add(time.Hour), Reason: "x",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	list, err := st.ListMaintenanceWindowsByProject(ctx, proj.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v (err %v), want 1", list, err)
	}
	if _, err := st.GetMaintenanceWindow(ctx, mw.ID); err != nil {
		t.Fatalf("get: %v", err)
	}
	// The product contract removes a window by ARCHIVING it: the row survives as the
	// retained exclusion record, and only an annul removes its past effect. There is no
	// exported hard delete any more — that path destroyed the provenance a later recompute
	// depends on.
	if err := st.ArchiveMaintenanceWindow(ctx, proj.ID, mw.ID, storeFixtureActor); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := st.GetMaintenanceWindow(ctx, mw.ID); err != nil {
		t.Fatalf("an archived window vanished; archiving must retain the row: %v", err)
	}
	// Archiving is idempotent-hostile on purpose: the second archive finds nothing active.
	if err := st.ArchiveMaintenanceWindow(ctx, proj.ID, mw.ID, storeFixtureActor); err != store.ErrNotFound {
		t.Fatalf("second archive = %v, want ErrNotFound", err)
	}
}

func TestIncidentLifecyclePersistence(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	inc, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{
		ProjectID: proj.ID, Title: "api down", Status: domain.IncidentInvestigating,
		Impact: domain.ImpactMajor, Source: domain.SourceManual,
	}, domain.ImpactBasisManual, "we are investigating", "author1", store.AuditActor{ViaToken: true, Label: "token:fixture"})
	if err != nil {
		t.Fatalf("create incident: %v", err)
	}
	if inc.ResolvedAt != nil {
		t.Fatal("new incident should not be resolved")
	}

	// The opening update is created in the same transaction.
	ups, err := st.ListIncidentUpdates(ctx, inc.ID)
	if err != nil || len(ups) != 1 {
		t.Fatalf("opening update: %+v (err %v), want 1", ups, err)
	}

	// Advancing status is reflected on the incident; resolving stamps resolved_at.
	if _, err := st.AddIncidentUpdateForTest(ctx, domain.IncidentUpdate{
		IncidentID: inc.ID, Status: domain.IncidentIdentified, Body: "found it", Author: "author1",
	}); err != nil {
		t.Fatalf("add update: %v", err)
	}
	if _, err := st.AddIncidentUpdateForTest(ctx, domain.IncidentUpdate{
		IncidentID: inc.ID, Status: domain.IncidentResolved, Body: "fixed", Author: "author1",
	}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatalf("get incident: %v", err)
	}
	if got.Status != domain.IncidentResolved {
		t.Fatalf("status = %q, want resolved", got.Status)
	}
	if got.ResolvedAt == nil {
		t.Fatal("resolved_at should be stamped once resolved")
	}
	if ups, err := st.ListIncidentUpdates(ctx, inc.ID); err != nil {
		t.Fatalf("ListIncidentUpdates: %v", err)
	} else if len(ups) != 3 {
		t.Fatalf("timeline = %d entries, want 3", len(ups))
	}

	// Postmortem upsert then read back.
	if _, err := st.UpsertPostmortemByPrincipal(ctx, inc.ID, "root cause", "author1", store.AuditActor{ViaToken: true, Label: "token:test"}); err != nil {
		t.Fatalf("upsert postmortem: %v", err)
	}
	pm, err := st.UpsertPostmortemByPrincipal(ctx, inc.ID, "root cause v2", "author2", store.AuditActor{ViaToken: true, Label: "token:test"})
	if err != nil {
		t.Fatalf("re-upsert postmortem: %v", err)
	}
	if pm.Body != "root cause v2" || pm.Author != "author2" {
		t.Fatalf("postmortem not replaced: %+v", pm)
	}
	got2, err := st.GetPostmortem(ctx, inc.ID)
	if err != nil || got2.Body != "root cause v2" {
		t.Fatalf("get postmortem = %+v (err %v)", got2, err)
	}

	// Incidents are project-isolated.
	if list, err := st.ListIncidentsByProject(ctx, proj.ID); err != nil {
		t.Fatalf("ListIncidentsByProject: %v", err)
	} else if len(list) != 1 {
		t.Fatalf("list incidents = %d, want 1", len(list))
	}
	if _, err := st.GetPostmortem(ctx, "00000000-0000-0000-0000-000000000000"); err != store.ErrNotFound {
		t.Fatal("missing postmortem should be ErrNotFound")
	}
}

func TestStatusPageAndComponentPersistence(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "api-health", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	sp, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: org.ID, Slug: "acme-status", Title: "Acme", Visibility: domain.VisibilityPublic,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create status page: %v", err)
	}
	// Slug is unique.
	if _, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: org.ID, Slug: "acme-status", Title: "Dup", Visibility: domain.VisibilityPublic,
	}, storeFixtureActor); err == nil {
		t.Fatal("duplicate slug should be rejected")
	}

	got, err := st.GetStatusPageBySlug(ctx, "acme-status")
	if err != nil || got.ID != sp.ID {
		t.Fatalf("get by slug = %+v (err %v)", got, err)
	}

	comp, err := st.CreateComponent(ctx, domain.Component{
		StatusPageID: sp.ID, Name: "API", MonitorID: mon.ID, Position: 1,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create component: %v", err)
	}
	manual, err := st.CreateComponent(ctx, domain.Component{
		StatusPageID: sp.ID, Name: "Docs", ManualStatus: domain.CompOperational, Position: 2,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create manual component: %v", err)
	}
	comps, err := st.ListComponentsByPage(ctx, sp.ID)
	if err != nil || len(comps) != 2 || comps[0].ID != comp.ID {
		t.Fatalf("list components = %+v (err %v), want 2 ordered", comps, err)
	}

	if err := st.DeleteComponent(ctx, manual.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete component: %v", err)
	}
	if _, err := st.GetComponent(ctx, manual.ID); err != store.ErrNotFound {
		t.Fatal("deleted component should be gone")
	}

	// Open-incident query excludes resolved ones.
	openInc, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{
		ProjectID: proj.ID, Title: "down", Status: domain.IncidentInvestigating,
		Impact: domain.ImpactMajor, Source: domain.SourceManual,
	}, domain.ImpactBasisManual, "opening", "a", store.AuditActor{ViaToken: true, Label: "token:fixture"})
	if err != nil {
		t.Fatalf("CreateIncidentByPrincipal: %v", err)
	}
	_, err = st.CreateIncidentByPrincipal(ctx, domain.Incident{
		ProjectID: proj.ID, Title: "old", Status: domain.IncidentResolved,
		Impact: domain.ImpactMinor, Source: domain.SourceManual,
	}, domain.ImpactBasisManual, "opening", "a", store.AuditActor{ViaToken: true, Label: "token:fixture"})
	if err != nil {
		t.Fatalf("CreateIncidentByPrincipal: %v", err)
	}
	open, err := st.ListOpenIncidentsByProject(ctx, proj.ID)
	if err != nil || len(open) != 1 || open[0].ID != openInc.ID {
		t.Fatalf("open incidents = %+v (err %v), want 1 unresolved", open, err)
	}
}

func TestStatusPageUpdateAndDeleteCascade(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	sp, err := st.CreateStatusPage(ctx, domain.StatusPage{
		OrgID: org.ID, Slug: "s", Title: "S", Visibility: domain.VisibilityInternal,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create status page: %v", err)
	}
	comp, err := st.CreateComponent(ctx, domain.Component{
		StatusPageID: sp.ID, Name: "API", ManualStatus: domain.CompOperational,
	}, storeFixtureActor)
	if err != nil {
		t.Fatalf("create component: %v", err)
	}

	// Update title + visibility (unlisted token set by the handler/caller).
	sp.Title = "Renamed"
	sp.Visibility = domain.VisibilityUnlisted
	sp.UnlistedToken = "tok123"
	updated, err := st.UpdateStatusPage(ctx, sp, storeFixtureActor)
	if err != nil {
		t.Fatalf("update status page: %v", err)
	}
	if updated.Title != "Renamed" || updated.Visibility != domain.VisibilityUnlisted || updated.UnlistedToken != "tok123" {
		t.Fatalf("update = %+v, want renamed unlisted with token", updated)
	}

	// Delete the page → its components cascade away (FK ON DELETE CASCADE).
	if err := st.DeleteStatusPage(ctx, sp.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete status page: %v", err)
	}
	if _, err := st.GetStatusPage(ctx, sp.ID); err != store.ErrNotFound {
		t.Fatalf("get after delete = %v, want ErrNotFound", err)
	}
	if _, err := st.GetComponent(ctx, comp.ID); err != store.ErrNotFound {
		t.Fatalf("component after page delete = %v, want ErrNotFound (cascade)", err)
	}
	// Deleting a missing page is ErrNotFound.
	if err := st.DeleteStatusPage(ctx, sp.ID, storeFixtureActor); err != store.ErrNotFound {
		t.Fatalf("delete missing = %v, want ErrNotFound", err)
	}
}

func TestStateSequenceIncrementsOnTransition(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "seq", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	// pending→down (seq 1), down→up (seq 2), up→up (no transition, seq unchanged).
	for _, s := range []domain.MonitorStatus{domain.StatusDown, domain.StatusUp, domain.StatusUp} {
		if _, err := st.SetMonitorStatus(ctx, mon.ID, s); err != nil {
			t.Fatalf("set status %s: %v", s, err)
		}
	}
	got, err := st.GetMonitor(ctx, mon.ID)
	if err != nil {
		t.Fatalf("get monitor: %v", err)
	}
	if got.StateSequence != 2 {
		t.Fatalf("state_sequence = %d, want 2 (one bump per real transition, none for the no-op)", got.StateSequence)
	}

	// Each transition event carries the sequence it was stamped at (1 then 2).
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("raw connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx,
		`SELECT payload FROM outbox_events WHERE topic = 'monitor_transition' ORDER BY created_at, id`)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			t.Fatalf("scan payload: %v", err)
		}
		var mt domain.MonitorTransition
		if err := json.Unmarshal(payload, &mt); err != nil {
			t.Fatalf("unmarshal transition: %v", err)
		}
		seqs = append(seqs, mt.Seq)
	}
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("enqueued transition seqs = %v, want [1 2]", seqs)
	}
}

func TestMonitorStatusTransitionAndAutoIncident(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "api-health", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	// SetMonitorStatus returns the previous status (transition detection).
	prev, err := st.SetMonitorStatus(ctx, mon.ID, domain.StatusDown)
	if err != nil || prev != domain.StatusPending {
		t.Fatalf("first transition prev = %q (err %v), want pending", prev, err)
	}
	prev, err = st.SetMonitorStatus(ctx, mon.ID, domain.StatusUp)
	if err != nil {
		t.Fatalf("SetMonitorStatus: %v", err)
	}
	if prev != domain.StatusDown {
		t.Fatalf("second transition prev = %q, want down", prev)
	}
	if _, err := st.SetMonitorStatus(ctx, "00000000-0000-0000-0000-000000000000", domain.StatusUp); err != store.ErrNotFound {
		t.Fatal("status on missing monitor should be ErrNotFound")
	}

	// An auto-incident links to the monitor and is found while open.
	inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{
		ProjectID: proj.ID, MonitorID: mon.ID, Title: "api-health is down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto,
	}, "auto-opened", "auto")
	if err != nil || inc.MonitorID != mon.ID {
		t.Fatalf("create auto incident: %+v (err %v)", inc, err)
	}
	found, err := st.FindOpenAutoIncidentByMonitor(ctx, mon.ID)
	if err != nil || found.ID != inc.ID {
		t.Fatalf("find open auto = %+v (err %v)", found, err)
	}

	// Resolving it clears the open lookup.
	if _, err := st.AddIncidentUpdateForTest(ctx, domain.IncidentUpdate{
		IncidentID: inc.ID, Status: domain.IncidentResolved, Author: "auto",
	}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := st.FindOpenAutoIncidentByMonitor(ctx, mon.ID); err != store.ErrNotFound {
		t.Fatal("no open auto-incident should remain after resolve")
	}
}

func TestWebhookScopeSelection(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	p1, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	p2, err := st.CreateProject(ctx, org.ID, "web", "Web")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Org-wide (enabled), p1-scoped (enabled), p2-scoped (enabled), and a disabled org-wide.
	orgWide, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: org.ID, URL: "https://a", Enabled: true}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	p1Hook, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: org.ID, ProjectID: p1.ID, URL: "https://b", Enabled: true}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	_, err = st.CreateWebhook(ctx, domain.Webhook{OrgID: org.ID, ProjectID: p2.ID, URL: "https://c", Enabled: true}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	_, err = st.CreateWebhook(ctx, domain.Webhook{OrgID: org.ID, URL: "https://d", Enabled: false}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}

	hooks, err := st.ListEnabledWebhooksForProject(ctx, p1.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	ids := map[string]bool{}
	for _, h := range hooks {
		ids[h.ID] = true
	}
	// p1 sees the org-wide + its own hook, but not p2's and not the disabled one.
	if len(hooks) != 2 || !ids[orgWide.ID] || !ids[p1Hook.ID] {
		t.Fatalf("p1 applicable webhooks = %+v, want org-wide + p1", hooks)
	}

	// Delete works.
	if err := st.DeleteWebhook(ctx, p1Hook.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetWebhook(ctx, p1Hook.ID); err != store.ErrNotFound {
		t.Fatal("deleted webhook should be gone")
	}
}

func TestNotificationChannelPersistence(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "api-health", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	enabled, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{
		ProjectID: proj.ID, Type: domain.ChannelWebhook, Name: "ops",
		Config: map[string]string{"url": "https://hook/x"}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if enabled.Config["url"] != "https://hook/x" {
		t.Fatalf("config not round-tripped: %+v", enabled.Config)
	}
	disabled, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{
		ProjectID: proj.ID, Type: domain.ChannelSlack, Name: "muted",
		Config: map[string]string{"url": "https://hook/y"}, Enabled: false,
	})
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}

	if list, err := st.ListChannelsByProject(ctx, proj.ID); err != nil {
		t.Fatalf("ListChannelsByProject: %v", err)
	} else if len(list) != 2 {
		t.Fatalf("list channels = %d, want 2", len(list))
	}

	// Link both; only the enabled one is a delivery target.
	if err := st.LinkMonitorChannel(ctx, mon.ID, enabled.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := st.LinkMonitorChannel(ctx, mon.ID, disabled.ID); err != nil {
		t.Fatalf("LinkMonitorChannel: %v", err)
	}
	if err := st.LinkMonitorChannel(ctx, mon.ID, enabled.ID); err != nil {
		t.Fatalf("re-link should be idempotent: %v", err)
	}
	if linked, err := st.ListMonitorChannels(ctx, mon.ID); err != nil {
		t.Fatalf("ListMonitorChannels: %v", err)
	} else if len(linked) != 2 {
		t.Fatalf("linked channels = %d, want 2", len(linked))
	}
	forDelivery, err := st.ListEnabledChannelsForMonitor(ctx, mon.ID)
	if err != nil || len(forDelivery) != 1 || forDelivery[0].ID != enabled.ID {
		t.Fatalf("enabled-for-monitor = %+v (err %v), want only the enabled one", forDelivery, err)
	}

	// Unlink + delete.
	if err := st.UnlinkMonitorChannel(ctx, mon.ID, enabled.ID); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	// A link that is not there is ErrNotFound (iter-0232 round 3).
	if err := st.UnlinkMonitorChannel(ctx, mon.ID, enabled.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unlink again = %v, want ErrNotFound", err)
	}
	if linked, err := st.ListMonitorChannels(ctx, mon.ID); err != nil {
		t.Fatalf("ListMonitorChannels: %v", err)
	} else if len(linked) != 1 {
		t.Fatalf("after unlink = %d, want 1", len(linked))
	}
	if err := st.DeleteNotificationChannel(ctx, disabled.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetNotificationChannel(ctx, disabled.ID); err != store.ErrNotFound {
		t.Fatal("deleted channel should be gone")
	}
}

func TestGetUserByEmail(t *testing.T) {
	st, ctx := testStore(t)
	u, err := upsertHuman(ctx, st, "https://idp.test", "kc-1", "alice@x", "Alice")
	if err != nil {
		t.Fatalf("upsert user u: %v", err)
	}
	got, err := st.GetUserByEmail(ctx, "alice@x")
	if err != nil || got.ID != u.ID {
		t.Fatalf("by email = %+v (err %v)", got, err)
	}
	if _, err := st.GetUserByEmail(ctx, "nobody@x"); err != store.ErrNotFound {
		t.Fatal("unknown email should be ErrNotFound")
	}
}

func TestUpdateMonitor(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "old", Type: domain.MonitorHTTP, Target: "https://a",
		IntervalSeconds: 60, TimeoutSeconds: 10, Conditions: []string{"[STATUS] == 200"}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}

	mon.Name = "new"
	mon.Target = "https://b"
	mon.IntervalSeconds = 30
	mon.Conditions = []string{"[STATUS] == 204", "[RESPONSE_TIME] < 300"}
	mon.Enabled = false
	updated, err := st.UpdateMonitor(ctx, mon)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "new" || updated.Target != "https://b" || updated.IntervalSeconds != 30 ||
		len(updated.Conditions) != 2 || updated.Enabled {
		t.Fatalf("update not applied: %+v", updated)
	}
	if updated.Type != domain.MonitorHTTP {
		t.Fatalf("type should be immutable, got %q", updated.Type)
	}
	// Persisted.
	got, err := st.GetMonitor(ctx, mon.ID)
	if err != nil {
		t.Fatalf("GetMonitor: %v", err)
	}
	if got.Name != "new" || got.IntervalSeconds != 30 {
		t.Fatalf("update not persisted: %+v", got)
	}
	// Unknown id.
	missing := mon
	missing.ID = "00000000-0000-0000-0000-000000000000"
	if _, err := st.UpdateMonitor(ctx, missing); err != store.ErrNotFound {
		t.Fatal("update of missing monitor should be ErrNotFound")
	}
}

func TestPushMonitorToken(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	created, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "nightly-backup", Type: domain.MonitorPush,
		IntervalSeconds: 3600, Enabled: true, PushToken: "cbxp_secret",
	})
	if err != nil {
		t.Fatalf("create push monitor: %v", err)
	}
	if created.PushToken != "cbxp_secret" {
		t.Fatalf("push_token not persisted: %q", created.PushToken)
	}
	got, _, err := st.GetMonitorByPushToken(ctx, "cbxp_secret")
	if err != nil || got.ID != created.ID {
		t.Fatalf("get by push token = %+v (err %v)", got, err)
	}
	if _, _, err := st.GetMonitorByPushToken(ctx, "nope"); err != store.ErrNotFound {
		t.Fatal("unknown push token should be ErrNotFound")
	}
}

func TestApiTokenPersistence(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	hash := store.HashToken("cbx_secret-value")
	tok, err := st.CreateApiToken(ctx, domain.ApiToken{
		OrgID: org.ID, Name: "ci", Role: domain.RoleEditor, CreatedBy: "u1",
	}, hash, storeFixtureActor)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if tok.LastUsedAt != nil {
		t.Fatal("new token should not have last_used_at")
	}

	got, err := st.ApiTokenByHash(ctx, hash)
	if err != nil || got.ID != tok.ID {
		t.Fatalf("by hash = %+v (err %v)", got, err)
	}
	if _, err := st.ApiTokenByHash(ctx, store.HashToken("wrong")); err != store.ErrNotFound {
		t.Fatal("unknown hash should be ErrNotFound")
	}

	if err := st.TouchApiToken(ctx, tok.ID); err != nil {
		t.Fatalf("touch: %v", err)
	}
	after, err := st.GetApiToken(ctx, tok.ID)
	if err != nil {
		t.Fatalf("GetApiToken: %v", err)
	}
	if after.LastUsedAt == nil {
		t.Fatal("last_used_at should be set after touch")
	}

	list, err := st.ListApiTokensByOrg(ctx, org.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v (err %v), want 1", list, err)
	}

	// Hash uniqueness.
	if _, err := st.CreateApiToken(ctx, domain.ApiToken{OrgID: org.ID, Name: "dup", Role: domain.RoleViewer}, hash, storeFixtureActor); err == nil {
		t.Fatal("duplicate hash should be rejected")
	}

	if err := st.DeleteApiToken(ctx, tok.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetApiToken(ctx, tok.ID); err != store.ErrNotFound {
		t.Fatal("deleted token should be gone")
	}
}

func TestProjectMembershipMustBelongToOrg(t *testing.T) {
	st, ctx := testStore(t)

	acme, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	globex, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	globexProj, err := st.CreateProject(ctx, globex.ID, "file-service", "File Service")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	user, err := upsertHuman(ctx, st, "https://idp.test", "eve", "eve@x", "Eve")
	if err != nil {
		t.Fatalf("upsert user user: %v", err)
	}

	// Grant references a project from a different org than org_id → composite FK
	// must reject it.
	_, err = st.CreateMembership(ctx, domain.Membership{
		UserID: user.ID, OrgID: acme.ID, ProjectID: globexProj.ID, Role: domain.RoleEditor,
	}, storeFixtureActor)
	if err == nil {
		t.Fatal("expected FK violation for cross-org project membership")
	}
}

func TestOrgMembersEnrichmentAndMutation(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	admin, err := upsertHuman(ctx, st, "https://idp.test", "sub-admin", "admin@x.com", "Ada Admin")
	if err != nil {
		t.Fatalf("upsert user admin: %v", err)
	}
	editor, err := upsertHuman(ctx, st, "https://idp.test", "sub-ed", "ed@x.com", "Ed Editor")
	if err != nil {
		t.Fatalf("upsert user editor: %v", err)
	}
	am, err := st.CreateMembership(ctx, domain.Membership{UserID: admin.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateMembership: %v", err)
	}
	em, err := st.CreateMembership(ctx, domain.Membership{UserID: editor.ID, OrgID: org.ID, Role: domain.RoleEditor}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateMembership: %v", err)
	}
	// A session makes the editor "last active".
	if _, err := st.CreateSession(ctx, editor.ID, "tok-ed", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	members, err := st.ListOrgMembers(ctx, org.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("list members = %+v (err %v), want 2", members, err)
	}
	byUser := map[string]domain.Member{}
	for _, m := range members {
		byUser[m.UserID] = m
	}
	if byUser[admin.ID].Email != "admin@x.com" || byUser[admin.ID].DisplayName != "Ada Admin" {
		t.Fatalf("admin enrichment = %+v", byUser[admin.ID])
	}
	if byUser[editor.ID].LastActiveAt == nil {
		t.Fatal("editor signed in: last_active_at (users.last_seen_at) should be set")
	}
	if byUser[admin.ID].LastActiveAt != nil {
		t.Fatal("admin never signed in: last_active_at (users.last_seen_at) should be nil")
	}

	// Admin count reflects the single org admin.
	if n, err := st.CountOrgAdmins(ctx, org.ID); err != nil {
		t.Fatalf("CountOrgAdmins: %v", err)
	} else if n != 1 {
		t.Fatalf("org admins = %d, want 1", n)
	}
	// Promote the editor to org admin.
	if _, err := st.UpdateMembershipRole(ctx, em.ID, domain.RoleOrgAdmin, storeFixtureActor); err != nil {
		t.Fatalf("update role: %v", err)
	}
	if n, err := st.CountOrgAdmins(ctx, org.ID); err != nil {
		t.Fatalf("CountOrgAdmins: %v", err)
	} else if n != 2 {
		t.Fatalf("org admins after promote = %d, want 2", n)
	}
	// Remove the original admin; one admin remains.
	if _, err := st.DeleteMembership(ctx, am.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete membership: %v", err)
	}
	if _, err := st.GetMembership(ctx, am.ID); err != store.ErrNotFound {
		t.Fatalf("get after delete = %v, want ErrNotFound", err)
	}
	if n, err := st.CountOrgAdmins(ctx, org.ID); err != nil {
		t.Fatalf("CountOrgAdmins: %v", err)
	} else if n != 1 {
		t.Fatalf("org admins after delete = %d, want 1", n)
	}
}

func TestSubscriberLifecycleAndFanout(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "api", Type: domain.MonitorHTTP, Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("create monitor mon: %v", err)
	}
	page, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: org.ID, Slug: "s", Title: "S", Visibility: domain.VisibilityPublic}, storeFixtureActor)
	if err != nil {
		t.Fatalf("CreateStatusPage: %v", err)
	}
	if _, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "API", MonitorID: mon.ID}, storeFixtureActor); err != nil {
		t.Fatalf("component: %v", err)
	}

	// Unconfirmed subscriber does not appear in the fan-out.
	sub, err := st.CreateSubscriber(ctx, domain.Subscriber{StatusPageID: page.ID, Email: "a@x.com", ConfirmToken: "tok1"})
	if err != nil || sub.ConfirmedAt != nil {
		t.Fatalf("create = %+v (err %v)", sub, err)
	}
	if emails, err := st.ConfirmedSubscriberEmailsForProject(ctx, proj.ID); err != nil {
		t.Fatalf("ConfirmedSubscriberEmailsForProject: %v", err)
	} else if len(emails) != 0 {
		t.Fatalf("unconfirmed appeared: %v", emails)
	}

	// Re-subscribing the same email re-issues the token on the same row.
	sub2, err := st.CreateSubscriber(ctx, domain.Subscriber{StatusPageID: page.ID, Email: "a@x.com", ConfirmToken: "tok2"})
	if err != nil {
		t.Fatalf("CreateSubscriber: %v", err)
	}
	if sub2.ID != sub.ID || sub2.ConfirmToken != "tok2" {
		t.Fatalf("re-subscribe = %+v, want same id / new token", sub2)
	}

	// Confirm → appears; idempotent; unknown token → ErrNotFound.
	if _, err := st.ConfirmSubscriber(ctx, "tok2"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	emails, err := st.ConfirmedSubscriberEmailsForProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ConfirmedSubscriberEmailsForProject: %v", err)
	}
	if len(emails) != 1 || emails[0] != "a@x.com" {
		t.Fatalf("fanout = %v, want [a@x.com]", emails)
	}
	// Re-subscribing an ALREADY-CONFIRMED address must NOT rotate the token (that token
	// is also the unsubscribe link) — the returned row keeps tok2 and stays confirmed.
	if resub, err := st.CreateSubscriber(ctx, domain.Subscriber{StatusPageID: page.ID, Email: "a@x.com", ConfirmToken: "tok3"}); err != nil {
		t.Fatalf("CreateSubscriber: %v", err)
	} else if resub.ConfirmToken != "tok2" || resub.ConfirmedAt == nil {
		t.Fatalf("re-subscribe of confirmed addr = %+v, want token unchanged (tok2) + confirmed", resub)
	}
	if _, err := st.ConfirmSubscriber(ctx, "nope"); err != store.ErrNotFound {
		t.Fatalf("confirm unknown = %v, want ErrNotFound", err)
	}

	// Unsubscribe removes it from the fan-out; deleting again is ErrNotFound.
	if err := st.DeleteSubscriberByToken(ctx, "tok2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if emails, err := st.ConfirmedSubscriberEmailsForProject(ctx, proj.ID); err != nil {
		t.Fatalf("ConfirmedSubscriberEmailsForProject: %v", err)
	} else if len(emails) != 0 {
		t.Fatalf("after unsubscribe = %v, want empty", emails)
	}
	if err := st.DeleteSubscriberByToken(ctx, "tok2"); err != store.ErrNotFound {
		t.Fatalf("delete again = %v, want ErrNotFound", err)
	}
}

func TestAuditRecordAndList(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	other, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	actor, err := upsertHuman(ctx, st, "https://idp.test", "sub-a", "ada@x.com", "Ada")
	if err != nil {
		t.Fatalf("upsert user actor: %v", err)
	}

	if err := st.RecordAudit(ctx, domain.AuditEntry{OrgID: org.ID, ActorUserID: actor.ID, Action: "member.add", Target: "viewer"}); err != nil {
		t.Fatalf("record 1: %v", err)
	}
	if err := st.RecordAudit(ctx, domain.AuditEntry{OrgID: org.ID, ActorUserID: actor.ID, ViaToken: true, Action: "token.create", Target: "ci"}); err != nil {
		t.Fatalf("record 2: %v", err)
	}
	// A machine actor without a user resolves to NULL.
	if err := st.RecordAudit(ctx, domain.AuditEntry{OrgID: org.ID, Action: "member.remove", Target: "user x"}); err != nil {
		t.Fatalf("record 3: %v", err)
	}
	// A different org's entry must not leak.
	if err := st.RecordAudit(ctx, domain.AuditEntry{OrgID: other.ID, ActorUserID: actor.ID, Action: "member.add", Target: "editor"}); err != nil {
		t.Fatalf("record other: %v", err)
	}

	entries, err := st.ListAuditByOrg(ctx, org.ID, 100)
	if err != nil || len(entries) != 3 {
		t.Fatalf("list = %d (err %v), want 3", len(entries), err)
	}
	// Newest first: the NULL-actor member.remove is last written → first.
	if entries[0].Action != "member.remove" || entries[0].ActorUserID != "" {
		t.Fatalf("first = %+v, want member.remove with no actor", entries[0])
	}
	// Actor identity is joined for entries that have one.
	if entries[1].Action != "token.create" || !entries[1].ViaToken || entries[1].ActorEmail != "ada@x.com" {
		t.Fatalf("second = %+v, want token.create by ada via token", entries[1])
	}
	// Limit is honoured.
	if lim, err := st.ListAuditByOrg(ctx, org.ID, 1); err != nil {
		t.Fatalf("ListAuditByOrg: %v", err)
	} else if len(lim) != 1 {
		t.Fatalf("limit 1 returned %d", len(lim))
	}
}

func TestMonitorConfigAndStatuses(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	a, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "a", Type: domain.MonitorHTTP, Target: "https://a", IntervalSeconds: 60, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("create monitor a: %v", err)
	}
	b, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "b", Type: domain.MonitorHTTP, Target: "https://b", IntervalSeconds: 60, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("create monitor b: %v", err)
	}

	// A composite persists and round-trips its config map.
	comp, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "group", Type: domain.MonitorComposite, IntervalSeconds: 60,
		Config: map[string]string{"children": a.ID + "," + b.ID, "mode": "any"},
	})
	if err != nil {
		t.Fatalf("create composite: %v", err)
	}
	got, err := st.GetMonitor(ctx, comp.ID)
	if err != nil {
		t.Fatalf("GetMonitor: %v", err)
	}
	if got.Config["mode"] != "any" || len(got.ChildIDs()) != 2 {
		t.Fatalf("config round-trip = %+v", got.Config)
	}

	// MonitorStatuses returns each child's status (both pending initially); a
	// valid-but-absent id is simply not in the map.
	const absent = "00000000-0000-0000-0000-000000000000"
	statuses, err := st.MonitorStatuses(ctx, []string{a.ID, b.ID, absent})
	if err != nil {
		t.Fatalf("statuses: %v", err)
	}
	if statuses[a.ID] != domain.StatusPending || statuses[b.ID] != domain.StatusPending {
		t.Fatalf("statuses = %+v, want both pending", statuses)
	}
	if _, ok := statuses[absent]; ok {
		t.Fatal("absent id should not be in the map")
	}
}

func TestTOTPSecretAndRecoveryCodes(t *testing.T) {
	st, ctx := testStore(t)
	u, err := st.CreateLocalUser(ctx, "2fa@x", "TwoFA", "hash-abc", false)
	if err != nil {
		t.Fatalf("create local user: %v", err)
	}

	// Fresh account: no secret, disabled.
	if sec, en, err := st.GetTOTP(ctx, u.ID); err != nil || sec != "" || en {
		t.Fatalf("fresh totp = (%q,%v,%v), want empty/false/nil", sec, en, err)
	}

	// Set a pending secret (encrypted at rest, decrypted on read), still disabled.
	if err := st.SetTOTPSecret(ctx, u.ID, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatalf("set secret: %v", err)
	}
	if sec, en, err := st.GetTOTP(ctx, u.ID); err != nil {
		t.Fatalf("GetTOTP: %v", err)
	} else if sec != "JBSWY3DPEHPK3PXP" || en {
		t.Fatalf("pending totp = (%q,%v), want secret/false", sec, en)
	}
	// Credential lookup must surface the decrypted secret + enabled flag for login.
	cred, err := st.LocalCredentialByEmail(ctx, "2fa@x")
	if err != nil || cred.TOTPEnabled || cred.TOTPSecret != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("cred pre-enable: %+v err=%v", cred, err)
	}

	// Enable, storing the recovery codes in the same transaction; a second enable is refused.
	hashes := []string{store.HashToken("code-a"), store.HashToken("code-b")}
	// A confirmation against another secret than the stored one is refused and writes nothing.
	if err := st.EnableTOTP(ctx, u.ID, "OTHERSECRET234567", hashes); !errors.Is(err, store.ErrTOTPSecretChanged) {
		t.Fatalf("enable with another secret = %v, want ErrTOTPSecretChanged", err)
	}
	if err := st.EnableTOTP(ctx, u.ID, "JBSWY3DPEHPK3PXP", hashes); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := st.EnableTOTP(ctx, u.ID, "JBSWY3DPEHPK3PXP", []string{store.HashToken("code-z")}); !errors.Is(err, store.ErrTOTPAlreadyEnabled) {
		t.Fatalf("second enable = %v, want ErrTOTPAlreadyEnabled", err)
	}
	// A new enrollment never replaces the secret of an enabled 2FA.
	if err := st.SetTOTPSecret(ctx, u.ID, "NEWSECRET234567"); !errors.Is(err, store.ErrTOTPAlreadyEnabled) {
		t.Fatalf("enroll over an enabled 2FA = %v, want ErrTOTPAlreadyEnabled", err)
	}
	if sec, en, err := st.GetTOTP(ctx, u.ID); err != nil {
		t.Fatalf("GetTOTP: %v", err)
	} else if sec != "JBSWY3DPEHPK3PXP" || !en {
		t.Fatalf("after a refused enroll: (%q, %v), want the live secret, enabled", sec, en)
	}
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("code-z")); err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	} else if ok {
		t.Fatal("a refused enable stored its recovery codes")
	}
	if cred, err := st.LocalCredentialByEmail(ctx, "2fa@x"); err != nil {
		t.Fatalf("LocalCredentialByEmail: %v", err)
	} else if !cred.TOTPEnabled {
		t.Fatal("cred should be TOTPEnabled after enable")
	}

	// Consume a recovery code once; a second attempt fails.
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("code-a")); err != nil || !ok {
		t.Fatalf("first consume = (%v,%v), want true", ok, err)
	}
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("code-a")); err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	} else if ok {
		t.Fatal("reused recovery code should not consume again")
	}
	// Unknown code never matches.
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("nope")); err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	} else if ok {
		t.Fatal("unknown recovery code should not consume")
	}

	// ReplaceRecoveryCodes wipes the old set (used + unused).
	if err := st.ReplaceRecoveryCodes(ctx, u.ID, []string{store.HashToken("code-c")}); err != nil {
		t.Fatalf("replace again: %v", err)
	}
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("code-b")); err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	} else if ok {
		t.Fatal("old recovery code should be gone after replace")
	}

	// Disable clears secret + all recovery codes.
	if err := st.DisableTOTP(ctx, u.ID); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if sec, en, err := st.GetTOTP(ctx, u.ID); err != nil {
		t.Fatalf("GetTOTP: %v", err)
	} else if sec != "" || en {
		t.Fatalf("post-disable totp = (%q,%v), want empty/false", sec, en)
	}
	if ok, err := st.ConsumeRecoveryCode(ctx, u.ID, store.HashToken("code-c")); err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	} else if ok {
		t.Fatal("recovery codes should be cleared on disable")
	}
}

// S7 (sec-hardening-2 H-7): the sign-in's compare-and-set accepts a step once and only above the
// last one; a new enrollment and a disable forget it.
func TestTOTPStepIsAcceptedOnceAndForgottenOnReEnrollment(t *testing.T) {
	st, ctx := testStore(t)
	u, err := st.CreateLocalUser(ctx, "step@x", "Step", "hash-abc", false)
	if err != nil {
		t.Fatalf("create local user: %v", err)
	}
	accept := func(step int64) bool {
		t.Helper()
		ok, err := st.AcceptTOTPStep(ctx, u.ID, step)
		if err != nil {
			t.Fatalf("accept %d: %v", step, err)
		}
		return ok
	}
	if !accept(100) {
		t.Fatal("first step refused")
	}
	if accept(100) {
		t.Fatal("the same step accepted twice")
	}
	if accept(99) {
		t.Fatal("an earlier step accepted after a later one")
	}
	if !accept(101) {
		t.Fatal("the next step refused")
	}
	if err := st.SetTOTPSecret(ctx, u.ID, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatalf("set secret: %v", err)
	}
	if !accept(50) {
		t.Fatal("a new enrollment did not forget the last step")
	}
	if err := st.DisableTOTP(ctx, u.ID); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if !accept(10) {
		t.Fatal("disabling did not forget the last step")
	}
	if ok, err := st.AcceptTOTPStep(ctx, "00000000-0000-0000-0000-000000000000", 1); err != nil || ok {
		t.Fatalf("unknown user = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestPasswordResetTokens(t *testing.T) {
	st, ctx := testStore(t)
	u, err := st.CreateLocalUser(ctx, "reset@x", "Reset", "hash-abc", false)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// Valid token → consumes once, returns the user id.
	if err := st.CreatePasswordResetToken(ctx, u.ID, store.HashToken("tok-a"), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("create token: %v", err)
	}
	got, err := st.ConsumePasswordResetToken(ctx, store.HashToken("tok-a"))
	if err != nil || got != u.ID {
		t.Fatalf("consume = (%q,%v), want %q/nil", got, err, u.ID)
	}
	// Second use of the same token → ErrNotFound (single-use).
	if _, err := st.ConsumePasswordResetToken(ctx, store.HashToken("tok-a")); err != store.ErrNotFound {
		t.Fatalf("reused token err = %v, want ErrNotFound", err)
	}

	// Expired token → ErrNotFound.
	if err := st.CreatePasswordResetToken(ctx, u.ID, store.HashToken("tok-exp"), time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("create expired token: %v", err)
	}
	if _, err := st.ConsumePasswordResetToken(ctx, store.HashToken("tok-exp")); err != store.ErrNotFound {
		t.Fatalf("expired token err = %v, want ErrNotFound", err)
	}

	// Unknown token → ErrNotFound.
	if _, err := st.ConsumePasswordResetToken(ctx, store.HashToken("tok-nope")); err != store.ErrNotFound {
		t.Fatalf("unknown token err = %v, want ErrNotFound", err)
	}

	// ResetPasswordWithToken: atomically consumes + sets the password; single-use.
	if err := st.CreatePasswordResetToken(ctx, u.ID, store.HashToken("tok-r"), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("create token: %v", err)
	}
	if uid, err := st.ResetPasswordWithToken(ctx, store.HashToken("tok-r"), "new-hash"); err != nil || uid != u.ID {
		t.Fatalf("reset = (%q,%v), want %q/nil", uid, err, u.ID)
	}
	if got, err := st.PasswordHashByID(ctx, u.ID); err != nil {
		t.Fatalf("PasswordHashByID: %v", err)
	} else if got != "new-hash" {
		t.Fatalf("password not set atomically: %q", got)
	}
	if _, err := st.ResetPasswordWithToken(ctx, store.HashToken("tok-r"), "again"); err != store.ErrNotFound {
		t.Fatalf("reused reset token err = %v, want ErrNotFound", err)
	}
}

func TestRecordCheckStatusConfirmationsAndMaintenance(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "api", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, FailureThreshold: 2,
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}

	// First success: pending → up.
	if prev, cur, sup, err := st.RecordCheckStatus(ctx, mon.ID, true); err != nil || cur != domain.StatusUp || sup {
		t.Fatalf("up: (%q→%q sup=%v err=%v), want →up", prev, cur, sup, err)
	}
	// First failure (threshold 2): stays up, no flip.
	if prev, cur, _, err := st.RecordCheckStatus(ctx, mon.ID, false); err != nil || prev != domain.StatusUp || cur != domain.StatusUp {
		t.Fatalf("1st fail: (%q→%q err=%v), want up→up (unconfirmed)", prev, cur, err)
	}
	// Second consecutive failure: confirmed down.
	if prev, cur, sup, err := st.RecordCheckStatus(ctx, mon.ID, false); err != nil || prev != domain.StatusUp || cur != domain.StatusDown || sup {
		t.Fatalf("2nd fail: (%q→%q sup=%v err=%v), want up→down not suppressed", prev, cur, sup, err)
	}
	// Recovery is immediate and resets the counter.
	if _, cur, _, err := st.RecordCheckStatus(ctx, mon.ID, true); err != nil {
		t.Fatalf("RecordCheckStatus: %v", err)
	} else if cur != domain.StatusUp {
		t.Fatalf("recovery cur=%q, want up", cur)
	}
	if _, cur, _, err := st.RecordCheckStatus(ctx, mon.ID, false); err != nil {
		t.Fatalf("RecordCheckStatus: %v", err)
	} else if cur != domain.StatusUp {
		t.Fatalf("counter should reset after recovery: 1 fail cur=%q, want up", cur)
	}

	// With an active maintenance window over the project, a down flip is suppressed.
	now := time.Now()
	if _, err := st.SeedMaintenanceWindowForTest(ctx, domain.MaintenanceWindow{
		ProjectID: proj.ID, Reason: "maint", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create maintenance: %v", err)
	}
	// threshold now needs one more failure to confirm (counter is at 1 from above).
	if _, cur, sup, err := st.RecordCheckStatus(ctx, mon.ID, false); err != nil || cur != domain.StatusDown || !sup {
		t.Fatalf("down in maintenance: (cur=%q sup=%v err=%v), want down + suppressed", cur, sup, err)
	}
}

func TestRenotifyReminders(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	// One monitor with re-notify on, one with it off (default).
	on, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "on", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, FailureThreshold: 1, RenotifySeconds: 1,
	})
	if err != nil {
		t.Fatalf("create monitor on: %v", err)
	}
	off, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "off", Type: domain.MonitorHTTP, Target: "https://y",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, FailureThreshold: 1, RenotifySeconds: 0,
	})
	if err != nil {
		t.Fatalf("create monitor off: %v", err)
	}
	// Both go down (threshold 1 → immediate); this stamps last_notified_at.
	if _, cur, _, err := st.RecordCheckStatus(ctx, on.ID, false); err != nil {
		t.Fatalf("RecordCheckStatus: %v", err)
	} else if cur != domain.StatusDown {
		t.Fatalf("on should be down")
	}
	if _, cur, _, err := st.RecordCheckStatus(ctx, off.ID, false); err != nil {
		t.Fatalf("RecordCheckStatus: %v", err)
	} else if cur != domain.StatusDown {
		t.Fatalf("off should be down")
	}

	// Not due yet (just stamped).
	if n, err := st.EnqueueRenotifyReminders(ctx); err != nil || n != 0 {
		t.Fatalf("immediate renotify = (%d,%v), want 0", n, err)
	}
	// After the interval, only the re-notify-enabled monitor is due.
	time.Sleep(1200 * time.Millisecond)
	if n, err := st.EnqueueRenotifyReminders(ctx); err != nil || n != 1 {
		t.Fatalf("due renotify = (%d,%v), want 1 (only 'on')", n, err)
	}
	// Bumped → not due again immediately.
	if n, err := st.EnqueueRenotifyReminders(ctx); err != nil {
		t.Fatalf("EnqueueRenotifyReminders: %v", err)
	} else if n != 0 {
		t.Fatalf("renotify should have bumped last_notified_at, got %d due", n)
	}
	// Recovery clears last_notified_at → never due again.
	if _, cur, _, err := st.RecordCheckStatus(ctx, on.ID, true); err != nil {
		t.Fatalf("RecordCheckStatus: %v", err)
	} else if cur != domain.StatusUp {
		t.Fatalf("on should recover")
	}
	time.Sleep(1200 * time.Millisecond)
	if n, err := st.EnqueueRenotifyReminders(ctx); err != nil {
		t.Fatalf("EnqueueRenotifyReminders: %v", err)
	} else if n != 0 {
		t.Fatalf("recovered monitor must not renotify, got %d", n)
	}
}

// TestSearchScopeBeforeLimit proves tenant scoping is applied in SQL BEFORE the
// per-type LIMIT: an allowed monitor that sorts AFTER a full page of another
// tenant's matches must still be returned. With the old post-LIMIT filtering it
// would be crowded out (the global top-8 were all the other tenant's, then removed).
func TestSearchScopeBeforeLimit(t *testing.T) {
	st, ctx := testStore(t)
	orgA, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	orgB, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	pA, err := st.CreateProject(ctx, orgA.ID, "a", "A")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	pB, err := st.CreateProject(ctx, orgB.ID, "b", "B")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	mk := func(projectID, name string) {
		if _, err := st.CreateMonitor(ctx, domain.Monitor{
			RecoveryThreshold: 1,
			ProjectID:         projectID, Name: name, Type: domain.MonitorHTTP, Target: "https://x",
			IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
		}); err != nil {
			t.Fatalf("create monitor %s: %v", name, err)
		}
	}
	// 9 matches in org B that sort BEFORE the single org-A match (limit is 8).
	for i := 0; i < 9; i++ {
		mk(pB.ID, fmt.Sprintf("widget-b-%02d", i))
	}
	mk(pA.ID, "widget-z-target") // sorts last by name

	// Caller sees only org A.
	scope := store.SearchScope{OrgIDs: []string{orgA.ID}}
	hits, err := st.Search(ctx, "widget", 8, scope)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var gotTarget bool
	for _, h := range hits {
		if h.OrgID != orgA.ID {
			t.Fatalf("search leaked a non-visible org's hit: %+v", h)
		}
		if h.Type == "monitor" && h.Label == "widget-z-target" {
			gotTarget = true
		}
	}
	if !gotTarget {
		t.Fatalf("the allowed monitor was crowded out by another tenant (scope applied after LIMIT?); hits=%+v", hits)
	}

	// A global admin (AllOrgs) sees both tenants' matches.
	admin, err := st.Search(ctx, "widget", 8, store.SearchScope{AllOrgs: true})
	if err != nil {
		t.Fatalf("admin search: %v", err)
	}
	if len(admin) == 0 {
		t.Fatal("admin search returned nothing")
	}
}

func TestFileManagedOwnershipGuard(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "api", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true, Region: "core",
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}

	// Unmanaged: normal CRUD works, provenance absent.
	if _, ok, err := st.MonitorProvenance(ctx, mon.ID); err != nil {
		t.Fatalf("MonitorProvenance: %v", err)
	} else if ok {
		t.Fatal("fresh monitor must have no provenance")
	}
	mon.Name = "api-renamed"
	if _, err := st.UpdateMonitor(ctx, mon); err != nil {
		t.Fatalf("update unmanaged: %v", err)
	}

	// Claim ownership via a managed_monitors row (the apply path, iter-0089, will write this).
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx,
		`INSERT INTO managed_monitors (monitor_id, provider_id, org_id, project_id, source_uid, source_path)
		 VALUES ($1, 'platform', $2, $3, 'api', 'acme-payments.yaml')`,
		mon.ID, org.ID, proj.ID); err != nil {
		t.Fatalf("seed ownership: %v", err)
	}

	// Now user-managed writes are rejected atomically.
	if _, err := st.UpdateMonitor(ctx, mon); !errors.Is(err, store.ErrManagedByFile) {
		t.Fatalf("update file-managed = %v, want ErrManagedByFile", err)
	}
	if err := st.DeleteMonitor(ctx, mon.ID); !errors.Is(err, store.ErrManagedByFile) {
		t.Fatalf("delete file-managed = %v, want ErrManagedByFile", err)
	}
	fm, ok, err := st.MonitorProvenance(ctx, mon.ID)
	if err != nil || !ok || fm.Provider != "platform" || fm.UID != "api" || fm.SourcePath != "acme-payments.yaml" {
		t.Fatalf("provenance = %+v ok=%v err=%v", fm, ok, err)
	}

	// The composite FK proves tenant integrity: the monitor still lives in its project.
	if got, err := st.GetMonitor(ctx, mon.ID); err != nil {
		t.Fatalf("GetMonitor: %v", err)
	} else if got.ProjectID != proj.ID {
		t.Fatalf("monitor project drift: %s", got.ProjectID)
	}
}

// TestDeleteProject covers FR-018: hard delete via DB cascade, tenant scoping, and the
// file-provider refusal (spec func-project-deletion §5/§7).
func TestDeleteProject(t *testing.T) {
	st, ctx := testStore(t)

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	other, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "web", Type: domain.MonitorHTTP,
		Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}

	// Tenant scoping: deleting under the wrong org matches nothing and leaves it intact.
	if err := st.DeleteProject(ctx, other.ID, proj.ID, storeFixtureActor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-tenant delete = %v, want ErrNotFound", err)
	}
	if _, err := st.GetProject(ctx, proj.ID); err != nil {
		t.Fatalf("project must survive a cross-tenant delete: %v", err)
	}

	// Happy path: the project is gone and its monitors cascade away.
	if err := st.DeleteProject(ctx, org.ID, proj.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if _, err := st.GetProject(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("project after delete = %v, want ErrNotFound", err)
	}
	if _, err := st.GetMonitor(ctx, mon.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("monitor after project delete = %v, want ErrNotFound (cascade)", err)
	}
	if mons, err := st.ListMonitorsByProject(ctx, proj.ID); err != nil || len(mons) != 0 {
		t.Fatalf("monitors after delete = %d err=%v, want 0", len(mons), err)
	}

	// A file-provider-owned project is refused and survives (a reconcile would recreate it).
	proj2, err := st.CreateProject(ctx, org.ID, "orders", "Orders")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon2, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj2.ID, Name: "orders", Type: domain.MonitorHTTP,
		Target: "https://y", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon2: %v", err)
	}
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx,
		`INSERT INTO managed_monitors (monitor_id, provider_id, org_id, project_id, source_uid, source_path)
		 VALUES ($1, 'platform', $2, $3, 'orders', 'orders.yaml')`,
		mon2.ID, org.ID, proj2.ID); err != nil {
		t.Fatalf("seed ownership: %v", err)
	}
	if err := st.DeleteProject(ctx, org.ID, proj2.ID, storeFixtureActor); !errors.Is(err, store.ErrManagedByFile) {
		t.Fatalf("delete file-managed project = %v, want ErrManagedByFile", err)
	}
	if _, err := st.GetProject(ctx, proj2.ID); err != nil {
		t.Fatalf("file-managed project must survive a refused delete: %v", err)
	}
}

// TestDeleteOrganization covers FR-019: hard delete via DB cascade (through projects to
// monitors), other orgs untouched, unknown ⇒ ErrNotFound, and the file-provider refusal
// (spec func-org-deletion §5/§7).
func TestDeleteOrganization(t *testing.T) {
	st, ctx := testStore(t)

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	other, err := st.CreateOrganization(ctx, "globex", "Globex")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "web", Type: domain.MonitorHTTP,
		Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}

	// Unknown org ⇒ ErrNotFound (a valid but absent UUID).
	if err := st.DeleteOrganization(ctx, "00000000-0000-0000-0000-000000000000", storeFixtureActor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete unknown org = %v, want ErrNotFound", err)
	}

	// Happy path: cascades through projects → monitors; other orgs survive.
	if err := st.DeleteOrganization(ctx, org.ID, storeFixtureActor); err != nil {
		t.Fatalf("delete org: %v", err)
	}
	if _, err := st.GetOrganization(ctx, org.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("org after delete = %v, want ErrNotFound", err)
	}
	if _, err := st.GetProject(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("project after org delete = %v, want ErrNotFound (cascade)", err)
	}
	if _, err := st.GetMonitor(ctx, mon.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("monitor after org delete = %v, want ErrNotFound (cascade)", err)
	}
	if _, err := st.GetOrganization(ctx, other.ID); err != nil {
		t.Fatalf("unrelated org must survive: %v", err)
	}

	// A file-provider-owned org is refused and survives.
	org2, err := st.CreateOrganization(ctx, "beta", "Beta")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj2, err := st.CreateProject(ctx, org2.ID, "svc", "Svc")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mon2, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj2.ID, Name: "svc", Type: domain.MonitorHTTP,
		Target: "https://y", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create monitor mon2: %v", err)
	}
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx,
		`INSERT INTO managed_monitors (monitor_id, provider_id, org_id, project_id, source_uid, source_path)
		 VALUES ($1, 'platform', $2, $3, 'svc', 'svc.yaml')`,
		mon2.ID, org2.ID, proj2.ID); err != nil {
		t.Fatalf("seed ownership: %v", err)
	}
	if err := st.DeleteOrganization(ctx, org2.ID, storeFixtureActor); !errors.Is(err, store.ErrManagedByFile) {
		t.Fatalf("delete file-managed org = %v, want ErrManagedByFile", err)
	}
	if _, err := st.GetOrganization(ctx, org2.ID); err != nil {
		t.Fatalf("file-managed org must survive a refused delete: %v", err)
	}
}

// The instance-level audit listing (iter-0155): `RecordAudit` stores an empty OrgID as NULL, and
// those rows are a GLOBAL admin's own history. Both directions of the isolation are asserted here,
// because each one alone would leave a real leak available: an org listing that swept in instance
// rows would show one tenant the installation's history, and an instance listing that swept in org
// rows would do the reverse.
func TestGlobalAuditIsSeparateFromEveryOrgListing(t *testing.T) {
	st, ctx := testStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	actor, err := upsertHuman(ctx, st, "https://idp.test", "sub-ga", "ga@x.com", "Grace")
	if err != nil {
		t.Fatalf("upsert user actor: %v", err)
	}

	// Two instance-level entries (no org) and one org-scoped entry.
	if err := st.RecordAudit(ctx, domain.AuditEntry{ActorUserID: actor.ID, Action: "user.global_admin", Target: "u2"}); err != nil {
		t.Fatalf("record global 1: %v", err)
	}
	if err := st.RecordAudit(ctx, domain.AuditEntry{Action: "user.delete", Target: "u3"}); err != nil {
		t.Fatalf("record global 2 (machine actor): %v", err)
	}
	if err := st.RecordAudit(ctx, domain.AuditEntry{OrgID: org.ID, ActorUserID: actor.ID, Action: "member.add", Target: "viewer"}); err != nil {
		t.Fatalf("record org: %v", err)
	}

	global, err := st.ListGlobalAudit(ctx, 100)
	if err != nil {
		t.Fatalf("list global: %v", err)
	}
	if len(global) != 2 {
		t.Fatalf("instance entries = %d, want 2 — an org-scoped row reached the instance listing, or a "+
			"NULL org broke the scan", len(global))
	}
	for _, e := range global {
		if e.OrgID != "" {
			t.Errorf("instance entry %s carries org %q: this listing is org_id IS NULL only", e.Action, e.OrgID)
		}
	}
	// Newest first, and the actor is enriched from the users table exactly as in the org listing.
	if global[0].Action != "user.delete" {
		t.Errorf("first entry = %q, want the newest (user.delete)", global[0].Action)
	}
	var enriched bool
	for _, e := range global {
		if e.Action == "user.global_admin" {
			enriched = e.ActorEmail == "ga@x.com" && e.ActorName == "Grace"
		}
	}
	if !enriched {
		t.Error("the instance listing did not enrich its actor — the shared read shape was not used")
	}

	// ...and the org's own listing still sees only its own row.
	byOrg, err := st.ListAuditByOrg(ctx, org.ID, 100)
	if err != nil {
		t.Fatalf("list by org: %v", err)
	}
	if len(byOrg) != 1 || byOrg[0].Action != "member.add" {
		t.Fatalf("org listing = %+v, want exactly its own entry — an instance row leaked into an org view", byOrg)
	}
}

// TestCreateUnderAnAbsentOrganizationIsNotFound: a project, an API token or a webhook created under an
// organization that does not exist — a well-formed id naming nothing, or one deleted under the write —
// is ErrNotFound, as a read of the organization is, not the foreign key's error (iter-0232 round 2:
// the API answered it 500).
func TestCreateUnderAnAbsentOrganizationIsNotFound(t *testing.T) {
	st, ctx := testStore(t)
	const absent = "00000000-0000-4000-8000-0000000000ef"
	if _, err := st.CreateProject(ctx, absent, "p", "P"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("CreateProject under an absent organization: %v, want ErrNotFound", err)
	}
	if _, err := st.CreateApiToken(ctx, domain.ApiToken{OrgID: absent, Name: "t", Role: domain.RoleViewer}, store.HashToken("absent-org"), storeFixtureActor); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("CreateApiToken under an absent organization: %v, want ErrNotFound", err)
	}
	if _, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: absent, URL: "https://hooks.example.com/x", Secret: "s", Enabled: true}, storeFixtureActor); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("CreateWebhook under an absent organization: %v, want ErrNotFound", err)
	}
}
