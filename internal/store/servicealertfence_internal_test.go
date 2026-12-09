package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// FR-021 §16.7 / invariant 85, as FR-049 builds the fence (I4): the evaluators are FENCED by the
// leader's epoch, not merely gated by a leader check.
//
// The scenario this exists for: a leader passes its watchdog sample, its lock connection then dies,
// a successor takes leadership — and the old process, still inside the window before its next
// sample, finishes an evaluation. Gating cannot see that. A generation/lease CAS cannot fix it
// either, because the episode and its outbox row are written BEFORE the latch upsert.
//
// With two connections the evaluation runs on a work connection, so the lock's death does not
// abort it. What the fence guarantees instead: the successor's acquisition cannot return while the
// evaluation's transaction — opened in the old epoch, holding the epoch row FOR SHARE — is open, so
// that transaction ends before the successor leads; and the deposed leader's NEXT evaluation is
// refused. No transaction of the old epoch commits after the successor's acquisition returned.
//
// The old leader runs on a store of its own whose every statement is recorded with the instant
// before it was sent (iter-0232): the end of the old epoch's transaction is the instant its COMMIT
// was sent, not the instant the evaluation's goroutine heard the answer. The successor wakes when the
// server commits, which is before that goroutine hears it, so an instant taken after the evaluation
// returned raced the successor's own clock read by construction.
func TestADeposedLeaderCannotCommitAnEvaluation(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := burnAlertService(t, st, ctx, oneBurnRule)
	plantBurn(t, st, ctx, f, 5, minute/60) // over the threshold: this pass WOULD fire
	rec := &stmtRecorder{}
	old := tracedStore(t, ctx, fenceTestDSN(t), rec, 0)

	// A unique key per run: a fixed one leaks across runs when a test process is killed while a
	// connection still holds the session-scoped advisory lock.
	key := testdb.LockKey()
	session, ok, err := old.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
	if err != nil || !ok {
		t.Fatalf("elect: %v ok=%v", err, ok)
	}
	defer session.Release()
	lockPID, err := lockHolderPID(ctx, st.pool, key)
	if err != nil || lockPID == 0 {
		t.Fatalf("lock backend: %d %v", lockPID, err)
	}

	// Block the evaluation from inside: an uncommitted row on the exact primary key the evaluator
	// must upsert holds it on the unique index, in the middle of its transaction.
	blocker, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	// Released on every path, including a t.Fatal below: a blocker left holding the row would keep
	// the evaluation's connection checked out and the pool would never close.
	defer blocker.Rollback(context.Background()) //nolint:errcheck // best effort on the failure path
	if _, err := blocker.Exec(ctx, `
		INSERT INTO service_burn_alert_state
		  (service_id, project_id, sla_target_id, rule_key, last_verdict,
		   target_generation, config_generation, evaluated_at, lease_until)
		VALUES ($1,$2,$3,$4,'clear',0,0, now(), now())`,
		f.serviceID, f.projectID, f.targetID, oneBurnRuleKey); err != nil {
		t.Fatalf("blocker insert: %v", err)
	}
	var blockerPID int
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatalf("blocker pid: %v", err)
	}

	rec.start()
	done := make(chan error, 1)
	go func() {
		_, err := session.EvaluateServiceBurnAlerts(ctx, burnCadence)
		done <- err
	}()

	// The evaluation waits on the blocker's row — on a work connection, not on the lock's.
	deadline := time.Now().Add(10 * time.Second)
	var waiterPID int
	for waiterPID == 0 {
		if err := st.pool.QueryRow(ctx, `
			SELECT COALESCE(max(pid), 0) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND $1 = ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&waiterPID); err != nil {
			t.Fatalf("probe waiters: %v", err)
		}
		if waiterPID != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the evaluation never reached the contended write")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if waiterPID == lockPID {
		t.Fatalf("the evaluation runs on the lock's own backend %d: a budget refusal there would cost the leadership", lockPID)
	}

	// The lock connection dies: what a network partition does to a leader, and what makes the lock
	// available to a successor. The successor's acquisition then waits for the evaluation.
	if _, err := st.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, lockPID); err != nil {
		t.Fatalf("terminate the lock connection: %v", err)
	}
	succ := contendInBackground(t, st, ctx, key, LeaderHolderScheduler, 15*time.Second)
	waitForQueryLockWait(t, ctx, st, waiterPID, "INSERT INTO leader_epochs")
	// The evaluation stays open a while with the successor parked behind it: a successor that stops
	// waiting returns inside this window, before the old epoch's transaction can end.
	time.Sleep(successorHold)
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("rollback blocker: %v", err)
	}

	var evErr error
	select {
	case evErr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the evaluation neither committed nor failed")
	}
	r := <-succ
	recs := rec.stop()
	if !r.ok {
		t.Fatalf("the successor did not lead: %v", r.err)
	}
	// Every transaction the old epoch ran ended — its COMMIT or ROLLBACK was sent — before the
	// successor's acquisition returned. The server cannot end a transaction before its end is sent,
	// so a successor that waited returns after that instant on every schedule; one that returned
	// before it returned while the old epoch's transaction was certainly open.
	txs, _ := transactions(recs)
	sawWaiter := false
	for _, tx := range txs {
		if tx.end == nil {
			t.Fatalf("the old epoch's transaction on backend %d has no COMMIT or ROLLBACK (the evaluation answered %v)", tx.pid, evErr)
		}
		if int(tx.pid) == waiterPID {
			sawWaiter = true
		}
		if r.at.Before(tx.end.at) {
			t.Fatalf("the successor's acquisition returned at %s, before the old epoch's transaction on backend %d sent its %s at %s", r.at, tx.pid, tx.end.sql, tx.end.at)
		}
	}
	if !sawWaiter {
		t.Fatalf("no transaction was recorded on the evaluation's backend %d: the comparison saw nothing (%d transactions)", waiterPID, len(txs))
	}

	// The deposed leader's next evaluation is refused, and publishes nothing.
	before := allServiceAlerts(t, st, ctx)
	if _, err := session.EvaluateServiceBurnAlerts(ctx, burnCadence); !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("the deposed leader's next evaluation answered %v, want ErrLeadershipLost", err)
	}
	if after := allServiceAlerts(t, st, ctx); len(after) != len(before) {
		t.Fatalf("a refused evaluation published %d alerts", len(after)-len(before))
	}

	// And the successor evaluates normally. Between the two of them the edge is announced exactly
	// once: by the old epoch's evaluation, which committed before the successor led, or by the
	// successor.
	if _, err := r.ls.EvaluateServiceBurnAlerts(ctx, burnCadence); err != nil {
		t.Fatalf("successor evaluation: %v", err)
	}
	if n := len(allServiceAlerts(t, st, ctx)); n != 1 {
		t.Fatalf("%d service alerts published for one edge, want exactly one (the old epoch's evaluation answered %v)", n, evErr)
	}
}

func assertEmpty(t *testing.T, st *Store, ctx context.Context, table string) {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if n != 0 {
		t.Fatalf("%s has %d rows after a deposed leader's evaluation, want none", table, n)
	}
}

// The CAS is the second half of the same protection, and its RESULT has to be acted on. The episode
// and the outbox row are written BEFORE the latch upsert, so a CAS that silently changed nothing
// would leave the one pairing nobody can defend: a page that went out and a latch that never moved,
// after which the next pass announces the same edge again while the sequence stands still.
func TestAnEvaluationThatLosesTheCASPublishesNothing(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := burnAlertService(t, st, ctx, oneBurnRule)
	plantBurn(t, st, ctx, f, 5, minute/60) // this pass would fire

	// A NEWER verdict already exists for the rule — what a successor writes while a slower
	// evaluator is still mid-pass.
	if _, err := st.pool.Exec(ctx, `
		INSERT INTO service_burn_alert_state
		  (service_id, project_id, sla_target_id, rule_key, firing, last_verdict,
		   target_generation, config_generation, evaluated_at, lease_until)
		VALUES ($1,$2,$3,$4,false,'clear',0,0, now() + interval '1 hour', now() + interval '2 hours')`,
		f.serviceID, f.projectID, f.targetID, oneBurnRuleKey); err != nil {
		t.Fatalf("newer verdict: %v", err)
	}

	if _, err := st.evaluateServiceBurnAlertsOn(ctx, st.pool, burnCadence); err == nil {
		t.Fatal("an evaluation that lost the CAS reported success")
	}
	if events := allServiceAlerts(t, st, ctx); len(events) != 0 {
		t.Fatalf("it published %+v anyway", events)
	}
	assertEmpty(t, st, ctx, "service_alert_episodes")

	// The newer verdict is untouched: the loser rolled back whole.
	var verdict string
	var firing bool
	if err := st.pool.QueryRow(ctx,
		`SELECT last_verdict, firing FROM service_burn_alert_state`).Scan(&verdict, &firing); err != nil {
		t.Fatalf("read latch: %v", err)
	}
	if verdict != "clear" || firing {
		t.Fatalf("the newer verdict became %q/firing=%v", verdict, firing)
	}
}
