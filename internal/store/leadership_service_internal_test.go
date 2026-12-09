package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// The fenced slice end to end on a long-lived session (FR-049): it commits its work, a second
// contender is refused while the first holds the key, and a release makes the key contendable
// again. That a deposed leader cannot commit behind its successor is proved by the epoch fence's
// own tests (leaderfence_internal_test.go).
func TestFencedRepairSliceCannotCommitAfterLosingTheLock(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	// Inside the adopted window: the retroactive first revision reaches back two hours, so a
	// range older than that is governed by no epoch and would correctly produce nothing.
	base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// A unique key per run. A fixed one leaks across runs whenever a test process is
	// killed mid-test: the pooled connection stays idle holding a session-scoped advisory
	// lock, and every later run then fails to elect for a reason that has nothing to do
	// with the code.
	//
	// The slice's claim and its closing COMPLETE run under lifecycleWriteBound; a host too loaded
	// for them refuses, and that refusal is not what this test proves. Such an attempt is run again
	// (repairStepWithinBudget re-arms the queue) on a fresh session under a fresh key, since the
	// refusal can close the session's connection; the election properties are checked on every one.
	var key int64
	var session *LeaderSession
	defer func() {
		if session != nil {
			session.Release()
		}
	}()
	var worked bool
	err := repairStepWithinBudget(t, st, ctx, func(err error) bool {
		return sliceRefusalIsOurs(claimOrLifecycleRefusals, worked, 0, err)
	}, func(ctx context.Context, _ bool) error {
		if session != nil {
			session.Release()
			session = nil
		}
		key = testdb.LockKey()
		s, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
		if err != nil || !ok {
			t.Fatalf("elect: %v ok=%v", err, ok)
		}
		session = s
		// A second contender must be refused while the first holds it.
		if _, ok2, err := leaderSessionForTest(t, st, ctx, key); err != nil {
			t.Fatalf("second election: %v", err)
		} else if ok2 {
			t.Fatal("two sessions hold one leadership key")
		}
		var serr error
		worked, serr = session.RunServiceRepairSlice(ctx, time.Now().Add(20*time.Second))
		return serr
	})
	if err != nil {
		t.Fatalf("slice: %v", err)
	}
	if !worked {
		t.Fatal("the slice found nothing to do although a range was pending")
	}
	var facts int
	if err := st.pool.QueryRow(ctx,
		`SELECT count(*) FROM service_reliability_buckets WHERE service_id=$1`, f.serviceID).Scan(&facts); err != nil {
		t.Fatalf("count: %v", err)
	}
	if facts == 0 {
		t.Fatal("the fenced slice wrote no facts")
	}

	// Release, and the key becomes contendable again — a deposed leader's successor is not
	// blocked by a lock nobody holds.
	session.Release()
	session = nil
	next, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
	if err != nil || !ok {
		t.Fatalf("re-election after release: %v ok=%v", err, ok)
	}
	next.Release()
}

// The slice reports "nothing to do" on an empty queue, so an installation with no services
// costs two statements per sub-tick and no more (FR-049 I12).
//
// Counted, not timed: every statement a fenced transaction sends through its deadline envelope
// passes deadlineTxStatementHook, the fence statement included and the SET LOCAL bounds not. An
// empty RunServiceRepairSlice is two — the fence statement and the claim. An empty RunServiceSlice
// on an installation without services is five, in two transactions: the repair's two, then the
// forward pass's fence statement, its clock and its claim of a due service. The claim's own budget
// (lifecycleWriteBound, 100 ms of HOST clock from the claim's start) is the product's cadence
// guard, not this test's subject: on a host too loaded to fit the claim in it, the claim refuses (a
// budget refusal) as it is built to. Such an attempt proves nothing either way, so it is run again —
// but only when the refusal is real: budget-shaped AND at least the budget late. A refusal inside
// the budget, an answer of work, or a statement too many fails at once.
func TestFencedSliceOnAnEmptyQueueIsCheap(t *testing.T) {
	st, ctx := declStore(t)
	var statements atomic.Int32
	deadlineTxStatementHook = func() { statements.Add(1) }
	t.Cleanup(func() { deadlineTxStatementHook = nil })

	for _, tc := range []struct {
		name string
		want int32
		run  func(ctx context.Context, ls *LeaderSession) (bool, error)
	}{
		{"RunServiceRepairSlice", 2, func(ctx context.Context, ls *LeaderSession) (bool, error) {
			return ls.RunServiceRepairSlice(ctx, time.Now().Add(time.Second))
		}},
		{"RunServiceSlice", 5, func(ctx context.Context, ls *LeaderSession) (bool, error) {
			return ls.RunServiceSlice(ctx, time.Now().Add(time.Second))
		}},
	} {
		// A key per attempt keeps the attempts independent of each other.
		key := testdb.LockKey()
		err := untilWithinBudget(t, ctx, lifecycleWriteBound, func(ctx context.Context) error {
			key++
			session, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderScheduler)
			if err != nil || !ok {
				t.Fatalf("%s: elect: %v ok=%v", tc.name, err, ok)
			}
			defer session.Release()
			statements.Store(0)
			worked, sliceErr := tc.run(ctx, session)
			if worked {
				t.Fatalf("%s: the slice claimed work from an empty queue (err %v)", tc.name, sliceErr)
			}
			if n := statements.Load(); n > tc.want {
				t.Fatalf("%s: an empty-queue slice sent %d statements, want %d", tc.name, n, tc.want)
			}
			return sliceErr
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n := statements.Load(); n != tc.want {
			t.Fatalf("%s: an empty-queue slice sent %d statements, want exactly %d", tc.name, n, tc.want)
		}
	}
}

// isBudgetRefusal reports the answers a bounded store step gives when its caller-side budget is
// spent: the client-side gate (errSliceBudget), the client net (a context deadline), or the server
// bound derived from the remainder (statement_timeout, 57014).
func isBudgetRefusal(err error) bool {
	return errors.Is(err, errSliceBudget) || errors.Is(err, context.DeadlineExceeded) || isStatementTimeout(err)
}

// untilWithinBudget runs attempt until it gives an answer that is a verdict, and returns that
// answer for the caller to assert on. An attempt whose step has a HOST-clock budget (budget, from
// the attempt's start) and which was refused for it — budget-shaped AND at least budget late — is
// a host too slow for the budget, not a verdict on what the test proves: it is logged and run
// again while ctx lives. Anything else (nil, any other error, a budget-shaped refusal that came
// early) is returned at once.
func untilWithinBudget(t *testing.T, ctx context.Context, budget time.Duration, attempt func(ctx context.Context) error) error {
	t.Helper()
	return untilWithinBudgetIf(t, ctx, budget, func(error) bool { return true }, attempt)
}

// untilWithinBudgetIf is untilWithinBudget for an attempt that runs more than the budgeted step:
// a budget-shaped refusal is run again only when ours also says it came from that step. Any other
// refusal is the attempt's verdict.
func untilWithinBudgetIf(t *testing.T, ctx context.Context, budget time.Duration,
	ours func(err error) bool, attempt func(ctx context.Context) error) error {
	t.Helper()
	for n := 1; ; n++ {
		started := time.Now()
		err := attempt(ctx)
		late := time.Since(started)
		if err == nil || !isBudgetRefusal(err) || !ours(err) || (late < budget && !timeoutReportedAtBegin(err)) || ctx.Err() != nil {
			return err
		}
		t.Logf("attempt %d refused after %v against a %v budget, again: %v", n, late, budget, err)
	}
}

// timeoutReportedAtBegin reports a statement timeout answered to a BEGIN. A BEGIN carries no bound
// of its own — an envelope's SET LOCALs come after it — so the timeout is the previous statement's:
// when its timer fires as that statement ends, PostgreSQL reports it against the next command it
// reads on the backend, which on a work connection the session keeps between fenced transactions is
// the next transaction's BEGIN. It is the host's, early or not: at the gate's density the claim of a
// repair slice answered `store: begin claim: store: begin fenced transaction: ERROR: canceling
// statement due to statement timeout (SQLSTATE 57014)` within its first 100 ms, and the early
// refusal was taken for a verdict (iter-0232 round 6 gates, once in forty runs).
func timeoutReportedAtBegin(err error) bool {
	if err == nil || !isStatementTimeout(err) {
		return false
	}
	msg := err.Error()
	for _, at := range []string{"begin fenced transaction: ", "begin lifecycle write: ", "begin repair batch: ", "begin claim: "} {
		if i := strings.Index(msg, at); i >= 0 && strings.HasPrefix(msg[i+len(at):], "ERROR: ") {
			return true
		}
	}
	return false
}

// ── The repair queue under lifecycleWriteBound (iter-0227 item 8) ──────────────────────────────
//
// Every claim of a repair range (claimRepairRangeBounded, also behind claimRepairRangeOn and
// ClaimRepairRange) and every closing lifecycle write of a run (boundedLifecycleExec: release,
// complete, fail, unrecomputable) runs under the product's 100 ms HOST-clock cap, D-0159. A fenced
// slice (RunServiceRepairSlice, RunServiceSlice) begins with that claim. On a host too loaded to fit
// one of them in 100 ms the step refuses, as designed. A test whose subject is not that budget runs
// such a step through the helpers below: a real budget refusal is run again, anything else is the
// verdict the test asserts on.

// repairQueueRow is what a claim or a closing lifecycle write may change in one queued range. The
// cursor is not in it: only a committed batch moves the cursor, and that is progress a run keeps.
type repairQueueRow struct {
	id, state, lastError string
	lease                *time.Time
	attempts             int
	nextAttempt, updated time.Time
	generation           int64
}

func snapshotRepairQueue(ctx context.Context, st *Store) ([]repairQueueRow, error) {
	rows, err := st.pool.Query(ctx,
		`SELECT id, state, last_error, lease_expires_at, attempts, next_attempt_at, updated_at, maintenance_generation
		   FROM service_repair_ranges`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var snap []repairQueueRow
	for rows.Next() {
		var r repairQueueRow
		if err := rows.Scan(&r.id, &r.state, &r.lastError, &r.lease, &r.attempts, &r.nextAttempt, &r.updated, &r.generation); err != nil {
			return nil, err
		}
		snap = append(snap, r)
	}
	return snap, rows.Err()
}

// rearmRepairQueue puts every range of snap back as it was, keeping each one's durable cursor: a
// refused claim or lifecycle write may still have committed (the client net can fire after the
// server's COMMIT). Each UPDATE waits for a backend that still holds its row, so it is also the
// barrier behind a refused step whose server side has not finished yet.
func rearmRepairQueue(ctx context.Context, st *Store, snap []repairQueueRow) error {
	for _, r := range snap {
		if _, err := st.pool.Exec(ctx,
			`UPDATE service_repair_ranges
			    SET state = $2, last_error = $3, lease_expires_at = $4, attempts = $5, next_attempt_at = $6,
			        updated_at = $7, maintenance_generation = $8
			  WHERE id = $1`,
			r.id, r.state, r.lastError, r.lease, r.attempts, r.nextAttempt, r.updated, r.generation); err != nil {
			return err
		}
	}
	return nil
}

// repairStepWithinBudget runs attempt — one product step on the repair queue — through
// untilWithinBudgetIf against lifecycleWriteBound. Before every attempt after the first, the queue
// is re-armed to its state before the first, so each attempt meets the queue the test built and a
// refused attempt leaves nothing behind for the assertions. attempt learns whether it is a retry.
func repairStepWithinBudget(t *testing.T, st *Store, ctx context.Context, ours func(err error) bool,
	attempt func(ctx context.Context, retry bool) error) error {
	t.Helper()
	snap, err := snapshotRepairQueue(ctx, st)
	if err != nil {
		return fmt.Errorf("snapshot the repair queue: %w", err)
	}
	retry := false
	return untilWithinBudgetIf(t, ctx, lifecycleWriteBound, ours, func(ctx context.Context) error {
		if retry {
			if err := rearmRepairQueue(ctx, st, snap); err != nil {
				return fmt.Errorf("re-arm the repair queue: %w", err)
			}
		}
		again := retry
		retry = true
		return attempt(ctx, again)
	})
}

// claimWithinBudget is claimRepairRangeOn, run again while it is refused for its budget.
func claimWithinBudget(t *testing.T, st *Store, ctx context.Context, db dbConn) (RepairRange, bool, error) {
	t.Helper()
	var r RepairRange
	var ok bool
	err := repairStepWithinBudget(t, st, ctx, func(error) bool { return true }, func(ctx context.Context, _ bool) error {
		var err error
		r, ok, err = st.claimRepairRangeOn(ctx, db)
		return err
	})
	return r, ok, err
}

// isLifecycleWriteRefusal: the closing lifecycle write of a run refused for its budget. Its error
// says which write it was; a refusal inside a batch does not carry these prefixes.
func isLifecycleWriteRefusal(err error) bool {
	if !isBudgetRefusal(err) {
		return false
	}
	for _, prefix := range []string{"store: release repair range:", "store: complete repair range:",
		"store: fail repair range:", "store: mark range unrecomputable:"} {
		if strings.HasPrefix(err.Error(), prefix) {
			return true
		}
	}
	return false
}

// runWithinBudget is runRepairRangeOn for a claimed range, run again while its closing lifecycle
// write is refused for its budget. A retry starts at the range's durable cursor: the batches that
// committed are not run twice, so a range that finished its work goes straight to its closing write.
// It does not call t.Fatal, so it may run on another goroutine.
func runWithinBudget(t *testing.T, st *Store, ctx context.Context, db dbConn, r RepairRange,
	deadline time.Time, policy lifecyclePolicy) error {
	t.Helper()
	return repairStepWithinBudget(t, st, ctx, isLifecycleWriteRefusal, func(ctx context.Context, retry bool) error {
		if retry {
			if err := st.pool.QueryRow(ctx,
				`SELECT COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id = $1`, r.ID).
				Scan(&r.Cursor); err != nil && !noRows(err) {
				return fmt.Errorf("read the durable cursor: %w", err)
			}
		}
		return st.runRepairRangeOn(ctx, db, r, deadline, policy)
	})
}

// sliceRule says which refusals of a fenced slice are run again.
type sliceRule int

const (
	// claimRefusals: only the slice's claim — for a test whose subject is the slice's own budget,
	// where any later refusal is the verdict.
	claimRefusals sliceRule = iota + 1
	// claimOrLifecycleRefusals: the claim or the run's closing lifecycle write.
	claimOrLifecycleRefusals
	// anyRefusal: any budget-shaped refusal — for a slice whose deadline is generous (seconds), so
	// that only a host far too slow refuses it.
	anyRefusal
)

// sliceRefusalIsOurs applies rule to one slice's answer. statements is the number of statements
// the slice sent through its deadline envelopes (deadlineTxStatementHook): a claim sends at most
// two — its fence statement and the claim (FR-049) — so an answer of no work after at most two
// statements is the claim's, never the forward pass's, whose own fence statement and clock come
// after the claim's two.
func sliceRefusalIsOurs(rule sliceRule, worked bool, statements int32, err error) bool {
	claim := !worked && statements <= 2
	switch rule {
	case claimRefusals:
		return claim
	case claimOrLifecycleRefusals:
		return claim || isLifecycleWriteRefusal(err)
	default:
		return true
	}
}

// countSliceStatements counts the statements sent through deadline envelopes while the test runs a
// slice, keeping any hook already installed.
func countSliceStatements(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	prev := deadlineTxStatementHook
	deadlineTxStatementHook = func() {
		n.Add(1)
		if prev != nil {
			prev()
		}
	}
	t.Cleanup(func() { deadlineTxStatementHook = prev })
	return &n
}

// budgetLeader is a leader session for a test that runs fenced slices under rule-based retries. A
// refused slice costs its work connection, never the leadership (FR-049); every retry still runs on
// a freshly elected session, under a fresh key, so each attempt starts from the same state.
type budgetLeader struct {
	t          *testing.T
	st         *Store
	ls         *LeaderSession
	key        int64
	statements *atomic.Int32
}

func electBudgetLeader(t *testing.T, st *Store, _ context.Context) *budgetLeader {
	t.Helper()
	b := &budgetLeader{t: t, st: st, statements: countSliceStatements(t)}
	// The election's own steps are bounded (the session bounds, the keepalives and the epoch write,
	// each under the session bound), and a loaded host refuses them for that bound like any other
	// budgeted step (iter-0232 round 6 gates: `leader session: store: leader session bounds: timeout:
	// context deadline exceeded`). Such a refusal is the host's and the election runs again, on a
	// context that only stops a hang; any other error is fatal. A retried slice re-elects through
	// repairStepWithinBudget, which already runs a refused election again.
	ectx := sliceLoopContext(t)
	for n := 1; ; n++ {
		err := b.elect(ectx)
		if err == nil {
			break
		}
		if !isBudgetRefusal(err) || ectx.Err() != nil {
			t.Fatalf("leader session: %v", err)
		}
		t.Logf("election %d was refused for its bound on this host, again: %v", n, err)
	}
	t.Cleanup(func() {
		if b.ls != nil {
			b.ls.Release()
		}
	})
	return b
}

func (b *budgetLeader) elect(ctx context.Context) error {
	if b.ls != nil {
		b.ls.Release()
		b.ls = nil
	}
	b.key = testdb.LockKey()
	ls, ok, err := b.st.TryBecomeLongLivedLeader(ctx, b.key, LeaderHolderScheduler)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("could not take leadership in a test that owns the database")
	}
	b.ls = ls
	return nil
}

// slice runs one slice through repairStepWithinBudget under rule. each, when not nil, sees every
// attempt's answer, refused or not, before the queue is re-armed: the place for a property the
// test proves of every slice.
func (b *budgetLeader) slice(ctx context.Context, rule sliceRule, each func(worked bool, err error),
	run func(ctx context.Context, ls *LeaderSession) (bool, error)) (bool, error) {
	b.t.Helper()
	var worked bool
	err := repairStepWithinBudget(b.t, b.st, ctx, func(err error) bool {
		return sliceRefusalIsOurs(rule, worked, b.statements.Load(), err)
	}, func(ctx context.Context, retry bool) error {
		if retry {
			if err := waitForARefusedForwardPass(ctx, b.st); err != nil {
				return err
			}
			if err := b.elect(ctx); err != nil {
				return fmt.Errorf("re-elect: %w", err)
			}
		}
		warmPool(ctx, b.st)
		b.statements.Store(0)
		var err error
		worked, err = run(ctx, b.ls)
		if each != nil {
			each(worked, err)
		}
		return err
	})
	return worked, err
}

// waitForARefusedForwardPass is the barrier behind a refused slice's forward pass, as
// rearmRepairQueue is behind its claim. A slice cut by its client net closes its work connection,
// and on a loaded host its backend may still be running — a backend that waits for a core notices
// the closed socket only at its next write — holding the service_materialization row the forward
// pass claimed FOR UPDATE. The forward pass claims with SKIP LOCKED, so the retry skipped that row
// and answered "no work", and a caller that stops on "no work" (leaderSliceFor) stopped with the
// service unmaterialized: `test setup: … is not sealed (sealed_through=<nil>)` (iter-0232 round 6,
// reproduced by stopping the forward pass's backend). Locking every row here waits for such a
// backend to end; the rows are released at once.
func waitForARefusedForwardPass(ctx context.Context, st *Store) error {
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("wait for a refused forward pass: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM service_materialization ORDER BY service_id FOR UPDATE`); err != nil {
		return fmt.Errorf("wait for a refused forward pass: %w", err)
	}
	return nil
}

// warmPool leaves the pool a connection used a moment ago, before a slice takes its work connection.
// A refused opening closes its work connection and a re-election takes a lock connection of its own,
// so a retried slice found the pool empty and its claim opened a new connection inside its 100 ms
// (lifecycleWriteBound) — about 100 ms alone at the gate's density, where a round trip took 17 ms
// (p50) to 51 ms (p90), so the claim was refused on almost every attempt (iter-0232 round 6 gates:
// `store: begin claim: store: acquire work connection: context deadline exceeded`, the commonest
// refusal). A live service's pool is not idle like a test's; the pool hands out its most recently
// used connection first. Failure here is not the test's concern: the slice then meets the pool as it
// is.
func warmPool(ctx context.Context, st *Store) {
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, _ = st.pool.Exec(wctx, `SELECT 1`)
}

// repairSlice is RunServiceRepairSlice with a deadline `within` from each attempt's start.
func (b *budgetLeader) repairSlice(ctx context.Context, within time.Duration, rule sliceRule,
	each func(worked bool, err error)) (bool, error) {
	b.t.Helper()
	return b.slice(ctx, rule, each, func(ctx context.Context, ls *LeaderSession) (bool, error) {
		return ls.RunServiceRepairSlice(ctx, time.Now().Add(within))
	})
}

// serviceSlice is RunServiceSlice with a deadline `within` from each attempt's start.
func (b *budgetLeader) serviceSlice(ctx context.Context, within time.Duration, rule sliceRule,
	each func(worked bool, err error)) (bool, error) {
	b.t.Helper()
	return b.slice(ctx, rule, each, func(ctx context.Context, ls *LeaderSession) (bool, error) {
		return ls.RunServiceSlice(ctx, time.Now().Add(within))
	})
}
