package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// iter-0232 round 7, step 8 (P1-2): every path that locks more than one row of `services` — by an
// explicit lock, by writing it, or through a foreign key's FOR KEY SHARE at an insert — takes them in
// ONE pass in ascending id order, before anything that hangs off them (lock_order.go, "Rows of
// services"). Each pair of those paths, each path against itself, and each against the deletions of a
// service, a project and an organization runs here in both orders over one world, forced into the
// interleaving that closes a cycle under another order, exactly as the monitors' matrix does
// (TestMonitorRowWritersDoNotDeadlockWithEachOther): a holder takes the first path's pause row, the
// first path queues behind it holding what it took before, the second path starts and queues or
// finishes, the holder lets go.
//
// The world: three UI services S0 < S1 < S2 by id in one project, S1 and S2 depending on S0. Each
// service's SLI holds a monitor of its own that references the secret "app-db" — the lowest such
// monitor in S2's, the highest in S0's — a monitor the edit changes, one the deletion removes, a push
// monitor, and (outside a tenant deletion's pairs) a file-managed monitor of its own: f-a in S2's,
// f-b in S1's, f-c in S0's. Each declares one more monitor as context only, with an open incident on
// each, which the correlation of S0's links to S1 and S2. All three name one escalation policy and one
// on-call rotation. Every path below touches all three services but the declaration (S2 only) and the
// service's deletion (S1 only); each is paused at S1, the declaration at S2.
//
// Round 8 (step 3, P2-3) adds what references the policy and the rotation: the push monitor names the
// policy, and the bundle declares a file-managed service f-svc (SLI f-a) whose owner names both. A
// foreign key to a policy or a rotation is checked — FOR KEY SHARE on it — when a write inserts a row
// that names one, changes the reference, or writes a row a second time in its transaction (PostgreSQL
// checks the key again on a row version its own transaction created): the push result writes its
// monitor twice, the file apply its service. Two writers join: the push result, and the attachment of
// the policy to the edit's monitor; the create names the policy and the rotation as its owner.
//
// Before the order was one, the replacement of S2's dependencies took S2 and then its parents in the
// request's order (S1, S0); the create with dependencies its parents in the request's order (S2, S1,
// S0); the rotation of the secret, the file apply and the suppression took S2 before S0 (each monitor's
// services, or the owners in slug order); and a monitor's edit and its deletion took S0, then the
// epoch counter, then S1 — the counter, a single row every epoch writer bumps, between two services;
// and the deletions of a project, an organization, an escalation policy and an on-call rotation took
// them in the order of their cascade's scan (S2, S1, S0 here for the policy and the rotation).

// svcLockWorld is one project every path acts on.
type svcLockWorld struct {
	st *Store
	lt lockOrderTenant
	s  [3]string // S0 < S1 < S2
	// refs reference the secret: refs[0] < refs[1] < refs[2]; refs[0] is S2's, refs[2] S0's.
	refs       [3]string
	edit       domain.Monitor
	doomed     string
	push       string
	anchor     string   // the open incident of S0's context monitor
	event      string   // an outbox event the suppression is recorded for
	decl       []string // S2's members without the edit's monitor
	generation int64    // S2's graph generation
	provider   string
	bundle2    *fileprovider.DesiredProject // nil: a world without the file-managed monitors
	// policy and rotation: an escalation policy and an on-call rotation all three services name, f-svc
	// names (in a world with the file-managed rows), and the policy the push monitor names.
	policy, rotation string
}

type svcLockPath struct {
	name     string
	run      func(ctx context.Context, w *svcLockWorld) (string, error)
	pause    func(w *svcLockWorld) lockOrderHold
	refusals []error
	// refused is a typed refusal that is not a sentinel (a serialization failure); nil: none.
	refused func(err error) bool
	// global: the path is a pass over the whole database (the live evaluation); its pairs run one at
	// a time, in a world whose services only they make page.
	global bool
	// tenantDeletion: the deletion of the project or of the organization, which refuses a project
	// with file-managed rows before it locks anything; its pairs run in a world without them.
	tenantDeletion bool
	// fileManaged: the path needs the world's file-managed monitors.
	fileManaged bool
	// projectRecheck: the path writes its monitor twice and so key-shares the project after the monitor,
	// a cycle with a deletion of the project or the organization that round 7 found (found 7) and no step
	// of round 8 fixes; its pairs with those two deletions are not run.
	projectRecheck bool
}

func holdService(id string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM services WHERE id = $1 FOR UPDATE`, id}
}

func pauseS1(w *svcLockWorld) lockOrderHold { return holdService(w.s[1]) }

var svcLockPaths = []svcLockPath{
	// ReplaceServiceDependencies of S2 with parents S1 and S0: S2 FOR UPDATE, S1 and S0 FOR KEY SHARE
	// (each edge's foreign key).
	{name: "replace", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		_, err := w.st.ReplaceServiceDependencies(ctx, w.lt.project, w.s[2], []string{w.s[1], w.s[0]}, w.generation, w.lt.graph)
		return noNote(err)
	}, pause: pauseS1, refusals: []error{ErrServiceGraphStale, ErrServiceGraphForeign, ErrNotFound}},
	// CreateServiceWithDependencies with parents S2, S1 and S0: each FOR KEY SHARE. Its owner is the
	// policy and the rotation (round 8): each FOR KEY SHARE, by its owner check and its insert's keys.
	{name: "create", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		_, err := w.st.CreateServiceWithDependencies(ctx, domain.Service{ProjectID: w.lt.project, Slug: "created", Name: "created",
			EscalationPolicyID: w.policy, OncallScheduleID: w.rotation},
			[]string{w.s[2], w.s[1], w.s[0]}, w.lt.graph)
		return noNote(err)
	}, pause: pauseS1, refusals: []error{ErrConflict, ErrServiceGraphForeign, ErrNotFound, ErrOwnerNotInProject}},
	// The file provider's apply of a changed bundle: f-a, f-b and f-c change, so each opens an epoch of
	// the service whose SLI names it (S2, S1, S0) — FOR KEY SHARE through the epoch's foreign key. And
	// f-svc's name and paging change, so the apply writes f-svc twice, whose owner names the policy and
	// the rotation (round 8). A policy or a rotation deleted first is a refusal of the bundle.
	{name: "file apply", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		_, err := w.st.ApplyFileManagedBundleForTest(ctx, w.provider, w.bundle2, "/bundles/ls.yaml", time.Hour, 100, true)
		return noNote(err)
	}, pause: pauseS1, fileManaged: true, refusals: []error{ErrServiceOwnerUnknown}},
	// The live evaluation: S0, S1, S2 FOR UPDATE. Under its REPEATABLE READ snapshot a lock that waited
	// for a committed change is 40001: the leader evaluates again on its next tick.
	{name: "evaluate", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		got, err := w.st.evaluateServiceAlertsOn(ctx, w.st.pool, evalCadence)
		return fmt.Sprintf("%d evaluated", got.Evaluated), err
	}, pause: pauseS1, refused: isSerializationFailure, global: true},
	// CorrelateIncident of S0's anchor: S0, S1, S2 FOR KEY SHARE (its links name them).
	{name: "correlate", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		links, _, err := w.st.CorrelateIncident(ctx, w.anchor)
		return fmt.Sprintf("%d links", len(links)), err
	}, pause: pauseS1},
	// The secret's rotation: refs FOR UPDATE, then an epoch of each one's service — S2, S1, S0.
	{name: "secret rotation", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		value := "rotated"
		_, _, _, err := w.st.UpdateProjectSecret(ctx, w.lt.secret, w.lt.project, "app-db", nil, &value)
		return noNote(err)
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// The edit of a monitor in all three SLIs: an epoch of each service.
	{name: "monitor edit", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		m := w.edit
		m.Target = "https://edited.example.com/"
		_, err := w.st.UpdateMonitorByPrincipal(ctx, m, w.lt.actor, false, nil)
		return noNote(err)
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// The deletion of a monitor in all three declarations: a system revision of each service, FOR
	// UPDATE. One attempt, not the retrying door: a retry would hide a 40P01.
	{name: "monitor delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.deleteMonitorByPrincipalOnce(ctx, w.doomed, w.lt.actor))
	}, pause: pauseS1, refusals: []error{ErrNotFound, ErrRevisionConflict}},
	// An agent's results (RecordHistoricalResults) of a monitor in all three SLIs: the ingest marks of
	// S0, S1, S2, FOR KEY SHARE. One attempt. (A push or a scheduled result takes the same pass; its
	// second write of its monitor key-shares the project after the monitor, a cycle with a deletion
	// of the project of its own — see the iteration report.)
	{name: "agent results", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		n, _, err := w.st.recordHistoricalResultsOnce(ctx, []domain.Heartbeat{{MonitorID: w.push, Ts: time.Now().Add(-30 * time.Second),
			Up: false, Msg: "down"}})
		return fmt.Sprintf("%d inserted", n), err
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// A push result of the push monitor, which names the policy (round 8): the monitor FOR UPDATE, the
	// ingest marks of S0, S1, S2 FOR KEY SHARE, then its status and its watermark — two writes of the
	// monitor, the second of which key-shares the policy (and the project) again. One attempt.
	{name: "push result", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		now := time.Now()
		out, err := w.st.recordPushResultOnce(ctx, w.push, false, "down", now, now)
		return fmt.Sprintf("applied %t", out.Applied), err
	}, pause: pauseS1, refusals: []error{ErrNotFound}, projectRecheck: true},
	// The attachment of the policy to the edit's monitor, which names none (round 8): the monitor FOR
	// UPDATE, its write — whose foreign key key-shares the policy — and an epoch of each service.
	{name: "policy attach", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		m := w.edit
		m.EscalationPolicyID = w.policy
		_, err := w.st.UpdateMonitorByPrincipal(ctx, m, w.lt.actor, false, nil)
		return noNote(err)
	}, pause: pauseS1, refusals: []error{ErrNotFound}, refused: func(err error) bool {
		var gone EscalationPolicyNotInProjectError
		return errors.As(err, &gone)
	}},
	// A suppression the three services own, in slug order — here S2, S1, S0.
	{name: "suppression", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		owners := []DelegationOwner{{ServiceID: w.s[2], Slug: "a", Name: "a"}, {ServiceID: w.s[1], Slug: "b", Name: "b"},
			{ServiceID: w.s[0], Slug: "c", Name: "c"}}
		return noNote(w.st.RecordSuppression(ctx, w.event, w.edit.ID, w.lt.project, "monitor_transition", owners))
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// A declaration of S2 without the edit's monitor: S2 FOR UPDATE, its revision, its epoch and the
	// epoch counter. One service row: the writer whose counter the others met between two services.
	{name: "declaration", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		_, _, err := w.st.PutServiceDeclaration(ctx, w.lt.project, w.s[2], domain.ServiceDeclaration{
			Monitors: w.decl, SLI: w.decl}, 1, DeclarationOptions{CreatedBy: "lock order"}, fixtureActor)
		return noNote(err)
	}, pause: func(w *svcLockWorld) lockOrderHold { return holdService(w.s[2]) },
		refusals: []error{ErrRevisionConflict, ErrNotFound}},
	// The deletion of S1. One attempt.
	{name: "service delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.deleteServiceOnce(ctx, w.lt.project, w.s[1], w.lt.actor))
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// The deletion of the escalation policy and of the on-call rotation the three services name: their
	// foreign keys' SET NULL writes S2, S1, S0 — the order of the cascade's scan here.
	{name: "policy delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.DeleteEscalationPolicy(ctx, w.policy))
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	{name: "rotation delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.DeleteOnCallSchedule(ctx, w.rotation))
	}, pause: pauseS1, refusals: []error{ErrNotFound}},
	// The deletions of the project and of the organization: every service of the project, in the order
	// of the cascade. One attempt each.
	{name: "project delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.deleteProjectOnce(ctx, w.lt.org, w.lt.project, fixtureActor))
	}, pause: pauseS1, refusals: []error{ErrNotFound}, tenantDeletion: true},
	{name: "org delete", run: func(ctx context.Context, w *svcLockWorld) (string, error) {
		return noNote(w.st.deleteOrganizationOnce(ctx, w.lt.org, fixtureActor))
	}, pause: pauseS1, refusals: []error{ErrNotFound}, tenantDeletion: true},
}

// svcLockBundle is the world's bundle: three monitors and f-svc, whose owner names the world's policy
// ("ladder") and rotation ("rota"), and from v2 on declares its paging.
func svcLockBundle(t *testing.T, org, version string) *fileprovider.DesiredProject {
	t.Helper()
	// v2 changes f-svc's paging declaration as well as its name: the apply then writes f-svc twice
	// (its row, then its alerting), and the second write checks the owner's keys again.
	alerting := ""
	if version != "v1" {
		alerting = "\n    alerting:\n      confirm_evaluations: 3"
	}
	y := fmt.Sprintf(`format: 2
organization: %[2]s
project: ls-p
monitors:
  f-a:
    name: File A
    type: http
    target: https://fa.example.com/%[1]s
    interval: 60s
  f-b:
    name: File B
    type: http
    target: https://fb.example.com/%[1]s
    interval: 60s
  f-c:
    name: File C
    type: http
    target: https://fc.example.com/%[1]s
    interval: 60s
services:
  f-svc:
    name: File service %[1]s
    owner:
      escalation_policy: ladder
      oncall_schedule: rota
    monitors: [f-a]
    sli: [f-a]%[3]s
`, version, org, alerting)
	dp, err := fileprovider.Decode([]byte(y), config.ProviderScopeConfig{Type: "instance"})
	if err != nil {
		t.Fatalf("decode the bundle: %v", err)
	}
	return dp
}

// newSvcLockWorld builds world n. file: with the file-managed monitors (a project or an organization
// with them is never deleted: each deletion refuses it before its first lock).
func newSvcLockWorld(t *testing.T, st *Store, ctx context.Context, n int, file bool) *svcLockWorld {
	t.Helper()
	org, err := st.CreateOrganization(ctx, fmt.Sprintf("ls-%d", n), "Services lock order")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "ls-p", "Services lock order project")
	if err != nil {
		t.Fatal(err)
	}
	email := fmt.Sprintf("svc-lock-%d@example.com", n)
	user := phoneUser(t, st, ctx, email)
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: user, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w := &svcLockWorld{st: st, provider: fmt.Sprintf("svc-lock-%d", n), lt: lockOrderTenant{org: org.ID, project: proj.ID, user: user,
		actor: AuditActor{ActorUserID: user, Label: email}, gate: GateActor{ActorUserID: user, Label: email},
		alert: AlertActor{ActorUserID: user}, graph: GraphActor{UserID: user, Label: email}, secret: SecretActor{ActorUserID: user}}}
	if _, err := st.CreateProjectSecret(ctx, w.lt.secret, proj.ID, "app-db", "s3cret"); err != nil {
		t.Fatal(err)
	}
	// The policy and the rotation first: the push monitor and the bundle's f-svc name them.
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelWebhook,
		Name: "ops", Config: map[string]string{"url": "https://hook.example/ops"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: proj.ID, Name: "ladder",
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
	if err != nil {
		t.Fatal(err)
	}
	rotation, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{ProjectID: proj.ID, Name: "rota", ShiftSeconds: 3600,
		AnchorAt: time.Now().UTC().Truncate(time.Hour), Participants: []string{ch.ID}})
	if err != nil {
		t.Fatal(err)
	}
	w.policy, w.rotation = policy.ID, rotation.ID
	var svcs []string
	for _, slug := range []string{"sv-x", "sv-y", "sv-z"} {
		svcs = append(svcs, newLockOrderService(t, st, ctx, proj.ID, slug).ID)
	}
	sort.Strings(svcs)
	copy(w.s[:], svcs)
	var refs []string
	for i := 0; i < 3; i++ {
		refs = append(refs, createRefMonitor(t, st, ctx, proj.ID, fmt.Sprintf("ref-%d", i), "app-db", true).ID)
	}
	sort.Strings(refs)
	copy(w.refs[:], refs)
	w.edit = newLockOrderMonitor(t, st, ctx, proj.ID, "edit")
	w.doomed = newLockOrderMonitor(t, st, ctx, proj.ID, "doomed").ID
	push, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "push",
		Type: domain.MonitorPush, IntervalSeconds: 60, FailureThreshold: 1, Enabled: true, EscalationPolicyID: w.policy})
	if err != nil {
		t.Fatal(err)
	}
	w.push = push.ID
	var files [3]string // f-c (S0's), f-b (S1's), f-a (S2's)
	if file {
		for try := 1; ; try++ {
			_, err := st.ApplyFileManagedBundleForTest(ctx, w.provider, svcLockBundle(t, org.Slug, "v1"), "/bundles/ls.yaml", time.Hour, 100, true)
			if err == nil {
				break
			}
			// The epoch counter is one row for the whole database (see newLockOrderWorld).
			if pgErrCode(err) != "55P03" || try == 5 {
				t.Fatalf("the first apply (try %d): %v", try, err)
			}
		}
		for i, uid := range []string{"f-c", "f-b", "f-a"} {
			if err := st.pool.QueryRow(ctx, `SELECT monitor_id::text FROM managed_monitors WHERE provider_id = $1 AND source_uid = $2`,
				w.provider, uid).Scan(&files[i]); err != nil {
				t.Fatal(err)
			}
		}
		w.bundle2 = svcLockBundle(t, org.Slug, "v2")
	}
	from := time.Now().UTC().Add(-2 * time.Hour)
	for i := 0; i < 3; i++ {
		contextOnly := newLockOrderMonitor(t, st, ctx, proj.ID, fmt.Sprintf("ctx-%d", i)).ID
		sli := []string{w.refs[2-i], w.edit.ID, w.doomed, w.push}
		if file {
			sli = append(sli, files[i])
		}
		members := append(append([]string(nil), sli...), contextOnly)
		if _, _, err := st.PutServiceDeclaration(ctx, proj.ID, w.s[i], domain.ServiceDeclaration{Monitors: members, SLI: sli}, 0,
			DeclarationOptions{CreatedBy: "lock order", BackfillFrom: from}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			for _, id := range members {
				if id != w.edit.ID {
					w.decl = append(w.decl, id)
				}
			}
		}
		inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: proj.ID, MonitorID: contextOnly,
			Title: "context down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "context failed", "auto")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			w.anchor = inc.ID
		}
	}
	for _, i := range []int{1, 2} {
		if _, err := st.ReplaceServiceDependencies(ctx, proj.ID, w.s[i], []string{w.s[0]}, 0, w.lt.graph); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.pool.QueryRow(ctx, `SELECT graph_generation FROM services WHERE id = $1`, w.s[2]).Scan(&w.generation); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `INSERT INTO outbox_events (topic, payload, status) VALUES ('monitor_transition', '{}', 'delivered')
		 RETURNING id::text`).Scan(&w.event); err != nil {
		t.Fatal(err)
	}
	// S2, then S1, then S0, one statement each and last: their newest row versions lie in the heap in
	// that order, the order the cascade's scan meets them in.
	for _, i := range []int{2, 1, 0} {
		if _, err := st.pool.Exec(ctx, `UPDATE services SET escalation_policy_id = $2, oncall_schedule_id = $3 WHERE id = $1`,
			w.s[i], w.policy, w.rotation); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// page makes the world's services page, for a pair with the live evaluation; unpage ends it, so no
// later pass reaches them.
func (w *svcLockWorld) page(t *testing.T, ctx context.Context, on bool) {
	t.Helper()
	if _, err := w.st.pool.Exec(ctx, `UPDATE services SET owns_paging = $2 WHERE project_id = $1`, w.lt.project, on); err != nil {
		t.Fatal(err)
	}
}

func assertSvcLockAnswer(t *testing.T, p svcLockPath, err error) {
	t.Helper()
	if _, bounded := lockBoundedPaths[p.name]; bounded && pgErrCode(err) == "55P03" {
		return // a bounded refusal whose retry svcBoundedAnswer has judged
	}
	if err != nil && p.refused != nil && !isDeadlock(err) && p.refused(err) {
		return
	}
	assertPathAnswer(t, p.name, p.refusals, err)
}

// svcBoundedAnswer is boundedAnswer (lock_order_monitors_internal_test.go) for this matrix: the file
// apply's 55P03 after its 10 s lock bound is accepted only when its retry, with the pair over, answers
// nil.
func svcBoundedAnswer(t *testing.T, ctx context.Context, w *svcLockWorld, p svcLockPath, err error, note string) string {
	t.Helper()
	answer := pairAnswer(err, note)
	if _, bounded := lockBoundedPaths[p.name]; !bounded || pgErrCode(err) != "55P03" {
		return answer
	}
	for try := 1; ; try++ {
		rnote, rerr := p.run(ctx, w)
		answer += fmt.Sprintf(" → its retry %d: %s", try, pairAnswer(rerr, rnote))
		if pgErrCode(rerr) != "55P03" || try == 3 {
			assertPathAnswer(t, p.name+"'s retry", p.refusals, rerr)
			return answer
		}
	}
}

// The pairs run four at a time, each in a project of its own; a pair with the live evaluation runs
// alone, before the others start.
func TestServiceRowWritersDoNotDeadlockWithEachOther(t *testing.T) {
	serviceSchemaStore(t) // migrated and emptied
	ctx := raceCtx(t)
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	st, err := Open(ctx, dsn+sep+fmt.Sprintf("pool_max_conns=%d", 4*lockOrderParallelPairs+poolMaxConnsFloor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	withSecrets(t, st)
	attempts := countAttempts(t, st)
	slots := make(chan struct{}, lockOrderParallelPairs)
	grid := newPairGrid()
	t.Run("pairs", func(t *testing.T) {
		n := 0
		for _, first := range svcLockPaths {
			for _, second := range svcLockPaths {
				first, second := first, second
				tenant := first.tenantDeletion || second.tenantDeletion
				if tenant && (first.fileManaged || second.fileManaged) {
					// The deletion refuses a project with file-managed rows before it locks anything, and an
					// apply that finds none yet — the project's first — names no service of the project.
					grid.put(first.name, second.name, "not run", "the two never meet")
					continue
				}
				if tenant && (first.projectRecheck || second.projectRecheck) {
					grid.put(first.name, second.name, "not run", "found 7 of round 7")
					continue
				}
				n++
				n := n
				serial := first.global || second.global
				t.Run(first.name+" first, "+second.name+" second", func(t *testing.T) {
					if !serial {
						t.Parallel()
						slots <- struct{}{}
						defer func() { <-slots }()
					}
					ctx := raceCtx(t)
					w := newSvcLockWorld(t, st, ctx, n, !tenant)
					if serial {
						w.page(t, ctx, true)
						defer w.page(t, context.Background(), false)
					}
					var fnote, snote string
					ferr, serr := forcePairRace(t, st, ctx, first.pause(w),
						func(ctx context.Context) (err error) { fnote, err = first.run(ctx, w); return err },
						func(ctx context.Context) (err error) { snote, err = second.run(ctx, w); return err })
					fans := svcBoundedAnswer(t, ctx, w, first, ferr, fnote)
					sans := svcBoundedAnswer(t, ctx, w, second, serr, snote)
					grid.put(first.name, second.name, fans, sans)
					t.Logf("%s: %s; %s: %s", first.name, fans, second.name, sans)
					assertSvcLockAnswer(t, first, ferr)
					assertSvcLockAnswer(t, second, serr)
				})
			}
		}
	})
	names := make([]string, 0, len(svcLockPaths))
	for _, p := range svcLockPaths {
		names = append(names, p.name)
	}
	grid.log(t, names, fmt.Sprintf("highest attempt of a retrying door: %d", attempts.Load()))
	assertNoDeadlockRetry(t, attempts)
}

// fileApplyServicesBundle is a bundle with one monitor and two services that declare it, alpha and
// beta; version changes their names.
func fileApplyServicesBundle(t *testing.T, org, version string) *fileprovider.DesiredProject {
	t.Helper()
	y := fmt.Sprintf(`format: 2
organization: %[2]s
project: fo-p
monitors:
  f-a:
    name: File A
    type: http
    target: https://fa.example.com/
    interval: 60s
services:
  alpha:
    name: Alpha %[1]s
    monitors: [f-a]
    sli: [f-a]
  beta:
    name: Beta %[1]s
    monitors: [f-a]
    sli: [f-a]
`, version, org)
	dp, err := fileprovider.Decode([]byte(y), config.ProviderScopeConfig{Type: "instance"})
	if err != nil {
		t.Fatalf("decode the bundle: %v", err)
	}
	return dp
}

// The file apply takes the services it declares in ascending id order, not in the order of their
// slugs: queued at the lower of two whose slugs sort the other way, it holds neither.
func TestFileApplyLocksItsServicesInIdOrder(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	var provider, org string
	var low, high string // beta < alpha by id; alpha first by slug
	for i := 0; ; i++ {
		if i == 40 {
			t.Fatal("no two services whose slugs sort against their ids in 40 tries")
		}
		o, err := st.CreateOrganization(ctx, fmt.Sprintf("fo-%d", i), "File order")
		if err != nil {
			t.Fatal(err)
		}
		proj, err := st.CreateProject(ctx, o.ID, "fo-p", "File order project")
		if err != nil {
			t.Fatal(err)
		}
		provider, org = fmt.Sprintf("file-order-%d", i), o.Slug
		if _, err := st.ApplyFileManagedBundleForTest(ctx, provider, fileApplyServicesBundle(t, org, "v1"), "/bundles/fo.yaml",
			time.Hour, 100, true); err != nil {
			t.Fatal(err)
		}
		var alpha, beta string
		if err := st.pool.QueryRow(ctx, `SELECT (SELECT id::text FROM services WHERE project_id = $1 AND slug = 'alpha'),
			        (SELECT id::text FROM services WHERE project_id = $1 AND slug = 'beta')`, proj.ID).Scan(&alpha, &beta); err != nil {
			t.Fatal(err)
		}
		if alpha > beta {
			low, high = beta, alpha
			break
		}
	}
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var pid, one int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRow(ctx, `SELECT 1 FROM services WHERE id = $1 FOR UPDATE`, low).Scan(&one); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.ApplyFileManagedBundleForTest(ctx, provider, fileApplyServicesBundle(t, org, "v2"), "/bundles/fo.yaml",
			time.Hour, 100, true)
		done <- err
	}()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
		t.Fatalf("the apply never queued at the lower service (%v)", err)
	}
	probe, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, probeErr := probe.Exec(ctx, `SELECT 1 FROM services WHERE id = $1 FOR UPDATE NOWAIT`, high)
	_ = probe.Rollback(ctx)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the apply answered %v", err)
	}
	if probeErr != nil {
		t.Errorf("queued at the lower service, the apply holds the higher (%v): it locked its services in the order of their slugs", probeErr)
	}
}
