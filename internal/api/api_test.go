package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/contracttest"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/sla"
	"github.com/teamlead-com/cerbix/internal/store"
)

const (
	componentBindingID         = "00000000-0000-4000-8000-000000000001"
	componentBindingProjectBID = "00000000-0000-4000-8000-000000000002"
	componentBindingForeignID  = "00000000-0000-4000-8000-000000000003"
	componentBindingMissingID  = "00000000-0000-4000-8000-000000000099"
)

// fakeStore implements api.Store in memory for hermetic handler tests.
// fakePullRow is a queued pull job with the carrier generation it was enqueued under.
type fakePullRow struct {
	payload    []byte
	generation int
	// workflowKind is the capability the row REQUIRES (FR-029 invariant 6). Empty means any agent
	// may run it, which is every ordinary job; the fake filters on it exactly as the SQL does, so a
	// handler that dropped the claim's declaration is visible here.
	workflowKind string
}

type fakePullTest struct {
	region          string
	payload         []byte
	result          []byte
	claimed         bool
	protocolVersion int
}

type fakeStore struct {
	// noAvailability makes the daily availability reads answer no days, as the store does for a new
	// monitor or project: a nil slice (iter-0232 round 2).
	noAvailability bool

	// auditActors records "<action>|<label>" for every PRINCIPAL door the handlers called. A fake
	// that silently dropped the actor would let a test assert an audited write that never carried
	// its principal, which is the property FR-026 exists for.
	auditActors []string

	// userAliases maps another spelling of a user's id to the id as stored: the database's uuid
	// input accepts upper case, braces and no hyphens, so GetUser finds a row under any of them.
	// DeleteUser does not resolve them — a handler must act on the stored id.
	userAliases map[string]string

	// projectDefaultActors records the actor of every project default-impact write.
	projectDefaultActors []store.AuditActor

	// createBases records the impact-basis source every PRINCIPAL create stated (FR-042 I14).
	createBases []domain.ImpactBasisSource

	// createComponentErr, when set, is what CreateComponent returns instead of a row. It exists so
	// a test can drive the handler's error CLASSIFICATION: an expected refusal and an
	// infrastructure failure must not answer alike (reviewer P1, iter-0181).
	createComponentErr error

	// FR-032 §13a fixtures and recordings.
	expectedRunQueries []store.ExpectedRunQuery
	expectedRunPage    store.ExpectedRunPage
	expectedRunErr     error
	// expectedRunRetentionDays is the CONFIGURED ledger window the handler bounds a range by.
	// Zero takes the documented default.
	expectedRunRetentionDays int

	// announcedWorkflowKinds records what an agent's heartbeat claimed it can run (FR-029
	// invariant 6). A fake that dropped it would let a receiver test pass while announcing
	// nothing, which is exactly the silent-incapability failure the invariant guards.
	announcedWorkflowKinds []string
	// declaredWorkflowKinds records what each CLAIM declared, which is a different assertion from
	// the heartbeat's: the header is re-asserted per request and is what the SQL filter uses.
	declaredWorkflowKinds []string

	rep *fakeReporting
	// deleteServiceErr injects a store-level delete failure (e.g. the §14.2 file pin).
	deleteServiceErr error
	// createIncidentErr and addIncidentUpdateErr inject the two errors D8b's contract turns on:
	// the loser of a concurrent duplicate delivery loses the partial unique index (ErrAlreadyOpen)
	// or the status guard (ErrIncidentTerminal). The RACE itself is proven against the real database
	// in internal/store; what is proven here is what the receiver ANSWERS when it loses one.
	createIncidentErr    error
	addIncidentUpdateErr error
	// FR-021 phase-5 fakes: which monitors a service is covering, and an injected lookup failure.
	delegatedMonitors map[string][]store.DelegationOwner
	delegationErr     error
	// FR-021 phase-3 fakes: the impact graph + correlation reads.
	graphs               map[string]*fakeGraph
	graphErr             error
	impacts              map[string][]domain.ServiceImpactLink
	impactsErr           error
	impactBases          map[string]*domain.ImpactBasis
	impactBasisErr       error
	memberSnapshots      map[string][]domain.IncidentMember // FR-022: present iff the key exists
	memberSnapshotErr    error
	graphActors          []store.GraphActor
	serviceSeq           int
	neighbourHealth      map[string]domain.ServiceHealthNow
	neighbourHealthErr   error
	neighbourHealthCalls int
	// FR-021 phase-4 fakes: the status-page projection, the page CAS counter and the strips.
	projections     map[string]store.ServiceStatusProjection
	serviceDaily    map[string][]store.ServiceDayPoint
	serviceUptime   map[string]*float64
	serviceWithheld map[string]string
	monitorUptime   map[string]float64
	// sliDataFrom / sliLatencyFrom, when set, are the coverage fields every SLI read returns, and
	// monitorUptimeSince the per-monitor uptime_since of the status-page projection (D-0268).
	sliDataFrom            *time.Time
	sliLatencyFrom         *time.Time
	monitorUptimeSince     map[string]time.Time
	pageGeneration         map[string]int64
	projectionCalls        int
	monitorProjectionCalls int
	pageIncidentCalls      int
	// sliCalls counts MonitorSLI and ProjectSLI calls: one per computed SLA window (iter-0204).
	sliCalls     int
	historyCalls int
	// historyMu guards historyCalls: the limiter test runs history renders concurrently.
	historyMu sync.Mutex
	// historyGate, when set, holds every IncidentHistory call until it is closed or fed, and
	// historyInside counts the calls that have arrived — the limiter test's two handles.
	historyGate          chan struct{}
	historyInside        *atomic.Int32
	pageMaintenanceCalls int
	timelineCalls        int
	postmortemCalls      int
	// previews and sealedThrough model the retroactive-maintenance gate.
	previews           map[string]store.MaintenancePreview
	sealedThrough      time.Time
	services           map[string]*fakeService
	orgs               map[string]domain.Organization
	projects           map[string]domain.Project
	users              map[string]domain.User
	byOrg              map[string][]domain.Project
	userOrgs           map[string][]domain.Organization
	members            map[string][]domain.Membership
	monitors           map[string]domain.Monitor
	managed            map[string]store.FileManagement // monitor id → file provenance (ownership)
	managedProjects    map[string]bool                 // project id → owned by a file provider (blocks delete)
	managedOrgs        map[string]bool                 // org id → owns a file-managed project (blocks delete)
	diagnostics        []fakeDiag                      // file-provider bundle diagnostics
	passwords          map[string]string
	sessionsDeletedFor []string
	changePasswordErr  error // ChangePassword fails with this when set
	slaTargets         map[string]domain.SLATarget
	slaReports         map[string]bool // project id -> weekly report enabled
	oidcSettings       *domain.OIDCSettings
	instanceSettings   domain.InstanceSettings
	telephonyNoKey     bool                              // EncryptionKeyConfigured reports false
	telephonyRefusal   *domain.ServicesWithoutRouteError // SaveTelephonySettings answers it unless confirmed
	telephonySaves     []domain.TelephonySaveOptions     // every SaveTelephonySettings call
	// FR-041b: the instance route key (created by the first save, replaced by a regenerate), a phone
	// action list and a snooze per incident id, and the count of regenerates.
	telephonyRouteKey string
	// FR-041c §6.5: the projects' own blocks (by project id) and every block write's options.
	projectBlocks     map[string]domain.ProjectTelephony
	projectBlockSaves []domain.TelephonySaveOptions
	phoneActions      map[string][]domain.PhoneActionView
	snoozes           map[string]*domain.IncidentSnoozeView
	// FR-041b §5.1–§5.3: the inbound half — senders, open codes, action targets, the doors' outcomes —
	// and every read and write the telephony router made (telephony_inbound_test.go).
	inb *fakeInbound
	// FR-041a §4.2 — a person's own number. The fake keeps the plaintext so a test can prove the
	// handlers never echo it; the store's own tests cover the code machinery.
	telephonyOn      bool                           // TelephonyEnabled reports it
	phones           map[string]*fakePhone          // user id -> phone
	phoneCode        string                         // the code SetUserPhone issues ("" = "482193")
	phoneSetErr      error                          // SetUserPhone answers it when set
	phoneVerifyErr   error                          // VerifyUserPhone answers it when set
	phoneGetErr      error                          // GetUserPhone answers it when set
	telephonyErr     error                          // TelephonyEnabled answers it when set
	phoneSendErr     error                          // SendUserPhoneCode answers it when set
	voiceLanguage    string                         // TelephonyVoiceLanguage reports it ("" = en-US)
	voiceLanguageErr error                          // TelephonyVoiceLanguage answers it when set
	canCall          bool                           // TelephonyCanCall reports it (FR-041a revision 9)
	canCallErr       error                          // TelephonyCanCall answers it when set
	onlyRoute        map[string]domain.OnlyRouteFor // PhoneChannelsOnlyRouteFor's scripted lists
	onlyRouteErr     error                          // PhoneChannelsOnlyRouteFor answers it when set
	pc               *fakePhoneChannels             // FR-041a phone channels (api_phonechannels_test.go)
	pr               *fakePhoneReads                // FR-041a refs and phone deliveries (api_phoneread_test.go)
	maintenance      map[string]domain.MaintenanceWindow
	incidents        map[string]domain.Incident
	escPolicies      map[string]domain.EscalationPolicy
	oncall           map[string]domain.OnCallSchedule
	overrides        map[string]domain.OnCallOverride
	pullJobs         map[string][]fakePullRow
	pullSeq          int
	acked            []string
	pullTests        map[string]fakePullTest
	agentHeartbeats  map[string]string
	agentTokens      map[string]domain.AgentToken
	backfilled       []domain.Heartbeat
	incUpdates       map[string][]domain.IncidentUpdate
	// lastUpdateStatus is the status the HANDLER passed down, verbatim — "" for a plain comment.
	lastUpdateStatus string
	postmortems      map[string]domain.Postmortem
	pages            map[string]domain.StatusPage
	components       map[string]domain.Component
	apiTokens        map[string]domain.ApiToken
	webhooks         map[string]domain.Webhook
	channels         map[string]domain.NotificationChannel
	monLinks         map[string][]string // monitor id -> channel ids
	deadOutbox       map[string]domain.OutboxEventView
	replayDeadErr    error // ReplayDeadOutbox and ReplayAllDeadOutbox answer it when set
	searchHits       []domain.SearchHit
	subscribers      map[string]domain.Subscriber // keyed by confirm token
	outboxEvents     []struct {
		Topic   string
		Payload []byte
	}
	audit []domain.AuditEntry

	// iter-0206: model a membership deleted (or cascaded with its project) between the handler's
	// gate and its write, and a project deleted between the gate and the INSERT.
	membershipVanishesOnWrite bool
	projectVanishesOnCreate   bool
	totp                      map[string]struct {
		secret  string
		enabled bool
	}
	recovery map[string]bool // userID|hash -> available

	secrets        map[string]map[string]*fakeSecret // project id → name → secret
	secretRefs     map[string]int                    // "projectID/name" → UI-managed ref count
	secretFileRefs map[string]int                    // "projectID/name" → file-managed ref count
	secretSeq      int
	// project-scoped SLO objective (iter-0155)
	projectTargets map[string]domain.SLATarget
	// global audit (iter-0155)
	globalAudit    []domain.AuditEntry
	globalAuditErr error
	// FR-023: policies belonging to ANOTHER project, and how many escalation-policy writes landed.
	foreignPolicies        map[string]bool
	escalationPolicyWrites int
	// FR-024: the reliability gate's scripted half (see fakeGate); nil until a test touches it.
	gate *fakeGate
	// FR-025: change intelligence's scripted half (see fakeChange); nil until a test touches it.
	change *fakeChange
}

// fakeSecret backs the project secret inventory in memory. The value is kept
// only so tests can assert it never appears in any response body.
type fakeSecret struct {
	id        string
	value     string
	createdAt time.Time
	rotatedAt *time.Time
}

func seededStore() *fakeStore {
	fs := &fakeStore{
		orgs:            map[string]domain.Organization{},
		projects:        map[string]domain.Project{},
		users:           map[string]domain.User{},
		byOrg:           map[string][]domain.Project{},
		userOrgs:        map[string][]domain.Organization{},
		members:         map[string][]domain.Membership{},
		monitors:        map[string]domain.Monitor{},
		passwords:       map[string]string{},
		slaTargets:      map[string]domain.SLATarget{},
		slaReports:      map[string]bool{},
		maintenance:     map[string]domain.MaintenanceWindow{},
		incidents:       map[string]domain.Incident{},
		incUpdates:      map[string][]domain.IncidentUpdate{},
		postmortems:     map[string]domain.Postmortem{},
		pages:           map[string]domain.StatusPage{},
		components:      map[string]domain.Component{},
		projections:     map[string]store.ServiceStatusProjection{},
		serviceDaily:    map[string][]store.ServiceDayPoint{},
		serviceUptime:   map[string]*float64{},
		serviceWithheld: map[string]string{},
		monitorUptime:   map[string]float64{},
		pageGeneration:  map[string]int64{},
		apiTokens:       map[string]domain.ApiToken{},
		webhooks:        map[string]domain.Webhook{},
		channels:        map[string]domain.NotificationChannel{},
		monLinks:        map[string][]string{},
		deadOutbox:      map[string]domain.OutboxEventView{},
		subscribers:     map[string]domain.Subscriber{},
	}
	o1 := domain.Organization{ID: "o1", Slug: "acme", Name: "Acme"}
	o2 := domain.Organization{ID: "o2", Slug: "globex", Name: "Globex"}
	fs.orgs[o1.ID], fs.orgs[o2.ID] = o1, o2
	p1 := domain.Project{ID: "p1", OrgID: "o1", Slug: "api", Name: "API", DefaultIncidentImpact: domain.ImpactMajor}
	p2 := domain.Project{ID: "p2", OrgID: "o1", Slug: "webhook", Name: "Webhook", DefaultIncidentImpact: domain.ImpactMajor}
	p3 := domain.Project{ID: "p3", OrgID: "o2", Slug: "file", Name: "File", DefaultIncidentImpact: domain.ImpactMajor}
	for _, p := range []domain.Project{p1, p2, p3} {
		fs.projects[p.ID] = p
		fs.byOrg[p.OrgID] = append(fs.byOrg[p.OrgID], p)
	}
	fs.users["u1"] = domain.User{ID: "u1", Email: "u1@x"}
	fs.monitors["mon1"] = domain.Monitor{RecoveryThreshold: 1, ID: "mon1", ProjectID: "p1", Name: "api-health", Type: domain.MonitorHTTP, Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true}
	fs.monitors["mon3"] = domain.Monitor{RecoveryThreshold: 1, ID: "mon3", ProjectID: "p3", Name: "globex", Type: domain.MonitorHTTP, Target: "https://y", IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true}
	fs.monitors["monp"] = domain.Monitor{RecoveryThreshold: 1, ID: "monp", ProjectID: "p1", Name: "nightly-backup", Type: domain.MonitorPush, IntervalSeconds: 3600, Enabled: true, PushToken: "tok-push"}
	// A seeded open incident in p1, and a resolved one in p3 (other org).
	fs.incidents["inc1"] = domain.Incident{ID: "inc1", ProjectID: "p1", Title: "api degraded", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual}
	fs.incUpdates["inc1"] = []domain.IncidentUpdate{{ID: "iu1", IncidentID: "inc1", Status: domain.IncidentInvestigating, Body: "looking into it"}}
	fs.incidents["inc3"] = domain.Incident{ID: "inc3", ProjectID: "p3", Title: "file outage", Status: domain.IncidentResolved, Impact: domain.ImpactMinor, Source: domain.SourceManual}
	// Status pages in o1 across the three visibilities, one with a monitor-backed component.
	fs.pages["sp1"] = domain.StatusPage{ID: "sp1", OrgID: "o1", Slug: "acme-status", Title: "Acme", Visibility: domain.VisibilityPublic}
	fs.pages["sp2"] = domain.StatusPage{ID: "sp2", OrgID: "o1", Slug: "internal-status", Title: "Internal", Visibility: domain.VisibilityInternal}
	fs.pages["sp3"] = domain.StatusPage{ID: "sp3", OrgID: "o1", Slug: "secret-status", Title: "Secret", Visibility: domain.VisibilityUnlisted, UnlistedToken: "tok123"}
	// A migrated row: the backfill gave every monitor-bound component source='monitor' (00081).
	fs.components["c1"] = domain.Component{ID: "c1", StatusPageID: "sp1", OrgID: "o1", Name: "API",
		Source: domain.ComponentSourceMonitor, SourceProject: "p1", MonitorID: "mon1"}
	fs.apiTokens["at1"] = domain.ApiToken{ID: "at1", OrgID: "o1", Name: "ci", Role: domain.RoleEditor}
	fs.webhooks["wh1"] = domain.Webhook{ID: "wh1", OrgID: "o1", URL: "https://hook.example/x", Secret: "s", Enabled: true}
	fs.channels["nc1"] = domain.NotificationChannel{ID: "nc1", ProjectID: "p1", Type: domain.ChannelWebhook, Name: "ops", Config: map[string]string{"url": "https://hook.example/n"}, Enabled: true}
	fs.channels["nc3"] = domain.NotificationChannel{ID: "nc3", ProjectID: "p3", Type: domain.ChannelSlack, Name: "globex", Config: map[string]string{"url": "https://hook.example/c"}, Enabled: true}
	return fs
}

func (f *fakeStore) ListOrganizations(context.Context) ([]domain.Organization, error) {
	return []domain.Organization{f.orgs["o1"], f.orgs["o2"]}, nil
}
func (f *fakeStore) ListOrganizationsForUser(_ context.Context, userID string) ([]domain.Organization, error) {
	return f.userOrgs[userID], nil
}
func (f *fakeStore) CreateOrganization(_ context.Context, slug, name string) (domain.Organization, error) {
	for _, existing := range f.orgs {
		if existing.Slug == slug {
			return domain.Organization{}, store.ErrConflict
		}
	}
	o := domain.Organization{ID: "new", Slug: slug, Name: name}
	f.orgs[o.ID] = o
	return o, nil
}
func (f *fakeStore) GetOrganization(_ context.Context, id string) (domain.Organization, error) {
	o, ok := f.orgs[id]
	if !ok {
		return domain.Organization{}, store.ErrNotFound
	}
	return o, nil
}
func (f *fakeStore) DeleteOrganization(_ context.Context, orgID string, actor store.AuditActor) (err error) {
	org := f.orgs[orgID]
	defer func() {
		f.auditOnSuccess(&err, "", actor, "org.delete", func() string { return store.OrgDeleteAuditTarget(org.Slug, org.Name, orgID) })
	}()
	if _, ok := f.orgs[orgID]; !ok {
		return store.ErrNotFound
	}
	if f.managedOrgs[orgID] {
		return store.ErrManagedByFile
	}
	delete(f.orgs, orgID)
	return nil
}
func (f *fakeStore) ListProjectsByOrg(_ context.Context, orgID string) ([]domain.Project, error) {
	return f.byOrg[orgID], nil
}
func (f *fakeStore) CreateProject(_ context.Context, orgID, slug, name string) (domain.Project, error) {
	for _, existing := range f.projects {
		if existing.OrgID == orgID && existing.Slug == slug {
			return domain.Project{}, store.ErrConflict
		}
	}
	p := domain.Project{ID: "np", OrgID: orgID, Slug: slug, Name: name, DefaultIncidentImpact: domain.ImpactMajor}
	f.projects[p.ID] = p
	return p, nil
}
func (f *fakeStore) GetProject(_ context.Context, id string) (domain.Project, error) {
	p, ok := f.projects[id]
	if !ok {
		return domain.Project{}, store.ErrNotFound
	}
	return p, nil
}
func (f *fakeStore) SetProjectDefaultIncidentImpact(_ context.Context, projectID string, impact domain.IncidentImpact, actor store.AuditActor) (domain.Project, error) {
	p, ok := f.projects[projectID]
	if !ok {
		return domain.Project{}, store.ErrNotFound
	}
	f.projectDefaultActors = append(f.projectDefaultActors, actor)
	p.DefaultIncidentImpact = impact
	f.projects[projectID] = p
	return p, nil
}
func (f *fakeStore) DeleteProject(_ context.Context, orgID, projectID string, actor store.AuditActor) (err error) {
	defer func() { f.auditOnSuccess(&err, orgID, actor, "project.delete", func() string { return projectID }) }()
	p, ok := f.projects[projectID]
	if !ok || p.OrgID != orgID {
		return store.ErrNotFound
	}
	if f.managedProjects[projectID] {
		return store.ErrManagedByFile
	}
	delete(f.projects, projectID)
	return nil
}
func (f *fakeStore) CreateMembership(_ context.Context, m domain.Membership, actor store.AuditActor) (created domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, m.OrgID, actor, "member.add", func() string { return store.MemberAuditTarget(created) })
	}()
	if _, ok := f.users[m.UserID]; !ok {
		return domain.Membership{}, store.ErrMembershipRefused // the user's foreign key
	}
	m.ID = "m-new"
	return m, nil
}
func (f *fakeStore) ListOrgMembers(_ context.Context, orgID string) ([]domain.Member, error) {
	var out []domain.Member
	for _, m := range f.members[orgID] {
		u := f.users[m.UserID]
		out = append(out, domain.Member{Membership: m, Email: u.Email, DisplayName: u.DisplayName})
	}
	return out, nil
}
func (f *fakeStore) GetMembership(_ context.Context, id string) (domain.Membership, error) {
	for _, list := range f.members {
		for _, m := range list {
			if m.ID == id {
				return m, nil
			}
		}
	}
	return domain.Membership{}, store.ErrNotFound
}

// Project-scoped member methods (iter-0206). They filter by project the way the SQL does; the
// store tests on a real database are what hold the SQL scope itself.
func (f *fakeStore) ListProjectMembers(_ context.Context, projectID string) ([]domain.Member, error) {
	p := f.projects[projectID]
	var out []domain.Member
	for _, m := range f.members[p.OrgID] {
		if m.ProjectID == projectID {
			u := f.users[m.UserID]
			out = append(out, domain.Member{Membership: m, Email: u.Email, DisplayName: u.DisplayName})
		}
	}
	return out, nil
}
func (f *fakeStore) ListProjectInheritedMembers(_ context.Context, projectID string) ([]domain.InheritedMember, error) {
	p := f.projects[projectID]
	var out []domain.InheritedMember
	for _, m := range f.members[p.OrgID] {
		if m.ProjectID == "" {
			u := f.users[m.UserID]
			out = append(out, domain.InheritedMember{Role: m.Role, Email: u.Email, DisplayName: u.DisplayName})
		}
	}
	return out, nil
}
func (f *fakeStore) CreateProjectMembership(_ context.Context, projectID, userID string, role domain.Role, actor store.AuditActor) (created domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, created.OrgID, actor, "member.add", func() string { return store.MemberAuditTarget(created) })
	}()
	p, ok := f.projects[projectID]
	if !ok || f.projectVanishesOnCreate {
		return domain.Membership{}, store.ErrNotFound
	}
	if _, ok := f.users[userID]; !ok {
		return domain.Membership{}, store.ErrUnknownUser
	}
	for _, m := range f.members[p.OrgID] {
		if m.ProjectID == projectID && m.UserID == userID {
			return domain.Membership{}, store.ErrConflict
		}
	}
	m := domain.Membership{ID: "m-new-" + userID, UserID: userID, OrgID: p.OrgID, ProjectID: projectID, Role: role}
	if err := m.Validate(); err != nil {
		return domain.Membership{}, err
	}
	f.members[p.OrgID] = append(f.members[p.OrgID], m)
	return m, nil
}
func (f *fakeStore) UpdateProjectMembershipRole(_ context.Context, projectID, id string, role domain.Role, actor store.AuditActor) (updated domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, updated.OrgID, actor, "member.role_change", func() string { return store.MemberAuditTarget(updated) })
	}()
	if f.membershipVanishesOnWrite {
		return domain.Membership{}, store.ErrNotFound
	}
	p := f.projects[projectID]
	for i, m := range f.members[p.OrgID] {
		if m.ID == id && m.ProjectID == projectID {
			f.members[p.OrgID][i].Role = role
			return f.members[p.OrgID][i], nil
		}
	}
	return domain.Membership{}, store.ErrNotFound
}
func (f *fakeStore) DeleteProjectMembership(_ context.Context, projectID, id string, actor store.AuditActor) (gone domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, gone.OrgID, actor, "member.remove", func() string { return store.MemberRemoveAuditTarget(gone) })
	}()
	if f.membershipVanishesOnWrite {
		return domain.Membership{}, store.ErrNotFound
	}
	p := f.projects[projectID]
	list := f.members[p.OrgID]
	for i, m := range list {
		if m.ID == id && m.ProjectID == projectID {
			f.members[p.OrgID] = append(list[:i:i], list[i+1:]...)
			return m, nil
		}
	}
	return domain.Membership{}, store.ErrNotFound
}
func (f *fakeStore) UpdateMembershipRole(_ context.Context, id string, role domain.Role, actor store.AuditActor) (updated domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, updated.OrgID, actor, "member.role_change", func() string { return store.MemberAuditTarget(updated) })
	}()
	if f.membershipVanishesOnWrite {
		return domain.Membership{}, store.ErrNotFound
	}
	for orgID, list := range f.members {
		for i, m := range list {
			if m.ID == id {
				f.members[orgID][i].Role = role
				return f.members[orgID][i], nil
			}
		}
	}
	return domain.Membership{}, store.ErrNotFound
}
func (f *fakeStore) DeleteMembership(_ context.Context, id string, actor store.AuditActor) (gone domain.Membership, err error) {
	defer func() {
		f.auditOnSuccess(&err, gone.OrgID, actor, "member.remove", func() string { return store.MemberRemoveAuditTarget(gone) })
	}()
	if f.membershipVanishesOnWrite {
		return domain.Membership{}, store.ErrNotFound
	}
	for orgID, list := range f.members {
		for i, m := range list {
			if m.ID == id {
				f.members[orgID] = append(list[:i], list[i+1:]...)
				return m, nil
			}
		}
	}
	return domain.Membership{}, store.ErrNotFound
}
func (f *fakeStore) CountOrgAdmins(_ context.Context, orgID string) (int, error) {
	n := 0
	for _, m := range f.members[orgID] {
		if m.ProjectID == "" && m.Role == domain.RoleOrgAdmin {
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) GetUser(_ context.Context, id string) (domain.User, error) {
	if stored, ok := f.userAliases[id]; ok {
		id = stored
	}
	u, ok := f.users[id]
	if !ok {
		return domain.User{}, store.ErrNotFound
	}
	return u, nil
}
func (f *fakeStore) GetUserByEmail(_ context.Context, email string) (domain.User, error) {
	for _, u := range f.users {
		if u.Email == email {
			return u, nil
		}
	}
	return domain.User{}, store.ErrNotFound
}
func (f *fakeStore) ListAllUsers(_ context.Context, q string) ([]domain.AdminUser, error) {
	var out []domain.AdminUser
	for _, u := range f.users {
		if q != "" && !strings.Contains(strings.ToLower(u.Email+" "+u.DisplayName), strings.ToLower(q)) {
			continue
		}
		au := domain.AdminUser{User: u, AuthType: "local", Memberships: []domain.AdminUserMembership{}}
		for _, ms := range f.members {
			for _, m := range ms {
				if m.UserID == u.ID {
					au.Memberships = append(au.Memberships, domain.AdminUserMembership{OrgID: m.OrgID, ProjectID: m.ProjectID, Role: m.Role})
				}
			}
		}
		out = append(out, au)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}
func (f *fakeStore) SetGlobalAdminByPrincipal(_ context.Context, id string, admin bool, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "user.global_admin", func() string { return store.UserGlobalAdminAuditTarget(f.users[id].Email, id, admin) })
	}()
	u, ok := f.users[id]
	if !ok {
		return store.ErrNotFound
	}
	u.IsGlobalAdmin = admin
	f.users[id] = u
	return nil
}
func (f *fakeStore) DeleteUser(_ context.Context, id string, actor store.AuditActor) (err error) {
	email := f.users[id].Email
	defer func() {
		f.auditOnSuccess(&err, "", actor, "user.delete", func() string { return store.UserDeleteAuditTarget(email, id) })
	}()
	if _, ok := f.users[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.users, id)
	for orgID, ms := range f.members {
		kept := ms[:0]
		for _, m := range ms {
			if m.UserID != id {
				kept = append(kept, m)
			}
		}
		f.members[orgID] = kept
	}
	return nil
}
func (f *fakeStore) CountGlobalAdmins(_ context.Context) (int, error) {
	n := 0
	for _, u := range f.users {
		if u.IsGlobalAdmin {
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) ListMonitorsByProject(_ context.Context, projectID string) ([]domain.Monitor, error) {
	var out []domain.Monitor
	for _, m := range f.monitors {
		if m.ProjectID == projectID {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeStore) ListRegions(_ context.Context) ([]string, error) {
	seen := map[string]bool{domain.DefaultRegion: true}
	out := []string{domain.DefaultRegion}
	for _, m := range f.monitors {
		if m.Region != "" && !seen[m.Region] {
			seen[m.Region] = true
			out = append(out, m.Region)
		}
	}
	return out, nil
}

// The three monitor doors of FR-026 §10 record their actor exactly as the incident doors do, so a
// handler test can assert the write carried its principal — a fake that dropped it would pass while
// the product wrote an anonymous row.
//
// As the store, the create is all or nothing: a parent or a channel that is not the project's refuses
// it before anything is kept or audited.
func (f *fakeStore) CreateMonitorWithLinksByPrincipal(ctx context.Context, m domain.Monitor, links store.MonitorLinks, actor store.AuditActor) (domain.Monitor, error) {
	m.ID = "mon-new"
	for _, p := range links.DependsOn {
		if parent, ok := f.monitors[p]; p != "" && (!ok || parent.ProjectID != m.ProjectID) {
			return domain.Monitor{}, store.ErrDependencyForeign
		}
	}
	var chans []string
	for _, c := range links.NotificationChannelIDs {
		ch, ok := f.channels[c]
		if !ok || ch.ProjectID != m.ProjectID {
			return domain.Monitor{}, store.ErrRoutingReferenceNotInProject
		}
		if !containsID(chans, c) {
			chans = append(chans, c)
		}
	}
	f.auditActors = append(f.auditActors, string(store.MonitorAuditCreate)+"|"+actor.Label)
	m.DependsOn = dedupeNonEmpty(links.DependsOn)
	f.monitors[m.ID] = m
	if len(chans) > 0 {
		f.monLinks[m.ID] = chans
	}
	return m, nil
}

// CreateMonitorSetByPrincipal is the set's door (iter-0232 round 5): each monitor as the single
// create's fake keeps it, the composite's children the members' ids, and all or nothing — a refusal
// restores what was there and names the monitor it was about.
func (f *fakeStore) CreateMonitorSetByPrincipal(ctx context.Context, members []store.MonitorDraft, composite store.MonitorDraft, actor store.AuditActor) (domain.Monitor, []domain.Monitor, error) {
	monitors, links, actors := map[string]domain.Monitor{}, map[string][]string{}, append([]string(nil), f.auditActors...)
	for k, v := range f.monitors {
		monitors[k] = v
	}
	for k, v := range f.monLinks {
		links[k] = v
	}
	restore := func() { f.monitors, f.monLinks, f.auditActors = monitors, links, actors }
	keep := func(m domain.Monitor, id string) domain.Monitor {
		delete(f.monitors, m.ID)
		m.ID = id
		f.monitors[id] = m
		if l, ok := f.monLinks["mon-new"]; ok {
			delete(f.monLinks, "mon-new")
			f.monLinks[id] = l
		}
		return m
	}
	created := make([]domain.Monitor, 0, len(members))
	ids := make([]string, 0, len(members))
	for i, d := range members {
		m, err := f.CreateMonitorWithLinksByPrincipal(ctx, d.Monitor, d.Links, actor)
		if err != nil {
			restore()
			return domain.Monitor{}, nil, store.MonitorSetMemberError{Member: i, Err: err}
		}
		m = keep(m, fmt.Sprintf("mon-set-%d", i))
		created = append(created, m)
		ids = append(ids, m.ID)
	}
	c := composite.Monitor
	c.Config = map[string]string{}
	for k, v := range composite.Monitor.Config {
		c.Config[k] = v
	}
	c.Config["children"] = strings.Join(ids, ",")
	cm, err := f.CreateMonitorWithLinksByPrincipal(ctx, c, composite.Links, actor)
	if err != nil {
		restore()
		return domain.Monitor{}, nil, store.MonitorSetMemberError{Member: store.MonitorSetComposite, Err: err}
	}
	return keep(cm, "mon-set-composite"), created, nil
}

func dedupeNonEmpty(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id != "" && !containsID(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// The writer-mode readers of FR-028: the fake keeps ONE map, so what distinguishes them here
// is what they hand back — the safe readers strip the writer-only keys the way the store's
// safe scanner omits them, which is what an API test asserting a viewer's response needs.
func (f *fakeStore) GetMonitorForWriter(ctx context.Context, id string) (domain.Monitor, error) {
	return f.getMonitorRaw(id)
}
func (f *fakeStore) ListMonitorsByProjectForWriter(ctx context.Context, projectID string) ([]domain.Monitor, error) {
	var out []domain.Monitor
	for _, m := range f.monitors {
		if m.ProjectID == projectID {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeStore) getMonitorRaw(id string) (domain.Monitor, error) {
	m, ok := f.monitors[id]
	if !ok {
		return domain.Monitor{}, store.ErrNotFound
	}
	return m, nil
}

func (f *fakeStore) GetMonitor(_ context.Context, id string) (domain.Monitor, error) {
	m, ok := f.monitors[id]
	if !ok {
		return domain.Monitor{}, store.ErrNotFound
	}
	return m, nil
}
func (f *fakeStore) GetMonitorByPushToken(_ context.Context, token string) (domain.Monitor, time.Time, error) {
	for _, m := range f.monitors {
		if m.PushToken == token {
			return m, time.Unix(1700000000, 0), nil // fixed ingress received_at for tests
		}
	}
	return domain.Monitor{}, time.Time{}, store.ErrNotFound
}
func (f *fakeStore) UpdateMonitorByPrincipal(ctx context.Context, m domain.Monitor, actor store.AuditActor, _ bool, dependsOn *[]string) (domain.Monitor, error) {
	f.auditActors = append(f.auditActors, string(store.MonitorAuditUpdate)+"|"+actor.Label)
	if _, ok := f.monitors[m.ID]; !ok {
		return domain.Monitor{}, store.ErrNotFound
	}
	if _, managed := f.managed[m.ID]; managed {
		return domain.Monitor{}, store.ErrManagedByFile
	}
	// As the store: the dependencies after the ownership check, the refusal changing nothing.
	if dependsOn != nil {
		if err := f.replaceDependencies(ctx, m.ID, m.ProjectID, *dependsOn); err != nil {
			return domain.Monitor{}, err
		}
		m.DependsOn = *dependsOn
	}
	f.monitors[m.ID] = m
	return m, nil
}
func (f *fakeStore) DeleteMonitorByPrincipal(_ context.Context, id string, actor store.AuditActor) error {
	f.auditActors = append(f.auditActors, string(store.MonitorAuditDelete)+"|"+actor.Label)
	if _, ok := f.monitors[id]; !ok {
		return store.ErrNotFound
	}
	if _, managed := f.managed[id]; managed {
		return store.ErrManagedByFile
	}
	delete(f.monitors, id)
	return nil
}
func (f *fakeStore) MonitorProvenance(_ context.Context, id string) (store.FileManagement, bool, error) {
	fm, ok := f.managed[id]
	return fm, ok, nil
}

// fakeDiag pairs a diagnostic with its org id for the org-scoped filter.
type fakeDiag struct {
	orgID string
	diag  store.FileProviderDiagnostic
}

func (f *fakeStore) FileProviderDiagnostics(_ context.Context, orgID string) ([]store.FileProviderDiagnostic, error) {
	var out []store.FileProviderDiagnostic
	for _, d := range f.diagnostics {
		if orgID == "" || d.orgID == orgID {
			out = append(out, d.diag)
		}
	}
	return out, nil
}
func (f *fakeStore) MonitorProvenanceBatch(_ context.Context, ids []string) (map[string]store.FileManagement, error) {
	out := map[string]store.FileManagement{}
	for _, id := range ids {
		if fm, ok := f.managed[id]; ok {
			out[id] = fm
		}
	}
	return out, nil
}
func (f *fakeStore) replaceDependencies(_ context.Context, monitorID, projectID string, parents []string) error {
	for _, p := range parents {
		parent, ok := f.monitors[p]
		if !ok || parent.ProjectID != projectID || p == monitorID {
			return store.ErrDependencyForeign
		}
		for _, gp := range parent.DependsOn { // one-level cycle check is enough for the fake
			if gp == monitorID {
				return store.ErrDependencyCycle
			}
		}
	}
	if m, ok := f.monitors[monitorID]; ok {
		m.DependsOn = parents
		f.monitors[monitorID] = m
	}
	return nil
}
func (f *fakeStore) ListRecentHeartbeats(_ context.Context, _ string, _ int) ([]domain.Heartbeat, error) {
	return nil, nil
}

// FR-032 §13a. The fake RECORDS the query and returns a planted page, which is what lets a handler
// test assert the parameters the handler DERIVED — the range, the limit, the decoded cursor — as
// well as the body it renders. The store's own SQL is tested against a real database.
func (f *fakeStore) ListExpectedRuns(_ context.Context, q store.ExpectedRunQuery) (store.ExpectedRunPage, error) {
	f.expectedRunQueries = append(f.expectedRunQueries, q)
	return f.expectedRunPage, f.expectedRunErr
}

// FR-032 §13a. Zero means "nobody planted one", and the store's own default is then the honest
// answer — the same rule `(*Store).ExpectedRunRetentionDays` applies to a store nobody wired.
func (f *fakeStore) ExpectedRunRetentionDays() int {
	if f.expectedRunRetentionDays <= 0 {
		return domain.DefaultExpectedRunRetentionDays
	}
	return f.expectedRunRetentionDays
}
func (f *fakeStore) PasswordHashByID(_ context.Context, id string) (string, error) {
	h, ok := f.passwords[id]
	if !ok {
		return "", store.ErrNotFound
	}
	return h, nil
}

// ChangePassword models the one transaction: on failure neither the hash nor the sessions change.
func (f *fakeStore) ChangePassword(_ context.Context, id, passwordHash, _ string) (int64, error) {
	if f.changePasswordErr != nil {
		return 0, f.changePasswordErr
	}
	if _, ok := f.passwords[id]; !ok {
		return 0, store.ErrNotFound
	}
	f.passwords[id] = passwordHash
	f.sessionsDeletedFor = append(f.sessionsDeletedFor, id)
	return 0, nil
}
func (f *fakeStore) MonitorSLI(_ context.Context, _ string, _ time.Time) (store.SLICounts, error) {
	f.sliCalls++
	return store.SLICounts{Total: 100, Up: 99, AvgLatencyMS: 12, DataFrom: f.sliDataFrom, LatencyFrom: f.sliLatencyFrom}, nil
}
func (f *fakeStore) ProjectSLI(_ context.Context, _ string, _ time.Time) (store.SLICounts, error) {
	f.sliCalls++
	return store.SLICounts{Total: 200, Up: 198, AvgLatencyMS: 15, DataFrom: f.sliDataFrom, LatencyFrom: f.sliLatencyFrom}, nil
}
func (f *fakeStore) MonitorDailyAvailability(_ context.Context, _ string, _ time.Time) ([]store.DailyAvailability, error) {
	if f.noAvailability {
		return nil, nil
	}
	return []store.DailyAvailability{{Up: 90, Total: 100, UptimePercent: 90}, {Up: 100, Total: 100, UptimePercent: 100}}, nil
}
func (f *fakeStore) ProjectDailyAvailability(_ context.Context, _ string, _ time.Time) ([]store.DailyAvailability, error) {
	if f.noAvailability {
		return nil, nil
	}
	return []store.DailyAvailability{{Up: 198, Total: 200, UptimePercent: 99}}, nil
}
func (f *fakeStore) UpsertMonitorSLATarget(_ context.Context, monitorID, window string, objective float64, burnAlert bool, rules []domain.BurnRule) (domain.SLATarget, error) {
	// Mirror the store contract: enabling with no rules seeds the SRE defaults.
	if burnAlert && rules == nil {
		if prev, ok := f.slaTargets[monitorID+"|"+window]; ok && len(prev.BurnRules) > 0 {
			rules = prev.BurnRules
		} else {
			rules = domain.DefaultBurnRules()
		}
	}
	t := domain.SLATarget{ID: "t", MonitorID: monitorID, Window: window, Objective: objective, BurnAlertEnabled: burnAlert, BurnRules: rules}
	f.slaTargets[monitorID+"|"+window] = t
	return t, nil
}
func (f *fakeStore) GetMonitorSLATarget(_ context.Context, monitorID, window string) (domain.SLATarget, error) {
	t, ok := f.slaTargets[monitorID+"|"+window]
	if !ok {
		return domain.SLATarget{}, store.ErrNotFound
	}
	return t, nil
}
func (f *fakeStore) SetProjectSLAReport(_ context.Context, projectID string, enabled bool) (bool, error) {
	f.slaReports[projectID] = enabled
	return enabled, nil
}
func (f *fakeStore) ProjectSLAReportEnabled(_ context.Context, projectID string) (bool, error) {
	return f.slaReports[projectID], nil
}
func (f *fakeStore) GetOIDCSettings(_ context.Context) (domain.OIDCSettings, error) {
	if f.oidcSettings == nil {
		return domain.OIDCSettings{}, store.ErrNotFound
	}
	return *f.oidcSettings, nil
}
func (f *fakeStore) GetInstanceSettings(_ context.Context) (domain.InstanceSettings, error) {
	return f.instanceSettings, nil
}
func (f *fakeStore) UpsertBranding(_ context.Context, b domain.Branding) error {
	f.instanceSettings.Branding = b
	return nil
}
func (f *fakeStore) UpsertAuthPolicy(_ context.Context, p domain.AuthPolicy) error {
	f.instanceSettings.AuthPolicy = p
	return nil
}
func (f *fakeStore) UpsertAlerting(_ context.Context, a domain.Alerting) error {
	f.instanceSettings.Alerting = a
	return nil
}
func (f *fakeStore) UpsertMonitorDefaults(_ context.Context, d domain.MonitorDefaults) error {
	f.instanceSettings.MonitorDefaults = d
	return nil
}
func (f *fakeStore) UpsertMail(_ context.Context, m domain.MailSettings) error {
	f.instanceSettings.Mail = m
	return nil
}
func (f *fakeStore) EncryptionKeyConfigured() bool { return !f.telephonyNoKey }

func (f *fakeStore) TelephonyEnabled(context.Context) (bool, error) {
	if f.telephonyErr != nil {
		return false, f.telephonyErr
	}
	return f.telephonyOn, nil
}

type fakePhone struct {
	number   string
	verified bool
	language *string
	quiet    *domain.QuietHours
	code     string
}

// view is the phone as its owner reads it; the fake does not judge `active` (the store's SQL does).
func (p *fakePhone) view() domain.UserPhone {
	v := domain.UserPhone{NumberMasked: domain.MaskPhone(p.number), Verified: p.verified, Language: p.language}
	if p.quiet != nil {
		v.QuietHours = &domain.UserQuietHours{QuietHours: *p.quiet}
	}
	return v
}

// SetUserPhone models the store's contract: key, E.164, a person, one number per person, the
// verified re-PUT no-op, replacing clears verification and keeps the language.
func (f *fakeStore) SetUserPhone(_ context.Context, userID, number string, actor store.AuditActor, _ ...*domain.PhoneQuotaCharge) (phone domain.UserPhone, code string, err error) {
	defer func() {
		if code != "" { // the verified number again writes nothing
			f.auditOnSuccess(&err, "", actor, "user.phone.set", func() string { return store.UserAuditTarget(userID) })
		}
	}()
	if f.phoneSetErr != nil {
		return domain.UserPhone{}, "", f.phoneSetErr
	}
	if f.telephonyNoKey {
		return domain.UserPhone{}, "", domain.ErrPhoneKeyMissing
	}
	n, err := domain.NormalizeE164(number)
	if err != nil {
		return domain.UserPhone{}, "", err
	}
	u, ok := f.users[userID]
	if !ok {
		return domain.UserPhone{}, "", store.ErrNotFound
	}
	if u.Kind == domain.UserKindMachine {
		return domain.UserPhone{}, "", domain.ErrPhoneNotHuman
	}
	if f.phones == nil {
		f.phones = map[string]*fakePhone{}
	}
	cur := f.phones[userID]
	if cur != nil && cur.number == n && cur.verified {
		return cur.view(), "", nil
	}
	for id, p := range f.phones {
		if id != userID && p.number == n {
			return domain.UserPhone{}, "", domain.ErrPhoneNumberInUse
		}
	}
	code = f.phoneCode
	if code == "" {
		code = "482193"
	}
	next := &fakePhone{number: n, code: code}
	if cur != nil {
		next.language = cur.language
	}
	f.phones[userID] = next
	return next.view(), code, nil
}

func (f *fakeStore) VerifyUserPhone(_ context.Context, userID, code string, actor store.AuditActor) (_ domain.UserPhone, err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "user.phone.verify", func() string { return store.UserAuditTarget(userID) })
	}()
	p := f.phones[userID]
	if p == nil {
		return domain.UserPhone{}, store.ErrNotFound
	}
	if f.phoneVerifyErr != nil {
		return domain.UserPhone{}, f.phoneVerifyErr
	}
	if p.code == "" {
		return domain.UserPhone{}, domain.ErrPhoneCodeExpired
	}
	if code != p.code {
		return domain.UserPhone{}, domain.ErrPhoneCodeIncorrect
	}
	p.verified, p.code = true, ""
	return p.view(), nil
}

func (f *fakeStore) DeleteUserPhone(_ context.Context, userID string, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "user.phone.delete", func() string { return store.UserAuditTarget(userID) })
	}()
	if f.phones[userID] == nil {
		return store.ErrNotFound
	}
	delete(f.phones, userID)
	return nil
}

// SetUserPhonePreferences models the store: ErrNotFound without a number; a zone under "Mars/" is one
// the database does not know (the real check is PostgreSQL's, PLAN L9).
func (f *fakeStore) SetUserPhonePreferences(_ context.Context, userID string, prefs domain.UserPhonePreferences) (domain.UserPhone, error) {
	p := f.phones[userID]
	if p == nil {
		return domain.UserPhone{}, store.ErrNotFound
	}
	if prefs.SetQuietHours && prefs.QuietHours != nil && strings.HasPrefix(prefs.QuietHours.TZ, "Mars/") {
		return domain.UserPhone{}, domain.ErrQuietHoursUnknownZone
	}
	if prefs.SetLanguage {
		p.language = prefs.Language
	}
	if prefs.SetQuietHours {
		p.quiet = prefs.QuietHours
	}
	return p.view(), nil
}

func (f *fakeStore) GetUserPhone(_ context.Context, userID string) (*domain.UserPhone, error) {
	if f.phoneGetErr != nil {
		return nil, f.phoneGetErr
	}
	p := f.phones[userID]
	if p == nil {
		return nil, nil
	}
	v := p.view()
	return &v, nil
}

func (f *fakeStore) VerifiedUserPhoneNumber(_ context.Context, userID string) (string, error) {
	p := f.phones[userID]
	if p == nil || !p.verified {
		return "", store.ErrNotFound
	}
	if f.telephonyNoKey { // the number is ciphertext; opening it needs the key (D29)
		return "", domain.ErrPhoneKeyMissing
	}
	return p.number, nil
}

// SaveTelephonySettings models the store's contract (§4.1): refused without a key, blank secrets
// keep, headers_clear removes the map and conflicts with new headers, and the scripted 409 list is
// answered unless the write is confirmed. Routability itself is the store's own test.
func (f *fakeStore) SaveTelephonySettings(_ context.Context, ts domain.TelephonySettings, opts domain.TelephonySaveOptions, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "settings.telephony.update", func() string { return store.TelephonySettingsAuditTarget })
	}()
	f.telephonySaves = append(f.telephonySaves, opts)
	if f.telephonyNoKey {
		return domain.ErrEncryptionKeyMissing
	}
	if opts.HeadersClear && len(ts.GenericHTTP.Headers) > 0 {
		return domain.ErrTelephonyHeadersConflict
	}
	if f.telephonyRefusal != nil && !opts.ConfirmUnroutable {
		return f.telephonyRefusal
	}
	stored := f.instanceSettings.Telephony
	if ts.Twilio.AuthToken == "" {
		ts.Twilio.AuthToken, ts.AuthTokenUnreadable = stored.Twilio.AuthToken, stored.AuthTokenUnreadable
	}
	switch {
	case opts.HeadersClear:
		ts.GenericHTTP.Headers = nil
	case len(ts.GenericHTTP.Headers) == 0:
		ts.GenericHTTP.Headers, ts.HeadersUnreadable = stored.GenericHTTP.Headers, stored.HeadersUnreadable
	}
	// PLAN L14: a limit the request did not name keeps the stored one.
	if opts.KeepQuota.SMSSegments {
		ts.QuotaSMSSegments = stored.QuotaSMSSegments
	}
	if opts.KeepQuota.CallMinutes {
		ts.QuotaCallMinutes = stored.QuotaCallMinutes
	}
	if opts.KeepQuota.ProjectSMSSegments {
		ts.ProjectQuotaSMSSegments = stored.ProjectQuotaSMSSegments
	}
	if opts.KeepQuota.ProjectCallMinutes {
		ts.ProjectQuotaCallMinutes = stored.ProjectQuotaCallMinutes
	}
	ts.Configured = true
	f.instanceSettings.Telephony = ts
	if f.telephonyRouteKey == "" { // R2: the first save creates the instance's key
		f.telephonyRouteKey = "AbCdEfGhIjKlMnOpQrStUv"
	}
	return nil
}

// TelephonyInbound models the store's contract (§5.1): the state and URLs of the stored group under
// the instance's key — none before the first save.
func (f *fakeStore) TelephonyInbound(_ context.Context) (domain.TelephonyInbound, error) {
	return domain.NewTelephonyInbound(f.instanceSettings.Telephony, f.telephonyRouteKey), nil
}

// RegenerateTelephonyRoutes replaces the key; ErrTelephonyNotConfigured while there is none (R39).
func (f *fakeStore) RegenerateTelephonyRoutes(ctx context.Context, actor store.AuditActor) (domain.TelephonyInbound, error) {
	if f.telephonyRouteKey == "" {
		return domain.TelephonyInbound{}, store.ErrTelephonyNotConfigured
	}
	f.telephonyRouteKey = "ZyXwVuTsRqPoNmLkJiHgFe"
	// The real store audits in the same transaction (§5.1).
	_ = f.recordAudit(domain.AuditEntry{ActorUserID: actor.ActorUserID, ViaToken: actor.ViaToken,
		Action: "telephony.routes.regenerate", Target: "telephony routes · instance"})
	return f.TelephonyInbound(ctx)
}

// ProjectTelephonyEffective models the store's effective configuration (§6.5) over the instance's
// stored group and the project's block in projectBlocks.
func (f *fakeStore) ProjectTelephonyEffective(_ context.Context, projectID string) (domain.EffectiveTelephony, error) {
	if _, ok := f.projects[projectID]; !ok {
		return domain.EffectiveTelephony{}, store.ErrNotFound
	}
	inst := f.instanceSettings.Telephony
	inst.Enabled = inst.Enabled || f.telephonyOn
	if b, ok := f.projectBlocks[projectID]; ok {
		return domain.EffectiveTelephonyFor(inst, &b), nil
	}
	return domain.EffectiveTelephonyFor(inst, nil), nil
}

func (f *fakeStore) GetProjectTelephony(_ context.Context, projectID string) (domain.ProjectTelephony, bool, error) {
	b, ok := f.projectBlocks[projectID]
	return b, ok, nil
}

func (f *fakeStore) ProjectTelephonyInbound(ctx context.Context, projectID string) (domain.TelephonyInbound, error) {
	eff, err := f.ProjectTelephonyEffective(ctx, projectID)
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	if !eff.OwnBlock {
		return domain.TelephonyInbound{}, store.ErrNotFound
	}
	return domain.NewTelephonyInbound(eff.Settings, "PrOjEcTkEy0123456789ab"), nil
}

// SaveProjectTelephony keeps the block (blank secrets and absent quotas keep what is stored) and audits
// it as the store does, in the same step.
func (f *fakeStore) SaveProjectTelephony(ctx context.Context, projectID string, pt domain.ProjectTelephony,
	opts domain.TelephonySaveOptions, actor store.AuditActor) error {
	f.projectBlockSaves = append(f.projectBlockSaves, opts)
	proj, ok := f.projects[projectID]
	if !ok {
		return store.ErrNotFound
	}
	if f.telephonyNoKey {
		return domain.ErrEncryptionKeyMissing
	}
	if f.telephonyRefusal != nil && !opts.ConfirmUnroutable {
		return f.telephonyRefusal
	}
	stored := f.projectBlocks[projectID]
	if pt.Twilio.AuthToken == "" {
		pt.Twilio.AuthToken = stored.Twilio.AuthToken
	}
	if opts.HeadersClear {
		pt.GenericHTTP.Headers = nil
	} else if len(pt.GenericHTTP.Headers) == 0 {
		pt.GenericHTTP.Headers = stored.GenericHTTP.Headers
	}
	if opts.KeepQuota.SMSSegments {
		pt.QuotaSMSSegments = stored.QuotaSMSSegments
	}
	if opts.KeepQuota.CallMinutes {
		pt.QuotaCallMinutes = stored.QuotaCallMinutes
	}
	if f.projectBlocks == nil {
		f.projectBlocks = map[string]domain.ProjectTelephony{}
	}
	f.projectBlocks[projectID] = pt
	return f.recordAudit(domain.AuditEntry{OrgID: proj.OrgID, ActorUserID: actor.ActorUserID,
		ViaToken: actor.ViaToken, Action: "project.telephony.update", Target: "telephony · project " + proj.Name})
}

func (f *fakeStore) DeleteProjectTelephony(ctx context.Context, projectID string, opts domain.TelephonySaveOptions,
	actor store.AuditActor) error {
	f.projectBlockSaves = append(f.projectBlockSaves, opts)
	proj, ok := f.projects[projectID]
	if _, has := f.projectBlocks[projectID]; !ok || !has {
		return store.ErrNotFound
	}
	if f.telephonyRefusal != nil && !opts.ConfirmUnroutable {
		return f.telephonyRefusal
	}
	delete(f.projectBlocks, projectID)
	return f.recordAudit(domain.AuditEntry{OrgID: proj.OrgID, ActorUserID: actor.ActorUserID,
		ViaToken: actor.ViaToken, Action: "project.telephony.delete", Target: "telephony · project " + proj.Name})
}

func (f *fakeStore) RegenerateProjectTelephonyRoutes(ctx context.Context, projectID string, actor store.AuditActor) (domain.TelephonyInbound, error) {
	proj, ok := f.projects[projectID]
	if !ok {
		return domain.TelephonyInbound{}, store.ErrNotFound
	}
	b, has := f.projectBlocks[projectID]
	if !has || !domain.TelephonyProviderSupportsInbound(b.Provider) {
		return domain.TelephonyInbound{}, store.ErrTelephonyNotConfigured
	}
	_ = f.recordAudit(domain.AuditEntry{OrgID: proj.OrgID, ActorUserID: actor.ActorUserID,
		ViaToken: actor.ViaToken, Action: "project.telephony.routes.regenerate", Target: "telephony routes · project " + proj.Name})
	return f.ProjectTelephonyInbound(ctx, projectID)
}

func (f *fakeStore) ListIncidentPhoneActions(_ context.Context, incidentID string) ([]domain.PhoneActionView, error) {
	out := []domain.PhoneActionView{}
	return append(out, f.phoneActions[incidentID]...), nil
}

func (f *fakeStore) IncidentSnooze(_ context.Context, incidentID string) (*domain.IncidentSnoozeView, error) {
	return f.snoozes[incidentID], nil
}
func (f *fakeStore) UpsertOIDCSettings(_ context.Context, s domain.OIDCSettings) error {
	cp := s
	f.oidcSettings = &cp
	return nil
}

// The fake models the retroactive contract, not just the row write: a window reaching back
// over sealed facts demands a token bound to THIS mutation. A fake that accepted anything
// would let the handler ship with the gate removed and the tests still green.
// fakePrincipalValid refuses the actors the store refuses (store.AuditActor's check): no label, or a label
// with neither a user nor the token flag. A handler that hands a principal door no principal then
// fails its own tests here, as it would against the store.
func fakePrincipalValid(a store.AuditActor) error {
	if strings.TrimSpace(a.Label) == "" || (a.ActorUserID == "" && !a.ViaToken) {
		return fmt.Errorf("fake store: an audited write needs a principal, got %+v", a)
	}
	return nil
}

func (f *fakeStore) CreateMaintenanceWindowChecked(
	_ context.Context, mw domain.MaintenanceWindow, previewID string, rawRetention time.Duration, actor store.AuditActor,
) (domain.MaintenanceWindow, error) {
	if err := fakePrincipalValid(actor); err != nil {
		return domain.MaintenanceWindow{}, err
	}
	if mw.StartsAt.Before(f.sealedThrough) {
		if rawRetention > 0 && mw.StartsAt.Before(time.Now().Add(-rawRetention)) {
			return domain.MaintenanceWindow{}, store.ErrUnrecomputableRange
		}
		p, ok := f.previews[previewID]
		if !ok {
			return domain.MaintenanceWindow{}, store.ErrRetroactiveNeedsPreview
		}
		if p.Mutation != store.MutationCreate || p.MonitorID != mw.MonitorID ||
			!p.From.Equal(mw.StartsAt) || !p.To.Equal(mw.EndsAt) {
			return domain.MaintenanceWindow{}, store.ErrPreviewStale
		}
	}
	mw.ID = "mw-new"
	f.maintenance[mw.ID] = mw
	return mw, nil
}

func (f *fakeStore) PreviewMutationOf(
	_ context.Context, projectID, monitorID, targetID string, mutation store.MaintenanceMutation,
	from, to time.Time, rawRetention time.Duration, createdBy string,
) (store.MaintenancePreview, error) {
	if f.previews == nil {
		f.previews = map[string]store.MaintenancePreview{}
	}
	p := store.MaintenancePreview{
		ID: fmt.Sprintf("prev-%d", len(f.previews)+1), ProjectID: projectID,
		MonitorID: monitorID, TargetID: targetID, Mutation: mutation, From: from, To: to,
		Coverage: "complete", ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	f.previews[p.ID] = p
	return p, nil
}

func (f *fakeStore) ArchiveMaintenanceWindow(_ context.Context, projectID, id string, actor store.AuditActor) error {
	if err := fakePrincipalValid(actor); err != nil {
		return err
	}
	mw, ok := f.maintenance[id]
	if !ok || mw.ProjectID != projectID {
		return store.ErrNotFound
	}
	// Archiving retires the window; it does NOT destroy the row, which is the whole
	// difference from the delete this endpoint used to perform.
	mw.Reason = mw.Reason + " (archived)"
	f.maintenance[id] = mw
	return nil
}

func (f *fakeStore) AnnulMaintenanceWindow(_ context.Context, projectID, id, previewID string, rawRetention time.Duration, actor store.AuditActor) error {
	if err := fakePrincipalValid(actor); err != nil {
		return err
	}
	mw, ok := f.maintenance[id]
	if !ok || mw.ProjectID != projectID {
		return store.ErrNotFound
	}
	if mw.StartsAt.Before(f.sealedThrough) {
		p, ok := f.previews[previewID]
		if !ok {
			return store.ErrRetroactiveNeedsPreview
		}
		if p.Mutation != store.MutationAnnul || p.MonitorID != mw.MonitorID || p.TargetID != id {
			return store.ErrPreviewStale
		}
	}
	delete(f.maintenance, id)
	return nil
}
func (f *fakeStore) ListMaintenanceWindowsByProject(_ context.Context, projectID string) ([]domain.MaintenanceWindow, error) {
	var out []domain.MaintenanceWindow
	for _, mw := range f.maintenance {
		if mw.ProjectID == projectID {
			out = append(out, mw)
		}
	}
	return out, nil
}
func (f *fakeStore) GetMaintenanceWindow(_ context.Context, id string) (domain.MaintenanceWindow, error) {
	mw, ok := f.maintenance[id]
	if !ok {
		return domain.MaintenanceWindow{}, store.ErrNotFound
	}
	return mw, nil
}

func (f *fakeStore) CreateIncidentByPrincipal(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource, openingBody, author string, actor store.AuditActor) (domain.Incident, error) {
	f.createBases = append(f.createBases, basis)
	f.auditActors = append(f.auditActors, string(store.IncidentAuditCreate)+"|"+actor.Label)
	if f.createIncidentErr != nil {
		return domain.Incident{}, f.createIncidentErr
	}
	return f.createIncidentAny(ctx, inc, openingBody, author)
}

func (f *fakeStore) createIncidentAny(_ context.Context, inc domain.Incident, openingBody, author string) (domain.Incident, error) {
	inc.ID = "inc-new"
	inc.StartedAt = time.Now()
	f.incidents[inc.ID] = inc
	f.incUpdates[inc.ID] = append(f.incUpdates[inc.ID], domain.IncidentUpdate{
		ID: "iu-open", IncidentID: inc.ID, Status: inc.Status, Body: openingBody, Author: author,
	})
	return inc, nil
}

// WellFormedID: the fake names its entities p1, o1, inc1…, so it cannot tell a malformed id by its
// shape alone. A text of a UUID's length or with braces is held to the one definition (domain.IsUUID),
// the empty text names nothing, and the values this package's tests send as a malformed id are
// named in fakeMalformedIDs; any other text names an entity or is the fake's not found. The rule
// itself (requestvalues.go) is held on the database's store, whose ids are UUIDs
// (TestRequestValuesAreNeverServerErrors, TestANonCanonicalIDIsOneAnswerWhoeverAsks,
// TestMalformedIncidentIDIs400, appmux TestMalformedIDsAnswer400AndUnknownIDs404).
func (f *fakeStore) WellFormedID(id string) bool {
	// No id of the fake holds white space: one that does is malformed, as a UUID with it is.
	if id == "" || fakeMalformedIDs[id] || strings.ContainsAny(id, " \t\r\n") {
		return false
	}
	if len(id) >= 32 || strings.ContainsAny(id, "{}") {
		return domain.IsUUID(id)
	}
	return true
}

// fakeMalformedIDs are the values the package's tests send where an id is malformed.
var fakeMalformedIDs = map[string]bool{"not-a-uuid": true, "checkout": true}

func (f *fakeStore) GetIncident(_ context.Context, id string) (domain.Incident, error) {
	inc, ok := f.incidents[id]
	if !ok {
		return domain.Incident{}, store.ErrNotFound
	}
	return inc, nil
}
func (f *fakeStore) AcknowledgeIncidentByPrincipal(_ context.Context, id, by string, actor store.AuditActor) (domain.Incident, error) {
	f.auditActors = append(f.auditActors, string(store.IncidentAuditAcknowledge)+"|"+actor.Label)
	return f.acknowledgeIncident(id, by)
}

func (f *fakeStore) acknowledgeIncident(id, by string) (domain.Incident, error) {
	inc, ok := f.incidents[id]
	if !ok || inc.Status == domain.IncidentResolved {
		return domain.Incident{}, store.ErrNotFound
	}
	if inc.AcknowledgedAt == nil {
		now := time.Now()
		inc.AcknowledgedAt, inc.AcknowledgedBy = &now, by
		f.incidents[id] = inc
	}
	return inc, nil
}

// The fake models real generations rather than delegating: a fake that always returns
// generation 0 cannot catch a handler that forgets to stamp, which is the whole point of
// the response field.
func (f *fakeStore) ClaimPullJobs(ctx context.Context, region string, max, lease int, kinds []string) ([]store.PullJob, error) {
	return f.claimPullJobsUpTo(ctx, region, 1, kinds)
}
func (f *fakeStore) ClaimPullJobsV2(ctx context.Context, region string, max, lease int, kinds []string) ([]store.PullJob, error) {
	return f.claimPullJobsUpTo(ctx, region, 2, kinds)
}

func (f *fakeStore) ClaimPullJobsV3(ctx context.Context, region string, max, lease int, kinds []string) ([]store.PullJob, error) {
	return f.claimPullJobsUpTo(ctx, region, 3, kinds)
}

func (f *fakeStore) ClaimPullJobsV4(ctx context.Context, region string, max, lease int, kinds []string) ([]store.PullJob, error) {
	return f.claimPullJobsUpTo(ctx, region, 4, kinds)
}

func (f *fakeStore) ClaimPullTestV3(ctx context.Context, region string) (string, []byte, int, bool, error) {
	return f.claimPullTestUpTo(ctx, region, 3)
}

func (f *fakeStore) claimPullJobsUpTo(_ context.Context, region string, maxGeneration int, kinds []string) ([]store.PullJob, error) {
	f.declaredWorkflowKinds = append(f.declaredWorkflowKinds, kinds...)
	if f.pullJobs == nil {
		return nil, nil
	}
	kept := f.pullJobs[region][:0:0]
	out := make([]store.PullJob, 0, len(f.pullJobs[region]))
	for _, row := range f.pullJobs[region] {
		generation := row.generation
		if generation == 0 {
			generation = 1
		}
		if generation > maxGeneration {
			kept = append(kept, row)
			continue
		}
		if row.workflowKind != "" && !domain.CanaryCapabilityAnnounced(kinds, row.workflowKind) {
			kept = append(kept, row)
			continue
		}
		f.pullSeq++
		out = append(out, store.PullJob{
			Token:           fmt.Sprintf("tok-%s-%d", region, f.pullSeq),
			Payload:         row.payload,
			ProtocolVersion: generation,
		})
	}
	f.pullJobs[region] = kept
	return out, nil
}

func (f *fakeStore) AckPullJobs(_ context.Context, tokens []string) error {
	f.acked = append(f.acked, tokens...)
	return nil
}

// Like the jobs fake, the tests fake models the capability boundary: delegating v2 to v1
// would let a handler call the wrong claim and still look correct.
func (f *fakeStore) ClaimPullTest(ctx context.Context, region string) (string, []byte, int, bool, error) {
	return f.claimPullTestUpTo(ctx, region, 1)
}
func (f *fakeStore) ClaimPullTestV2(ctx context.Context, region string) (string, []byte, int, bool, error) {
	return f.claimPullTestUpTo(ctx, region, 2)
}

func (f *fakeStore) claimPullTestUpTo(_ context.Context, region string, maxGeneration int) (string, []byte, int, bool, error) {
	if f.pullTests == nil {
		return "", nil, 0, false, nil
	}
	// Deterministic order so a two-row fixture cannot pass by map-iteration luck.
	ids := make([]string, 0, len(f.pullTests))
	for id := range f.pullTests {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		pt := f.pullTests[id]
		generation := pt.protocolVersion
		if generation == 0 {
			generation = 1
		}
		if pt.region != region || pt.claimed || generation > maxGeneration {
			continue
		}
		pt.claimed = true
		f.pullTests[id] = pt
		return id, pt.payload, generation, true, nil
	}
	return "", nil, 0, false, nil
}
func (f *fakeStore) SavePullTestResult(_ context.Context, id, region string, result []byte) error {
	if pt, ok := f.pullTests[id]; ok && pt.region == region {
		pt.result = result
		f.pullTests[id] = pt
	}
	return nil
}

func (f *fakeStore) RecordAgentHeartbeat(_ context.Context, region, agentID string) error {
	if f.agentHeartbeats == nil {
		f.agentHeartbeats = map[string]string{}
	}
	f.agentHeartbeats[region] = agentID
	return nil
}
func (f *fakeStore) RecordAgentCapabilities(ctx context.Context, region, agentID string, _ int, _ bool, kinds []string, _ int) error {
	f.announcedWorkflowKinds = append(f.announcedWorkflowKinds, kinds...)
	return f.RecordAgentHeartbeat(ctx, region, agentID)
}
func (f *fakeStore) RecordHistoricalResults(_ context.Context, hbs []domain.Heartbeat) (int, int, error) {
	f.backfilled = append(f.backfilled, hbs...)
	return len(hbs), 0, nil
}
func (f *fakeStore) MonitorRegions(_ context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if m, ok := f.monitors[id]; ok {
			r := m.Region
			if r == "" {
				r = "core"
			}
			out[id] = r
		}
	}
	return out, nil
}
func (f *fakeStore) CreateAgentToken(_ context.Context, name, region, hash string, actor store.AuditActor) (created domain.AgentToken, err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "agenttoken.create", func() string { return store.AgentTokenAuditTarget(created) })
	}()
	if f.agentTokens == nil {
		f.agentTokens = map[string]domain.AgentToken{}
	}
	t := domain.AgentToken{ID: "at-" + name, Name: name, Region: region}
	f.agentTokens[hash] = t
	return t, nil
}
func (f *fakeStore) ResolveAgentTokenRegion(_ context.Context, hash string) (string, bool, error) {
	t, ok := f.agentTokens[hash]
	return t.Region, ok, nil
}
func (f *fakeStore) ListAgentTokens(_ context.Context) ([]domain.AgentToken, error) {
	var out []domain.AgentToken
	for _, t := range f.agentTokens {
		out = append(out, t)
	}
	return out, nil
}
func (f *fakeStore) RevokeAgentToken(_ context.Context, id string, actor store.AuditActor) (bool, error) {
	for h, t := range f.agentTokens {
		if t.ID == id {
			delete(f.agentTokens, h)
			var err error
			f.auditOnSuccess(&err, "", actor, "agenttoken.revoke", func() string { return store.AgentTokenAuditTarget(t) })
			return true, nil
		}
	}
	return false, store.ErrNotFound
}

func (f *fakeStore) CreateEscalationPolicy(_ context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error) {
	if !f.escalationTargetsInProject(p.ProjectID, p.Steps) {
		return domain.EscalationPolicy{}, store.ErrRoutingReferenceNotInProject
	}
	if f.escPolicies == nil {
		f.escPolicies = map[string]domain.EscalationPolicy{}
	}
	p.ID = "esc-" + p.Name
	f.escPolicies[p.ID] = p
	return p, nil
}
func (f *fakeStore) GetEscalationPolicy(_ context.Context, id string) (domain.EscalationPolicy, error) {
	p, ok := f.escPolicies[id]
	if !ok {
		return domain.EscalationPolicy{}, store.ErrNotFound
	}
	return p, nil
}
func (f *fakeStore) ListEscalationPolicies(_ context.Context, projectID string) ([]domain.EscalationPolicy, error) {
	var out []domain.EscalationPolicy
	for _, p := range f.escPolicies {
		if p.ProjectID == projectID {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeStore) UpdateEscalationPolicy(_ context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error) {
	if _, ok := f.escPolicies[p.ID]; !ok {
		return domain.EscalationPolicy{}, store.ErrNotFound
	}
	if !f.escalationTargetsInProject(p.ProjectID, p.Steps) {
		return domain.EscalationPolicy{}, store.ErrRoutingReferenceNotInProject
	}
	f.escPolicies[p.ID] = p
	return p, nil
}
func (f *fakeStore) DeleteEscalationPolicy(_ context.Context, id string) error {
	if _, ok := f.escPolicies[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.escPolicies, id)
	return nil
}

func (f *fakeStore) escalationTargetsInProject(projectID string, steps []domain.EscalationStep) bool {
	for _, step := range steps {
		for _, target := range step.Targets {
			switch target.Type {
			case domain.EscalationTargetChannel:
				channel, ok := f.channels[target.ID]
				if !ok || channel.ProjectID != projectID {
					return false
				}
			case domain.EscalationTargetSchedule:
				schedule, ok := f.oncall[target.ID]
				if !ok || schedule.ProjectID != projectID {
					return false
				}
			}
		}
	}
	return true
}

func (f *fakeStore) channelsBelongToProject(projectID string, channelIDs []string) bool {
	for _, channelID := range channelIDs {
		channel, ok := f.channels[channelID]
		if !ok || channel.ProjectID != projectID {
			return false
		}
	}
	return true
}

func (f *fakeStore) CreateOnCallSchedule(_ context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	if !f.channelsBelongToProject(sc.ProjectID, sc.Participants) {
		return domain.OnCallSchedule{}, store.ErrRoutingReferenceNotInProject
	}
	if f.oncall == nil {
		f.oncall = map[string]domain.OnCallSchedule{}
	}
	sc.ID = "oncall-" + sc.Name
	f.oncall[sc.ID] = sc
	return sc, nil
}
func (f *fakeStore) GetOnCallSchedule(_ context.Context, id string) (domain.OnCallSchedule, error) {
	sc, ok := f.oncall[id]
	if !ok {
		return domain.OnCallSchedule{}, store.ErrNotFound
	}
	return sc, nil
}
func (f *fakeStore) ListOnCallSchedules(_ context.Context, projectID string) ([]domain.OnCallSchedule, error) {
	var out []domain.OnCallSchedule
	for _, sc := range f.oncall {
		if sc.ProjectID == projectID {
			out = append(out, sc)
		}
	}
	return out, nil
}
func (f *fakeStore) UpdateOnCallSchedule(_ context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	if _, ok := f.oncall[sc.ID]; !ok {
		return domain.OnCallSchedule{}, store.ErrNotFound
	}
	if !f.channelsBelongToProject(sc.ProjectID, sc.Participants) {
		return domain.OnCallSchedule{}, store.ErrRoutingReferenceNotInProject
	}
	f.oncall[sc.ID] = sc
	return sc, nil
}
func (f *fakeStore) DeleteOnCallSchedule(_ context.Context, id string) error {
	if _, ok := f.oncall[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.oncall, id)
	return nil
}
func (f *fakeStore) AddOnCallOverride(_ context.Context, o domain.OnCallOverride) (domain.OnCallOverride, error) {
	schedule, scheduleOK := f.oncall[o.ScheduleID]
	channel, channelOK := f.channels[o.ChannelID]
	if !scheduleOK || !channelOK || schedule.ProjectID != channel.ProjectID {
		return domain.OnCallOverride{}, store.ErrRoutingReferenceNotInProject
	}
	if f.overrides == nil {
		f.overrides = map[string]domain.OnCallOverride{}
	}
	o.ID = "ov-" + o.ScheduleID
	f.overrides[o.ID] = o
	return o, nil
}
func (f *fakeStore) ListOnCallOverrides(_ context.Context, scheduleID string) ([]domain.OnCallOverride, error) {
	var out []domain.OnCallOverride
	for _, o := range f.overrides {
		if o.ScheduleID == scheduleID {
			out = append(out, o)
		}
	}
	return out, nil
}
func (f *fakeStore) GetOnCallOverride(_ context.Context, id string) (domain.OnCallOverride, error) {
	o, ok := f.overrides[id]
	if !ok {
		return domain.OnCallOverride{}, store.ErrNotFound
	}
	return o, nil
}
func (f *fakeStore) DeleteOnCallOverride(_ context.Context, id string) error {
	if _, ok := f.overrides[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.overrides, id)
	return nil
}

func (f *fakeStore) FindOpenIncidentByExternalKey(_ context.Context, projectID, key, legacyKey string) (domain.Incident, error) {
	for _, inc := range f.incidents {
		if inc.ProjectID == projectID && (inc.ExternalKey == key || (legacyKey != "" && inc.ExternalKey == legacyKey)) &&
			inc.Status != domain.IncidentResolved {
			return inc, nil
		}
	}
	return domain.Incident{}, store.ErrNotFound
}
func (f *fakeStore) ListIncidentsByProject(_ context.Context, projectID string) ([]domain.Incident, error) {
	var out []domain.Incident
	for _, inc := range f.incidents {
		if inc.ProjectID == projectID {
			out = append(out, inc)
		}
	}
	return out, nil
}
func (f *fakeStore) AddIncidentUpdateByPrincipal(ctx context.Context, upd domain.IncidentUpdate, actor store.AuditActor) (domain.IncidentUpdate, error) {
	// The fake mirrors the store's OWN branch (FR-026 D4): a resolve is not its own action — it is a
	// status change — and an update that keeps the current status is a note. Recording one word for
	// both would let an API test assert an action the product never writes.
	action := store.IncidentAuditNote
	if inc, ok := f.incidents[upd.IncidentID]; ok && upd.Status != "" && upd.Status != inc.Status {
		action = store.IncidentAuditStatus
	}
	f.auditActors = append(f.auditActors, string(action)+"|"+actor.Label)
	if f.addIncidentUpdateErr != nil {
		return domain.IncidentUpdate{}, f.addIncidentUpdateErr
	}
	return f.writeIncidentUpdate(ctx, upd)
}

func (f *fakeStore) writeIncidentUpdate(_ context.Context, upd domain.IncidentUpdate) (domain.IncidentUpdate, error) {
	upd.ID = "iu-new"
	// The fake records what the HANDLER sent, before resolving anything, because that is what the
	// handler's regression is about: an empty status is the keep-current INTENT, and materializing
	// it into the incident's last-read value is the defect. The real store resolves it against a
	// locked row; the fake stands in for that below.
	f.lastUpdateStatus = string(upd.Status)
	f.incUpdates[upd.IncidentID] = append(f.incUpdates[upd.IncidentID], upd)
	if inc, ok := f.incidents[upd.IncidentID]; ok {
		if upd.Status == "" {
			upd.Status = inc.Status
			f.incUpdates[upd.IncidentID][len(f.incUpdates[upd.IncidentID])-1].Status = inc.Status
		}
		inc.Status = upd.Status
		if upd.Status == domain.IncidentResolved && inc.ResolvedAt == nil {
			now := time.Now()
			inc.ResolvedAt = &now
		}
		f.incidents[upd.IncidentID] = inc
	}
	return upd, nil
}
func (f *fakeStore) ListIncidentUpdates(_ context.Context, incidentID string) ([]domain.IncidentUpdate, error) {
	return f.incUpdates[incidentID], nil
}
func (f *fakeStore) UpsertPostmortemByPrincipal(_ context.Context, incidentID, body, author string, actor store.AuditActor) (domain.Postmortem, error) {
	f.auditActors = append(f.auditActors, string(store.IncidentAuditPostmortem)+"|"+actor.Label)
	return f.upsertPostmortem(incidentID, body, author)
}

func (f *fakeStore) upsertPostmortem(incidentID, body, author string) (domain.Postmortem, error) {
	pm := domain.Postmortem{ID: "pm", IncidentID: incidentID, Body: body, Author: author}
	f.postmortems[incidentID] = pm
	return pm, nil
}
func (f *fakeStore) GetPostmortem(_ context.Context, incidentID string) (domain.Postmortem, error) {
	pm, ok := f.postmortems[incidentID]
	if !ok {
		return domain.Postmortem{}, store.ErrNotFound
	}
	return pm, nil
}

func (f *fakeStore) CreateStatusPage(_ context.Context, sp domain.StatusPage, actor store.AuditActor) (created domain.StatusPage, err error) {
	defer func() {
		f.auditOnSuccess(&err, created.OrgID, actor, "statuspage.create", func() string { return store.StatusPageCreateAuditTarget(created) })
	}()
	sp.ID = "sp-new"
	f.pages[sp.ID] = sp
	return sp, nil
}

func (f *fakeStore) UpdateStatusPage(_ context.Context, sp domain.StatusPage, actor store.AuditActor) (updated domain.StatusPage, err error) {
	before := f.pages[sp.ID]
	defer func() {
		f.auditOnSuccess(&err, updated.OrgID, actor, "statuspage.update", func() string { return store.StatusPageUpdateAuditTarget(before, updated) })
	}()
	if _, ok := f.pages[sp.ID]; !ok {
		return domain.StatusPage{}, store.ErrNotFound
	}
	f.pages[sp.ID] = sp
	return sp, nil
}

func (f *fakeStore) DeleteStatusPage(_ context.Context, id string, actor store.AuditActor) (err error) {
	gone := f.pages[id]
	defer func() {
		f.auditOnSuccess(&err, gone.OrgID, actor, "statuspage.delete", func() string { return store.StatusPageAuditTarget(gone) })
	}()
	if _, ok := f.pages[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.pages, id)
	return nil
}
func (f *fakeStore) GetStatusPage(_ context.Context, id string) (domain.StatusPage, error) {
	sp, ok := f.pages[id]
	if !ok {
		return domain.StatusPage{}, store.ErrNotFound
	}
	return sp, nil
}
func (f *fakeStore) GetStatusPageBySlug(_ context.Context, slug string) (domain.StatusPage, error) {
	for _, sp := range f.pages {
		if sp.Slug == slug {
			return sp, nil
		}
	}
	return domain.StatusPage{}, store.ErrNotFound
}
func (f *fakeStore) ListStatusPagesByOrg(_ context.Context, orgID string) ([]domain.StatusPage, error) {
	var out []domain.StatusPage
	for _, sp := range f.pages {
		if sp.OrgID == orgID {
			out = append(out, sp)
		}
	}
	return out, nil
}
func (f *fakeStore) CreateComponent(_ context.Context, c domain.Component, actor store.AuditActor) (created domain.Component, err error) {
	defer func() {
		f.auditOnSuccess(&err, f.pages[c.StatusPageID].OrgID, actor, "statuspage.component.create", func() string { return store.ComponentAuditTarget(f.pages[c.StatusPageID].Slug, created) })
	}()
	if f.createComponentErr != nil {
		return domain.Component{}, f.createComponentErr
	}
	sp, ok := f.pages[c.StatusPageID]
	if !ok {
		return domain.Component{}, store.ErrNotFound
	}
	if err := c.Validate(); err != nil {
		return domain.Component{}, err
	}
	bindingProject := ""
	resolveProject := func(projectID string, exists bool) (string, error) {
		project, projectExists := f.projects[projectID]
		if !exists || !projectExists || project.OrgID != sp.OrgID {
			return "", store.ErrComponentBindingNotFound
		}
		return projectID, nil
	}
	if c.ServiceID != "" {
		service, exists := f.serviceStore()[c.ServiceID]
		projectID := ""
		if exists {
			projectID = service.svc.ProjectID
		}
		var err error
		bindingProject, err = resolveProject(projectID, exists)
		if err != nil {
			return domain.Component{}, err
		}
	} else if c.MonitorID != "" {
		monitor, exists := f.monitors[c.MonitorID]
		var err error
		bindingProject, err = resolveProject(monitor.ProjectID, exists)
		if err != nil {
			return domain.Component{}, err
		}
	}
	if sp.ProjectID != "" && bindingProject != "" && sp.ProjectID != bindingProject {
		return domain.Component{}, store.ErrComponentConversionTarget
	}
	if c.MonitorID != "" && c.ServiceID != "" {
		monitor, monitorExists := f.monitors[c.MonitorID]
		service, serviceExists := f.serviceStore()[c.ServiceID]
		if !monitorExists || !serviceExists {
			return domain.Component{}, store.ErrComponentBindingNotFound
		}
		if monitor.ProjectID != service.svc.ProjectID {
			return domain.Component{}, store.ErrComponentConversionTarget
		}
	}
	c.ID = "c-new"
	// Mirrors the store: the source is DERIVED, never taken from the caller, and a service
	// binding wins over a leftover monitor one.
	switch {
	case c.ServiceID != "":
		c.Source = domain.ComponentSourceService
	case c.MonitorID != "":
		c.Source = domain.ComponentSourceMonitor
	default:
		c.Source = domain.ComponentSourceManual
	}
	c.OrgID = sp.OrgID
	c.SourceProject = bindingProject
	f.components[c.ID] = c
	return c, nil
}

func TestFakeStoreComponentCreateContract(t *testing.T) {
	for _, contract := range contracttest.ComponentCreateCases {
		t.Run(contract.Name, func(t *testing.T) {
			fs := seededStore()
			seedComponentContractBindings(fs)
			fs.pages["sp-project-a"] = domain.StatusPage{ID: "sp-project-a", OrgID: "o1", ProjectID: "p1", Slug: "project-a", Title: "Project A", Visibility: domain.VisibilityInternal}
			component := domain.Component{
				StatusPageID: componentContractPageID(contract.Page),
				Name:         "Contract component",
				MonitorID:    componentContractRefID(contract.Monitor),
				ServiceID:    componentContractRefID(contract.Service),
			}
			created, err := fs.CreateComponent(context.Background(), component, fixtureAuditActor)
			if got := componentContractError(err); got != contract.WantError {
				t.Fatalf("error class = %q, want %q: %v", got, contract.WantError, err)
			}
			if contract.WantError != contracttest.ComponentOK {
				return
			}
			if string(created.Source) != contract.WantSource {
				t.Fatalf("source = %q, want %q", created.Source, contract.WantSource)
			}
			if created.SourceProject != componentContractProjectID(contract.WantSourceProject) {
				t.Fatalf("source project = %q, want %q", created.SourceProject, componentContractProjectID(contract.WantSourceProject))
			}
			if created.OrgID != "o1" {
				t.Fatalf("org id = %q, want o1", created.OrgID)
			}
		})
	}
}

func seedComponentContractBindings(fs *fakeStore) {
	fs.monitors[componentBindingID] = domain.Monitor{RecoveryThreshold: 1, ID: componentBindingID, ProjectID: "p1", Name: "contract-a", Type: domain.MonitorHTTP, Target: "https://a.example.test", IntervalSeconds: 60, Enabled: true}
	fs.monitors[componentBindingProjectBID] = domain.Monitor{RecoveryThreshold: 1, ID: componentBindingProjectBID, ProjectID: "p2", Name: "contract-b", Type: domain.MonitorHTTP, Target: "https://b.example.test", IntervalSeconds: 60, Enabled: true}
	fs.monitors[componentBindingForeignID] = domain.Monitor{RecoveryThreshold: 1, ID: componentBindingForeignID, ProjectID: "p3", Name: "contract-foreign", Type: domain.MonitorHTTP, Target: "https://foreign.example.test", IntervalSeconds: 60, Enabled: true}
	fs.serviceStore()[componentBindingID] = &fakeService{svc: domain.Service{ID: componentBindingID, ProjectID: "p1", Slug: "contract-a", Name: "Contract A"}}
	fs.serviceStore()[componentBindingProjectBID] = &fakeService{svc: domain.Service{ID: componentBindingProjectBID, ProjectID: "p2", Slug: "contract-b", Name: "Contract B"}}
	fs.serviceStore()[componentBindingForeignID] = &fakeService{svc: domain.Service{ID: componentBindingForeignID, ProjectID: "p3", Slug: "contract-foreign", Name: "Contract foreign"}}
}

func componentContractPageID(page contracttest.ComponentPage) string {
	switch page {
	case contracttest.PageOrg:
		return "sp1"
	case contracttest.PageProjectA:
		return "sp-project-a"
	default:
		return "missing-page"
	}
}

func componentContractRefID(ref contracttest.ComponentRef) string {
	switch ref {
	case contracttest.RefLocalA:
		return componentBindingID
	case contracttest.RefLocalB:
		return componentBindingProjectBID
	case contracttest.RefForeignOrg:
		return componentBindingForeignID
	case contracttest.RefMissing:
		return componentBindingMissingID
	default:
		return ""
	}
}

func componentContractProjectID(ref contracttest.ComponentRef) string {
	switch ref {
	case contracttest.RefLocalA:
		return "p1"
	case contracttest.RefLocalB:
		return "p2"
	case contracttest.RefForeignOrg:
		return "p3"
	default:
		return ""
	}
}

func componentContractError(err error) contracttest.ComponentError {
	switch {
	case err == nil:
		return contracttest.ComponentOK
	case errors.Is(err, store.ErrNotFound):
		return contracttest.ComponentNotFound
	case errors.Is(err, store.ErrComponentBindingNotFound):
		return contracttest.ComponentBindingNotFound
	case errors.Is(err, store.ErrComponentConversionTarget):
		return contracttest.ComponentConversionTarget
	default:
		return contracttest.ComponentError(err.Error())
	}
}

// ── FR-021 phase 4: the status-page projection and the composite lifecycle ────────────────

// The page's incident/maintenance context, batched. Each carries a call counter, because the
// difference between "batched" and "looped" is invisible in the payload ([318] P1-1).
// DatabaseNow is the fake's database clock: this process's.
func (f *fakeStore) DatabaseNow(context.Context) (time.Time, error) { return time.Now(), nil }

func (f *fakeStore) IncidentsForPage(ctx context.Context, projectIDs []string, since, until time.Time, recentLimit int) (store.PageIncidents, error) {
	f.pageIncidentCalls++
	out := store.PageIncidents{Active: []domain.Incident{}, Recent: []domain.Incident{}}
	want := map[string]bool{}
	for _, id := range projectIDs {
		want[id] = true
	}
	for _, in := range f.incidents {
		if !want[in.ProjectID] {
			continue
		}
		if in.Status != domain.IncidentResolved {
			out.Active = append(out.Active, in)
			continue
		}
		if in.ResolvedAt != nil && in.ResolvedAt.After(since) && !in.ResolvedAt.After(until) {
			out.Recent = append(out.Recent, in)
		}
	}
	sort.Slice(out.Active, func(i, j int) bool { return out.Active[i].ID < out.Active[j].ID })
	sortHistoryOrder(out.Recent)
	if len(out.Recent) > recentLimit {
		out.Recent, out.RecentMore = out.Recent[:recentLimit], true
	}
	return out, nil
}

// sortHistoryOrder is the store's history order (resolved_at DESC, id DESC), which the real SQL
// owns and internal/store's tests prove; the fake only mirrors it so handler tests can read order.
func sortHistoryOrder(incs []domain.Incident) {
	sort.Slice(incs, func(i, j int) bool {
		a, b := incs[i], incs[j]
		if !a.ResolvedAt.Equal(*b.ResolvedAt) {
			return a.ResolvedAt.After(*b.ResolvedAt)
		}
		return a.ID > b.ID
	})
}

// IncidentHistory is a deliberately plain mirror of the store's month query: same filters and
// order, no snapshot. The SQL itself is proved against PostgreSQL in internal/store.
func (f *fakeStore) IncidentHistory(ctx context.Context, projectIDs []string, since, until, monthStart, monthEnd time.Time,
	after *store.HistoryCursor, limit int) (store.IncidentHistoryPage, error) {
	f.historyMu.Lock()
	f.historyCalls++
	f.historyMu.Unlock()
	if f.historyInside != nil {
		f.historyInside.Add(1)
	}
	if f.historyGate != nil {
		<-f.historyGate // the limiter test holds renders here
	}
	out := store.IncidentHistoryPage{Counts: map[string]int{}, Incidents: []domain.Incident{}}
	want := map[string]bool{}
	for _, id := range projectIDs {
		want[id] = true
	}
	var month []domain.Incident
	for _, in := range f.incidents {
		if !want[in.ProjectID] || in.Status != domain.IncidentResolved || in.ResolvedAt == nil || !in.ResolvedAt.After(since) || in.ResolvedAt.After(until) {
			continue
		}
		out.Counts[in.ResolvedAt.UTC().Format("2006-01")]++
		if in.ResolvedAt.Before(monthStart) || !in.ResolvedAt.Before(monthEnd) {
			continue
		}
		if after != nil && !(in.ResolvedAt.Before(after.ResolvedAt) || (in.ResolvedAt.Equal(after.ResolvedAt) && in.ID < after.ID)) {
			continue
		}
		month = append(month, in)
	}
	sortHistoryOrder(month)
	if len(month) > limit {
		month, out.More = month[:limit], true
	}
	out.Incidents = month
	return out, nil
}

func (f *fakeStore) MaintenanceForPage(ctx context.Context, projectIDs []string, now time.Time) ([]domain.MaintenanceWindow, error) {
	f.pageMaintenanceCalls++
	want := map[string]bool{}
	for _, id := range projectIDs {
		want[id] = true
	}
	out := []domain.MaintenanceWindow{}
	for _, mw := range f.maintenance {
		if want[mw.ProjectID] && mw.ArchivedAt == nil && mw.EndsAt.After(now) {
			out = append(out, mw)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartsAt.Before(out[j].StartsAt) })
	return out, nil
}

func (f *fakeStore) IncidentTimelines(ctx context.Context, incidentIDs []string) (map[string][]domain.IncidentUpdate, error) {
	f.timelineCalls++
	out := map[string][]domain.IncidentUpdate{}
	for _, id := range incidentIDs {
		if ups, ok := f.incUpdates[id]; ok {
			out[id] = ups
		}
	}
	return out, nil
}

func (f *fakeStore) PostmortemsForIncidents(ctx context.Context, incidentIDs []string) (map[string]domain.Postmortem, error) {
	f.postmortemCalls++
	out := map[string]domain.Postmortem{}
	for _, id := range incidentIDs {
		if pm, ok := f.postmortems[id]; ok {
			out[id] = pm
		}
	}
	return out, nil
}

func (f *fakeStore) UpdateComponent(_ context.Context, orgID string, c domain.Component, actor store.AuditActor) (updated domain.Component, err error) {
	before := f.components[c.ID]
	defer f.auditOnSuccess(&err, orgID, actor, "statuspage.component.update", func() string {
		return store.ComponentUpdateAuditTarget(f.pages[before.StatusPageID].Slug, before, updated)
	})
	cur, ok := f.components[c.ID]
	if !ok || cur.OrgID != orgID {
		return domain.Component{}, store.ErrNotFound
	}
	cur.Name, cur.Description, cur.GroupName, cur.Position = c.Name, c.Description, c.GroupName, c.Position
	if cur.Source == domain.ComponentSourceManual {
		cur.ManualStatus = c.ManualStatus
	}
	cur.Revision++
	f.components[c.ID] = cur
	f.pageGeneration[cur.StatusPageID]++
	return cur, nil
}

// ServicePageProjections is ONE call for the whole page, across projects. The call counter is what
// pins that: a per-component or per-project loop would satisfy every behavioural assertion.
func (f *fakeStore) ServicePageProjections(_ context.Context, refs []store.ServiceRef, withHistory bool) (map[string]store.ServicePageProjection, error) {
	f.projectionCalls++
	out := map[string]store.ServicePageProjection{}
	for _, ref := range refs {
		p, ok := f.projections[ref.ServiceID]
		if !ok {
			continue // absent on purpose: invariant 71a's unreadable-service case
		}
		page := store.ServicePageProjection{
			ProjectID: ref.ProjectID, ServiceID: ref.ServiceID,
			SLI: p.SLI, Excluded: p.Excluded, Reason: p.Reason,
			SealedThrough: p.SealedThrough, SealedInWindow: p.SealedInWindow,
			Uptime: f.serviceUptime[ref.ServiceID], UptimeWithheld: f.serviceWithheld[ref.ServiceID],
		}
		if withHistory {
			page.Daily = f.serviceDaily[ref.ServiceID]
		}
		out[ref.ServiceID] = page
	}
	return out, nil
}

// MonitorPageProjections is the batched monitor half, with its own call counter.
func (f *fakeStore) MonitorPageProjections(_ context.Context, monitorIDs []string, since time.Time, withHistory bool) (map[string]store.MonitorPageProjection, error) {
	f.monitorProjectionCalls++
	out := map[string]store.MonitorPageProjection{}
	for _, id := range monitorIDs {
		m, ok := f.monitors[id]
		if !ok {
			continue // a deleted monitor simply does not come back
		}
		p := store.MonitorPageProjection{MonitorID: id, ProjectID: m.ProjectID, Status: m.Status}
		if withHistory {
			// The same two days and the same aggregate the per-monitor fakes served, so the
			// batching change does not silently alter what the render tests assert.
			p.Daily = []store.DailyAvailability{
				{Up: 90, Total: 100, UptimePercent: 90},
				{Up: 100, Total: 100, UptimePercent: 100},
			}
			u := 95.0
			if custom, ok := f.monitorUptime[id]; ok {
				u = custom
			}
			p.Uptime = &u
			if since, ok := f.monitorUptimeSince[id]; ok {
				p.UptimeSince = &since
			}
		}
		out[id] = p
	}
	return out, nil
}

func (f *fakeStore) PreviewComponentConversion(_ context.Context, orgID, componentID string, target store.ComponentConversionTarget) (store.ComponentConversionPlan, error) {
	cur, ok := f.components[componentID]
	if !ok || cur.OrgID != orgID {
		return store.ComponentConversionPlan{}, store.ErrNotFound
	}
	proposed := cur
	proposed.Source = target.Source
	switch target.Source {
	case domain.ComponentSourceService:
		if target.ServiceID != "" {
			proposed.ServiceID = target.ServiceID
		}
		if proposed.ServiceID == "" {
			return store.ComponentConversionPlan{}, store.ErrComponentConversionTarget
		}
	case domain.ComponentSourceMonitor:
		if target.MonitorID != "" {
			proposed.MonitorID = target.MonitorID
		}
		if proposed.MonitorID == "" {
			return store.ComponentConversionPlan{}, store.ErrComponentConversionTarget
		}
	case domain.ComponentSourceManual:
		if target.ManualStatus != "" {
			proposed.ManualStatus = target.ManualStatus
		}
	default:
		return store.ComponentConversionPlan{}, store.ErrComponentConversionTarget
	}
	return store.ComponentConversionPlan{
		Current: cur, Proposed: proposed, Revision: cur.Revision,
		PageGeneration: f.pageGeneration[cur.StatusPageID],
		NoOp:           cur.Source == proposed.Source && cur.ServiceID == proposed.ServiceID && cur.MonitorID == proposed.MonitorID && cur.ManualStatus == proposed.ManualStatus,
	}, nil
}

func (f *fakeStore) ConfirmComponentConversion(ctx context.Context, orgID, componentID string, target store.ComponentConversionTarget, revision, pageGeneration int64, actor store.GraphActor) (domain.Component, error) {
	plan, err := f.PreviewComponentConversion(ctx, orgID, componentID, target)
	if err != nil {
		return domain.Component{}, err
	}
	if plan.Revision != revision || plan.PageGeneration != pageGeneration {
		return domain.Component{}, store.ErrComponentConversionStale
	}
	if plan.NoOp {
		return plan.Current, nil
	}
	next := plan.Proposed
	next.Revision++
	f.components[componentID] = next
	f.pageGeneration[next.StatusPageID]++
	return next, nil
}

func (f *fakeStore) SetMonitorSuccessor(_ context.Context, projectID, monitorID, serviceID string, actor store.GraphActor) (domain.Monitor, error) {
	m, ok := f.monitors[monitorID]
	if !ok || m.ProjectID != projectID {
		return domain.Monitor{}, store.ErrNotFound
	}
	if m.Type != domain.MonitorComposite {
		return domain.Monitor{}, store.ErrNotAComposite
	}
	if serviceID != "" {
		if fs, ok := f.serviceStore()[serviceID]; !ok || fs.svc.ProjectID != projectID {
			return domain.Monitor{}, store.ErrSuccessorNotAService
		}
	}
	m.SupersededByServiceID = serviceID
	f.monitors[monitorID] = m
	return m, nil
}

func (f *fakeStore) RetireMonitor(_ context.Context, projectID, monitorID string, actor store.GraphActor) (domain.Monitor, error) {
	m, ok := f.monitors[monitorID]
	if !ok || m.ProjectID != projectID {
		return domain.Monitor{}, store.ErrNotFound
	}
	if m.Type != domain.MonitorComposite {
		return domain.Monitor{}, store.ErrNotAComposite
	}
	if m.RetiredAt != nil {
		return domain.Monitor{}, store.ErrMonitorAlreadyRetired
	}
	now := time.Now()
	m.RetiredAt, m.Enabled, m.Status = &now, false, domain.StatusPending
	m.ExecutionRevision++
	m.StateSequence++
	f.monitors[monitorID] = m
	return m, nil
}

func (f *fakeStore) ReactivateMonitor(_ context.Context, projectID, monitorID string, actor store.GraphActor) (domain.Monitor, error) {
	m, ok := f.monitors[monitorID]
	if !ok || m.ProjectID != projectID {
		return domain.Monitor{}, store.ErrNotFound
	}
	if m.Type != domain.MonitorComposite {
		return domain.Monitor{}, store.ErrNotAComposite
	}
	if m.RetiredAt == nil {
		return domain.Monitor{}, store.ErrMonitorNotRetired
	}
	m.RetiredAt, m.Enabled, m.Status = nil, true, domain.StatusPending
	m.ExecutionRevision++
	m.StateSequence++
	f.monitors[monitorID] = m
	return m, nil
}

func (f *fakeStore) ConvertCompositeToService(_ context.Context, projectID, monitorID string, sli []string, actor store.GraphActor) (store.CompositeConversion, error) {
	m, ok := f.monitors[monitorID]
	if !ok || m.ProjectID != projectID {
		return store.CompositeConversion{}, store.ErrNotFound
	}
	if m.Type != domain.MonitorComposite {
		return store.CompositeConversion{}, store.ErrCompositeNotComposite
	}
	// Mirrors the store: the SLI is the operator's statement and every member must be a live child.
	if len(sli) == 0 && m.SupersededByServiceID == "" {
		return store.CompositeConversion{}, store.ErrCompositeSLIRequired
	}
	children := map[string]bool{}
	for _, id := range m.ChildIDs() {
		children[id] = true
	}
	for _, id := range sli {
		if !children[id] {
			return store.CompositeConversion{}, store.ErrCompositeSLINotAChild
		}
	}
	if m.SupersededByServiceID != "" {
		fs, ok := f.serviceStore()[m.SupersededByServiceID]
		if !ok {
			return store.CompositeConversion{}, store.ErrNotFound
		}
		return store.CompositeConversion{Service: fs.svc, Monitor: m, AlreadyConverted: true}, nil
	}
	slug := m.Slug
	if slug == "" {
		slug = "converted"
	}
	for _, existing := range f.serviceStore() {
		if existing.svc.ProjectID == projectID && existing.svc.Slug == slug {
			return store.CompositeConversion{}, store.ErrServiceSlugTaken
		}
	}
	f.serviceSeq++
	svc := domain.Service{
		ID:        fmt.Sprintf("00000000-0000-4000-8000-%012d", f.serviceSeq),
		ProjectID: projectID, Slug: slug, Name: m.Name,
	}
	f.serviceStore()[svc.ID] = &fakeService{svc: svc}
	m.SupersededByServiceID = svc.ID
	f.monitors[monitorID] = m
	return store.CompositeConversion{Service: svc, Monitor: m}, nil
}

func (f *fakeStore) ListMonitorsSupersededBy(_ context.Context, projectID, serviceID string) ([]domain.Monitor, error) {
	out := []domain.Monitor{}
	for _, m := range f.monitors {
		if m.ProjectID == projectID && m.SupersededByServiceID == serviceID {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// The fake mirrors the real query's AXIS, not its SQL: the page's own project, UNION every
// component's non-NULL source_project. Filtering by `source` here would let a handler test pass
// against a rule the database does not apply.
func (f *fakeStore) StatusPageProjectIDs(_ context.Context, pageID string) ([]string, error) {
	set := map[string]struct{}{}
	for _, sp := range f.pages {
		if sp.ID == pageID && sp.ProjectID != "" {
			set[sp.ProjectID] = struct{}{}
		}
	}
	for _, c := range f.components {
		if c.StatusPageID == pageID && c.SourceProject != "" {
			set[c.SourceProject] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeStore) ListComponentsByPage(_ context.Context, pageID string) ([]domain.Component, error) {
	var out []domain.Component
	for _, c := range f.components {
		if c.StatusPageID == pageID {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Position != out[j].Position {
			return out[i].Position < out[j].Position
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
func (f *fakeStore) GetComponent(_ context.Context, id string) (domain.Component, error) {
	c, ok := f.components[id]
	if !ok {
		return domain.Component{}, store.ErrNotFound
	}
	return c, nil
}
func (f *fakeStore) DeleteComponent(_ context.Context, id string, actor store.AuditActor) (err error) {
	gone := f.components[id]
	defer func() {
		f.auditOnSuccess(&err, f.pages[gone.StatusPageID].OrgID, actor, "statuspage.component.delete", func() string { return store.ComponentAuditTarget(f.pages[gone.StatusPageID].Slug, gone) })
	}()
	if _, ok := f.components[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.components, id)
	return nil
}
func (f *fakeStore) ListOpenIncidentsByProject(_ context.Context, projectID string) ([]domain.Incident, error) {
	var out []domain.Incident
	for _, inc := range f.incidents {
		if inc.ProjectID == projectID && inc.Status != domain.IncidentResolved {
			out = append(out, inc)
		}
	}
	return out, nil
}

func (f *fakeStore) CreateApiToken(_ context.Context, t domain.ApiToken, hash string, actor store.AuditActor) (created domain.ApiToken, err error) {
	defer func() {
		f.auditOnSuccess(&err, created.OrgID, actor, "token.create", func() string { return store.TokenAuditTarget(created) })
	}()
	t.ID = "tok-new"
	f.apiTokens[t.ID] = t
	return t, nil
}
func (f *fakeStore) ListApiTokensByOrg(_ context.Context, orgID string) ([]domain.ApiToken, error) {
	var out []domain.ApiToken
	for _, t := range f.apiTokens {
		if t.OrgID == orgID {
			out = append(out, t)
		}
	}
	return out, nil
}
func (f *fakeStore) GetApiToken(_ context.Context, id string) (domain.ApiToken, error) {
	t, ok := f.apiTokens[id]
	if !ok {
		return domain.ApiToken{}, store.ErrNotFound
	}
	return t, nil
}
func (f *fakeStore) DeleteApiToken(_ context.Context, id string, actor store.AuditActor) (err error) {
	gone := f.apiTokens[id]
	defer func() { f.auditOnSuccess(&err, gone.OrgID, actor, "token.delete", func() string { return gone.Name }) }()
	if _, ok := f.apiTokens[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.apiTokens, id)
	return nil
}

func (f *fakeStore) CreateWebhook(_ context.Context, h domain.Webhook, actor store.AuditActor) (created domain.Webhook, err error) {
	defer func() {
		f.auditOnSuccess(&err, created.OrgID, actor, "webhook.create", func() string { return created.AuditTarget() })
	}()
	h.ID = "wh-new"
	f.webhooks[h.ID] = h
	return h, nil
}
func (f *fakeStore) SetWebhookEnabled(_ context.Context, id string, enabled bool, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, f.webhooks[id].OrgID, actor, "webhook.toggle", func() string { return f.webhooks[id].ToggleAuditTarget(enabled) })
	}()
	h, ok := f.webhooks[id]
	if !ok {
		return store.ErrNotFound
	}
	h.Enabled = enabled
	f.webhooks[id] = h
	return nil
}
func (f *fakeStore) UpdateNotificationChannel(_ context.Context, ch domain.NotificationChannel) (domain.NotificationChannel, error) {
	stored, ok := f.channels[ch.ID]
	if !ok {
		return domain.NotificationChannel{}, store.ErrNotFound
	}
	// The real store rewrites name and config only: identity, type and enabled are
	// the stored row's, so a test that edits cannot silently change them.
	stored.Name = ch.Name
	stored.Config = ch.Config
	f.channels[ch.ID] = stored
	return stored, nil
}
func (f *fakeStore) SetNotificationChannelEnabled(_ context.Context, id string, enabled bool) error {
	c, ok := f.channels[id]
	if !ok {
		return store.ErrNotFound
	}
	c.Enabled = enabled
	f.channels[id] = c
	return nil
}
func (f *fakeStore) GetWebhook(_ context.Context, id string) (domain.Webhook, error) {
	h, ok := f.webhooks[id]
	if !ok {
		return domain.Webhook{}, store.ErrNotFound
	}
	return h, nil
}
func (f *fakeStore) ListWebhooksByOrg(_ context.Context, orgID string) ([]domain.Webhook, error) {
	var out []domain.Webhook
	for _, h := range f.webhooks {
		if h.OrgID == orgID {
			out = append(out, h)
		}
	}
	return out, nil
}
func (f *fakeStore) DeleteWebhook(_ context.Context, id string, actor store.AuditActor) (err error) {
	gone := f.webhooks[id]
	defer func() {
		f.auditOnSuccess(&err, gone.OrgID, actor, "webhook.delete", func() string { return gone.AuditTarget() })
	}()
	if _, ok := f.webhooks[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.webhooks, id)
	return nil
}

func (f *fakeStore) CreateNotificationChannel(_ context.Context, ch domain.NotificationChannel) (domain.NotificationChannel, error) {
	ch.ID = "nc-new"
	f.channels[ch.ID] = ch
	return ch, nil
}
func (f *fakeStore) GetNotificationChannel(_ context.Context, id string) (domain.NotificationChannel, error) {
	ch, ok := f.channels[id]
	if !ok {
		return domain.NotificationChannel{}, store.ErrNotFound
	}
	return ch, nil
}
func (f *fakeStore) ListChannelsByProject(_ context.Context, projectID string) ([]domain.NotificationChannel, error) {
	var out []domain.NotificationChannel
	for _, ch := range f.channels {
		if ch.ProjectID == projectID {
			out = append(out, ch)
		}
	}
	return out, nil
}
func (f *fakeStore) DeleteNotificationChannel(_ context.Context, id string) error {
	if _, ok := f.channels[id]; !ok {
		return store.ErrNotFound
	}
	// FR-041c §6.3: a channel phone channels name as their fallback is not deleted.
	var backed []domain.ChannelRef
	for _, ch := range f.channels {
		if ch.FallbackChannelID.ID == id {
			backed = append(backed, domain.ChannelRef{ID: ch.ID, Name: ch.Name})
		}
	}
	if len(backed) > 0 {
		sort.Slice(backed, func(i, j int) bool { return backed[i].Name < backed[j].Name })
		return &domain.FallbackInUseError{PhoneChannels: backed}
	}
	delete(f.channels, id)
	return nil
}
func (f *fakeStore) LinkMonitorChannel(_ context.Context, monitorID, channelID string) error {
	monitor, monitorOK := f.monitors[monitorID]
	channel, channelOK := f.channels[channelID]
	if !monitorOK || !channelOK || monitor.ProjectID != channel.ProjectID {
		return store.ErrRoutingReferenceNotInProject
	}
	f.monLinks[monitorID] = append(f.monLinks[monitorID], channelID)
	return nil
}
func (f *fakeStore) UnlinkMonitorChannel(_ context.Context, monitorID, channelID string) error {
	kept := f.monLinks[monitorID][:0]
	removed := false
	for _, c := range f.monLinks[monitorID] {
		if c != channelID {
			kept = append(kept, c)
		} else {
			removed = true
		}
	}
	f.monLinks[monitorID] = kept
	if !removed {
		return store.ErrNotFound // as the store: no link to remove
	}
	return nil
}
func (f *fakeStore) ListMonitorChannels(_ context.Context, monitorID string) ([]domain.NotificationChannel, error) {
	var out []domain.NotificationChannel
	for _, id := range f.monLinks[monitorID] {
		if ch, ok := f.channels[id]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}

func (f *fakeStore) ListDeadOutbox(_ context.Context, limit int) ([]domain.OutboxEventView, error) {
	var out []domain.OutboxEventView
	for _, e := range f.deadOutbox {
		if len(out) >= limit {
			break
		}
		out = append(out, e)
	}
	return out, nil
}

// ReplayDeadOutbox requeues the named dead event and, as the store does (FR-048 D6), every other dead
// incident_event naming the same non-empty incident; it returns how many it requeued.
func (f *fakeStore) ReplayDeadOutbox(_ context.Context, id string, actor store.AuditActor) (n int, err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "outbox.replay", func() string { return store.OutboxReplayAuditTarget(id, n) })
	}()
	if f.replayDeadErr != nil {
		return 0, f.replayDeadErr
	}
	named, ok := f.deadOutbox[id]
	if !ok {
		return 0, store.ErrNotFound
	}
	incidentOf := func(e domain.OutboxEventView) string {
		var p struct {
			Incident struct {
				ID string `json:"id"`
			} `json:"incident"`
		}
		if e.Topic != "incident_event" || json.Unmarshal(e.Payload, &p) != nil {
			return ""
		}
		return p.Incident.ID
	}
	n = 1
	delete(f.deadOutbox, id) // requeued
	if inc := incidentOf(named); inc != "" {
		for other, e := range f.deadOutbox {
			if incidentOf(e) == inc {
				delete(f.deadOutbox, other)
				n++
			}
		}
	}
	return n, nil
}

func (f *fakeStore) ReplayAllDeadOutbox(_ context.Context, actor store.AuditActor) (n int, err error) {
	defer func() {
		f.auditOnSuccess(&err, "", actor, "outbox.replay_all", func() string { return store.OutboxReplayAllAuditTarget(n) })
	}()
	if f.replayDeadErr != nil {
		return 0, f.replayDeadErr
	}
	n = len(f.deadOutbox)
	f.deadOutbox = map[string]domain.OutboxEventView{}
	return n, nil
}

func (f *fakeStore) Search(_ context.Context, _ string, _ int, scope store.SearchScope) ([]domain.SearchHit, error) {
	if scope.AllOrgs {
		return f.searchHits, nil
	}
	orgs := map[string]bool{}
	for _, o := range scope.OrgIDs {
		orgs[o] = true
	}
	projs := map[string]bool{}
	for _, p := range scope.ProjectIDs {
		projs[p] = true
	}
	var out []domain.SearchHit
	for _, h := range f.searchHits {
		if orgs[h.OrgID] || projs[h.ProjectID] {
			out = append(out, h)
		}
	}
	return out, nil
}

func newHandler(fs *fakeStore) http.Handler {
	return api.New(fs, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).Router()
}

func newPublicHandler(fs *fakeStore) http.Handler {
	return api.New(fs, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).PublicRouter()
}

// newHandlerWithFPStatus builds a router with a file-provider runtime status source wired in,
// so diagnostics tests can assert the "providers" section of the admin response.
func newHandlerWithFPStatus(fs *fakeStore, src api.FileProviderStatusSource) http.Handler {
	return api.New(fs, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithFileProviderStatus(src).Router()
}

// fakeFPStatus is a static FileProviderStatusSource for tests.
type fakeFPStatus []api.FileProviderRuntimeStatus

func (f fakeFPStatus) FileProviderRuntimeStatuses() []api.FileProviderRuntimeStatus { return f }

func do(h http.Handler, p authz.Principal, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		// Every real client declares its JSON (the SPA, the CLI, Alertmanager); a JSON body under
		// any other content type is 415 (sec-hardening-2 H-4 fix 2).
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(auth.WithPrincipal(req.Context(), p))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var (
	globalAdmin = authz.Principal{UserID: "ga", IsGlobalAdmin: true}
	o1Admin     = authz.Principal{UserID: "oa", Memberships: []domain.Membership{{OrgID: "o1", Role: domain.RoleOrgAdmin}}}
	o1Viewer    = authz.Principal{UserID: "u1", Memberships: []domain.Membership{{OrgID: "o1", Role: domain.RoleViewer}}}
	p1Viewer    = authz.Principal{UserID: "pv", Memberships: []domain.Membership{{OrgID: "o1", ProjectID: "p1", Role: domain.RoleViewer}}}
	outsider    = authz.Principal{UserID: "out"}
)

func TestMe(t *testing.T) {
	h := newHandler(seededStore())
	rec := do(h, o1Viewer, http.MethodGet, "/api/v1/me", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("me code = %d", rec.Code)
	}
}

func TestCreateOrganizationRequiresGlobalAdmin(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations", `{"slug":"x","name":"X"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("org admin create org = %d, want 403", rec.Code)
	}
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/organizations", `{"slug":"x","name":"X"}`); rec.Code != http.StatusCreated {
		t.Fatalf("global admin create org = %d, want 201", rec.Code)
	}
}

func TestGetOrganizationIsolation(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/organizations/o1", ""); rec.Code != http.StatusOK {
		t.Fatalf("member get own org = %d, want 200", rec.Code)
	}
	// Not a member of o2 → 404 (existence hidden).
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/organizations/o2", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("non-member get org = %d, want 404", rec.Code)
	}
	if rec := do(h, outsider, http.MethodGet, "/api/v1/organizations/o1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider get org = %d, want 404", rec.Code)
	}
}

func TestListProjectsVisibilityFiltering(t *testing.T) {
	h := newHandler(seededStore())

	// Org-level viewer sees all projects in o1.
	rec := do(h, o1Viewer, http.MethodGet, "/api/v1/organizations/o1/projects", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list projects code = %d", rec.Code)
	}
	var orgViewerProjects []domain.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &orgViewerProjects)
	if len(orgViewerProjects) != 2 {
		t.Fatalf("org viewer should see 2 projects, got %d", len(orgViewerProjects))
	}

	// Project-scoped viewer sees only p1.
	rec = do(h, p1Viewer, http.MethodGet, "/api/v1/organizations/o1/projects", "")
	var projViewerProjects []domain.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &projViewerProjects)
	if len(projViewerProjects) != 1 || projViewerProjects[0].ID != "p1" {
		t.Fatalf("project viewer should see only p1, got %+v", projViewerProjects)
	}
}

func TestGetProjectIsolation(t *testing.T) {
	h := newHandler(seededStore())
	// p1 viewer can see p1 but not p2 (same org) or p3 (other org).
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/projects/p1", ""); rec.Code != http.StatusOK {
		t.Fatalf("p1 viewer get p1 = %d, want 200", rec.Code)
	}
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/projects/p2", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("p1 viewer get p2 = %d, want 404", rec.Code)
	}
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/projects/p3", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("p1 viewer get p3 = %d, want 404", rec.Code)
	}
}

// TestDeleteProjectAuthz covers FR-018 authorization + status mapping: only an org
// admin (or global admin) may delete; a project admin cannot; invisible/unknown ⇒ 404;
// a file-managed project ⇒ 409 (spec func-project-deletion §6/§11).
func TestDeleteProjectAuthz(t *testing.T) {
	p1Admin := authz.Principal{UserID: "pa", Memberships: []domain.Membership{{OrgID: "o1", ProjectID: "p1", Role: domain.RoleProjectAdmin}}}

	// Denials — nothing is actually deleted here.
	h := newHandler(seededStore())
	if rec := do(h, outsider, http.MethodDelete, "/api/v1/projects/p1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider delete = %d, want 404", rec.Code)
	}
	if rec := do(h, p1Viewer, http.MethodDelete, "/api/v1/projects/p1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("project viewer delete = %d, want 403", rec.Code)
	}
	if rec := do(h, p1Admin, http.MethodDelete, "/api/v1/projects/p1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("project admin delete = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/projects/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project delete = %d, want 404", rec.Code)
	}

	// A file-provider-owned project is refused with 409 even for an org admin.
	fs := seededStore()
	fs.managedProjects = map[string]bool{"p1": true}
	if rec := do(newHandler(fs), o1Admin, http.MethodDelete, "/api/v1/projects/p1", ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete file-managed project = %d, want 409", rec.Code)
	}

	// Happy path: org admin deletes p1 (then it's gone); global admin deletes p2.
	h2 := newHandler(seededStore())
	if rec := do(h2, o1Admin, http.MethodDelete, "/api/v1/projects/p1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("org admin delete = %d, want 204", rec.Code)
	}
	if rec := do(h2, o1Admin, http.MethodGet, "/api/v1/projects/p1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get deleted project = %d, want 404", rec.Code)
	}
	if rec := do(h2, globalAdmin, http.MethodDelete, "/api/v1/projects/p2", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("global admin delete = %d, want 204", rec.Code)
	}
}

// TestDeleteOrganizationAuthz covers FR-019: global-admin only, 403 for everyone else
// (no existence leak), 404 for a global admin on an unknown org, 409 for a file-managed
// org (spec func-org-deletion §6/§10).
func TestDeleteOrganizationAuthz(t *testing.T) {
	// Non-global-admins are refused with 403 regardless of membership.
	h := newHandler(seededStore())
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("org admin delete org = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Viewer, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("member delete org = %d, want 403", rec.Code)
	}
	if rec := do(h, outsider, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("outsider delete org = %d, want 403", rec.Code)
	}

	// Global admin: 404 for an unknown org.
	if rec := do(h, globalAdmin, http.MethodDelete, "/api/v1/organizations/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("global admin delete unknown org = %d, want 404", rec.Code)
	}

	// File-provider-owned org ⇒ 409 even for a global admin.
	fs := seededStore()
	fs.managedOrgs = map[string]bool{"o1": true}
	if rec := do(newHandler(fs), globalAdmin, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusConflict {
		t.Fatalf("global admin delete file-managed org = %d, want 409", rec.Code)
	}

	// Happy path: global admin deletes o1; a re-delete then 404s (it's gone).
	h2 := newHandler(seededStore())
	if rec := do(h2, globalAdmin, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("global admin delete org = %d, want 204", rec.Code)
	}
	if rec := do(h2, globalAdmin, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("re-delete gone org = %d, want 404", rec.Code)
	}
}

func TestCreateProjectAuthz(t *testing.T) {
	h := newHandler(seededStore())
	// Outsider → 404 (org hidden).
	if rec := do(h, outsider, http.MethodPost, "/api/v1/organizations/o1/projects", `{"slug":"s","name":"n"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider create project = %d, want 404", rec.Code)
	}
	// In-org viewer → 403 (insufficient role).
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/organizations/o1/projects", `{"slug":"s","name":"n"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create project = %d, want 403", rec.Code)
	}
	// Org admin → 201.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/projects", `{"slug":"s","name":"n"}`); rec.Code != http.StatusCreated {
		t.Fatalf("org admin create project = %d, want 201", rec.Code)
	}
}

func TestMeUnauthorizedWithoutPrincipal(t *testing.T) {
	h := newHandler(seededStore())
	// No principal in context.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me without principal = %d, want 401", rec.Code)
	}
}

func TestListOrganizationsBranches(t *testing.T) {
	fs := seededStore()
	fs.userOrgs["u1"] = []domain.Organization{fs.orgs["o1"]}
	h := newHandler(fs)

	rec := do(h, globalAdmin, http.MethodGet, "/api/v1/organizations", "")
	var all []domain.Organization
	_ = json.Unmarshal(rec.Body.Bytes(), &all)
	if len(all) != 2 {
		t.Fatalf("global admin should see all orgs, got %d", len(all))
	}

	rec = do(h, o1Viewer, http.MethodGet, "/api/v1/organizations", "")
	var mine []domain.Organization
	_ = json.Unmarshal(rec.Body.Bytes(), &mine)
	if len(mine) != 1 || mine[0].ID != "o1" {
		t.Fatalf("member should see only o1, got %+v", mine)
	}
}

func TestCreateOrganizationValidation(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/organizations", `{"slug":"","name":""}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty fields = %d, want 400", rec.Code)
	}
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/organizations", `not json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json = %d, want 400", rec.Code)
	}
}

// TestDuplicateSlugConflict proves a duplicate slug is a clean 409, not a raw 500
// leaking the DB unique-constraint violation.
func TestDuplicateSlugConflict(t *testing.T) {
	h := newHandler(seededStore())
	// "acme" is o1's slug.
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/organizations", `{"slug":"acme","name":"Dup"}`); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate org slug = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	// "api" is p1's slug within o1.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/projects", `{"slug":"api","name":"Dup"}`); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate project slug = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	// A fresh slug still succeeds.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/projects", `{"slug":"brand-new","name":"New"}`); rec.Code != http.StatusCreated {
		t.Fatalf("fresh project slug = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
}

func TestListMembersAuthz(t *testing.T) {
	fs := seededStore()
	fs.members["o1"] = []domain.Membership{{ID: "m1", OrgID: "o1", UserID: "u1", Role: domain.RoleViewer}}
	h := newHandler(fs)

	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/organizations/o1/members", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer list members = %d, want 403", rec.Code)
	}
	if rec := do(h, outsider, http.MethodGet, "/api/v1/organizations/o1/members", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider list members = %d, want 404", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodGet, "/api/v1/organizations/o1/members", ""); rec.Code != http.StatusOK {
		t.Fatalf("org admin list members = %d, want 200", rec.Code)
	}
}

func TestGetProjectNotFound(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, globalAdmin, http.MethodGet, "/api/v1/projects/unknown", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project = %d, want 404", rec.Code)
	}
}

func TestAddMemberUnknownUser(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/members", `{"user_id":"ghost","role":"viewer"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown user = %d, want 400", rec.Code)
	}
}

func TestMonitorSLAAndTarget(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)

	// Read SLA (no target yet) → 200, no objective in windows.
	rec := do(h, o1Viewer, http.MethodGet, "/api/v1/monitors/mon1/sla", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("monitor sla = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "error_budget") {
		t.Fatal("no target set → no error_budget expected")
	}

	// Viewer cannot set target.
	if rec := do(h, o1Viewer, http.MethodPut, "/api/v1/monitors/mon1/sla-target", `{"objective":99.9,"window":"30d"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer set target = %d, want 403", rec.Code)
	}
	// Invalid objective / window.
	if rec := do(h, o1Admin, http.MethodPut, "/api/v1/monitors/mon1/sla-target", `{"objective":0,"window":"30d"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad objective = %d, want 400", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodPut, "/api/v1/monitors/mon1/sla-target", `{"objective":99.9,"window":"99y"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad window = %d, want 400", rec.Code)
	}
	// Admin sets a valid target; SLA read now includes error budget.
	if rec := do(h, o1Admin, http.MethodPut, "/api/v1/monitors/mon1/sla-target", `{"objective":99.9,"window":"30d"}`); rec.Code != http.StatusOK {
		t.Fatalf("set target = %d, want 200", rec.Code)
	}
	rec = do(h, o1Viewer, http.MethodGet, "/api/v1/monitors/mon1/sla", "")
	if !strings.Contains(rec.Body.String(), "error_budget") || !strings.Contains(rec.Body.String(), "objective") {
		t.Fatalf("expected objective+error_budget after target set: %s", rec.Body.String())
	}

	// Enabling burn-rate alerting persists and surfaces in the SLA read.
	if rec := do(h, o1Admin, http.MethodPut, "/api/v1/monitors/mon1/sla-target", `{"objective":99.9,"window":"30d","burn_alert":true}`); rec.Code != http.StatusOK {
		t.Fatalf("set burn target = %d, want 200", rec.Code)
	}
	if !fs.slaTargets["mon1|30d"].BurnAlertEnabled {
		t.Fatal("burn_alert=true not persisted on the target")
	}
	rec = do(h, o1Viewer, http.MethodGet, "/api/v1/monitors/mon1/sla", "")
	if !strings.Contains(rec.Body.String(), "burn_alert") {
		t.Fatalf("expected burn_alert in SLA read: %s", rec.Body.String())
	}
}

func TestProjectSLAReportToggle(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)

	// Default off, and it surfaces in the project SLA read.
	rec := do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p1/sla", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sla_report_weekly":false`) {
		t.Fatalf("default report state = %d %s", rec.Code, rec.Body.String())
	}
	// Viewer cannot toggle.
	if rec := do(h, o1Viewer, http.MethodPut, "/api/v1/projects/p1/sla-report", `{"enabled":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer toggle = %d, want 403", rec.Code)
	}
	// Admin enables it; state persists and reads back.
	if rec := do(h, o1Admin, http.MethodPut, "/api/v1/projects/p1/sla-report", `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("admin toggle = %d, want 200", rec.Code)
	}
	if !fs.slaReports["p1"] {
		t.Fatal("report flag not persisted")
	}
	rec = do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p1/sla", "")
	if !strings.Contains(rec.Body.String(), `"sla_report_weekly":true`) {
		t.Fatalf("enabled report not reflected: %s", rec.Body.String())
	}
}

func TestMonitorSLAIsolation(t *testing.T) {
	h := newHandler(seededStore())
	// mon3 is in p3 (org o2); an o1 member must not see its SLA.
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/monitors/mon3/sla", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-org monitor sla = %d, want 404", rec.Code)
	}
}

func TestProjectSLA(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p1/sla", ""); rec.Code != http.StatusOK {
		t.Fatalf("project sla = %d, want 200", rec.Code)
	}
	if rec := do(h, outsider, http.MethodGet, "/api/v1/projects/p1/sla", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider project sla = %d, want 404", rec.Code)
	}
}

func TestMaintenanceCRUD(t *testing.T) {
	h := newHandler(seededStore())
	body := `{"starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-01T01:00:00Z","reason":"upgrade"}`

	// Viewer cannot create.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/projects/p1/maintenance", body); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create maintenance = %d, want 403", rec.Code)
	}
	// Admin creates a project-level window.
	rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/maintenance", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create maintenance = %d, want 201", rec.Code)
	}
	// Monitor-scoped window with a foreign monitor → 400.
	bad := `{"monitor_id":"mon3","starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-01T01:00:00Z"}`
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/maintenance", bad); rec.Code != http.StatusBadRequest {
		t.Fatalf("foreign monitor maintenance = %d, want 400", rec.Code)
	}
	// Invalid range → 400.
	badRange := `{"starts_at":"2026-01-01T01:00:00Z","ends_at":"2026-01-01T00:00:00Z"}`
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/maintenance", badRange); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad range = %d, want 400", rec.Code)
	}
	// List, then delete.
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p1/maintenance", ""); rec.Code != http.StatusOK {
		t.Fatalf("list maintenance = %d, want 200", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/maintenance/mw-new", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete maintenance = %d, want 204", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/maintenance/ghost", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete unknown = %d, want 404", rec.Code)
	}
}

func TestChangePassword(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	old, _ := auth.HashPassword("oldpass12")
	fs.passwords["u1"] = old // o1Viewer.UserID == "u1"

	// Wrong current password → 400.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/me/password", `{"current_password":"nope","new_password":"newpass12"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong current = %d, want 400", rec.Code)
	}
	// New password too short → 400.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/me/password", `{"current_password":"oldpass12","new_password":"short"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("short new = %d, want 400", rec.Code)
	}
	// Success → 204 and hash updated.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/me/password", `{"current_password":"oldpass12","new_password":"newpass12"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("change = %d, want 204", rec.Code)
	}
	if ok, _ := auth.VerifyPassword(fs.passwords["u1"], "newpass12"); !ok {
		t.Fatal("password not updated to new value")
	}
	// Non-local user (no password) → 400.
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/me/password", `{"current_password":"x","new_password":"newpass12"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("non-local user = %d, want 400", rec.Code)
	}
}

// sec-hardening-2 H-5: the hash and the revocation of the other sessions are one transaction, so
// a store failure is a 500 — never a 204 that left stolen sessions alive (D-0139 swallowed it).
func TestChangePasswordStoreFailureIs500(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	old, _ := auth.HashPassword("oldpass12")
	fs.passwords["u1"] = old
	fs.changePasswordErr = errors.New("forced session delete failure")
	rec := do(h, o1Viewer, http.MethodPost, "/api/v1/me/password", `{"current_password":"oldpass12","new_password":"newpass12"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("store failure = %d, want 500", rec.Code)
	}
	if fs.passwords["u1"] != old {
		t.Fatal("the hash changed although the transaction failed")
	}
}

func TestMonitorListAndCreateAuthz(t *testing.T) {
	h := newHandler(seededStore())
	// Viewer can list monitors in a visible project.
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p1/monitors", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer list monitors = %d, want 200", rec.Code)
	}
	// Viewer cannot create (needs write).
	body := `{"name":"n","type":"http","target":"https://z","interval_seconds":60,"timeout_seconds":10}`
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/projects/p1/monitors", body); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create monitor = %d, want 403", rec.Code)
	}
	// Org admin can create.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/monitors", body); rec.Code != http.StatusCreated {
		t.Fatalf("admin create monitor = %d, want 201", rec.Code)
	}
	// Invalid monitor rejected.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/monitors", `{"name":"","type":"http"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid monitor = %d, want 400", rec.Code)
	}
}

func TestMonitorIsolationAcrossProjects(t *testing.T) {
	h := newHandler(seededStore())
	// p1 viewer can get mon1 (in p1) but not mon3 (in p3, another org).
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/monitors/mon1", ""); rec.Code != http.StatusOK {
		t.Fatalf("p1 viewer get mon1 = %d, want 200", rec.Code)
	}
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/monitors/mon3", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("p1 viewer get mon3 = %d, want 404", rec.Code)
	}
	// Listing p3 monitors as an o1 member → 404 (project hidden).
	if rec := do(h, o1Viewer, http.MethodGet, "/api/v1/projects/p3/monitors", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("o1 viewer list p3 monitors = %d, want 404", rec.Code)
	}
}

func TestMonitorDeleteAuthz(t *testing.T) {
	h := newHandler(seededStore())
	if rec := do(h, o1Viewer, http.MethodDelete, "/api/v1/monitors/mon1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer delete = %d, want 403", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/monitors/mon1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete = %d, want 204", rec.Code)
	}
	if rec := do(h, o1Admin, http.MethodGet, "/api/v1/monitors/mon1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", rec.Code)
	}
}

func TestAddMemberAuthz(t *testing.T) {
	h := newHandler(seededStore())
	body := `{"user_id":"u1","role":"viewer"}`
	// Viewer cannot manage members.
	if rec := do(h, o1Viewer, http.MethodPost, "/api/v1/organizations/o1/members", body); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer add member = %d, want 403", rec.Code)
	}
	// Org admin can.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/members", body); rec.Code != http.StatusCreated {
		t.Fatalf("org admin add member = %d, want 201", rec.Code)
	}
	// Invalid role rejected (domain validation) → 400.
	if rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/members", `{"user_id":"u1","role":"superuser"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid role = %d, want 400", rec.Code)
	}
}

func (f *fakeStore) ListSubscribersByPage(_ context.Context, pageID string) ([]domain.Subscriber, error) {
	var out []domain.Subscriber
	for _, sub := range f.subscribers {
		if sub.StatusPageID == pageID {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}
func (f *fakeStore) DeleteSubscriber(_ context.Context, pageID, id string, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, f.pages[pageID].OrgID, actor, "subscriber.remove", func() string { return store.SubscriberRemoveAuditTarget(f.pages[pageID].Slug) })
	}()
	// The fake map is keyed by confirm token; match on the row id.
	for tok, sub := range f.subscribers {
		if sub.ID == id && sub.StatusPageID == pageID {
			delete(f.subscribers, tok)
			return nil
		}
	}
	return store.ErrNotFound
}
func (f *fakeStore) CreateSubscriber(_ context.Context, sub domain.Subscriber) (domain.Subscriber, error) {
	// Emulate ON CONFLICT (page,email): reuse an existing row, re-issue the token.
	for tok, s := range f.subscribers {
		if s.StatusPageID == sub.StatusPageID && s.Email == sub.Email {
			delete(f.subscribers, tok)
			s.ConfirmToken = sub.ConfirmToken
			f.subscribers[s.ConfirmToken] = s
			return s, nil
		}
	}
	sub.ID = "sub-" + sub.ConfirmToken
	f.subscribers[sub.ConfirmToken] = sub
	return sub, nil
}

func (f *fakeStore) ConfirmSubscriber(_ context.Context, token string) (domain.Subscriber, error) {
	s, ok := f.subscribers[token]
	if !ok {
		return domain.Subscriber{}, store.ErrNotFound
	}
	if s.ConfirmedAt == nil {
		now := time.Now()
		s.ConfirmedAt = &now
		f.subscribers[token] = s
	}
	return s, nil
}

func (f *fakeStore) DeleteSubscriberByToken(_ context.Context, token string) error {
	if _, ok := f.subscribers[token]; !ok {
		return store.ErrNotFound
	}
	delete(f.subscribers, token)
	return nil
}

func (f *fakeStore) EnqueueOutbox(_ context.Context, topic string, payload []byte) error {
	f.outboxEvents = append(f.outboxEvents, struct {
		Topic   string
		Payload []byte
	}{topic, payload})
	return nil
}

// fakeMailer records sent messages for assertions.
type fakeMailer struct {
	sent []struct{ To, Subject, Body string }
}

func (m *fakeMailer) Send(to, subject, body string) error {
	m.sent = append(m.sent, struct{ To, Subject, Body string }{to, subject, body})
	return nil
}
func (m *fakeMailer) BaseURL() string { return "https://status.example" }

func (f *fakeStore) ListProjectsForUser(_ context.Context, userID string) ([]domain.Project, error) {
	var out []domain.Project
	for _, o := range f.userOrgs[userID] {
		out = append(out, f.byOrg[o.ID]...)
	}
	return out, nil
}

// recordAudit prepends one audit row, newest first, as the real store's in-transaction writers do.
func (f *fakeStore) recordAudit(e domain.AuditEntry) error {
	e.ID = "au-new"
	f.audit = append([]domain.AuditEntry{e}, f.audit...)
	return nil
}

// auditOnSuccess records, when the act succeeded, the audit row the real store writes in the act's
// own transaction (iter-0232 round 7, step 13), newest first.
func (f *fakeStore) auditOnSuccess(err *error, orgID string, actor store.AuditActor, action string, target func() string) {
	if *err != nil {
		return
	}
	_ = f.recordAudit(domain.AuditEntry{OrgID: orgID, ActorUserID: actor.ActorUserID, ViaToken: actor.ViaToken,
		Action: action, Target: target()})
}
func (f *fakeStore) ListAuditByOrg(_ context.Context, orgID string, limit int) ([]domain.AuditEntry, error) {
	var out []domain.AuditEntry
	for _, e := range f.audit {
		if e.OrgID == orgID {
			out = append(out, e)
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) DeleteProjectSLATarget(_ context.Context, projectID, window string, actor store.AuditActor) (err error) {
	defer func() {
		f.auditOnSuccess(&err, f.projects[projectID].OrgID, actor, "project.sla_target_clear", func() string { return store.ProjectSLAAuditTarget(f.projects[projectID].Slug, window) })
	}()
	key := projectID + "|" + window
	if _, ok := f.projectTargets[key]; !ok {
		return store.ErrNotFound
	}
	delete(f.projectTargets, key)
	return nil
}

func (f *fakeStore) GetProjectSLATarget(_ context.Context, projectID, window string) (domain.SLATarget, error) {
	if t, ok := f.projectTargets[projectID+"|"+window]; ok {
		return t, nil
	}
	return domain.SLATarget{}, store.ErrNotFound
}

func (f *fakeStore) UpsertProjectSLATarget(_ context.Context, projectID, window string, objective float64, actor store.AuditActor) (_ domain.SLATarget, err error) {
	defer func() {
		f.auditOnSuccess(&err, f.projects[projectID].OrgID, actor, "project.sla_target", func() string { return store.ProjectSLAAuditTarget(f.projects[projectID].Slug, window) })
	}()
	if f.projectTargets == nil {
		f.projectTargets = map[string]domain.SLATarget{}
	}
	t := domain.SLATarget{ProjectID: projectID, Window: window, Objective: objective}
	f.projectTargets[projectID+"|"+window] = t
	return t, nil
}

func (f *fakeStore) ListGlobalAudit(_ context.Context, limit int) ([]domain.AuditEntry, error) {
	if f.globalAuditErr != nil {
		return nil, f.globalAuditErr
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if len(f.globalAudit) > limit {
		return f.globalAudit[:limit], nil
	}
	return f.globalAudit, nil
}

func (f *fakeStore) totpState() map[string]struct {
	secret  string
	enabled bool
} {
	if f.totp == nil {
		f.totp = map[string]struct {
			secret  string
			enabled bool
		}{}
	}
	return f.totp
}
func (f *fakeStore) SetTOTPSecret(_ context.Context, userID, secret string) error {
	if f.totpState()[userID].enabled {
		return store.ErrTOTPAlreadyEnabled
	}
	f.totpState()[userID] = struct {
		secret  string
		enabled bool
	}{secret, false}
	return nil
}
func (f *fakeStore) GetTOTP(_ context.Context, userID string) (string, bool, error) {
	s := f.totpState()[userID]
	return s.secret, s.enabled, nil
}
func (f *fakeStore) EnableTOTP(ctx context.Context, userID, confirmed string, hashes []string) error {
	s := f.totpState()[userID]
	if s.enabled {
		return store.ErrTOTPAlreadyEnabled
	}
	if s.secret == "" || s.secret != confirmed {
		return store.ErrTOTPSecretChanged
	}
	s.enabled = true
	f.totpState()[userID] = s
	return f.ReplaceRecoveryCodes(ctx, userID, hashes)
}
func (f *fakeStore) DisableTOTP(_ context.Context, userID string) error {
	delete(f.totpState(), userID)
	return nil
}
func (f *fakeStore) ReplaceRecoveryCodes(_ context.Context, userID string, hashes []string) error {
	if f.recovery == nil {
		f.recovery = map[string]bool{}
	}
	for _, h := range hashes {
		f.recovery[userID+"|"+h] = true
	}
	return nil
}

// Project secret inventory (map-backed, honoring the store's typed errors).
// Mutations record their audit entry themselves, mirroring the real store's
// audit-in-tx behavior (spec §5): the handler no longer writes secret audit rows.

func fakeSecretValueInvalid(value string) bool {
	return len(value) == 0 || len(value) > 4096 || !utf8.ValidString(value)
}

// fakeActorRe mirrors Postgres's uuid column strictness: the real audit insert casts
// actor_user_id to uuid and ABORTS the whole tx on a non-uuid (fail-closed). The fake
// enforces the same contract so a synthetic "apitoken:*" id can never slip through
// silently in api tests. Fixture ids like "pe"/"u1" are accepted as test uuids stand-ins
// only when they carry no colon (the synthetic marker).
func fakeActorValid(id string) bool { return !strings.Contains(id, ":") }

// recordSecretAudit is the fake's stand-in for the store-level in-tx audit row. It
// returns an error exactly where Postgres would (non-uuid actor → 22P02 → tx rollback).
func (f *fakeStore) recordSecretAudit(projectID string, actor store.SecretActor, action, target string) error {
	if !fakeActorValid(actor.ActorUserID) {
		return fmt.Errorf("store: audit %s: invalid input syntax for type uuid (fake 22P02): %q", action, actor.ActorUserID)
	}
	org := ""
	if p, ok := f.projects[projectID]; ok {
		org = p.OrgID
	}
	f.audit = append([]domain.AuditEntry{{
		ID: "au-new", OrgID: org, ActorUserID: actor.ActorUserID, ViaToken: actor.ViaToken,
		Action: action, Target: target,
	}}, f.audit...)
	return nil
}

func (f *fakeStore) projectSecrets(projectID string) map[string]*fakeSecret {
	if f.secrets == nil {
		f.secrets = map[string]map[string]*fakeSecret{}
	}
	if f.secrets[projectID] == nil {
		f.secrets[projectID] = map[string]*fakeSecret{}
	}
	return f.secrets[projectID]
}

func (f *fakeStore) secretRefCounts(projectID, name string) (ui, file int) {
	key := projectID + "/" + name
	return f.secretRefs[key], f.secretFileRefs[key]
}

func (f *fakeStore) CreateProjectSecret(_ context.Context, actor store.SecretActor, projectID, name, value string) (store.ProjectSecret, error) {
	if !domain.ValidSecretName(name) {
		return store.ProjectSecret{}, store.ErrSecretNameInvalid
	}
	if fakeSecretValueInvalid(value) {
		return store.ProjectSecret{}, store.ErrSecretValueInvalid
	}
	if _, ok := f.projects[projectID]; !ok {
		return store.ProjectSecret{}, store.ErrNotFound
	}
	ps := f.projectSecrets(projectID)
	if _, ok := ps[name]; ok {
		return store.ProjectSecret{}, store.ErrSecretExists
	}
	if len(ps) >= 100 {
		return store.ProjectSecret{}, store.ErrSecretQuota
	}
	f.secretSeq++
	s := &fakeSecret{id: fmt.Sprintf("sec-%d", f.secretSeq), value: value, createdAt: time.Unix(1700000000, 0)}
	ps[name] = s
	if err := f.recordSecretAudit(projectID, actor, "secret.create", name); err != nil {
		delete(f.projectSecrets(projectID), name) // tx rollback
		return store.ProjectSecret{}, err
	}
	return store.ProjectSecret{ID: s.id, Name: name, CreatedAt: s.createdAt}, nil
}

func (f *fakeStore) UpdateProjectSecret(_ context.Context, actor store.SecretActor, projectID, name string, newName, newValue *string) (renamed, rotated bool, repointed int, err error) {
	ps := f.projectSecrets(projectID)
	s, ok := ps[name]
	if !ok {
		return false, false, 0, store.ErrNotFound
	}
	if newValue != nil && fakeSecretValueInvalid(*newValue) {
		return false, false, 0, store.ErrSecretValueInvalid
	}
	if newName != nil && !domain.ValidSecretName(*newName) {
		return false, false, 0, store.ErrSecretNameInvalid
	}
	if newName != nil && *newName != name {
		if _, file := f.secretRefCounts(projectID, name); file > 0 {
			return false, false, 0, store.SecretRenamedInUseError{Count: file}
		}
		if _, exists := ps[*newName]; exists {
			return false, false, 0, store.ErrSecretExists
		}
	}
	rotated = newValue != nil
	renamed = newName != nil && *newName != name
	if renamed {
		ui, _ := f.secretRefCounts(projectID, name)
		repointed = ui
	}
	if renamed || rotated {
		target := name
		if renamed {
			target = name + " → " + *newName
		}
		// Validate and append the fake audit BEFORE mutating any map/value. The real
		// store does both inside one transaction; ordering this way gives the fake
		// the same rollback outcome when the audit insert fails.
		if err := f.recordSecretAudit(projectID, actor, "secret.update",
			fmt.Sprintf("%s · renamed=%t rotated=%t repointed=%d", target, renamed, rotated, repointed)); err != nil {
			return false, false, 0, err
		}
	}
	if newValue != nil {
		s.value = *newValue
		now := time.Unix(1700000100, 0)
		s.rotatedAt = &now
	}
	if newName != nil && *newName != name {
		delete(ps, name)
		ps[*newName] = s
		if f.secretRefs != nil {
			delete(f.secretRefs, projectID+"/"+name)
			f.secretRefs[projectID+"/"+*newName] = repointed
		}
	}
	return renamed, rotated, repointed, nil
}

func (f *fakeStore) DeleteProjectSecret(_ context.Context, actor store.SecretActor, projectID, name string) error {
	ps := f.projectSecrets(projectID)
	if _, ok := ps[name]; !ok {
		return store.ErrNotFound
	}
	if ui, file := f.secretRefCounts(projectID, name); ui+file > 0 {
		return store.SecretInUseError{Count: ui + file}
	}
	if err := f.recordSecretAudit(projectID, actor, "secret.delete", name); err != nil {
		return err // real tx: audit failure rolls back the delete
	}
	delete(ps, name)
	return nil
}

func (f *fakeStore) ListProjectSecrets(_ context.Context, projectID string) ([]store.ProjectSecret, error) {
	ps := f.projectSecrets(projectID)
	names := make([]string, 0, len(ps))
	for n := range ps {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]store.ProjectSecret, 0, len(names))
	for _, n := range names {
		s := ps[n]
		ui, file := f.secretRefCounts(projectID, n)
		out = append(out, store.ProjectSecret{
			ID: s.id, Name: n, CreatedAt: s.createdAt, RotatedAt: s.rotatedAt,
			UsedByTotal: ui + file, UsedByFileManaged: file,
		})
	}
	return out, nil
}

// ── Service reliability (FR-021 phase 1) ────────────────────────────────────────────────
//
// The fake keeps just enough state to exercise the handlers: the resource, the declaration
// last written and the epoch that came with it. The store's own tests cover the transactional
// contract; these exist so the HTTP surface is not tested against a mock that agrees with
// whatever it is told.

type fakeService struct {
	svc    domain.Service
	rev    *domain.DefinitionRevision
	epoch  *domain.EvaluationEpoch
	detail store.ServiceDetail

	// FR-021 phase-5 alerting state (§16.6a). `alerting` is nil until something declares one, so
	// the fake reproduces the SCHEMA defaults rather than a zero struct: an undeclared service
	// pages for `down` only, not for unknown, confirmed over two evaluations. A zero value would
	// have been confirm_evaluations=0 — an invalid policy — and every merge assertion below would
	// then have passed for the wrong reason.
	alerting    *domain.ServiceAlertPolicy
	fileManaged bool
	// burnTargets is keyed by window name. A window with no objective is absent, because the
	// real store answers ErrNotFound for a burn write against a target nobody declared.
	burnTargets map[string]*fakeBurnTarget
	// slaTargets is the service's SLO target inventory keyed by window (FR-024 AC-0163-8), fed by
	// the fake UpsertServiceSLATarget so a PUT then GET round-trips the way the real store does.
	slaTargets map[string]domain.ServiceSLATarget
	// alertWrites / burnWrites count writes that were actually ATTEMPTED against the store, so a
	// test can assert that a refusal wrote nothing rather than only that it returned a status.
	alertWrites int
	burnWrites  int
	alertActors []store.AlertActor
}

type fakeBurnTarget struct {
	enabled bool
	rules   []domain.BurnRule
}

func (fs *fakeService) alertPolicy() domain.ServiceAlertPolicy {
	if fs.alerting == nil {
		return domain.DefaultServiceAlertPolicy()
	}
	return *fs.alerting
}

func (f *fakeStore) serviceStore() map[string]*fakeService {
	if f.services == nil {
		f.services = map[string]*fakeService{}
	}
	return f.services
}

func (f *fakeStore) ListServiceSummaries(_ context.Context, projectID string) ([]store.ServiceSummary, error) {
	out := []store.ServiceSummary{}
	for _, fs := range f.serviceStore() {
		if fs.svc.ProjectID != projectID {
			continue
		}
		v := store.ServiceSummary{Service: fs.svc, SealedThrough: fs.detail.SealedThrough}
		if fs.rev != nil {
			v.Revision = fs.rev.Revision
			v.EffectiveAt = &fs.rev.EffectiveAt
			v.ContextMembers, v.SLIMembers = len(fs.rev.Monitors), len(fs.rev.SLI)
		}
		if fs.epoch != nil {
			v.EpochSeq = fs.epoch.Seq
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service.Slug < out[j].Service.Slug })
	return out, nil
}

func (f *fakeStore) CreateService(_ context.Context, svc domain.Service) (domain.Service, error) {
	for _, fs := range f.serviceStore() {
		if fs.svc.ProjectID == svc.ProjectID && fs.svc.Slug == svc.Slug {
			// The real store maps the unique violation to ErrConflict; a fake that
			// returned a bare error would let a 500 pass for a 409.
			return domain.Service{}, store.ErrConflict
		}
	}
	// A REAL uuid shape: transport now validates service ids (the graph routes'
	// 400 contract), so a fake id like "svc-checkout" would make every handler
	// test fail at the boundary instead of exercising the handler.
	f.serviceSeq++
	svc.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.serviceSeq)
	svc.CreatedAt, svc.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	f.serviceStore()[svc.ID] = &fakeService{svc: svc}
	return svc, nil
}

func (f *fakeStore) ServiceDetail(_ context.Context, projectID, serviceID string) (store.ServiceDetail, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ServiceDetail{}, store.ErrNotFound
	}
	d := store.ServiceDetail{Service: fs.svc, Declaration: fs.rev, Epoch: fs.epoch}
	d.SealedThrough = fs.detail.SealedThrough
	d.Repairing = fs.detail.Repairing
	return d, nil
}

func (f *fakeStore) PutServiceDeclaration(
	_ context.Context, projectID, serviceID string,
	decl domain.ServiceDeclaration, expectedRevision int64, opts store.DeclarationOptions, actor store.AuditActor,
) (domain.DefinitionRevision, domain.EvaluationEpoch, error) {
	if err := fakePrincipalValid(actor); err != nil {
		return domain.DefinitionRevision{}, domain.EvaluationEpoch{}, err
	}
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return domain.DefinitionRevision{}, domain.EvaluationEpoch{}, store.ErrNotFound
	}
	inContext := map[string]bool{}
	for _, m := range decl.Monitors {
		inContext[m] = true
	}
	for _, m := range decl.SLI {
		if !inContext[m] {
			return domain.DefinitionRevision{}, domain.EvaluationEpoch{}, store.ErrSLINotInContext
		}
	}
	var current int64
	if fs.rev != nil {
		current = fs.rev.Revision
	}
	if current != expectedRevision {
		return domain.DefinitionRevision{}, domain.EvaluationEpoch{}, store.ErrRevisionConflict
	}
	now := time.Now().UTC()
	rev := domain.DefinitionRevision{
		ID: "rev", ServiceID: serviceID, ProjectID: projectID, Revision: current + 1,
		CreatedAt: now, EffectiveAt: domain.CeilToBucket(now), State: domain.RevisionEffective,
		Monitors: decl.Monitors, SLI: decl.SLI, Policies: decl.Policies, CreatedBy: opts.CreatedBy,
	}
	// Every revision gets a matching epoch, unconditionally — the fake mirrors that, so a
	// handler test cannot pass against a store that forgot it.
	epoch := domain.EvaluationEpoch{
		ID: "epoch", ServiceID: serviceID, ProjectID: projectID, Seq: rev.Revision,
		RevisionID: rev.ID, CreatedAt: now, EffectiveAt: rev.EffectiveAt,
		State: domain.RevisionEffective, SnapshotHash: "hash",
	}
	fs.rev, fs.epoch = &rev, &epoch
	return rev, epoch, nil
}

func (f *fakeStore) DeleteService(_ context.Context, projectID, serviceID string, actor store.AuditActor) error {
	if err := fakePrincipalValid(actor); err != nil {
		return err
	}
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ErrNotFound
	}
	if f.deleteServiceErr != nil {
		return f.deleteServiceErr
	}
	delete(f.serviceStore(), serviceID)
	return nil
}

// Phase-2 reporting fakes (iter-0141): canned payloads, tenant-checked like the real store —
// a nonexistent or foreign service is ErrNotFound, never an empty 200 shape.
type fakeReporting struct {
	report     domain.ServiceWindowReport
	health     domain.ServiceHealthNow
	series     []domain.ReliabilitySeriesPoint
	lastWindow string
	lastFrom   time.Time
	lastTo     time.Time
	lastStep   time.Duration
	slaWindow  string
	slaObj     float64
}

func (f *fakeStore) reporting() *fakeReporting {
	if f.rep == nil {
		f.rep = &fakeReporting{}
	}
	return f.rep
}

func (f *fakeStore) serviceOwned(projectID, serviceID string) bool {
	fs, ok := f.serviceStore()[serviceID]
	return ok && fs.svc.ProjectID == projectID
}

func (f *fakeStore) ServiceReliabilityReport(_ context.Context, projectID, serviceID string, window sla.Window) (domain.ServiceWindowReport, error) {
	if !f.serviceOwned(projectID, serviceID) {
		return domain.ServiceWindowReport{}, store.ErrNotFound
	}
	f.reporting().lastWindow = window.Name
	rep := f.reporting().report
	rep.ServiceID, rep.Window = serviceID, window.Name
	return rep, nil
}

func (f *fakeStore) ServiceHealthNow(_ context.Context, projectID, serviceID string) (domain.ServiceHealthNow, error) {
	if !f.serviceOwned(projectID, serviceID) {
		return domain.ServiceHealthNow{}, store.ErrNotFound
	}
	return f.reporting().health, nil
}

func (f *fakeStore) ServiceReliabilitySeries(_ context.Context, projectID, serviceID string, from, to time.Time, step time.Duration) ([]domain.ReliabilitySeriesPoint, error) {
	if !f.serviceOwned(projectID, serviceID) {
		return nil, store.ErrNotFound
	}
	r := f.reporting()
	r.lastFrom, r.lastTo, r.lastStep = from, to, step
	return r.series, nil
}

func (f *fakeStore) UpsertServiceSLATarget(_ context.Context, projectID, serviceID, window string, objective float64) error {
	if !f.serviceOwned(projectID, serviceID) {
		return store.ErrNotFound
	}
	r := f.reporting()
	r.slaWindow, r.slaObj = window, objective
	fs := f.serviceStore()[serviceID]
	if fs.slaTargets == nil {
		fs.slaTargets = map[string]domain.ServiceSLATarget{}
	}
	fs.slaTargets[window] = domain.ServiceSLATarget{Window: window, Objective: objective, UpdatedAt: time.Now().UTC()}
	return nil
}

// ListServiceSLATargets mirrors the real store's ORDER (sla.StandardWindows) but deliberately NOT
// its non-nil guarantee: a service with no targets yields a nil slice here, so the handler's own
// "never null" normalization is what the detail tests prove, not the fake's courtesy.
func (f *fakeStore) ListServiceSLATargets(_ context.Context, projectID, serviceID string) ([]domain.ServiceSLATarget, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return nil, store.ErrNotFound
	}
	var out []domain.ServiceSLATarget
	for _, w := range sla.StandardWindows {
		if t, ok := fs.slaTargets[w.Name]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// ── FR-021 phase 5 fakes: the alerting-ownership write surface (§16.6a) ─────
//
// These mirror the real store's REFUSALS, in its order, so the HTTP tests are not run against a
// mock that agrees with whatever it is told: a foreign or unknown id is ErrNotFound before
// anything else is looked at, a file-managed service is ErrServiceManagedByFile, and the ONE
// domain validator decides what is storable. `UpdateServiceAlertPolicy` returns the CANONICAL
// policy it stored, which is what lets the handler echo the stored value rather than the request.

func (f *fakeStore) ServiceAlertPolicy(_ context.Context, projectID, serviceID string) (domain.ServiceAlertPolicy, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return domain.ServiceAlertPolicy{}, store.ErrNotFound
	}
	return fs.alertPolicy(), nil
}

// The fake mirrors the real read's SHAPE, not its arming logic: the HTTP layer only passes it
// through, and the agreement between a badge and the delivery gate is pinned where it lives, against
// a real database.
// delegatedMonitors lets a test say "this monitor's live alerts are covered by that service", which
// is the only thing the HTTP layer does with the answer — the arming itself is pinned against a real
// database, where it lives.
func (f *fakeStore) MonitorDelegation(
	_ context.Context, monitorID, projectID string,
) (store.MonitorDelegation, error) {
	if f.delegationErr != nil {
		return store.MonitorDelegation{}, f.delegationErr
	}
	out := store.MonitorDelegation{
		Live: store.DelegationVerdict{FailOpenReason: "no_active_owner"},
		Burn: store.DelegationVerdict{FailOpenReason: "no_active_owner"},
	}
	if owners, ok := f.delegatedMonitors[monitorID]; ok {
		out.Live = store.DelegationVerdict{Owners: owners}
	}
	_ = projectID
	return out, nil
}

func (f *fakeStore) ServiceAlertingState(
	_ context.Context, projectID, serviceID string,
) (store.ServiceAlertingState, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ServiceAlertingState{}, store.ErrNotFound
	}
	p := fs.alertPolicy()
	live := store.ServiceSignalState{Armed: p.OwnsPaging}
	if !p.OwnsPaging {
		live.Reason = store.AlertReasonNotOwned
	}
	return store.ServiceAlertingState{Live: live, Burn: live}, nil
}

func (f *fakeStore) UpdateServiceAlertPolicy(
	_ context.Context, projectID, serviceID string, patch store.ServiceAlertPolicyPatch,
	actor store.AuditActor,
) (domain.ServiceAlertPolicy, error) {
	if err := fakePrincipalValid(actor); err != nil {
		return domain.ServiceAlertPolicy{}, err
	}
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return domain.ServiceAlertPolicy{}, store.ErrNotFound
	}
	if fs.fileManaged {
		return domain.ServiceAlertPolicy{}, store.ErrServiceManagedByFile
	}
	// The MERGE is the store's, and the fake mirrors that: it merges onto what it holds, so an
	// HTTP test asserting "an omitted field is unchanged" is asserting the real contract rather
	// than the handler's own arithmetic.
	next := patch.Merged(fs.alertPolicy()).Canonical()
	if err := next.Validate(); err != nil {
		return domain.ServiceAlertPolicy{}, err
	}
	fs.alertWrites++
	fs.alertActors = append(fs.alertActors, store.AlertActor{ActorUserID: actor.ActorUserID, ViaToken: actor.ViaToken})
	fs.alerting = &next
	return next, nil
}

func (f *fakeStore) SetServiceBurnAlerting(
	_ context.Context, projectID, serviceID, window string, enabled bool,
	rules []domain.BurnRule, actor store.AlertActor,
) error {
	if err := domain.ValidateBurnRules(rules); err != nil {
		return err
	}
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ErrNotFound
	}
	if fs.fileManaged {
		return store.ErrServiceManagedByFile
	}
	t, ok := fs.burnTargets[window]
	if !ok {
		// No objective for this window: the real store reaches sla_targets THROUGH the service and
		// answers ErrNotFound, because enabling burn alerting on an undeclared objective would page
		// against a number that does not exist.
		return store.ErrNotFound
	}
	fs.burnWrites++
	fs.alertActors = append(fs.alertActors, actor)
	t.enabled = enabled
	t.rules = make([]domain.BurnRule, 0, len(rules))
	for _, r := range rules {
		// The latch is server-owned: the store zeroes `firing` on the way in, so the fake does too.
		r.Firing = false
		t.rules = append(t.rules, r)
	}
	sort.Slice(t.rules, func(i, j int) bool { return t.rules[i].Key() < t.rules[j].Key() })
	return nil
}

// SetServiceEscalationPolicy mirrors the store's answers in the order the store gives them: tenancy
// first (one answer for wrong tenant and unknown id), then file ownership, then the no-op, then the
// policy's own tenancy. A fake that checked them in a different order would let a handler test pass
// against a sequence the real store never produces.
func (f *fakeStore) SetServiceEscalationPolicy(
	_ context.Context, projectID, serviceID, policyID string, actor store.AlertActor,
) (string, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return "", store.ErrNotFound
	}
	if fs.fileManaged {
		return "", store.ErrServiceManagedByFile
	}
	if fs.svc.EscalationPolicyID == policyID {
		return policyID, nil // not a write, and no actor recorded
	}
	if policyID != "" && f.foreignPolicies[policyID] {
		return "", store.ErrOwnerNotInProject
	}
	fs.svc.EscalationPolicyID = policyID
	f.escalationPolicyWrites++
	fs.alertActors = append(fs.alertActors, actor)
	return policyID, nil
}

// ── FR-021 phase 3 fakes: the impact graph + correlation reads ──────────────

func (f *fakeStore) graphStore() map[string]*fakeGraph {
	if f.graphs == nil {
		f.graphs = map[string]*fakeGraph{}
	}
	return f.graphs
}

type fakeGraph struct {
	generation int64
	parents    []string
}

func (f *fakeStore) GetServiceDependencies(_ context.Context, projectID, serviceID string) (store.ServiceGraphView, error) {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ServiceGraphView{}, store.ErrNotFound
	}
	g := f.graphStore()[serviceID]
	v := store.ServiceGraphView{}
	if g != nil {
		v.GraphGeneration = g.generation
		for _, p := range g.parents {
			if ps, ok := f.serviceStore()[p]; ok {
				v.DependsOn = append(v.DependsOn, store.ServiceEdge{ID: p, Slug: ps.svc.Slug, Name: ps.svc.Name})
			}
		}
	}
	for id, og := range f.graphStore() {
		if id == serviceID {
			continue
		}
		for _, p := range og.parents {
			if p == serviceID {
				if cs, ok := f.serviceStore()[id]; ok {
					v.DependedOnBy = append(v.DependedOnBy, store.ServiceEdge{ID: id, Slug: cs.svc.Slug, Name: cs.svc.Name})
				}
			}
		}
	}
	return v, nil
}

func (f *fakeStore) ReplaceServiceDependencies(_ context.Context, projectID, serviceID string, parents []string, expectedGeneration int64, actor store.GraphActor) (store.ServiceGraphView, error) {
	f.graphActors = append(f.graphActors, actor)
	if f.graphErr != nil {
		return store.ServiceGraphView{}, f.graphErr
	}
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ServiceGraphView{}, store.ErrNotFound
	}
	g := f.graphStore()[serviceID]
	if g == nil {
		g = &fakeGraph{}
		f.graphStore()[serviceID] = g
	}
	if g.generation != expectedGeneration {
		return store.ServiceGraphView{}, store.ErrServiceGraphStale
	}
	for _, p := range parents {
		ps, ok := f.serviceStore()[p]
		if !ok || ps.svc.ProjectID != projectID || p == serviceID {
			return store.ServiceGraphView{}, store.ErrServiceGraphForeign
		}
	}
	g.parents = append([]string(nil), parents...)
	g.generation++
	return f.GetServiceDependencies(context.Background(), projectID, serviceID)
}

// CreateServiceWithDependencies models the ATOMIC store contract: the fake
// validates the edges BEFORE the service exists, so a caller that ever commits
// the service first would fail this fake too. (The real transactional proof is
// the real-PG regression in the store package.)
func (f *fakeStore) CreateServiceWithDependencies(ctx context.Context, svc domain.Service, parents []string, actor store.GraphActor) (domain.Service, error) {
	if f.graphErr != nil {
		return domain.Service{}, f.graphErr
	}
	for _, p := range parents {
		ps, ok := f.serviceStore()[p]
		if !ok || ps.svc.ProjectID != svc.ProjectID {
			return domain.Service{}, store.ErrServiceGraphForeign
		}
	}
	out, err := f.CreateService(ctx, svc)
	if err != nil {
		return domain.Service{}, err
	}
	if _, err := f.ReplaceServiceDependencies(ctx, svc.ProjectID, out.ID, parents, 0, actor); err != nil {
		delete(f.serviceStore(), out.ID)
		return domain.Service{}, err
	}
	return out, nil
}

func (f *fakeStore) ServiceNeighbourHealth(_ context.Context, projectID string, ids []string) (map[string]domain.ServiceHealthNow, error) {
	f.neighbourHealthCalls++
	if f.neighbourHealthErr != nil {
		return nil, f.neighbourHealthErr
	}
	out := map[string]domain.ServiceHealthNow{}
	for _, id := range ids {
		if h, ok := f.neighbourHealth[id]; ok {
			out[id] = h
		}
	}
	return out, nil
}

// IncidentMemberSnapshot mirrors the store's three-way answer: an error, a present
// snapshot (possibly empty), or no snapshot at all. Presence is KEY EXISTENCE, not a
// non-empty slice, because "this service had no members" and "this incident has no
// snapshot" are different facts (FR-022 invariant 13).
func (f *fakeStore) IncidentMemberSnapshot(_ context.Context, incidentID string) ([]domain.IncidentMember, bool, error) {
	if f.memberSnapshotErr != nil {
		return nil, false, f.memberSnapshotErr
	}
	ms, ok := f.memberSnapshots[incidentID]
	return ms, ok, nil
}

func (f *fakeStore) ListIncidentImpacts(_ context.Context, projectID, incidentID string) ([]domain.ServiceImpactLink, error) {
	if f.impactsErr != nil {
		return nil, f.impactsErr
	}
	inc, ok := f.incidents[incidentID]
	if !ok || inc.ProjectID != projectID {
		return nil, nil // tenant-scoped: a foreign scope reads nothing
	}
	return f.impacts[incidentID], nil
}

func (f *fakeStore) IncidentImpactBasis(_ context.Context, projectID, incidentID string) (*domain.ImpactBasis, error) {
	inc, ok := f.incidents[incidentID]
	if !ok || inc.ProjectID != projectID {
		return nil, store.ErrNotFound
	}
	if f.impactBasisErr != nil {
		return nil, f.impactBasisErr
	}
	return f.impactBases[incidentID], nil
}

// ── FR-024: the reliability gate ─────────────────────────────────────────────────────────────

// fakeGate is the gate half of fakeStore. It is SCRIPTED, not modelled: every method records that
// it was called and what it was handed, enforces the one contract the HTTP layer relies on the
// store for (a service outside the project is store.ErrNotFound — D15), runs the ONE pure domain
// validator the real PutGatePolicy runs (so a duplicate or missing clause is refused by name
// through the same function), and otherwise returns what the test programmed. DecideGate can be
// made to BLOCK — signal `started`, wait on `release` — so the §5a in-flight bounds can be
// exercised with real concurrency and no sleeps.
type fakeGate struct {
	mu    sync.Mutex
	calls []string

	policy      *domain.GatePolicy
	policyErr   error
	putRevision int64
	putErr      error
	deleteErr   error
	createID    string
	createErr   error
	revokeErr   error
	active      *store.GateOverrideRecord
	activeErr   error
	overrides   map[string]store.GateOverrideRecord
	history     []store.GateOverrideRecord
	decision    domain.GateDecision
	decideErr   error
	// hold is how many of the NEXT DecideGate calls block: each sends on started, then waits on
	// release. Calls beyond hold proceed at once, so a test can hold n decisions and still send
	// an (n+1)th that is admitted.
	hold             int
	started          chan struct{}
	release          chan struct{}
	decisions        map[string]domain.GateDecision
	decisionProjects map[string]string
	listItems        []domain.GateDecisionSummary
	listNext         *store.GateCursor
	listErr          error

	actors             []store.GateActor
	lastDoc            *domain.GatePolicyDocument
	lastExpected       *int64
	lastDeleteExpected int64
	budgets            []time.Duration
	lastCreate         struct {
		policyRevision int64
		reason         string
		expiresAt      time.Time
	}
	lastRevokeID string
	lastList     struct {
		from, to  time.Time
		serviceID *string
		states    []domain.GateState
		cursor    *store.GateCursor
		limit     int
	}
}

func (f *fakeStore) gateState() *fakeGate {
	if f.gate == nil {
		f.gate = &fakeGate{}
	}
	return f.gate
}

func (g *fakeGate) record(call string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
}

// gateCalls is every gate store method the handlers reached, in order.
func (f *fakeStore) gateCalls() []string {
	g := f.gateState()
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

// gateService is the tenant check every service-scoped gate read and write shares.
func (f *fakeStore) gateService(projectID, serviceID string) error {
	fs, ok := f.serviceStore()[serviceID]
	if !ok || fs.svc.ProjectID != projectID {
		return store.ErrNotFound
	}
	return nil
}

func (f *fakeStore) GetGatePolicy(_ context.Context, projectID, serviceID string) (domain.GatePolicy, error) {
	g := f.gateState()
	g.record("GetGatePolicy")
	if err := f.gateService(projectID, serviceID); err != nil {
		return domain.GatePolicy{}, err
	}
	if g.policyErr != nil {
		return domain.GatePolicy{}, g.policyErr
	}
	if g.policy == nil {
		return domain.GatePolicy{}, store.ErrGatePolicyNotConfigured
	}
	return *g.policy, nil
}

func (f *fakeStore) PutGatePolicy(_ context.Context, projectID, serviceID string, expected *int64, doc domain.GatePolicyDocument, actor store.GateActor) (int64, bool, error) {
	g := f.gateState()
	g.record("PutGatePolicy")
	if err := f.gateService(projectID, serviceID); err != nil {
		return 0, false, err
	}
	// The real store validates the document first, through the domain (D11, D14).
	if _, err := domain.ValidateGatePolicyV1(doc); err != nil {
		return 0, false, err
	}
	g.mu.Lock()
	g.lastDoc, g.lastExpected = &doc, expected
	g.actors = append(g.actors, actor)
	g.mu.Unlock()
	if g.putErr != nil {
		return 0, false, g.putErr
	}
	return g.putRevision, true, nil
}

func (f *fakeStore) DeleteGatePolicy(_ context.Context, projectID, serviceID string, expected int64, actor store.GateActor) error {
	g := f.gateState()
	g.record("DeleteGatePolicy")
	if err := f.gateService(projectID, serviceID); err != nil {
		return err
	}
	g.mu.Lock()
	g.lastDeleteExpected = expected
	g.actors = append(g.actors, actor)
	g.mu.Unlock()
	return g.deleteErr
}

func (f *fakeStore) CreateGateOverride(_ context.Context, projectID, serviceID string, policyRevision int64, reason string, expiresAt time.Time, actor store.GateActor) (string, error) {
	g := f.gateState()
	g.record("CreateGateOverride")
	if err := f.gateService(projectID, serviceID); err != nil {
		return "", err
	}
	g.mu.Lock()
	g.lastCreate.policyRevision, g.lastCreate.reason, g.lastCreate.expiresAt = policyRevision, reason, expiresAt
	g.actors = append(g.actors, actor)
	g.mu.Unlock()
	if g.createErr != nil {
		return "", g.createErr
	}
	return g.createID, nil
}

func (f *fakeStore) RevokeGateOverride(_ context.Context, projectID, serviceID, overrideID string, actor store.GateActor) error {
	g := f.gateState()
	g.record("RevokeGateOverride")
	if err := f.gateService(projectID, serviceID); err != nil {
		return err
	}
	g.mu.Lock()
	g.lastRevokeID = overrideID
	g.actors = append(g.actors, actor)
	g.mu.Unlock()
	if g.revokeErr != nil {
		return g.revokeErr
	}
	if _, ok := g.overrides[overrideID]; !ok {
		return store.ErrNotFound
	}
	return nil
}

func (f *fakeStore) ActiveGateOverride(_ context.Context, projectID, serviceID string) (store.GateOverrideRecord, error) {
	g := f.gateState()
	g.record("ActiveGateOverride")
	if err := f.gateService(projectID, serviceID); err != nil {
		return store.GateOverrideRecord{}, err
	}
	if g.activeErr != nil {
		return store.GateOverrideRecord{}, g.activeErr
	}
	if g.active == nil {
		return store.GateOverrideRecord{}, store.ErrGateOverrideNone
	}
	return *g.active, nil
}

func (f *fakeStore) GetGateOverride(_ context.Context, projectID, serviceID, overrideID string) (store.GateOverrideRecord, error) {
	g := f.gateState()
	g.record("GetGateOverride")
	if err := f.gateService(projectID, serviceID); err != nil {
		return store.GateOverrideRecord{}, err
	}
	rec, ok := g.overrides[overrideID]
	if !ok {
		return store.GateOverrideRecord{}, store.ErrNotFound
	}
	return rec, nil
}

func (f *fakeStore) ListGateOverrides(_ context.Context, projectID, serviceID string) ([]store.GateOverrideRecord, error) {
	g := f.gateState()
	g.record("ListGateOverrides")
	if err := f.gateService(projectID, serviceID); err != nil {
		return nil, err
	}
	return append([]store.GateOverrideRecord{}, g.history...), nil
}

func (f *fakeStore) DecideGate(ctx context.Context, projectID, serviceID string, budget time.Duration) (domain.GateDecision, error) {
	g := f.gateState()
	g.record("DecideGate")
	g.mu.Lock()
	g.budgets = append(g.budgets, budget)
	block := g.hold > 0
	if block {
		g.hold--
	}
	started, release := g.started, g.release
	g.mu.Unlock()
	if err := f.gateService(projectID, serviceID); err != nil {
		return domain.GateDecision{}, err
	}
	if block {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return domain.GateDecision{}, ctx.Err()
		}
	}
	if g.decideErr != nil {
		return domain.GateDecision{}, g.decideErr
	}
	return g.decision, nil
}

func (f *fakeStore) GetGateDecision(_ context.Context, projectID, decisionID string) (domain.GateDecision, error) {
	g := f.gateState()
	g.record("GetGateDecision")
	dec, ok := g.decisions[decisionID]
	if !ok {
		return domain.GateDecision{}, store.ErrNotFound
	}
	// The real read is bound by the row's PERSISTED project_id and by nothing about the
	// service (D10): a planted row belongs to decisionProjects[id], or to the caller when unset.
	if owner, ok := g.decisionProjects[decisionID]; ok && owner != projectID {
		return domain.GateDecision{}, store.ErrNotFound
	}
	return dec, nil
}

func (f *fakeStore) ListGateDecisions(_ context.Context, projectID string, from, to time.Time, serviceID *string, states []domain.GateState, cursor *store.GateCursor, limit int) ([]domain.GateDecisionSummary, *store.GateCursor, error) {
	g := f.gateState()
	g.record("ListGateDecisions")
	g.mu.Lock()
	g.lastList.from, g.lastList.to, g.lastList.serviceID, g.lastList.states, g.lastList.cursor, g.lastList.limit = from, to, serviceID, states, cursor, limit
	g.mu.Unlock()
	if g.listErr != nil {
		return nil, nil, g.listErr
	}
	return g.listItems, g.listNext, nil
}

// ── FR-025: change intelligence ──────────────────────────────────────────────────────────────

// fakeChange is the change half of fakeStore. SCRIPTED, as fakeGate is: every method records
// that it was called and what it was handed, enforces the two tenant contracts the HTTP layer
// relies on the store for (a service outside the project and an incident outside the project
// are store.ErrNotFound), and otherwise returns what the test programmed. RecordChangePhase
// and ListChangeGroups can be made to BLOCK — signal `started`, wait on `release` — so the §5a
// in-flight bounds can be exercised with real concurrency and no sleeps. A record with no
// programmed row answers a row BUILT FROM THE INPUT, so a test can read what reached the store
// straight off the response.
type fakeChange struct {
	mu    sync.Mutex
	calls []string

	inputs    []store.RecordChangeInput
	row       domain.ChangePhaseRow
	replayed  bool
	recordErr error
	// hold is how many of the NEXT record/list calls block on release (each sends on started).
	hold    int
	started chan struct{}
	release chan struct{}

	groups   []domain.ChangeGroup
	next     *store.ChangeCursor
	listErr  error
	lastList struct {
		from, to time.Time
		kinds    []domain.ChangeKind
		source   *string
		cursor   *store.ChangeCursor
		limit    int
	}

	comparison  domain.ChangeComparison
	compareErr  error
	lastCompare struct {
		source, externalID string
		horizon            time.Duration
	}

	incidentLinks map[string][]domain.IncidentChangeLink // incident id → links
	incidentErr   error
}

func (f *fakeStore) changeState() *fakeChange {
	if f.change == nil {
		f.change = &fakeChange{}
	}
	return f.change
}

func (c *fakeChange) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

// changeCalls is every change store method the handlers reached, in order.
func (f *fakeStore) changeCalls() []string {
	c := f.changeState()
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// changeInputs is every RecordChangeInput the handler handed the store, in order.
func (f *fakeStore) changeInputs() []store.RecordChangeInput {
	c := f.changeState()
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]store.RecordChangeInput(nil), c.inputs...)
}

// blockIfHeld implements the scripted hold: the caller sends on started and waits on release.
func (c *fakeChange) blockIfHeld(ctx context.Context) error {
	c.mu.Lock()
	block := c.hold > 0
	if block {
		c.hold--
	}
	started, release := c.started, c.release
	c.mu.Unlock()
	if !block {
		return nil
	}
	started <- struct{}{}
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeStore) RecordChangePhase(ctx context.Context, in store.RecordChangeInput) (domain.ChangePhaseRow, bool, error) {
	c := f.changeState()
	c.record("RecordChangePhase")
	c.mu.Lock()
	c.inputs = append(c.inputs, in)
	c.mu.Unlock()
	if err := f.gateService(in.ProjectID, in.ServiceID); err != nil {
		return domain.ChangePhaseRow{}, false, err
	}
	if err := c.blockIfHeld(ctx); err != nil {
		return domain.ChangePhaseRow{}, false, err
	}
	if c.recordErr != nil {
		return domain.ChangePhaseRow{}, false, c.recordErr
	}
	if c.row.ID != "" {
		return c.row, c.replayed, nil
	}
	row := domain.ChangePhaseRow{
		ID: "019906c0-aaaa-7abc-8def-0123456789ab", ProjectID: in.ProjectID, ServiceID: in.ServiceID,
		Source: in.Source, ExternalID: in.ExternalID, Kind: in.Kind, Phase: in.Phase, Ref: in.Ref, URL: in.URL,
		OccurredAt: in.OccurredAt.UTC().Truncate(time.Microsecond), DecisionID: in.DecisionID,
		ActorLabel: in.Actor.Label, ViaToken: in.Actor.ViaToken, RecordedAt: gateT0,
	}
	if in.Actor.ActorUserID != "" {
		id := in.Actor.ActorUserID
		row.ActorUserID = &id
	}
	return row, c.replayed, nil
}

func (f *fakeStore) ListChangeGroups(ctx context.Context, projectID, serviceID string, from, to time.Time, kinds []domain.ChangeKind, source *string, cursor *store.ChangeCursor, limit int) ([]domain.ChangeGroup, *store.ChangeCursor, error) {
	c := f.changeState()
	c.record("ListChangeGroups")
	c.mu.Lock()
	c.lastList.from, c.lastList.to, c.lastList.kinds, c.lastList.source, c.lastList.cursor, c.lastList.limit = from, to, kinds, source, cursor, limit
	c.mu.Unlock()
	if err := f.gateService(projectID, serviceID); err != nil {
		return nil, nil, err
	}
	if err := c.blockIfHeld(ctx); err != nil {
		return nil, nil, err
	}
	if c.listErr != nil {
		return nil, nil, c.listErr
	}
	return c.groups, c.next, nil
}

func (f *fakeStore) ServiceReliabilityCompare(_ context.Context, projectID, serviceID, source, externalID string, horizon time.Duration) (domain.ChangeComparison, error) {
	c := f.changeState()
	c.record("ServiceReliabilityCompare")
	c.mu.Lock()
	c.lastCompare.source, c.lastCompare.externalID, c.lastCompare.horizon = source, externalID, horizon
	c.mu.Unlock()
	if err := f.gateService(projectID, serviceID); err != nil {
		return domain.ChangeComparison{}, err
	}
	if c.compareErr != nil {
		return domain.ChangeComparison{}, c.compareErr
	}
	return c.comparison, nil
}

func (f *fakeStore) ListIncidentChanges(_ context.Context, projectID, incidentID string) ([]domain.IncidentChangeLink, error) {
	c := f.changeState()
	c.record("ListIncidentChanges")
	inc, ok := f.incidents[incidentID]
	if !ok || inc.ProjectID != projectID {
		return nil, store.ErrNotFound
	}
	if c.incidentErr != nil {
		return nil, c.incidentErr
	}
	links := c.incidentLinks[incidentID]
	if links == nil {
		links = []domain.IncidentChangeLink{}
	}
	return links, nil
}
