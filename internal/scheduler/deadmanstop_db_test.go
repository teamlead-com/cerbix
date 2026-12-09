package scheduler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 2 (defect 14): the dead-man's DOWN commits the monitor's transition, and the
// automatic incident is opened after that commit, by the reconciler. A process that stops between
// the two must not lose the incident: the next leader's passes open it.

type deadmanWorld struct {
	ctx     context.Context
	st      *store.Store
	pool    *pgxpool.Pool
	project string
	admin   store.AuditActor
	monitor domain.Monitor
}

// newDeadmanWorld is a database with one push monitor that opens its incident automatically, a
// failure enough to call it down, and no ping for an hour: the dead-man finds it stale.
func newDeadmanWorld(t *testing.T) deadmanWorld {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the scheduler integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	dsn := probeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateLocalUser(ctx, "admin@example.com", "Admin", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	w := deadmanWorld{ctx: ctx, st: st, pool: pool, project: proj.ID,
		admin: store.AuditActor{ActorUserID: admin.ID, Label: "admin@example.com"}}
	w.monitor = w.pushMonitor(t, "nightly-job")
	return w
}

// pushMonitor creates a push monitor that opens its incident automatically, calls itself down at
// the first failure, and has not been pinged for an hour.
func (w deadmanWorld) pushMonitor(t *testing.T, name string) domain.Monitor {
	t.Helper()
	mon, err := w.st.CreateMonitorWithLinksByPrincipal(w.ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: w.project, Name: name,
		Type: domain.MonitorPush, IntervalSeconds: 60, FailureThreshold: 1, Enabled: true}, store.MonitorLinks{}, w.admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET auto_incident = true, created_at = now() - interval '1 hour'
		 WHERE id = $1`, mon.ID); err != nil {
		t.Fatal(err)
	}
	return mon
}

// down commits the dead-man's DOWN of m exactly as checkStalePush does, and then stops: the
// reconciler that would open the incident never runs.
func (w deadmanWorld) down(t *testing.T, m domain.Monitor) store.ResultOutcome {
	t.Helper()
	o, err := w.st.RecordDeadmanResult(w.ctx, m.ID, m.ExecutionRevision, time.Now().Add(-m.Interval()))
	if err != nil {
		t.Fatal(err)
	}
	if !o.Applied || o.Cur != domain.StatusDown || o.Prev == domain.StatusDown {
		t.Fatalf("the dead-man's DOWN: %+v; want an applied transition into down", o)
	}
	return o
}

func (w deadmanWorld) downWithoutReconcile(t *testing.T) { w.down(t, w.monitor) }

// reconciled runs the live reconciler on o, as checkStalePush does when no stop comes between.
func (w deadmanWorld) reconciled(m domain.Monitor, up bool, o store.ResultOutcome) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingest.NewReconciler(w.st, nil, nil, logger).ReconcileOutcome(w.ctx,
		domain.Heartbeat{MonitorID: m.ID, Up: up, Ts: time.Now()}, o)
}

// sentinel is a second monitor whose DOWN lost its reconcile an hour ago: once its incident is open,
// the next leader's repair pass has run past every debt older than its bound.
func (w deadmanWorld) sentinel(t *testing.T) domain.Monitor {
	t.Helper()
	m := w.pushMonitor(t, "sentinel")
	w.down(t, m)
	if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET incident_due_at = now() - interval '1 hour' WHERE id = $1`,
		m.ID); err != nil {
		t.Fatal(err)
	}
	return m
}

// deadmanDowns counts the monitor's dead-man heartbeats: more than one shows the next leader ran its
// dead-man pass.
func (w deadmanWorld) deadmanDowns(t *testing.T) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM heartbeats WHERE monitor_id = $1 AND NOT up`,
		w.monitor.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// openIncidentOf is m's open automatic incident, or ok=false.
func (w deadmanWorld) openIncidentOf(t *testing.T, m domain.Monitor) (domain.Incident, bool) {
	t.Helper()
	inc, err := w.st.FindOpenAutoIncidentByMonitor(w.ctx, m.ID)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Incident{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return inc, true
}

func (w deadmanWorld) openIncident(t *testing.T) (domain.Incident, bool) {
	return w.openIncidentOf(t, w.monitor)
}

// incidentsOf is every incident of m: how many, and how many are open.
func (w deadmanWorld) incidentsOf(t *testing.T, m domain.Monitor) (all, open int) {
	t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*), count(*) FILTER (WHERE status <> 'resolved')
		  FROM incidents WHERE monitor_id = $1`, m.ID).Scan(&all, &open); err != nil {
		t.Fatal(err)
	}
	return all, open
}

// owes is m's owed reconcile, nil for none.
func (w deadmanWorld) owes(t *testing.T, m domain.Monitor) *int64 {
	t.Helper()
	var seq *int64
	if err := w.pool.QueryRow(w.ctx, `SELECT incident_due_seq FROM monitors WHERE id = $1`, m.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return seq
}

// resolveByHand resolves m's open automatic incident as a person does.
func (w deadmanWorld) resolveByHand(t *testing.T, m domain.Monitor) {
	t.Helper()
	inc, ok := w.openIncidentOf(t, m)
	if !ok {
		t.Fatal("no open incident to resolve")
	}
	if _, err := w.st.AddIncidentUpdateByPrincipal(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: "fixed by hand", Author: "admin@example.com"}, w.admin); err != nil {
		t.Fatal(err)
	}
}

// nextLeader runs a new scheduler leader — the process that comes up after the stop — with the
// reconciler the product wires, its clock an hour ahead of the real one (leaderAhead: shift), until
// until() holds or the leader has run for a minute. It reports whether until() held.
func (w deadmanWorld) nextLeader(t *testing.T, until func() bool) bool {
	return w.leaderAhead(t, time.Hour, until)
}

func (w deadmanWorld) leaderAhead(t *testing.T, shift time.Duration, until func() bool) bool {
	t.Helper()
	logs := &bytes.Buffer{}
	var mu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: &mu, buf: logs}, nil))
	s := New(NewStoreAdapter(w.st), dispatch.NewInProc(64), logger).
		WithReconciler(ingest.NewReconciler(w.st, nil, nil, logger))
	s.leaderKey = fenceTestKey()
	s.tick = 50 * time.Millisecond
	s.now = func() time.Time { return time.Now().Add(shift) }
	runCtx, stop := context.WithCancel(w.ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	defer func() { stop(); <-done }()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if until() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return until()
}

// A stop between the commit of the dead-man's DOWN and the reconciler: the next leader opens the
// monitor's automatic incident, one.
func TestADeadmanDownWhoseReconcileAStopCutOffStillOpensItsIncident(t *testing.T) {
	w := newDeadmanWorld(t)
	w.downWithoutReconcile(t)
	if _, ok := w.openIncident(t); ok {
		t.Fatal("an incident is open before any reconciler ran")
	}
	// The repair opens the incident and then settles the debt, two steps: wait for both. Waiting for the
	// incident alone stopped the leader between them under load, and the debt a stop leaves there is
	// settled by a later pass (TestACoveredDownIsSettledNotOpenedAgain), not by this one (iter-0232).
	if !w.nextLeader(t, func() bool { _, ok := w.openIncident(t); return ok && w.owes(t, w.monitor) == nil }) {
		if _, ok := w.openIncident(t); ok {
			t.Fatal("the next leader opened the incident but never settled the DOWN's debt")
		}
		t.Fatalf("the dead-man's DOWN committed before a stop: the next leader's passes (%d dead-man DOWNs written) "+
			"opened no automatic incident", w.deadmanDowns(t))
	}
	if all, open := w.incidentsOf(t, w.monitor); all != 1 || open != 1 {
		t.Fatalf("%d incidents (%d open) after the next leader's passes; want one, open", all, open)
	}
	if seq := w.owes(t, w.monitor); seq != nil {
		t.Fatalf("the repaired DOWN still owes reconcile %d", *seq)
	}
}

// The other direction, through the push door: a stop between the commit of a push UP and the
// reconciler leaves the incident open; the next leader resolves it.
func TestAPushUpWhoseReconcileAStopCutOffStillResolvesItsIncident(t *testing.T) {
	w := newDeadmanWorld(t)
	w.reconciled(w.monitor, false, w.down(t, w.monitor))
	if _, ok := w.openIncident(t); !ok {
		t.Fatal("the live reconciler opened no incident")
	}
	now := time.Now()
	o, err := w.st.RecordPushResult(w.ctx, w.monitor.ID, true, "ok", now, now)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Applied || o.Cur != domain.StatusUp {
		t.Fatalf("the push UP: %+v", o)
	}
	if !w.nextLeader(t, func() bool { _, ok := w.openIncident(t); return !ok }) {
		t.Fatal("the push UP committed before a stop: the next leader's passes left the automatic incident open")
	}
	if all, open := w.incidentsOf(t, w.monitor); all != 1 || open != 0 {
		t.Fatalf("%d incidents (%d open); want the one, resolved", all, open)
	}
}

// Without a stop nothing is repaired: the live reconciler settled its DOWN, a person resolved the
// incident while the monitor stays down, and the next leader opens no second one.
func TestAReconciledDownIsNotOpenedAgainAfterAPersonResolvesIt(t *testing.T) {
	w := newDeadmanWorld(t)
	w.reconciled(w.monitor, false, w.down(t, w.monitor))
	if seq := w.owes(t, w.monitor); seq != nil {
		t.Fatalf("the live reconciler left reconcile %d owed", *seq)
	}
	w.resolveByHand(t, w.monitor)
	sentinel := w.sentinel(t)
	if !w.nextLeader(t, func() bool { _, ok := w.openIncidentOf(t, sentinel); return ok }) {
		t.Fatal("the next leader never repaired the sentinel")
	}
	if all, open := w.incidentsOf(t, w.monitor); all != 1 || open != 0 {
		t.Fatalf("%d incidents (%d open); want the one a person resolved, and no other", all, open)
	}
}

// A DOWN whose incident was opened but whose debt was not settled (a stop right after the opening)
// is covered: a person resolved the incident, and the repair opens no second one; it only settles.
func TestACoveredDownIsSettledNotOpenedAgain(t *testing.T) {
	w := newDeadmanWorld(t)
	w.reconciled(w.monitor, false, w.down(t, w.monitor))
	if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET incident_due_seq = state_sequence,
		       incident_due_at = now() - interval '1 hour' WHERE id = $1`, w.monitor.ID); err != nil {
		t.Fatal(err)
	}
	w.resolveByHand(t, w.monitor)
	if !w.nextLeader(t, func() bool { return w.owes(t, w.monitor) == nil }) {
		t.Fatal("the next leader never settled the covered DOWN")
	}
	if all, open := w.incidentsOf(t, w.monitor); all != 1 || open != 0 {
		t.Fatalf("%d incidents (%d open); want the one a person resolved, and no other", all, open)
	}
}

// The repair waits for the live reconciler: a debt younger than the grace is left to it.
func TestTheRepairLeavesAFreshDebtToTheLiveReconciler(t *testing.T) {
	w := newDeadmanWorld(t)
	w.downWithoutReconcile(t)
	sentinel := w.sentinel(t)
	if !w.leaderAhead(t, 0, func() bool { _, ok := w.openIncidentOf(t, sentinel); return ok }) {
		t.Fatal("the leader never repaired the sentinel")
	}
	if all, _ := w.incidentsOf(t, w.monitor); all != 0 {
		t.Fatalf("the repair opened %d incidents for a DOWN younger than its grace", all)
	}
	if w.owes(t, w.monitor) == nil {
		t.Fatal("the fresh debt was settled by the repair")
	}
}
