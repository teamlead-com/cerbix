package store

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// iter-0220: the writers outside the phone paths take their tenant first (lock_order.go).
//
// Each case forces the one interleaving that closes the cycle, with nothing left to chance and no
// seam in the product code. A HOLDER transaction locks, FOR UPDATE, the row the writer reaches late —
// the organization for a writer whose late lock is its audit row's foreign key, the project (or the
// row named) for one whose late lock is a row the deletion's cascade reaches first. Then:
//
//  1. the deletion starts and queues behind the holder, first in that row's queue;
//  2. the writer starts, takes its early locks and queues behind the deletion for the late one
//     (fixed, it queues at its first row lock, holding nothing);
//  3. the holder lets go: the deletion takes the row and cascades into what the writer holds.
//
// Without the fix the deletion waits for the writer and the writer for the deletion, and PostgreSQL
// aborts one of them with 40P01. With it, the deletion runs to its commit and the writer goes on after
// it, finding its tenant gone or not, as it would have had it started after the deletion.

// lockOrderHold is the row a case's holder locks FOR UPDATE: one statement selecting it, and its id.
type lockOrderHold struct {
	sql string
	arg string
}

func holdOrg(orgID string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, orgID}
}

func holdProject(projectID string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, projectID}
}

// lockOrderRig is one prepared world: its tenant, the writer under test, and per deletion the row the
// holder takes (the organization for DeleteOrganization, the project for DeleteProject, unless the
// case names another).
type lockOrderRig struct {
	org, project string
	writer       func(ctx context.Context) error
	holds        map[string]lockOrderHold
}

const (
	byOrgDeletion     = "DeleteOrganization"
	byProjectDeletion = "DeleteProject"
)

type lockOrderCase struct {
	name string
	// deletions the case runs against; each gets a fresh world.
	deletions []string
	setup     func(t *testing.T, st *Store, ctx context.Context) lockOrderRig
}

// lockOrderTenant is an organization, its project, a person who belongs to it, and that person as an
// audit actor of every shape the writers take.
type lockOrderTenant struct {
	org, project, user string
	actor              AuditActor
	gate               GateActor
	alert              AlertActor
	graph              GraphActor
	secret             SecretActor
}

func newLockOrderTenant(t *testing.T, st *Store, ctx context.Context, projectID string) lockOrderTenant {
	t.Helper()
	if projectID == "" {
		org, err := st.CreateOrganization(ctx, "lo", "Lock order")
		if err != nil {
			t.Fatal(err)
		}
		proj, err := st.CreateProject(ctx, org.ID, "lo-p", "Lock order project")
		if err != nil {
			t.Fatal(err)
		}
		projectID = proj.ID
	}
	var orgID string
	if err := st.pool.QueryRow(ctx, `SELECT org_id::text FROM projects WHERE id = $1`, projectID).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	user := phoneUser(t, st, ctx, "lock-order@example.com")
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: user, OrgID: orgID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	return lockOrderTenant{org: orgID, project: projectID, user: user,
		actor:  AuditActor{ActorUserID: user, Label: "lock-order@example.com"},
		gate:   GateActor{ActorUserID: user, Label: "lock-order@example.com"},
		alert:  AlertActor{ActorUserID: user},
		graph:  GraphActor{UserID: user, Label: "lock-order@example.com"},
		secret: SecretActor{ActorUserID: user}}
}

func (lt lockOrderTenant) rig(writer func(ctx context.Context) error) lockOrderRig {
	return lockOrderRig{org: lt.org, project: lt.project, writer: writer}
}

// waitForBlockedBy polls until n backends wait, directly or through one another, on the holder's
// backend; false when the writer (done) finished first. It waits as long as the subtest's ctx lives,
// not for a wall-clock budget of its own: a slow machine (-race, two suites sharing it) must not turn
// a writer that is merely late to queue into "the interleaving was not forced". When ctx ends first,
// it answers false with ctx's error.
func waitForBlockedBy(st *Store, ctx context.Context, holderPID, n int, done <-chan error) (bool, error) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var got int
		if err := st.pool.QueryRow(ctx, `WITH RECURSIVE chain(pid) AS (
			     SELECT a.pid FROM pg_stat_activity a WHERE $1 = ANY (pg_blocking_pids(a.pid))
			     UNION
			     SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY (pg_blocking_pids(a.pid)))
			 SELECT count(*) FROM chain`, holderPID).Scan(&got); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		if got >= n {
			return true, nil
		}
		if done != nil && len(done) > 0 {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
	}
}

// forceDeletionRace runs the three steps above and returns what the writer and the deletion answered.
func forceDeletionRace(t *testing.T, st *Store, ctx context.Context, hold lockOrderHold,
	deletion, writer func(ctx context.Context) error) (writerErr, deletionErr error) {
	t.Helper()
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var pid, one int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRow(ctx, hold.sql, hold.arg).Scan(&one); err != nil {
		t.Fatalf("the holder's row (%s): %v", hold.sql, err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- deletion(ctx) }()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, deleted); err != nil || !ok {
		t.Fatalf("the deletion never queued behind the holder (%v): the interleaving was not forced", err)
	}
	wrote := make(chan error, 1)
	go func() { wrote <- writer(ctx) }()
	ok, err := waitForBlockedBy(st, ctx, pid, 2, wrote)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		_ = holder.Rollback(ctx)
		werr := <-wrote
		<-deleted
		t.Fatalf("the writer never queued behind the deletion (it answered %v): the interleaving was not forced", werr)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	return <-wrote, <-deleted
}

func runLockOrderCases(t *testing.T, cases []lockOrderCase) {
	t.Helper()
	runLockOrderCasesOn(t, func(t *testing.T) *Store {
		st, _ := serviceSchemaStore(t)
		return st
	}, cases)
}

// runLockOrderCasesOn is runLockOrderCases on the stores storeFor hands each subtest — a private
// database whose foreign keys were recreated into another trigger order, emptied between subtests.
func runLockOrderCasesOn(t *testing.T, storeFor func(t *testing.T) *Store, cases []lockOrderCase) {
	t.Helper()
	for _, c := range cases {
		for _, del := range c.deletions {
			t.Run(c.name+"/"+del, func(t *testing.T) {
				st := storeFor(t)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				r := c.setup(t, st, ctx)
				hold, ok := r.holds[del]
				if !ok {
					if del == byOrgDeletion {
						hold = holdOrg(r.org)
					} else {
						hold = holdProject(r.project)
					}
				}
				// One attempt of each deletion, not the exported retrying door: DeleteOrganization and
				// DeleteProject run a 40P01 victim again (deadlock_retry.go), which would hide a cycle
				// whenever PostgreSQL picked the deletion as its victim. These tests prove there is no
				// cycle at all. A writer that is itself a retrying door is called through its one-pass
				// body too; the attempt count below catches one that is not.
				deletion := func(ctx context.Context) error { return st.deleteOrganizationOnce(ctx, r.org, fixtureActor) }
				if del == byProjectDeletion {
					deletion = func(ctx context.Context) error { return st.deleteProjectOnce(ctx, r.org, r.project, fixtureActor) }
				}
				attempts := countAttempts(t, st)
				werr, derr := forceDeletionRace(t, st, ctx, hold, deletion, r.writer)
				assertNoDeadlockRetry(t, attempts)
				if isDeadlock(werr) || isDeadlock(derr) {
					t.Fatalf("40P01: writer %v; %s %v", werr, del, derr)
				}
				if derr != nil {
					t.Fatalf("%s: %v", del, derr)
				}
				var left int
				if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE id = $1`, r.project).Scan(&left); err != nil || left != 0 {
					t.Fatalf("the project is still there (%d): %v", left, err)
				}
				t.Logf("writer after the deletion: %v", werr)
			})
		}
	}
}

// assertNoDeadlockRetry fails a test that proves a path has no 40P01 when any retrying door
// (deadlock_retry.go) on the store ran a second time while the test raced: that retry swallowed a
// deadlock the test exists to rule out. attempts is countAttempts' counter, installed before the race.
// It is store-wide, so a retry of ANY door counts — which can only fail such a test, never pass it.
func assertNoDeadlockRetry(t *testing.T, attempts *atomic.Int32) {
	t.Helper()
	if n := attempts.Load(); n > 1 {
		t.Fatalf("a retrying door ran %d times: it was a 40P01 victim and the retry hid it", n)
	}
}

func newLockOrderMonitor(t *testing.T, st *Store, ctx context.Context, projectID, name string) domain.Monitor {
	t.Helper()
	m, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: projectID, Name: name,
		Type: domain.MonitorHTTP, Target: "https://" + name + ".example.com/", IntervalSeconds: 60,
		Region: domain.DefaultRegion, Enabled: true})
	if err != nil {
		t.Fatalf("monitor %s: %v", name, err)
	}
	return m
}

func newLockOrderIncident(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant) domain.Incident {
	t.Helper()
	inc, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{ProjectID: lt.project, Title: "lock order",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor, Source: domain.SourceManual},
		domain.ImpactBasisManual, "opened", "alice", lt.actor)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

// The incident, monitor and project writers of the API: each locks a row under the project (the
// incident, the monitor, the project) and then writes its audit row.
func TestAuditedWritersDoNotDeadlockWithDeletions(t *testing.T) {
	org := []string{byOrgDeletion}
	runLockOrderCases(t, []lockOrderCase{
		{"CreateIncidentByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{ProjectID: lt.project, Title: "x",
					Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor, Source: domain.SourceManual},
					domain.ImpactBasisManual, "opened", "alice", lt.actor)
				return err
			})
		}},
		{"AcknowledgeIncidentByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			inc := newLockOrderIncident(t, st, ctx, lt)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.AcknowledgeIncidentByPrincipal(ctx, inc.ID, "alice", lt.actor)
				return err
			})
		}},
		{"AddIncidentUpdateByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			inc := newLockOrderIncident(t, st, ctx, lt)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.AddIncidentUpdateByPrincipal(ctx, domain.IncidentUpdate{IncidentID: inc.ID,
					Status: domain.IncidentResolved, Body: "fixed", Author: "alice"}, lt.actor)
				return err
			})
		}},
		{"UpsertPostmortemByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			inc := newLockOrderIncident(t, st, ctx, lt)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.UpsertPostmortemByPrincipal(ctx, inc.ID, "what happened", "alice", lt.actor)
				return err
			})
		}},
		{"CreateMonitorWithLinksByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project,
					Name: "web", Type: domain.MonitorHTTP, Target: "https://web.example.com/", IntervalSeconds: 60,
					Region: domain.DefaultRegion, Enabled: true}, MonitorLinks{}, lt.actor)
				return err
			})
		}},
		{"UpdateMonitorByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			m.Name = "web renamed"
			return lt.rig(func(ctx context.Context) error {
				_, err := st.UpdateMonitorByPrincipal(ctx, m, lt.actor, false, nil)
				return err
			})
		}},
		{"DeleteMonitorByPrincipal", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			return lt.rig(func(ctx context.Context) error {
				return st.deleteMonitorByPrincipalOnce(ctx, m.ID, lt.actor)
			})
		}},
		{"SetProjectDefaultIncidentImpact", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.SetProjectDefaultIncidentImpact(ctx, lt.project, domain.ImpactCritical, lt.actor)
				return err
			})
		}},
	})
}

func holdMonitor(monitorID string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, monitorID}
}

// withSecrets gives the store a cipher and turns project secrets on.
func withSecrets(t *testing.T, st *Store) {
	t.Helper()
	c, err := secret.New(randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
	st.WithSecretsEnabled(true)
}

// The gate's writers lock the service (or the project) and then audit; the secrets' writers lock the
// secret, then (a rotation) the monitors that use it, then audit; a composite's lifecycle locks the
// composite (a conversion then its children and a new service) and audits.
func TestGateSecretAndCompositeWritersDoNotDeadlockWithDeletions(t *testing.T) {
	org := []string{byOrgDeletion}
	both := []string{byOrgDeletion, byProjectDeletion}
	gate := func(t *testing.T, st *Store, ctx context.Context) (gateFixture, lockOrderTenant, int64) {
		f := gateService(t, st, ctx, 2*time.Minute, minute, 0)
		lt := newLockOrderTenant(t, st, ctx, f.projectID)
		rev := gatePut(t, st, ctx, f, nil, gateDoc(nil))
		return f, lt, rev
	}
	secretTenant := func(t *testing.T, st *Store, ctx context.Context) lockOrderTenant {
		withSecrets(t, st)
		lt := newLockOrderTenant(t, st, ctx, "")
		if _, err := st.CreateProjectSecret(ctx, lt.secret, lt.project, "app-db", "s3cret"); err != nil {
			t.Fatal(err)
		}
		return lt
	}
	composite := func(t *testing.T, st *Store, ctx context.Context) (lockOrderTenant, domain.Monitor, domain.Monitor, domain.Monitor) {
		lt := newLockOrderTenant(t, st, ctx, "")
		a := newChild(t, st, ctx, lt.project, "edge-a", domain.DefaultRegion)
		b := newChild(t, st, ctx, lt.project, "edge-b", domain.DefaultRegion)
		comp := newComposite(t, st, ctx, lt.project, "Zed", "all", "", []string{a.ID, b.ID})
		return lt, a, b, comp
	}
	runLockOrderCases(t, []lockOrderCase{
		{"PutGatePolicy", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, lt, rev := gate(t, st, ctx)
			doc := gateDoc(map[domain.GateClause]domain.ClauseAssignment{domain.ClauseBudgetConsumed: domain.ClauseAssignBlock})
			return lt.rig(func(ctx context.Context) error {
				_, _, err := st.PutGatePolicy(ctx, f.projectID, f.serviceID, &rev, doc, lt.gate)
				return err
			})
		}},
		{"DeleteGatePolicy", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, lt, rev := gate(t, st, ctx)
			return lt.rig(func(ctx context.Context) error {
				return st.DeleteGatePolicy(ctx, f.projectID, f.serviceID, rev, lt.gate)
			})
		}},
		{"CreateGateOverride", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, lt, rev := gate(t, st, ctx)
			at := gateDBNow(t, st, ctx).Add(time.Hour)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateGateOverride(ctx, f.projectID, f.serviceID, rev, "hotfix 1.2.3", at, lt.gate)
				return err
			})
		}},
		{"RevokeGateOverride", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, lt, rev := gate(t, st, ctx)
			id, err := st.CreateGateOverride(ctx, f.projectID, f.serviceID, rev, "hotfix 1.2.3", gateDBNow(t, st, ctx).Add(time.Hour), lt.gate)
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				return st.RevokeGateOverride(ctx, f.projectID, f.serviceID, id, lt.gate)
			})
		}},
		{"PutProjectGatePolicy", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, _, err := st.PutProjectGatePolicy(ctx, lt.project, nil, gateDoc(nil), lt.gate)
				return err
			})
		}},
		{"DeleteProjectGatePolicy", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			rev, _, err := st.PutProjectGatePolicy(ctx, lt.project, nil, gateDoc(nil), lt.gate)
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				return st.DeleteProjectGatePolicy(ctx, lt.project, rev, lt.gate)
			})
		}},
		{"CreateProjectSecret", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := secretTenant(t, st, ctx)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateProjectSecret(ctx, lt.secret, lt.project, "other-db", "v")
				return err
			})
		}},
		// A rotation locks the secret, then every monitor that references it: DeleteProject's cascade
		// reaches the monitors before the secrets, so its variant holds the monitor.
		{"UpdateProjectSecret", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := secretTenant(t, st, ctx)
			m := createRefMonitor(t, st, ctx, lt.project, "db", "app-db", true)
			value := "rotated"
			r := lt.rig(func(ctx context.Context) error {
				_, _, _, err := st.UpdateProjectSecret(ctx, lt.secret, lt.project, "app-db", nil, &value)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdMonitor(m.ID)}
			return r
		}},
		{"DeleteProjectSecret", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := secretTenant(t, st, ctx)
			return lt.rig(func(ctx context.Context) error {
				return st.DeleteProjectSecret(ctx, lt.secret, lt.project, "app-db")
			})
		}},
		{"SetMonitorSuccessor", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt, _, _, comp := composite(t, st, ctx)
			svc, err := st.CreateService(ctx, domain.Service{ProjectID: lt.project, Slug: "edge", Name: "Edge"})
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				_, err := st.SetMonitorSuccessor(ctx, lt.project, comp.ID, svc.ID, lt.graph)
				return err
			})
		}},
		{"RetireMonitor", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt, _, _, comp := composite(t, st, ctx)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.RetireMonitor(ctx, lt.project, comp.ID, lt.graph)
				return err
			})
		}},
		{"ReactivateMonitor", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt, _, _, comp := composite(t, st, ctx)
			if _, err := st.RetireMonitor(ctx, lt.project, comp.ID, lt.graph); err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				_, err := st.ReactivateMonitor(ctx, lt.project, comp.ID, lt.graph)
				return err
			})
		}},
		// A conversion locks the composite, then its children: DeleteProject's cascade deletes the
		// project's monitors in its scan order — by heap order or by the (project, slug) index, the
		// children first either way here (older rows, slugs before the composite's) — so its variant
		// holds a child.
		{"ConvertCompositeToService", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt, a, b, comp := composite(t, st, ctx)
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.ConvertCompositeToService(ctx, lt.project, comp.ID, []string{a.ID, b.ID}, lt.graph)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdMonitor(a.ID)}
			return r
		}},
	})
}

func holdRow(table, id string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM ` + table + ` WHERE id = $1 FOR UPDATE`, id}
}

func newLockOrderPolicy(t *testing.T, st *Store, ctx context.Context, projectID, name string) domain.EscalationPolicy {
	t.Helper()
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: projectID, Type: domain.ChannelSlack,
		Name: name, Config: map[string]string{"url": "https://hooks.example/" + name}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: projectID, Name: name,
		Steps: []domain.EscalationStep{{Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newLockOrderService(t *testing.T, st *Store, ctx context.Context, projectID, slug string) domain.Service {
	t.Helper()
	svc, err := st.CreateService(ctx, domain.Service{ProjectID: projectID, Slug: slug, Name: slug})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// The service writers (alerting, escalation, graph, declaration, deletion, creation), the maintenance
// writers and the repair of a sealed bucket.
func TestServiceAndMaintenanceWritersDoNotDeadlockWithDeletions(t *testing.T) {
	org := []string{byOrgDeletion}
	proj := []string{byProjectDeletion}
	both := []string{byOrgDeletion, byProjectDeletion}
	const rawRetention = 30 * 24 * time.Hour
	runLockOrderCases(t, []lockOrderCase{
		{"UpdateServiceAlertPolicy", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := adoptedService(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			owns := true
			return lt.rig(func(ctx context.Context) error {
				_, err := st.UpdateServiceAlertPolicy(ctx, f.projectID, f.serviceID, ServiceAlertPolicyPatch{OwnsPaging: &owns}, lt.actor)
				return err
			})
		}},
		{"SetServiceBurnAlerting", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := gateService(t, st, ctx, 2*time.Minute, minute, 0)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			rules := []domain.BurnRule{{LongWindowSeconds: 3600, ShortWindowSeconds: 300, Threshold: 14, Severity: domain.BurnSeverityPage}}
			return lt.rig(func(ctx context.Context) error {
				return st.SetServiceBurnAlerting(ctx, f.projectID, f.serviceID, gateWindow, true, rules, lt.alert)
			})
		}},
		// DeleteProject deletes the escalation policies — setting NULL on the services that name the
		// old one — before the services; its variant holds the new policy.
		{"SetServiceEscalationPolicy", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			old := newLockOrderPolicy(t, st, ctx, lt.project, "old")
			next := newLockOrderPolicy(t, st, ctx, lt.project, "next")
			svc, err := st.CreateService(ctx, domain.Service{ProjectID: lt.project, Slug: "api", Name: "API", EscalationPolicyID: old.ID})
			if err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.SetServiceEscalationPolicy(ctx, lt.project, svc.ID, next.ID, lt.alert)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdRow("escalation_policies", next.ID)}
			return r
		}},
		// The service, then the parent it key-shares: DeleteProject deletes the services in its scan
		// order (the parent, an older row with an earlier slug, first); its variant holds the parent.
		{"ReplaceServiceDependencies", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			parent := newLockOrderService(t, st, ctx, lt.project, "a-parent")
			svc := newLockOrderService(t, st, ctx, lt.project, "z-child")
			var gen int64
			if err := st.pool.QueryRow(ctx, `SELECT graph_generation FROM services WHERE id = $1`, svc.ID).Scan(&gen); err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.ReplaceServiceDependencies(ctx, lt.project, svc.ID, []string{parent.ID}, gen, lt.graph)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdRow("services", parent.ID)}
			return r
		}},
		{"CreateServiceWithDependencies", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			parent := newLockOrderService(t, st, ctx, lt.project, "a-parent")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateServiceWithDependencies(ctx, domain.Service{ProjectID: lt.project, Slug: "z-child", Name: "Child"},
					[]string{parent.ID}, lt.graph)
				return err
			})
		}},
		// The owner's policy is key-shared before the insert key-shares the project.
		{"CreateService", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			owner := newLockOrderPolicy(t, st, ctx, lt.project, "owner")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateService(ctx, domain.Service{ProjectID: lt.project, Slug: "api", Name: "API", EscalationPolicyID: owner.ID})
				return err
			})
		}},
		{"DeleteService", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			svc := newLockOrderService(t, st, ctx, lt.project, "api")
			return lt.rig(func(ctx context.Context) error { return st.deleteServiceOnce(ctx, lt.project, svc.ID, lt.actor) })
		}},
		{"PutServiceDeclaration", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := seedDeclaration(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			return lt.rig(func(ctx context.Context) error {
				_, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID, domain.ServiceDeclaration{
					Monitors: []string{f.http, f.redis}, SLI: []string{f.http}}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor)
				return err
			})
		}},
		// A retroactive window: the preview's row, the audit row, then the window's insert.
		{"CreateMaintenanceWindowChecked", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, base := sealedService(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			p, err := st.PreviewMaintenanceMutation(ctx, f.projectID, f.http, base, base.Add(5*time.Minute), rawRetention, "op")
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateMaintenanceWindowChecked(ctx, domain.MaintenanceWindow{ProjectID: f.projectID, MonitorID: f.http,
					StartsAt: base, EndsAt: base.Add(5 * time.Minute), Reason: "last night"}, p.ID, rawRetention, fixtureActor)
				return err
			})
		}},
		// The window, then the generation's upsert (the project) and the audit row (the organization).
		{"ArchiveMaintenanceWindow", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			from := time.Now().UTC().Add(time.Hour)
			w, err := st.createMaintenanceWindowUnchecked(ctx, domain.MaintenanceWindow{ProjectID: lt.project,
				StartsAt: from, EndsAt: from.Add(time.Hour), Reason: "planned"})
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				return st.ArchiveMaintenanceWindow(ctx, lt.project, w.ID, fixtureActor)
			})
		}},
		// A window over unsealed time: the window, then the generation's upsert.
		{"AnnulMaintenanceWindow/unsealed", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			from := time.Now().UTC().Add(time.Hour)
			w, err := st.createMaintenanceWindowUnchecked(ctx, domain.MaintenanceWindow{ProjectID: lt.project,
				StartsAt: from, EndsAt: from.Add(time.Hour), Reason: "planned"})
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				return st.AnnulMaintenanceWindow(ctx, lt.project, w.ID, "", rawRetention, fixtureActor)
			})
		}},
		// A window over sealed time: the window, the preview, then the audit row.
		{"AnnulMaintenanceWindow/sealed", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, base := sealedService(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			w, err := st.createMaintenanceWindowUnchecked(ctx, domain.MaintenanceWindow{ProjectID: f.projectID, MonitorID: f.http,
				StartsAt: base, EndsAt: base.Add(2 * time.Minute), Reason: "planned"})
			if err != nil {
				t.Fatal(err)
			}
			p, err := st.PreviewMutationOf(ctx, f.projectID, f.http, w.ID, MutationAnnul, base, base.Add(2*time.Minute), rawRetention, "op")
			if err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				return st.AnnulMaintenanceWindow(ctx, f.projectID, w.ID, p.ID, rawRetention, fixtureActor)
			})
		}},
		// The repair of sealed buckets under a window applied after they sealed: the bucket rows, then
		// the recompute's audit row.
		{"RunRepairRange", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f, base := sealedService(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			if _, err := st.createMaintenanceWindowUnchecked(ctx, domain.MaintenanceWindow{ProjectID: f.projectID, MonitorID: f.http,
				StartsAt: base, EndsAt: base.Add(2 * time.Minute), Reason: "planned"}); err != nil {
				t.Fatal(err)
			}
			if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(2*time.Minute), ReasonMaintenance); err != nil {
				t.Fatal(err)
			}
			// The claim is setup, under its own lifecycleWriteBound: a refusal for it is run again.
			r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
			if err != nil || !ok {
				t.Fatalf("claim the repair range: %v ok=%v", err, ok)
			}
			return lt.rig(func(ctx context.Context) error { return st.RunRepairRange(ctx, r, time.Now().Add(30*time.Second)) })
		}},
	})
}

func newLockOrderPage(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant, projectScoped bool) domain.StatusPage {
	t.Helper()
	sp := domain.StatusPage{OrgID: lt.org, Slug: "lo-org", Title: "Org", Visibility: domain.VisibilityPublic}
	if projectScoped {
		sp = domain.StatusPage{OrgID: lt.org, ProjectID: lt.project, Slug: "lo-project", Title: "Project", Visibility: domain.VisibilityPublic}
	}
	page, err := st.CreateStatusPage(ctx, sp, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// Paths whose late lock is a row under the project rather than the organization: a monitor's
// dependency rows, the canary slots, a monitor's secret rows, and a status page's component writes.
func TestMonitorCanaryAndComponentWritersDoNotDeadlockWithDeletions(t *testing.T) {
	both := []string{byOrgDeletion, byProjectDeletion}
	proj := []string{byProjectDeletion}
	onMonitor := func(r lockOrderRig, monitorID string) lockOrderRig {
		r.holds = map[string]lockOrderHold{byOrgDeletion: holdMonitor(monitorID), byProjectDeletion: holdMonitor(monitorID)}
		return r
	}
	runLockOrderCases(t, []lockOrderCase{
		// The dependency write inside an update (iter-0232 round 3, P1-3): the graph's advisory lock,
		// the tenant, the monitor FOR UPDATE, then the monitor's dependency rows deleted and the parents
		// key-shared. (The standalone dependency write had no product caller and was removed in
		// iter-0232 round 5.)
		{"UpdateMonitorByPrincipal/depends_on", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			x := newLockOrderMonitor(t, st, ctx, lt.project, "db")
			y := newLockOrderMonitor(t, st, ctx, lt.project, "cache")
			if err := st.ReplaceMonitorDependenciesForTest(ctx, m.ID, lt.project, []string{x.ID}); err != nil {
				t.Fatal(err)
			}
			parents := []string{y.ID}
			return onMonitor(lt.rig(func(ctx context.Context) error {
				_, err := st.UpdateMonitorByPrincipal(ctx, m, lt.actor, false, &parents)
				return err
			}), m.ID)
		}},
		// The sweep deletes the monitor's own expired slot, then the insert key-shares the monitor.
		{"ClaimCanaryInflight", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			exec(t, st, ctx, `INSERT INTO canary_inflight (monitor_id, region, run_key, expires_at)
				VALUES ($1, $2, 'crashed-run', now() - interval '1 minute')`, m.ID, domain.DefaultRegion)
			return onMonitor(lt.rig(func(ctx context.Context) error {
				return st.ClaimCanaryInflight(ctx, m.ID, domain.DefaultRegion, "next-run", time.Minute)
			}), m.ID)
		}},
		// A canary result releases its slot, then locks the monitor.
		{"RecordScheduledResult/canary", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			if err := st.ClaimCanaryInflight(ctx, m.ID, domain.DefaultRegion, "run-1", time.Minute); err != nil {
				t.Fatal(err)
			}
			hb := domain.Heartbeat{MonitorID: m.ID, Ts: time.Now().UTC(), Up: true, ExecutionRevision: m.ExecutionRevision,
				CanaryRunKey: "run-1"}
			return onMonitor(lt.rig(func(ctx context.Context) error {
				_, err := st.recordScheduledResultOnce(ctx, hb)
				return err
			}), m.ID)
		}},
		// The secret row is key-shared, then the monitor's insert key-shares the project.
		{"CreateMonitorWithLinksByPrincipal/secret", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			withSecrets(t, st)
			lt := newLockOrderTenant(t, st, ctx, "")
			if _, err := st.CreateProjectSecret(ctx, lt.secret, lt.project, "app-db", "s3cret"); err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: "db",
					Type: domain.MonitorPostgres, Target: "db:5432", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
					Config: map[string]string{"username": "cerbix", "database": "app", "password_ref": "app-db"}}, MonitorLinks{}, lt.actor)
				return err
			})
		}},
		// The secret row is key-shared, then the monitor is locked: DeleteProject reaches the monitors
		// first, so its variant holds the monitor.
		{"UpdateMonitorByPrincipal/secret", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			withSecrets(t, st)
			lt := newLockOrderTenant(t, st, ctx, "")
			if _, err := st.CreateProjectSecret(ctx, lt.secret, lt.project, "app-db", "s3cret"); err != nil {
				t.Fatal(err)
			}
			m := createRefMonitor(t, st, ctx, lt.project, "db", "app-db", true)
			m.Config = map[string]string{"username": "cerbix", "database": "app", "password_ref": "app-db", "sslmode": "require"}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.UpdateMonitorByPrincipal(ctx, m, lt.actor, true, nil)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdMonitor(m.ID)}
			return r
		}},
		// An organization's page is locked, then the component's insert key-shares the project and
		// the monitor that the organization's deletion holds before it reaches the page.
		{"CreateComponent/org page", []string{byOrgDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			page := newLockOrderPage(t, st, ctx, lt, false)
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "Web", MonitorID: m.ID}, fixtureActor)
				return err
			})
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdProject(lt.project)}
			return r
		}},
		// A project's page is locked, then the insert key-shares the project and the monitor; the
		// project's deletion deletes its monitors before its pages.
		{"CreateComponent/project page", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			page := newLockOrderPage(t, st, ctx, lt, true)
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "Web", MonitorID: m.ID}, fixtureActor)
				return err
			})
		}},
		// The page, the component, then the audit row (the organization); bound to a monitor of the
		// page's project, the update key-shares a monitor the project's deletion deletes before the
		// page.
		{"ConfirmComponentConversion", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			page := newLockOrderPage(t, st, ctx, lt, true)
			c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "Web"}, fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			target := ComponentConversionTarget{Source: domain.ComponentSourceMonitor, MonitorID: m.ID}
			plan, err := st.PreviewComponentConversion(ctx, lt.org, c.ID, target)
			if err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.ConfirmComponentConversion(ctx, lt.org, c.ID, target, plan.Revision, plan.PageGeneration, lt.graph)
				return err
			})
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdMonitor(m.ID)}
			return r
		}},
	})
}

// Paths of the scheduler, the sign-in and the file provider: the service alert evaluations, live and
// burn (services, then an onset's incident or episode key-shares the project), a machine identity becoming human (its grants
// deleted, then one audit row per organization), and a project's first file apply (its monitors,
// then the audit row).
func TestEvaluatorSignInAndFileApplyDoNotDeadlockWithDeletions(t *testing.T) {
	both := []string{byOrgDeletion, byProjectDeletion}
	org := []string{byOrgDeletion}
	runLockOrderCases(t, []lockOrderCase{
		{"evaluateServiceAlerts/onset", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := alertingService(t, st, ctx)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			setMemberHealth(t, st, ctx, f, true)
			evalOnce(t, st, ctx)
			setMemberHealth(t, st, ctx, f, false)
			evalOnce(t, st, ctx)
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.evaluateServiceAlertsOn(ctx, st.pool, evalCadence)
				return err
			})
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdProject(lt.project), byProjectDeletion: holdProject(lt.project)}
			return r
		}},
		{"evaluateServiceBurnAlerts/onset", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := burnAlertService(t, st, ctx, oneBurnRule)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			plantBurn(t, st, ctx, f, 5, minute/60)
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.evaluateServiceBurnAlertsOn(ctx, st.pool, burnCadence)
				return err
			})
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdProject(lt.project), byProjectDeletion: holdProject(lt.project)}
			return r
		}},
		{"UpsertHumanUserByOIDCIdentity/machine flip", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			machine, err := st.UpsertMachineUserByOIDCIdentity(ctx, kindIssuer, "sub-m", "svc@clients", "svc")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateMembership(ctx, domain.Membership{UserID: machine.ID, OrgID: lt.org, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateMembership(ctx, domain.Membership{UserID: machine.ID, OrgID: lt.org, ProjectID: lt.project,
				Role: domain.RoleProjectAdmin}, fixtureActor); err != nil {
				t.Fatal(err)
			}
			return lt.rig(func(ctx context.Context) error {
				_, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, kindIssuer, "sub-m", "m@x.com", "M")
				return err
			})
		}},
		{"ApplyFileManagedBundle/first apply", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			org, err := st.CreateOrganization(ctx, "acme", "Acme")
			if err != nil {
				t.Fatal(err)
			}
			proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
			if err != nil {
				t.Fatal(err)
			}
			lt := newLockOrderTenant(t, st, ctx, proj.ID)
			dp := mustDecodeStore(t, "format: 1\norganization: acme\nproject: payments\nmonitors:\n  api:\n    name: Payments API\n"+
				"    type: http\n    target: https://payments.internal/health\n    interval: 30s\n    timeout: 5s\n")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.ApplyFileManagedBundleForTest(ctx, "platform", dp, "acme-payments.yaml", 0, 0, true)
				return err
			})
		}},
	})
}

// Deleting a person first disables their phone channels, then (deleting the user) cascades into
// their memberships; a deletion of their project or organization deletes the project's memberships
// first and its channels later. Each variant holds the person's project membership.
func TestUserDeletionDoesNotDeadlockWithDeletions(t *testing.T) {
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCases(t, []lockOrderCase{
		{"DeleteUser", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			c, err := secret.New(randKey(t))
			if err != nil {
				t.Fatal(err)
			}
			st.WithCipher(c)
			lt := newLockOrderTenant(t, st, ctx, "")
			w := phoneChannelWorld{st: st, ctx: ctx, c: c, org: lt.org, project: lt.project, admin: lt.user, actor: lt.actor}
			w.telephony(t, true, domain.TelephonyProviderTwilio)
			u := w.member(t, "leaving@example.com", domain.RoleEditor)
			w.verifiedPhone(t, u, "+15550100777")
			w.userChannel(t, domain.ChannelSMS, u)
			var membership string
			if err := st.pool.QueryRow(ctx, `SELECT id::text FROM memberships WHERE user_id = $1 AND project_id = $2`,
				u, lt.project).Scan(&membership); err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error { return st.deleteUserOnce(ctx, u, fixtureActor) })
			hold := holdRow("memberships", membership)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
	})
}

// AddOnCallOverride key-shares the schedule, then the channel, in one statement (its row marks in
// FROM order); DeleteProject deletes the project's channels before its schedules. DeleteService
// locks the service, then the status pages that keep a dormant binding to it; DeleteProject deletes
// the project's pages before its services.
func TestOnCallAndServiceDeletionDoNotDeadlockWithDeletions(t *testing.T) {
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCases(t, []lockOrderCase{
		{"AddOnCallOverride", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: lt.project, Type: domain.ChannelSlack,
				Name: "duty", Config: map[string]string{"url": "https://hooks.example/duty"}, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			sc, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{ProjectID: lt.project, Name: "primary", ShiftSeconds: 3600,
				AnchorAt: time.Date(2026, time.September, 19, 10, 0, 0, 0, time.UTC), Participants: []string{ch.ID}})
			if err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.AddOnCallOverride(ctx, domain.OnCallOverride{ScheduleID: sc.ID, ChannelID: ch.ID,
					StartsAt: time.Date(2026, time.September, 20, 10, 0, 0, 0, time.UTC),
					EndsAt:   time.Date(2026, time.September, 20, 11, 0, 0, 0, time.UTC)})
				return err
			})
			hold := holdRow("notification_channels", ch.ID)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
		{"DeleteService/dormant binding", []string{byProjectDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			svc := newLockOrderService(t, st, ctx, lt.project, "api")
			page := newLockOrderPage(t, st, ctx, lt, true)
			c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "API", ServiceID: svc.ID}, fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			target := ComponentConversionTarget{Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational}
			plan, err := st.PreviewComponentConversion(ctx, lt.org, c.ID, target)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.ConfirmComponentConversion(ctx, lt.org, c.ID, target, plan.Revision, plan.PageGeneration, lt.graph); err != nil {
				t.Fatal(err)
			}
			var dormant string
			if err := st.pool.QueryRow(ctx, `SELECT COALESCE(service_id::text, '') FROM components WHERE id = $1`, c.ID).Scan(&dormant); err != nil || dormant != svc.ID {
				t.Fatalf("the fixture's binding is not dormant (%q): %v", dormant, err)
			}
			r := lt.rig(func(ctx context.Context) error { return st.deleteServiceOnce(ctx, lt.project, svc.ID, lt.actor) })
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdRow("status_pages", page.ID)}
			return r
		}},
	})
}
