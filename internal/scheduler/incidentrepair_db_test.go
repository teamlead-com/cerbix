package scheduler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/events"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 3 (D-0297, P1-1): a reconcile of a monitor's transition — the leader's repair of an
// owed one, or the live reconciler come late — acts on what it read of the monitor before its write.
// Whatever commits between that read and the write (the monitor recovering, falling again, a person
// resolving the incident) must not be undone by it: the open or the resolve is fenced, in its own
// transaction, by the monitor's current transition and its owed reconcile. A fenced reconcile opens
// nothing, resolves nothing and publishes nothing; it only settles its debt.
//
// Each interleaving is forced, not timed: the repair's read is the real store's, and the commits the
// test names run after that read returns and before the repair acts on it.

// eventLog records what a reconciler published to the live stream.
type eventLog struct {
	mu  sync.Mutex
	evs []events.Event
}

func (e *eventLog) Publish(ev events.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.evs = append(e.evs, ev)
}

func (e *eventLog) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.evs)
}

// staleRepairStore hands RepairDue the store's owed reconciles and then runs between: the commits
// that land after the repair's read and before its write.
type staleRepairStore struct {
	*store.Store
	between func()
}

func (s staleRepairStore) ClaimDueIncidentReconciles(ctx context.Context, before time.Time, limit int) ([]store.IncidentDue, error) {
	due, err := s.Store.ClaimDueIncidentReconciles(ctx, before, limit)
	if err == nil && s.between != nil {
		s.between()
	}
	return due, err
}

// repaired runs one repair pass over every owed reconcile, with between run after its read; it
// returns what the pass reported, what it published and what it logged.
func (w deadmanWorld) repaired(t *testing.T, between func()) (int, *eventLog, string) {
	t.Helper()
	pub := &eventLog{}
	var logs bytes.Buffer
	rc := ingest.NewReconciler(w.st, pub, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	n, err := rc.RepairDue(w.ctx, staleRepairStore{Store: w.st, between: between}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return n, pub, logs.String()
}

// push commits a push result of the monitor: up or down, at the first result (thresholds of 1).
func (w deadmanWorld) push(t *testing.T, up bool) store.ResultOutcome {
	t.Helper()
	now := time.Now()
	o, err := w.st.RecordPushResult(w.ctx, w.monitor.ID, up, "push", now, now)
	if err != nil {
		t.Fatal(err)
	}
	want := domain.StatusDown
	if up {
		want = domain.StatusUp
	}
	if !o.Applied || o.Cur != want || o.Prev == want {
		t.Fatalf("the push (up %v): %+v; want an applied transition into %s", up, o, want)
	}
	return o
}

// assertSettledOnly: the reconcile left the monitor's incidents as the test expects, published
// nothing and owes nothing.
func (w deadmanWorld) assertSettledOnly(t *testing.T, pub *eventLog, wantAll, wantOpen int, what string) {
	t.Helper()
	if all, open := w.incidentsOf(t, w.monitor); all != wantAll || open != wantOpen {
		t.Fatalf("%s: %d incidents (%d open); want %d (%d open)", what, all, open, wantAll, wantOpen)
	}
	if n := pub.count(); n != 0 {
		t.Fatalf("%s: %d live events published for a reconcile that did nothing", what, n)
	}
	if seq := w.owes(t, w.monitor); seq != nil {
		t.Fatalf("%s: the monitor still owes reconcile %d", what, *seq)
	}
}

// (a) The monitor came up between the repair's read of its DOWN and the repair's write: the repair
// opens no incident for an outage that is over.
func TestARepairOpensNothingForAMonitorThatCameUpMeanwhile(t *testing.T) {
	w := newDeadmanWorld(t)
	w.downWithoutReconcile(t)
	n, pub, _ := w.repaired(t, func() {
		w.reconciled(w.monitor, true, w.push(t, true))
	})
	w.assertSettledOnly(t, pub, 0, 0, fmt.Sprintf("the repair (%d repaired) of a DOWN the monitor recovered from before its write", n))
	if n != 0 {
		t.Fatalf("the repair reported %d repaired; want 0", n)
	}
}

// (b) The monitor fell again between the repair's read of its UP and the repair's write — and the
// live reconciler of that DOWN let the open incident cover it: the repair resolves nothing.
func TestARepairResolvesNothingForAMonitorThatFellAgain(t *testing.T) {
	w := newDeadmanWorld(t)
	w.reconciled(w.monitor, false, w.down(t, w.monitor))
	if _, ok := w.openIncident(t); !ok {
		t.Fatal("the live reconciler opened no incident")
	}
	w.push(t, true) // the UP commits; a stop takes its reconcile
	n, pub, _ := w.repaired(t, func() {
		w.reconciled(w.monitor, false, w.push(t, false))
	})
	w.assertSettledOnly(t, pub, 1, 1, fmt.Sprintf("the repair (%d repaired) of an UP the monitor fell from before its write", n))
}

// (c) A person resolved the DOWN's incident between the repair's read and its write — the live
// reconciler, late, had opened it meanwhile: the repair opens no second one.
func TestARepairDoesNotReopenAnIncidentAPersonResolvedMeanwhile(t *testing.T) {
	w := newDeadmanWorld(t)
	o := w.down(t, w.monitor)
	n, pub, _ := w.repaired(t, func() {
		w.reconciled(w.monitor, false, o)
		w.resolveByHand(t, w.monitor)
	})
	w.assertSettledOnly(t, pub, 1, 0, fmt.Sprintf("the repair (%d repaired) of a DOWN whose incident a person resolved before its write", n))
}

// (c) again, the incident opened by the system's door with the debt left standing — a binary of
// round 2 stopped between its opening and its settling: an automatic incident of the outage, resolved
// since, covers it, and the repair only settles.
func TestARepairDoesNotReopenACoveredIncidentAPersonResolvedMeanwhile(t *testing.T) {
	w := newDeadmanWorld(t)
	w.downWithoutReconcile(t)
	n, pub, _ := w.repaired(t, func() {
		// A round-2 binary opened the incident and stopped before it settled the transition's debt:
		// the product's door opens and settles in one transaction, so the debt is put back as it was.
		var dueSeq int64
		var dueAt time.Time
		if err := w.pool.QueryRow(w.ctx, `SELECT incident_due_seq, incident_due_at FROM monitors WHERE id = $1`,
			w.monitor.ID).Scan(&dueSeq, &dueAt); err != nil {
			t.Fatal(err)
		}
		if _, err := testdb.OpenAutoIncident(w.ctx, w.pool, w.st, domain.Incident{ProjectID: w.project, MonitorID: w.monitor.ID,
			Title: "nightly-job is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto},
			"Automatically opened: the monitor is failing its checks.", "system"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET incident_due_seq = $2, incident_due_at = $3 WHERE id = $1`,
			w.monitor.ID, dueSeq, dueAt); err != nil {
			t.Fatal(err)
		}
		w.resolveByHand(t, w.monitor)
	})
	w.assertSettledOnly(t, pub, 1, 0, fmt.Sprintf("the repair (%d repaired) of a covered DOWN whose incident a person resolved before its write", n))
}

// The live reconciler of a DOWN that comes after the monitor's UP has committed and been reconciled
// opens nothing and publishes nothing: the DOWN is no longer the monitor's transition.
func TestALateReconcileOfASupersededDownOpensNothing(t *testing.T) {
	w := newDeadmanWorld(t)
	down := w.down(t, w.monitor)
	w.reconciled(w.monitor, true, w.push(t, true))
	pub := &eventLog{}
	ingest.NewReconciler(w.st, pub, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
		ReconcileOutcome(w.ctx, domain.Heartbeat{MonitorID: w.monitor.ID, Ts: time.Now()}, down)
	w.assertSettledOnly(t, pub, 0, 0, "the late reconcile of a DOWN the monitor has recovered from")
}

// The live reconciler of an UP that comes after the monitor fell again (its open incident covering
// the new outage) resolves nothing and publishes nothing.
func TestALateReconcileOfASupersededUpResolvesNothing(t *testing.T) {
	w := newDeadmanWorld(t)
	w.reconciled(w.monitor, false, w.down(t, w.monitor))
	up := w.push(t, true)
	w.reconciled(w.monitor, false, w.push(t, false))
	pub := &eventLog{}
	ingest.NewReconciler(w.st, pub, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
		ReconcileOutcome(w.ctx, domain.Heartbeat{MonitorID: w.monitor.ID, Up: true, Ts: time.Now()}, up)
	w.assertSettledOnly(t, pub, 1, 1, "the late reconcile of an UP the monitor has fallen from")
}

// P2-4: owed reconciles that cannot be repaired do not stop the queue. A hundred of them, older than
// a repairable one, fail their opening on every pass; the repairable one is repaired by the second
// pass, and each failed one waits a grace period before it is tried again.
func TestUnrepairableDebtsDoNotStarveTheRepairQueue(t *testing.T) {
	w := newDeadmanWorld(t)
	// A trigger of this run's own (its name drawn at run time, its WHEN this world's project and the
	// unrepairable monitors' titles), so no other writer of incidents is refused and no other run's
	// trigger is replaced or dropped (TestNoTestCreatesAnObjectUnderAFixedName).
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	fn := pgx.Identifier{fmt.Sprintf("r3_refuse_incident_%d_%s", os.Getpid(), hex.EncodeToString(b))}.Sanitize()
	when := "NEW.project_id = '" + w.monitor.ProjectID + "' AND NEW.title LIKE 'unrepairable-%'"
	if _, err := w.pool.Exec(w.ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  RAISE EXCEPTION 'r3: this monitor''s incident cannot be opened';
		END $$;
		CREATE TRIGGER `+fn+` BEFORE INSERT ON incidents FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := w.pool.Exec(clean, `DROP TRIGGER IF EXISTS `+fn+` ON incidents; DROP FUNCTION IF EXISTS `+fn+`()`); err != nil {
			t.Errorf("drop the test trigger %s: %v", fn, err)
		}
	})

	const unrepairable = 100
	for i := 0; i < unrepairable; i++ {
		w.down(t, w.pushMonitor(t, fmt.Sprintf("unrepairable-%03d", i)))
	}
	w.downWithoutReconcile(t)
	// The unrepairable debts are the oldest, the repairable one the youngest; all are past the grace.
	if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET incident_due_at = now() - interval '2 hours'
		  + (substring(name from 14)::int * interval '1 millisecond')
		 WHERE name LIKE 'unrepairable-%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE monitors SET incident_due_at = now() - interval '1 hour' WHERE id = $1`,
		w.monitor.ID); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	rc := ingest.NewReconciler(w.st, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	before := time.Now().Add(-time.Minute)
	for pass := 1; pass <= 2; pass++ {
		if _, err := rc.RepairDue(w.ctx, w.st, before); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := w.openIncident(t); !ok {
		t.Fatalf("the repairable debt behind %d unrepairable ones was not repaired in two passes (%d failure lines)",
			unrepairable, strings.Count(logs.String(), "auto_incident_open_failed"))
	}
	if seq := w.owes(t, w.monitor); seq != nil {
		t.Fatalf("the repaired DOWN still owes reconcile %d", *seq)
	}
	// Every unrepairable debt still stands, and none of them is due again before a grace has passed.
	var owed, dueAgain int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FILTER (WHERE incident_due_seq IS NOT NULL),
		       count(*) FILTER (WHERE incident_due_seq IS NOT NULL AND incident_due_at < $1)
		  FROM monitors WHERE name LIKE 'unrepairable-%'`, before).Scan(&owed, &dueAgain); err != nil {
		t.Fatal(err)
	}
	if owed != unrepairable || dueAgain != 0 {
		t.Fatalf("after the passes %d unrepairable debts stand, %d due again at once; want %d and 0", owed, dueAgain, unrepairable)
	}
}

// Every origin of a transition reconciles at once, through ReconcileOutcome — not two minutes later
// through the repair, whose grace these leaders' real clocks never reach: the dead-man pass, and the
// push door.
func TestADeadmanDownAndAPushDownOpenTheirIncidentsAtOnce(t *testing.T) {
	w := newDeadmanWorld(t)
	if !w.leaderAhead(t, 0, func() bool { _, ok := w.openIncident(t); return ok && w.owes(t, w.monitor) == nil }) {
		t.Fatalf("the dead-man pass (%d DOWNs written) opened no incident at once, or left its debt", w.deadmanDowns(t))
	}

	pushed := w.pushMonitor(t, "pushed")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rec := ingest.NewPushRecorder(w.st, ingest.NewReconciler(w.st, nil, nil, logger), nil, logger)
	if err := rec.Record(w.ctx, pushed.ID, false, "disk full", time.Now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	inc, ok := w.openIncidentOf(t, pushed)
	if !ok {
		t.Fatal("a push DOWN opened no incident at once")
	}
	if seq := w.owes(t, pushed); seq != nil {
		t.Fatalf("the push DOWN still owes reconcile %d", *seq)
	}
	if inc.Title != "pushed is down" {
		t.Fatalf("the push DOWN's incident reads %q", inc.Title)
	}
}
