package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 6, item 8 (P2-2): every path that locks more than one row of `incidents` takes them
// in one pass in ascending id order (lock_order.go, "Rows of incidents"). Each pair of those paths, and
// each path against itself, runs here in both orders over one world, forced into the interleaving that
// closes a cycle under a different order, exactly as the monitors' matrix does
// (TestMonitorRowWritersDoNotDeadlockWithEachOther): a holder takes the first path's pause row, the
// first path queues behind it, the second path starts, the holder lets go.
//
// The world: services app and db, app depending on db; app declares the monitor mA, db the monitor mB,
// each as its SLI; both services own their paging and escalate. Four open incidents, S < X < M < T by
// id: S is db's service incident and T app's, both at degraded with their members down and one
// evaluation behind them, so the next evaluation raises both; M is mA's monitor incident, which
// escalates; X is mB's monitor incident, which does not. CorrelateIncident(M) locks M, S and X (S and
// X witness db upstream) and links them to app and db; an escalation pass locks S, M and T; the live
// evaluation locks app and db, then S and T to raise them.
//
// Before the order was one, the escalation pass locked the monitors' incidents in one statement and
// the services' in a second, each in the plan's order: it held M while it waited for S, and the
// correlation, which takes S before M, closed a cycle with it. The evaluation took its incidents in
// the order of its slice (the service evaluated longest ago first, app here): it held T while it
// waited for S, and the escalation pass held S while it waited for T. And the correlation locked its
// incidents before the services its links name (their foreign key's FOR KEY SHARE at the insert),
// while the evaluation holds the services FOR UPDATE before their incidents.

type incidentLockWorld struct {
	st                 *Store
	project            string
	s, x, m, tt        string // S < X < M < T
	serviceA, serviceB string
}

type incidentLockPath struct {
	name    string
	run     func(ctx context.Context, w *incidentLockWorld) (string, error)
	pause   func(w *incidentLockWorld) lockOrderHold
	refused func(err error) bool // the path's typed refusals; nil: none
}

func holdIncident(id string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM incidents WHERE id = $1 FOR UPDATE`, id}
}

var incidentLockPaths = []incidentLockPath{
	// The correlation of M: S, X and M FOR UPDATE; paused at X, between the two it holds and waits for.
	{"correlate", func(ctx context.Context, w *incidentLockWorld) (string, error) {
		links, _, err := w.st.CorrelateIncident(ctx, w.m)
		return fmt.Sprintf("%d links", len(links)), err
	}, func(w *incidentLockWorld) lockOrderHold { return holdIncident(w.x) }, nil},
	// An escalation pass: S, M and T FOR UPDATE; paused at M.
	{"escalate", func(ctx context.Context, w *incidentLockWorld) (string, error) {
		pass, err := w.st.AdvanceEscalations(ctx)
		return fmt.Sprintf("%d monitor steps, %d service steps", pass.MonitorSteps, pass.ServiceSteps), err
	}, func(w *incidentLockWorld) lockOrderHold { return holdIncident(w.m) }, nil},
	// The live evaluation: app and db FOR UPDATE, then S and T to raise them; paused at T. Under its
	// REPEATABLE READ snapshot a lock that waited for a committed change of the row is 40001, which
	// fails the pass and is evaluated again on the leader's next tick (servicealerteval.go).
	{"evaluate", func(ctx context.Context, w *incidentLockWorld) (string, error) {
		got, err := w.st.evaluateServiceAlertsOn(ctx, w.st.pool, evalCadence)
		return fmt.Sprintf("%d raised", got.IncidentsRaised), err
	}, func(w *incidentLockWorld) lockOrderHold { return holdIncident(w.tt) }, isSerializationFailure},
}

// newIncidentLockWorld builds world n in an organization of its own.
func newIncidentLockWorld(t *testing.T, st *Store, ctx context.Context, n int) *incidentLockWorld {
	t.Helper()
	org, err := st.CreateOrganization(ctx, fmt.Sprintf("li-%d", n), "Incident lock order")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "li-p", "Incident lock order project")
	if err != nil {
		t.Fatal(err)
	}
	w := &incidentLockWorld{st: st, project: proj.ID}
	// Registered before anything can fail, so a world that fails half-built leaves nothing a later
	// pass reaches.
	t.Cleanup(func() { w.done(t, context.Background()) })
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mon := map[string]string{}
	svc := map[string]string{}
	for _, name := range []string{"app", "db"} {
		m := newLockOrderMonitor(t, st, ctx, proj.ID, name)
		mon[name] = m.ID
		s, err := st.CreateService(ctx, domain.Service{ProjectID: proj.ID, Slug: name, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		svc[name] = s.ID
		if _, _, err := st.PutServiceDeclaration(ctx, proj.ID, s.ID, domain.ServiceDeclaration{
			Monitors: []string{m.ID}, SLI: []string{m.ID}}, 0, DeclarationOptions{CreatedBy: "incident lock order"}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		// The declaration and its epoch govern now (as armedService does), so the evaluation reads them.
		exec(`UPDATE service_definition_revisions SET effective_at = now() - interval '1 hour' WHERE service_id = $1`, s.ID)
		exec(`UPDATE service_evaluation_epochs SET effective_at = now() - interval '1 hour' WHERE service_id = $1`, s.ID)
		exec(`UPDATE services SET owns_paging = true, escalation_policy_id = $2 WHERE id = $1`, s.ID, policy.ID)
		// The member is down.
		exec(`INSERT INTO heartbeats (monitor_id, ts, up, latency_ms, code) VALUES ($1, now(), false, 10, 500)`, m.ID)
	}
	w.serviceA, w.serviceB = svc["app"], svc["db"]
	if _, err := st.ReplaceServiceDependencies(ctx, proj.ID, svc["app"], []string{svc["db"]}, 0, GraphActor{Label: "t"}); err != nil {
		t.Fatal(err)
	}
	// mA escalates: down, with the policy.
	exec(`UPDATE monitors SET escalation_policy_id = $2, status = 'down', consecutive_successes = 0 WHERE id = $1`, mon["app"], policy.ID)
	openMonitor := func(name string) string {
		inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: proj.ID, MonitorID: mon[name],
			Title: name + " is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, name+" failed", "auto")
		if err != nil {
			t.Fatal(err)
		}
		return inc.ID
	}
	openService := func(name string) string {
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
		inc, created, err := st.OpenServiceIncidentTx(ctx, tx, svc[name], proj.ID, name+" degraded",
			domain.ServiceAlertDegraded, domain.DefaultImpactMapping(), 2, nil)
		if err != nil || !created {
			t.Fatalf("open %s's incident: created=%v err=%v", name, created, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return inc.ID
	}
	// Each incident opened again until its id lies in its band: X's first digit 2 or 3, S below X,
	// M's 5 to 9, T's b to f — so S < X < M < T, each band reached in a few tries.
	reroll := func(what string, open func() string, ok func(id string) bool) string {
		for i := 0; i < 400; i++ {
			id := open()
			if ok(id) {
				return id
			}
			exec(`UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, id)
		}
		t.Fatalf("no %s in its band in 400 tries", what)
		return ""
	}
	w.x = reroll("X", func() string { return openMonitor("db") }, func(id string) bool { return id[0] == '2' || id[0] == '3' })
	w.s = reroll("S", func() string { return openService("db") }, func(id string) bool { return id < w.x })
	w.m = reroll("M", func() string { return openMonitor("app") }, func(id string) bool { return id[0] >= '5' && id[0] <= '9' })
	w.tt = reroll("T", func() string { return openService("app") }, func(id string) bool { return id[0] >= 'b' })
	// One evaluation: both services down, unconfirmed (streak 1 of 2), nothing raised.
	if got, err := st.evaluateServiceAlertsOn(ctx, st.pool, evalCadence); err != nil || got.IncidentsRaised != 0 {
		t.Fatalf("the first evaluation: %+v, %v", got, err)
	}
	// Both services fire on a fresh lease, so the escalation pass takes S and T; app was evaluated
	// longest ago, so the next evaluation's slice puts it first.
	exec(`UPDATE service_alert_state SET live_firing = true, lease_until = now() + interval '1 hour',
	        evaluated_at = evaluated_at - CASE WHEN service_id = $1 THEN interval '2 minutes' ELSE interval '1 minute' END
	  WHERE service_id IN ($1, $2)`, svc["app"], svc["db"])
	return w
}

// done resolves the world's incidents and ends its services' paging, so no pass of a later pair reaches
// them.
func (w *incidentLockWorld) done(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := w.st.pool.Exec(ctx, `UPDATE incidents SET status = 'resolved', resolved_at = now()
		 WHERE project_id = $1 AND status <> 'resolved'`, w.project); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(ctx, `UPDATE services SET owns_paging = false WHERE project_id = $1`, w.project); err != nil {
		t.Fatal(err)
	}
}

func assertIncidentPathAnswer(t *testing.T, p incidentLockPath, err error) {
	t.Helper()
	if err == nil || (p.refused != nil && !isDeadlock(err) && p.refused(err)) {
		return
	}
	assertPathAnswer(t, p.name, nil, err)
}

// The pairs run one at a time: an escalation pass and an evaluation take every escalating incident
// and every owning service of the database.
func TestIncidentRowWritersDoNotDeadlockWithEachOther(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	attempts := countAttempts(t, st)
	grid := newPairGrid()
	n := 0
	for _, first := range incidentLockPaths {
		for _, second := range incidentLockPaths {
			first, second := first, second
			n++
			n := n
			t.Run(first.name+" first, "+second.name+" second", func(t *testing.T) {
				ctx := raceCtx(t)
				w := newIncidentLockWorld(t, st, ctx, n)
				var fnote, snote string
				ferr, serr := forcePairRace(t, st, ctx, first.pause(w),
					func(ctx context.Context) (err error) { fnote, err = first.run(ctx, w); return err },
					func(ctx context.Context) (err error) { snote, err = second.run(ctx, w); return err })
				grid.put(first.name, second.name, pairAnswer(ferr, fnote), pairAnswer(serr, snote))
				assertIncidentPathAnswer(t, first, ferr)
				assertIncidentPathAnswer(t, second, serr)
			})
		}
	}
	names := make([]string, 0, len(incidentLockPaths))
	for _, p := range incidentLockPaths {
		names = append(names, p.name)
	}
	grid.log(t, names, fmt.Sprintf("highest attempt of a retrying door: %d", attempts.Load()))
	assertNoDeadlockRetry(t, attempts)
}
