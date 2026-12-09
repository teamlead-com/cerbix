package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 2 (defect 14), migration 00127: every transition records the reconcile it owes in
// its own transaction; a DOWN that began in maintenance owes none; a later flip supersedes the debt;
// SettleIncidentDue clears only the transition it names; DueIncidentReconciles lists a debt only
// once it is older than the caller's bound, and says whether an automatic incident already covers it.

type dueRow struct {
	seq   *int64
	at    *time.Time
	state int64
}

func incidentDueOf(t *testing.T, st *Store, ctx context.Context, monitorID string) dueRow {
	t.Helper()
	var r dueRow
	if err := st.pool.QueryRow(ctx, `SELECT incident_due_seq, incident_due_at, state_sequence FROM monitors WHERE id = $1`,
		monitorID).Scan(&r.seq, &r.at, &r.state); err != nil {
		t.Fatal(err)
	}
	return r
}

func dueFor(t *testing.T, st *Store, ctx context.Context, before time.Time, monitorID string) (IncidentDue, bool) {
	t.Helper()
	due, err := st.ClaimDueIncidentReconciles(ctx, before, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.MonitorID == monitorID {
			return d, true
		}
	}
	return IncidentDue{}, false
}

func TestATransitionRecordsTheReconcileItOwes(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	push, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: "due-push",
		Type: domain.MonitorPush, IntervalSeconds: 60, FailureThreshold: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if r := incidentDueOf(t, st, ctx, push.ID); r.seq != nil {
		t.Fatalf("a new monitor owes reconcile %d", *r.seq)
	}

	// DOWN: owed, with the transition's sequence, and the outcome carries it.
	now := time.Now()
	o, err := st.RecordPushResult(ctx, push.ID, false, "boom", now, now)
	if err != nil {
		t.Fatal(err)
	}
	r := incidentDueOf(t, st, ctx, push.ID)
	if o.Cur != domain.StatusDown || r.seq == nil || *r.seq != r.state || o.Seq != r.state || r.at == nil {
		t.Fatalf("after the DOWN: outcome %+v, due %v at %v, state_sequence %d; want the DOWN's sequence owed",
			o, r.seq, r.at, r.state)
	}
	// Fresh: not listed under a bound older than it; listed under a later one, current, not covered.
	if _, ok := dueFor(t, st, ctx, r.at.Add(-time.Second), push.ID); ok {
		t.Fatal("a debt younger than the caller's bound was listed")
	}
	d, ok := dueFor(t, st, ctx, r.at.Add(time.Second), push.ID)
	if !ok || d.Seq != *r.seq || d.Status != domain.StatusDown || !d.Current || d.Covered {
		t.Fatalf("listed %+v (ok %v); want the DOWN, current and not covered", d, ok)
	}
	// The claim puts the debt back (iter-0232 round 3): due again from the claim's clock, not the
	// transition's, so a debt a pass cannot repair goes behind the others.
	if r2 := incidentDueOf(t, st, ctx, push.ID); r2.seq == nil || *r2.seq != *r.seq || r2.at == nil || !r2.at.After(*r.at) {
		t.Fatalf("after the claim the monitor owes %v due at %v; want the DOWN's debt, due after %v", r2.seq, r2.at, *r.at)
	}

	// An automatic incident opened for this outage covers it.
	if _, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: push.ID,
		Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "opened", "auto"); err != nil {
		t.Fatal(err)
	}
	if d, _ := dueFor(t, st, ctx, time.Now().Add(time.Hour), push.ID); !d.Covered {
		t.Fatalf("listed %+v; want it covered by the open automatic incident", d)
	}

	// Settling another transition's sequence clears nothing; settling this one clears it.
	if current, err := st.SettleIncidentDue(ctx, push.ID, *r.seq-1); err != nil || current {
		t.Fatalf("settling an earlier transition: current %v, %v; want not current", current, err)
	}
	if r2 := incidentDueOf(t, st, ctx, push.ID); r2.seq == nil {
		t.Fatal("settling an earlier transition cleared the current debt")
	}
	if current, err := st.SettleIncidentDue(ctx, push.ID, *r.seq); err != nil || !current {
		t.Fatalf("settling the current transition: current %v, %v; want current", current, err)
	}
	if r2 := incidentDueOf(t, st, ctx, push.ID); r2.seq != nil || r2.at != nil {
		t.Fatalf("settled, the monitor still owes %v", *r2.seq)
	}

	// UP: owed again, a new sequence.
	o, err = st.RecordPushResult(ctx, push.ID, true, "ok", time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r = incidentDueOf(t, st, ctx, push.ID)
	if o.Cur != domain.StatusUp || r.seq == nil || *r.seq != r.state || o.Seq != r.state {
		t.Fatalf("after the UP: outcome %+v, due %v, state_sequence %d", o, r.seq, r.state)
	}
	// A result that changes nothing owes nothing new and keeps the debt.
	o, err = st.RecordPushResult(ctx, push.ID, true, "ok", time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r2 := incidentDueOf(t, st, ctx, push.ID); o.Seq != 0 || r2.seq == nil || *r2.seq != *r.seq {
		t.Fatalf("an UP on an up monitor: outcome seq %d, due %v; want 0 and the UP's debt kept", o.Seq, r2.seq)
	}

	// A DOWN that begins in maintenance owes nothing, and supersedes the UP's debt.
	if _, err := st.pool.Exec(ctx, `INSERT INTO maintenance_windows (project_id, monitor_id, starts_at, ends_at, reason)
		 VALUES ($1, $2, now() - interval '1 minute', now() + interval '1 hour', 'due test')`, lt.project, push.ID); err != nil {
		t.Fatal(err)
	}
	o, err = st.RecordPushResult(ctx, push.ID, false, "boom", time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r2 := incidentDueOf(t, st, ctx, push.ID); !o.Suppressed || o.Cur != domain.StatusDown || r2.seq != nil || r2.at != nil {
		t.Fatalf("a DOWN in maintenance: outcome %+v, due %v; want suppressed and nothing owed", o, r2.seq)
	}
}

// A debt whose monitor's state moved on since without recording a new one (a re-arm, a retire) is
// listed as superseded.
func TestAnOwedReconcileIsSupersededByALaterFlip(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	push, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: "due-superseded",
		Type: domain.MonitorPush, IntervalSeconds: 60, FailureThreshold: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordPushResult(ctx, push.ID, false, "boom", time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	// The re-arm: disabled, then enabled again — pending, a new state_sequence, no transition.
	m, err := st.GetMonitor(ctx, push.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.Enabled = false
	if m, err = st.UpdateMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Enabled = true
	if _, err = st.UpdateMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	d, ok := dueFor(t, st, ctx, time.Now().Add(time.Hour), push.ID)
	if !ok || d.Current || d.Status != domain.StatusPending {
		t.Fatalf("listed %+v (ok %v); want the DOWN's debt, superseded by the re-arm", d, ok)
	}
}

// owedTransition gives the monitor a transition into status that owes its reconcile, written as a flip
// writes it (bumpStateSequenceTx), and returns its sequence.
func owedTransition(t *testing.T, st *Store, ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, monitorID string, status domain.MonitorStatus) int64 {
	t.Helper()
	var seq int64
	if err := q.QueryRow(ctx, `UPDATE monitors SET status = $2, state_sequence = state_sequence + 1,
		       incident_due_seq = state_sequence + 1, incident_due_at = statement_timestamp()
		 WHERE id = $1 RETURNING state_sequence`, monitorID, string(status)).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return seq
}

func autoIncidentCounts(t *testing.T, st *Store, ctx context.Context, monitorID string) (all, open int) {
	t.Helper()
	if err := st.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status <> 'resolved')
		  FROM incidents WHERE monitor_id = $1`, monitorID).Scan(&all, &open); err != nil {
		t.Fatal(err)
	}
	return all, open
}

// iter-0232 round 3 (D-0297, P1-1): the reconciler's doors judge the transition under the monitor's
// row lock in their own transaction. A flip that holds the row when the door comes is waited for,
// and the door judges what it committed: the DOWN it was to open for is superseded by the UP, so it
// opens nothing; the UP it was to resolve for is superseded by a new DOWN, so it resolves nothing.
// The later flip's debt is left to its own reconcile.
func TestTheTransitionDoorsJudgeUnderTheMonitorsRowLock(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")

	// race runs door while a transaction that holds the monitor's row as a flip does (FOR UPDATE)
	// commits the flip into next once the door waits for it.
	race := func(t *testing.T, monitorID string, next domain.MonitorStatus, door func() error) (int64, error) {
		t.Helper()
		flip, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = flip.Rollback(ctx) }()
		var pid, one int
		if err := flip.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if err := flip.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, monitorID).Scan(&one); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- door() }()
		if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
			t.Fatalf("the door never waited for the flip holding the monitor's row (%v): it judged without the lock", err)
		}
		seq := owedTransition(t, st, ctx, flip, monitorID, next)
		if err := flip.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return seq, <-done
	}

	t.Run("open", func(t *testing.T) {
		m := newLockOrderMonitor(t, st, ctx, lt.project, "fence-open")
		down := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
		up, err := race(t, m.ID, domain.StatusUp, func() error {
			_, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
				Title: "fence-open is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system", down)
			return err
		})
		if !errors.Is(err, ErrTransitionNotOwed) {
			t.Fatalf("the opening of a DOWN an UP superseded under its lock answered %v; want ErrTransitionNotOwed", err)
		}
		if all, _ := autoIncidentCounts(t, st, ctx, m.ID); all != 0 {
			t.Fatalf("%d incidents opened for a DOWN the monitor recovered from", all)
		}
		if r := incidentDueOf(t, st, ctx, m.ID); r.seq == nil || *r.seq != up {
			t.Fatalf("the monitor owes %v; want the UP's debt %d, left to its own reconcile", r.seq, up)
		}
	})

	t.Run("resolve", func(t *testing.T) {
		m := newLockOrderMonitor(t, st, ctx, lt.project, "fence-resolve")
		owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
		if _, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
			Title: "fence-resolve is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); err != nil {
			t.Fatal(err)
		}
		up := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusUp)
		down, err := race(t, m.ID, domain.StatusDown, func() error {
			_, err := st.ResolveAutoIncidentOfTransition(ctx, m.ID, up, "recovered", "system")
			return err
		})
		if !errors.Is(err, ErrTransitionNotOwed) {
			t.Fatalf("the resolve of an UP a DOWN superseded under its lock answered %v; want ErrTransitionNotOwed", err)
		}
		if all, open := autoIncidentCounts(t, st, ctx, m.ID); all != 1 || open != 1 {
			t.Fatalf("%d incidents (%d open); want the one, still open over the new outage", all, open)
		}
		if r := incidentDueOf(t, st, ctx, m.ID); r.seq == nil || *r.seq != down {
			t.Fatalf("the monitor owes %v; want the DOWN's debt %d", r.seq, down)
		}
	})

	t.Run("no sequence", func(t *testing.T) {
		m := newLockOrderMonitor(t, st, ctx, lt.project, "fence-none")
		if _, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
			Title: "x", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system", 0); err == nil {
			t.Fatal("an opening that names no transition was taken")
		}
		if _, err := st.ResolveAutoIncidentOfTransition(ctx, m.ID, 0, "recovered", "system"); err == nil {
			t.Fatal("a resolve that names no transition was taken")
		}
	})
}

// P2-4: the reconciler's resolve of an incident a person is resolving at the same moment waits for the
// person's resolve and then finds the work done: no error, no second resolving update, the UP's debt
// settled.
func TestAFencedResolveOfAnIncidentAPersonResolvesMeanwhileIsWorkDone(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	m := newLockOrderMonitor(t, st, ctx, lt.project, "fence-person")
	owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
	inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
		Title: "fence-person is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
	if err != nil {
		t.Fatal(err)
	}
	up := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusUp)

	person, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = person.Rollback(ctx) }()
	var pid int
	if err := person.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := person.Exec(ctx, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, inc.ID); err != nil {
		t.Fatal(err)
	}
	var id string
	done := make(chan error, 1)
	go func() {
		var err error
		id, err = st.ResolveAutoIncidentOfTransition(ctx, m.ID, up, "recovered", "system")
		done <- err
	}()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
		t.Fatalf("the resolve never waited for the person's resolve (%v)", err)
	}
	if err := person.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || id != "" {
		t.Fatalf("the resolve of an incident a person resolved first answered %q, %v; want \"\" and no error", id, err)
	}
	var system int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM incident_updates WHERE incident_id = $1 AND author = 'system'
		   AND status = 'resolved'`, inc.ID).Scan(&system); err != nil {
		t.Fatal(err)
	}
	if system != 0 {
		t.Fatalf("%d resolving updates written by the system over the person's resolve", system)
	}
	if r := incidentDueOf(t, st, ctx, m.ID); r.seq != nil {
		t.Fatalf("the UP still owes reconcile %d", *r.seq)
	}
}

// iter-0232 round 3 (D-0297): the reconciler's work and the settling of the transition's debt commit
// together or not at all. A settling the database refuses takes the opening, and the resolve, with
// it: no incident opened (or resolved) whose debt still stands, and none settled whose work is lost.
func TestAnOpeningAndItsSettlingCommitTogether(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	// The settling of this test's own monitors is refused; no other writer of monitors is touched.
	plantTrigger(t, st, ctx, "r3_refuse_settle", "BEFORE UPDATE", "monitors",
		"NEW.project_id = "+sqlLiteral(lt.project)+" AND OLD.incident_due_seq IS NOT NULL AND NEW.incident_due_seq IS NULL",
		"RAISE EXCEPTION 'r3: the settling is refused'")

	m := newLockOrderMonitor(t, st, ctx, lt.project, "atomic-open")
	down := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
	if _, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
		Title: "atomic-open is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system", down); err == nil {
		t.Fatal("an opening whose settling was refused succeeded")
	}
	if all, _ := autoIncidentCounts(t, st, ctx, m.ID); all != 0 {
		t.Fatalf("%d incidents committed without their settling", all)
	}
	if r := incidentDueOf(t, st, ctx, m.ID); r.seq == nil || *r.seq != down {
		t.Fatalf("the DOWN owes %v; want its debt %d standing", r.seq, down)
	}

	m = newLockOrderMonitor(t, st, ctx, lt.project, "atomic-resolve")
	owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
	if _, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
		Title: "atomic-resolve is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); err != nil {
		t.Fatal(err)
	}
	up := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusUp)
	if _, err := st.ResolveAutoIncidentOfTransition(ctx, m.ID, up, "recovered", "system"); err == nil {
		t.Fatal("a resolve whose settling was refused succeeded")
	}
	if _, open := autoIncidentCounts(t, st, ctx, m.ID); open != 1 {
		t.Fatalf("%d incidents open; want the one, its resolve rolled back with the settling", open)
	}
	if r := incidentDueOf(t, st, ctx, m.ID); r.seq == nil || *r.seq != up {
		t.Fatalf("the UP owes %v; want its debt %d standing", r.seq, up)
	}
}

// iter-0232 round 3 (D-0297): the repair's claim never waits for a monitor's row — a flip holding it
// is skipped, its debt left for the next pass — so the claim takes part in no lock cycle and no slow
// flip holds a pass.
func TestTheRepairsClaimSkipsAMonitorAFlipHolds(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	held := newLockOrderMonitor(t, st, ctx, lt.project, "claim-held")
	free := newLockOrderMonitor(t, st, ctx, lt.project, "claim-free")
	owedTransition(t, st, ctx, st.pool, held.ID, domain.StatusDown)
	owedTransition(t, st, ctx, st.pool, free.ID, domain.StatusDown)

	flip, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = flip.Rollback(ctx) }()
	var one int
	if err := flip.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, held.ID).Scan(&one); err != nil {
		t.Fatal(err)
	}
	claimCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	due, err := st.ClaimDueIncidentReconciles(claimCtx, time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("the claim with a monitor's row held answered %v; it must not wait for it", err)
	}
	if len(due) != 1 || due[0].MonitorID != free.ID {
		t.Fatalf("claimed %+v; want only the free monitor's debt", due)
	}
	if err := flip.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if d, ok := dueFor(t, st, ctx, time.Now().Add(time.Hour), held.ID); !ok || d.MonitorID != held.ID {
		t.Fatalf("the skipped debt was not claimed by the next pass (%+v, %v)", d, ok)
	}
}
