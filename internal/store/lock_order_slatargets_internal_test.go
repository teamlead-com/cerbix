package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 6, item 8 (P2-2) and its follow-up 1: the paths that lock more than one row of
// `sla_targets` take them in ascending id order (lock_order.go, "Rows of sla_targets"): the monitors'
// burn evaluation (EvaluateBurnAlerts) every burn-enabled monitor target, the services' burn evaluation
// (evaluateServiceBurnAlertsOn, through lockAlertConfigRowsTx) its slice's services and then their
// targets, a monitor's deletion its monitor's targets, and a deletion of a project or an organization
// every target its cascade reaches — the last two through their tenant, which the burn evaluations
// take first.
//
// Follow-up 1: a deletion's cascade takes the targets of a monitor in the order of its own scan — by
// window name, or by the heap — not by id. Against a burn evaluation that held the lower of a
// monitor's two targets and waited for a third, the deletion held the higher and waited for the
// lower: 40P01. The world below lays the monitor's two targets so that both orders of the cascade's
// scan meet the higher one first.

// slaLockWorld: organization A's project holds the monitor m with targets T1 (window 30d) and T2
// (window 24h), and an owning service with a burn target of its own; organization B's project holds a
// monitor with target X. T1 < X < T2 by id, written T2, X, T1 — so the heap, and the window index,
// put T2 before T1.
type slaLockWorld struct {
	st             *Store
	orgA, projectA string
	projectB       string
	monitor        string
	actor          AuditActor
	targets        [3]string // T1, X, T2, ascending
	svc, svcTgt    string
}

// newSLALockWorld builds world n.
func newSLALockWorld(t *testing.T, st *Store, ctx context.Context, n int) *slaLockWorld {
	t.Helper()
	w := &slaLockWorld{st: st}
	t.Cleanup(func() { w.done(t, context.Background()) })
	var projects [2]string
	for i, tag := range []string{"a", "b"} {
		org, err := st.CreateOrganization(ctx, fmt.Sprintf("ls-%d-%s", n, tag), "SLA lock order")
		if err != nil {
			t.Fatal(err)
		}
		proj, err := st.CreateProject(ctx, org.ID, "ls-p", "SLA lock order project")
		if err != nil {
			t.Fatal(err)
		}
		projects[i] = proj.ID
		if i == 0 {
			w.orgA = org.ID
		}
	}
	w.projectA, w.projectB = projects[0], projects[1]
	email := fmt.Sprintf("sla-lock-%d@example.com", n)
	user := phoneUser(t, st, ctx, email)
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: user, OrgID: w.orgA, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w.actor = AuditActor{ActorUserID: user, Label: email}
	m := newLockOrderMonitor(t, st, ctx, w.projectA, "burn-m")
	other := newLockOrderMonitor(t, st, ctx, w.projectB, "burn-x")
	w.monitor = m.ID
	var ids []string
	for i := 0; i < 3; i++ {
		var id string
		if err := st.pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	copy(w.targets[:], ids)
	for _, tg := range []struct{ id, monitor, window string }{
		{w.targets[2], m.ID, "24h"}, {w.targets[1], other.ID, "30d"}, {w.targets[0], m.ID, "30d"},
	} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO sla_targets (id, monitor_id, window_name, objective, burn_alert_enabled, burn_rules)
			VALUES ($1, $2, $3, 99.9, true, '[{"long_window_seconds":3600,"short_window_seconds":300,"threshold":14,"severity":"page"}]')`,
			tg.id, tg.monitor, tg.window); err != nil {
			t.Fatal(err)
		}
	}
	member := newLockOrderMonitor(t, st, ctx, w.projectA, "svc-member")
	svc, err := st.CreateService(ctx, domain.Service{ProjectID: w.projectA, Slug: "svc", Name: "svc"})
	if err != nil {
		t.Fatal(err)
	}
	w.svc = svc.ID
	if _, _, err := st.PutServiceDeclaration(ctx, w.projectA, svc.ID, domain.ServiceDeclaration{
		Monitors: []string{member.ID}, SLI: []string{member.ID}}, 0, DeclarationOptions{CreatedBy: "sla lock order"}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE services SET owns_paging = true WHERE id = $1`, svc.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `INSERT INTO sla_targets (service_id, window_name, objective, burn_alert_enabled, burn_rules)
		VALUES ($1, '30d', 99.9, true, '[{"long_window_seconds":3600,"short_window_seconds":300,"threshold":14,"severity":"page"}]')
		RETURNING id`, svc.ID).Scan(&w.svcTgt); err != nil {
		t.Fatal(err)
	}
	return w
}

// done turns the world's burn alerting off, so no pass of a later pair reaches its targets.
func (w *slaLockWorld) done(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := w.st.pool.Exec(ctx, `UPDATE sla_targets SET burn_alert_enabled = false
		 WHERE monitor_id IN (SELECT id FROM monitors WHERE project_id = ANY($1::uuid[]))
		    OR service_id IN (SELECT id FROM services WHERE project_id = ANY($1::uuid[]))`,
		[]string{w.projectA, w.projectB}); err != nil {
		t.Fatal(err)
	}
}

func holdSLATarget(id string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM sla_targets WHERE id = $1 FOR UPDATE`, id}
}

// The monitors' burn evaluation takes its targets in ascending id order: queued at the middle one (X), it
// holds the lowest and not the highest — which, in the heap, it met first.
func TestBurnEvaluationLocksItsTargetsInIdOrder(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	w := newSLALockWorld(t, st, ctx, 0)
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var pid, one int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRow(ctx, `SELECT 1 FROM sla_targets WHERE id = $1 FOR UPDATE`, w.targets[1]).Scan(&one); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, _, err := st.EvaluateBurnAlerts(ctx); done <- err }()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
		t.Fatalf("the burn evaluation never queued at the middle target (%v)", err)
	}
	probe := func(id string) error {
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT 1 FROM sla_targets WHERE id = $1 FOR UPDATE NOWAIT`, id)
		return err
	}
	low, high := probe(w.targets[0]), probe(w.targets[2])
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the burn evaluation answered %v", err)
	}
	if low == nil {
		t.Errorf("queued at the middle target, the burn evaluation does not hold the lowest: it does not lock in id order")
	}
	if high != nil {
		t.Errorf("queued at the middle target, the burn evaluation holds the highest (%v): it locked a higher target before a lower one", high)
	}
}

type slaLockPath struct {
	name    string
	run     func(ctx context.Context, w *slaLockWorld) (string, error)
	pause   func(w *slaLockWorld) lockOrderHold
	refused func(err error) bool
}

var slaLockPaths = []slaLockPath{
	// The monitors' burn evaluation: T1, X, T2; paused at X.
	{"monitor burn", func(ctx context.Context, w *slaLockWorld) (string, error) {
		fired, resolved, err := w.st.EvaluateBurnAlerts(ctx)
		return fmt.Sprintf("%d fired, %d resolved", fired, resolved), err
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.targets[1]) }, nil},
	// The services' burn evaluation: the service, then its target; paused at the target. Under its
	// REPEATABLE READ snapshot a lock that waited for a committed change is 40001 (serviceburneval.go).
	{"service burn", func(ctx context.Context, w *slaLockWorld) (string, error) {
		got, err := w.st.evaluateServiceBurnAlertsOn(ctx, w.st.pool, evalCadence)
		return fmt.Sprintf("%d targets, %d holds", got.Targets, got.Holds), err
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.svcTgt) }, isSerializationFailure},
	// The monitor's deletion: m's targets T1 and T2; paused at T2. One attempt, not the retrying door.
	{"monitor delete", func(ctx context.Context, w *slaLockWorld) (string, error) {
		return noNote(w.st.deleteMonitorByPrincipalOnce(ctx, w.monitor, w.actor))
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.targets[2]) }, isNotFound},
	// The service's deletion: its target; paused there.
	{"service delete", func(ctx context.Context, w *slaLockWorld) (string, error) {
		return noNote(w.st.deleteServiceOnce(ctx, w.projectA, w.svc, w.actor))
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.svcTgt) }, isNotFound},
	// Project A's deletion and organization A's: every target of A; paused at T2.
	{"project delete", func(ctx context.Context, w *slaLockWorld) (string, error) {
		return noNote(w.st.deleteProjectOnce(ctx, w.orgA, w.projectA, fixtureActor))
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.targets[2]) }, isNotFound},
	{"org delete", func(ctx context.Context, w *slaLockWorld) (string, error) {
		return noNote(w.st.deleteOrganizationOnce(ctx, w.orgA, fixtureActor))
	}, func(w *slaLockWorld) lockOrderHold { return holdSLATarget(w.targets[2]) }, isNotFound},
}

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

func TestSLATargetWritersDoNotDeadlockWithEachOther(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	attempts := countAttempts(t, st)
	grid := newPairGrid()
	n := 0
	for _, first := range slaLockPaths {
		for _, second := range slaLockPaths {
			first, second := first, second
			n++
			n := n
			t.Run(first.name+" first, "+second.name+" second", func(t *testing.T) {
				ctx := raceCtx(t)
				w := newSLALockWorld(t, st, ctx, n)
				var fnote, snote string
				ferr, serr := forcePairRace(t, st, ctx, first.pause(w),
					func(ctx context.Context) (err error) { fnote, err = first.run(ctx, w); return err },
					func(ctx context.Context) (err error) { snote, err = second.run(ctx, w); return err })
				grid.put(first.name, second.name, pairAnswer(ferr, fnote), pairAnswer(serr, snote))
				for _, a := range []struct {
					p   slaLockPath
					err error
				}{{first, ferr}, {second, serr}} {
					if a.err == nil || (a.p.refused != nil && !isDeadlock(a.err) && a.p.refused(a.err)) {
						continue
					}
					assertPathAnswer(t, a.p.name, nil, a.err)
				}
			})
		}
	}
	names := make([]string, 0, len(slaLockPaths))
	for _, p := range slaLockPaths {
		names = append(names, p.name)
	}
	grid.log(t, names, fmt.Sprintf("highest attempt of a retrying door: %d", attempts.Load()))
	assertNoDeadlockRetry(t, attempts)
}
