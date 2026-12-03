package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// FR-049 D4 / I8 in the store: how the repair classifies a refused batch and a closing record that
// was not written, and the one predicate the scheduler asks. The cells are driven through a
// scriptedDB, which answers a chosen error in place of a statement; the repair under test is the
// product's runRepairRangeOn, shared by the pool's entry and the fenced slice.

func TestIsSliceBudgetRefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"refused before a statement", errSliceBudget, true},
		{"refused before a statement, wrapped", fmt.Errorf("store: claim repair range: %w", errSliceBudget), true},
		{"57014", fmt.Errorf("store: advance cursor: %w", serverRefusal("57014")), true},
		{"55P03", fmt.Errorf("store: key-share the tenant: %w", serverRefusal("55P03")), true},
		{"a client deadline", fmt.Errorf("store: begin claim: %w", fmt.Errorf("timeout: %w", context.DeadlineExceeded)), true},
		{"a cancelled context", fmt.Errorf("store: begin claim: %w", context.Canceled), false},
		{"another server error", serverRefusal("40001"), false},
		{"another error", errInjectedDatabase, false},
		{"a lost leadership", ErrLeadershipLost, false},
		{"a lost leadership beside a budget code", fmt.Errorf("%w: %w", ErrLeadershipLost, serverRefusal("57014")), false},
		{"a range the store failed", fmt.Errorf("%w: %w", errRepairRangeFailed, serverRefusal("57014")), false},
		{"a closing record refused for its budget after a failing batch",
			fmt.Errorf("store: fail repair range: %w: %w: %w", serverRefusal("57014"), errRepairBatchFailed, errInjectedDatabase), false},
	}
	for _, tc := range cases {
		if got := IsSliceBudgetRefusal(tc.err); got != tc.want {
			t.Errorf("%s: IsSliceBudgetRefusal(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// repairCell is one claimed range of `buckets` buckets on a fresh database, ready to be worked
// through a scriptedDB.
type repairCell struct {
	st  *Store
	ctx context.Context
	r   RepairRange
	db  *scriptedDB
}

func newRepairCell(t *testing.T, buckets int) *repairCell {
	t.Helper()
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Duration(buckets)*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	return &repairCell{st: st, ctx: ctx, r: r, db: &scriptedDB{Pool: st.pool}}
}

// run works the claimed range through the scripted connection, as the pool's entry does.
func (c *repairCell) run(ctx context.Context, within time.Duration) error {
	return c.st.runRepairRangeOn(ctx, c.db, c.r, time.Now().Add(within), standaloneLifecycle)
}

type repairRow struct {
	exists      bool
	state       string
	attempts    int
	nextAttempt time.Time
	lastError   string
}

func (c *repairCell) row(t *testing.T) repairRow {
	t.Helper()
	var r repairRow
	err := c.st.pool.QueryRow(c.ctx, `SELECT state, attempts, next_attempt_at, last_error FROM service_repair_ranges WHERE id = $1`, c.r.ID).
		Scan(&r.state, &r.attempts, &r.nextAttempt, &r.lastError)
	if noRows(err) {
		return r
	}
	if err != nil {
		t.Fatalf("read range: %v", err)
	}
	r.exists = true
	return r
}

// deleteRange removes the range the way a service's deletion cascades into it.
func (c *repairCell) deleteRange(t *testing.T) {
	t.Helper()
	if _, err := c.st.pool.Exec(c.ctx, `DELETE FROM service_repair_ranges WHERE id = $1`, c.r.ID); err != nil {
		t.Errorf("delete the range: %v", err)
	}
}

// refuseAt answers form in place of the first statement of the n-th transaction.
func refuseAt(n int, form func(ctx context.Context) error) func(ctx context.Context, tx, stmt int, sql string) error {
	return func(ctx context.Context, tx, stmt int, _ string) error {
		if tx == n && stmt == 1 {
			return form(ctx)
		}
		return nil
	}
}

func answer(err error) func(context.Context) error { return func(context.Context) error { return err } }

// The three forms of a batch refused in flight (D4).
var inFlightForms = []struct {
	name string
	form func(ctx context.Context) error
	is   func(error) bool
}{
	{"57014", answer(serverRefusal("57014")), func(err error) bool { return pgErrCode(err) == "57014" }},
	{"55P03", answer(serverRefusal("55P03")), func(err error) bool { return pgErrCode(err) == "55P03" }},
	{"the batch's client deadline", clientDeadline, func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
}

// I8: a batch refused in flight after progress — 57014, 55P03 or the batch's own client deadline —
// releases the range at its cursor with no attempt and no backoff, and the slice answers no error.
// On 1840985f only 57014 did; a 55P03 and a client deadline failed the range.
func TestABatchRefusedInFlightAfterProgressReleasesTheRange(t *testing.T) {
	for _, f := range inFlightForms {
		t.Run(f.name, func(t *testing.T) {
			c := newRepairCell(t, 4)
			before := c.row(t)
			c.db.onStatement = refuseAt(2, f.form)
			err := c.run(c.ctx, 2*time.Second)
			if err != nil {
				t.Fatalf("a batch refused in flight after progress answered %v, want no error", err)
			}
			got := c.row(t)
			if got.state != "pending" || got.attempts != 0 || !got.nextAttempt.Equal(before.nextAttempt) {
				t.Fatalf("range %+v after the refusal, want pending with no attempt and no backoff (next attempt %s)", got, before.nextAttempt)
			}
		})
	}
}

// I8: the first batch of one bucket refused in flight fails the range, as today (D-0267's
// limitation); the slice is an error, not a budget refusal, and its answer still carries the
// server's error. On 1840985f the answer carried no marker and read as a budget refusal.
func TestAFirstBucketRefusedInFlightFailsTheRange(t *testing.T) {
	for _, f := range inFlightForms {
		t.Run(f.name, func(t *testing.T) {
			c := newRepairCell(t, 4)
			c.db.onStatement = refuseAt(1, f.form)
			err := c.run(c.ctx, 2*time.Second)
			if err == nil {
				t.Fatal("a refused first bucket answered no error")
			}
			if IsSliceBudgetRefusal(err) {
				t.Fatalf("a slice in which the store failed a range reads as a budget refusal: %v", err)
			}
			if !errors.Is(err, errRepairRangeFailed) || !f.is(err) {
				t.Fatalf("the answer %v must carry the marker and the refusal", err)
			}
			if got := c.row(t); got.attempts != 1 || got.state != "pending" {
				t.Fatalf("range %+v, want failed once with a backoff", got)
			}
		})
	}
}

// I8, a regression guard: a first batch of one bucket refused BEFORE a statement — the envelope
// found no time left and sent nothing — releases the range with no attempt.
func TestAFirstBucketRefusedBeforeAStatementReleasesTheRange(t *testing.T) {
	c := newRepairCell(t, 4)
	c.db.onStatement = refuseAt(1, answer(errSliceBudget))
	if err := c.run(c.ctx, 2*time.Second); err != nil {
		t.Fatalf("a batch refused before a statement answered %v, want no error", err)
	}
	if got := c.row(t); got.state != "pending" || got.attempts != 0 {
		t.Fatalf("range %+v, want released with no attempt", got)
	}
}

// I8: a batch that fails for a reason other than its budget, whose closing record is then refused
// for ITS budget, is an error and carries both: the write's error under its prefix — so the store's
// retry helpers still see a refused lifecycle write — and the batch's, with errRepairBatchFailed. On
// 1840985f the answer carried the write's error alone and read as a budget refusal.
func TestAFailingBatchWhoseClosingRecordIsRefusedCarriesBoth(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		batch        error
	}{
		{"failure", "store: fail repair range:", errInjectedDatabase},
		{"evidence gone", "store: mark range unrecomputable:", fmt.Errorf("store: recompute: %w", ErrEvidenceGone)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRepairCell(t, 4)
			c.db.onStatement = func(ctx context.Context, n, stmt int, _ string) error {
				switch {
				case n == 1 && stmt == 1:
					return tc.batch
				case n == 2 && stmt == 1:
					return serverRefusal("57014")
				}
				return nil
			}
			err := c.run(c.ctx, 2*time.Second)
			if err == nil {
				t.Fatal("no error")
			}
			if IsSliceBudgetRefusal(err) {
				t.Fatalf("a failing batch read as a budget refusal: %v", err)
			}
			if !strings.HasPrefix(err.Error(), tc.prefix) || !isLifecycleWriteRefusal(err) {
				t.Fatalf("the answer %q does not keep the write's prefix %q as a refused lifecycle write", err, tc.prefix)
			}
			if !errors.Is(err, errRepairBatchFailed) || !errors.Is(err, tc.batch) {
				t.Fatalf("the answer %v does not carry the batch's error and errRepairBatchFailed", err)
			}
			if got := c.row(t); got.attempts != 0 || got.state != "running" {
				t.Fatalf("range %+v, want running: the refused record wrote nothing", got)
			}
		})
	}
}

// I8: a first batch refused in flight whose range is gone with its service is a budget refusal —
// the failing record changed no row, so the batch's error is answered without a marker.
func TestAFirstBucketRefusedInFlightWhoseRangeIsGoneIsABudgetRefusal(t *testing.T) {
	c := newRepairCell(t, 4)
	c.db.onStatement = refuseAt(1, answer(serverRefusal("57014")))
	c.db.onBegin = func(_ context.Context, n int) error {
		if n == 2 {
			c.deleteRange(t)
		}
		return nil
	}
	err := c.run(c.ctx, 2*time.Second)
	if !IsSliceBudgetRefusal(err) || errors.Is(err, errRepairRangeFailed) {
		t.Fatalf("answer %v, want the batch's budget refusal without a marker", err)
	}
}

// I8: a first batch refused in flight whose failing record meets a database error that is not a
// budget is an error, under the write's prefix.
func TestAFailingRecordThatMeetsADatabaseErrorIsAnError(t *testing.T) {
	c := newRepairCell(t, 4)
	c.db.onStatement = func(ctx context.Context, n, stmt int, _ string) error {
		switch {
		case n == 1 && stmt == 1:
			return serverRefusal("57014")
		case n == 2 && stmt == 1:
			return serverRefusal("XX000")
		}
		return nil
	}
	err := c.run(c.ctx, 2*time.Second)
	if err == nil || IsSliceBudgetRefusal(err) || !strings.HasPrefix(err.Error(), "store: fail repair range:") {
		t.Fatalf("answer %v, want an error under the failing record's prefix", err)
	}
}

// I8: a superseded range is released, never an error by itself; when that release is refused for
// its budget the slice is a budget refusal.
func TestASupersededRangeWhoseReleaseIsRefusedIsABudgetRefusal(t *testing.T) {
	c := newRepairCell(t, 4)
	c.db.onStatement = func(ctx context.Context, n, stmt int, _ string) error {
		switch {
		case n == 1 && stmt == 1:
			return ErrRangeSuperseded
		case n == 2 && stmt == 1:
			return serverRefusal("57014")
		}
		return nil
	}
	err := c.run(c.ctx, 2*time.Second)
	if !IsSliceBudgetRefusal(err) || !strings.HasPrefix(err.Error(), "store: release repair range:") {
		t.Fatalf("answer %v, want the release's budget refusal", err)
	}
	if got := c.row(t); got.attempts != 0 {
		t.Fatalf("range %+v: a superseded range was counted as a failure", got)
	}
}

// I8, a regression guard: a range gone with its service answers no error at a completion, at a
// release for a spent remainder, after a batch refused for its budget and after a superseded range.
func TestARangeGoneWithItsServiceIsNoErrorAtAReleaseOrACompletion(t *testing.T) {
	gone := func(c *repairCell, t *testing.T, at int) func(context.Context, int) error {
		return func(_ context.Context, n int) error {
			if n == at {
				c.deleteRange(t)
			}
			return nil
		}
	}
	t.Run("completion", func(t *testing.T) {
		c := newRepairCell(t, 1)
		c.db.onBegin = gone(c, t, 2)
		if err := c.run(c.ctx, 2*time.Second); err != nil {
			t.Fatalf("answer %v, want none", err)
		}
	})
	t.Run("release for a spent remainder", func(t *testing.T) {
		c := newRepairCell(t, 4)
		const within = 600 * time.Millisecond
		deadline := time.Now().Add(within)
		c.db.onCommit = func(n int) {
			if n == 1 {
				time.Sleep(time.Until(deadline))
			}
		}
		c.db.onBegin = gone(c, t, 2)
		if err := c.st.runRepairRangeOn(c.ctx, c.db, c.r, deadline, standaloneLifecycle); err != nil {
			t.Fatalf("answer %v, want none", err)
		}
	})
	t.Run("release after a batch refused for its budget", func(t *testing.T) {
		c := newRepairCell(t, 4)
		c.db.onStatement = refuseAt(1, answer(errSliceBudget))
		c.db.onBegin = gone(c, t, 2)
		if err := c.run(c.ctx, 2*time.Second); err != nil {
			t.Fatalf("answer %v, want none", err)
		}
	})
	t.Run("release after a superseded range", func(t *testing.T) {
		c := newRepairCell(t, 4)
		c.db.onStatement = refuseAt(1, answer(ErrRangeSuperseded))
		c.db.onBegin = gone(c, t, 2)
		if err := c.run(c.ctx, 2*time.Second); err != nil {
			t.Fatalf("answer %v, want none", err)
		}
	})
}

// I8, the stop: the repair's caller's context ends — cancelled in one case, expired in the other —
// while a batch runs. The repair writes no closing record, leaves the range running for its lease,
// and answers an error that wraps the context's. On 1840985f it sent a closing record on the ended
// context.
func TestARepairWhoseCallerStoppedWritesNoClosingRecord(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		c := newRepairCell(t, 4)
		ctx, cancel := context.WithCancel(c.ctx)
		defer cancel()
		c.db.onStatement = refuseAt(2, func(context.Context) error {
			cancel()
			return fmt.Errorf("store: key-share the tenant: %w", context.Canceled)
		})
		err := c.run(ctx, 2*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("answer %v, want one that wraps context.Canceled", err)
		}
		if n := c.db.beginCount(); n != 2 {
			t.Fatalf("%d transactions were begun, want the two batches and no closing record", n)
		}
		if got := c.row(t); got.state != "running" || got.attempts != 0 {
			t.Fatalf("range %+v, want running for its lease", got)
		}
	})
	t.Run("expired", func(t *testing.T) {
		c := newRepairCell(t, 4)
		ctx, cancel := context.WithTimeout(c.ctx, 500*time.Millisecond)
		defer cancel()
		c.db.onStatement = refuseAt(2, func(context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("timeout: %w", ctx.Err())
		})
		err := c.run(ctx, 5*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("answer %v, want one that wraps context.DeadlineExceeded", err)
		}
		if n := c.db.beginCount(); n != 2 {
			t.Fatalf("%d transactions were begun, want the two batches and no closing record", n)
		}
		if got := c.row(t); got.state != "running" || got.attempts != 0 {
			t.Fatalf("range %+v, want running for its lease", got)
		}
	})
	t.Run("the fenced slice hands it up", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		f := adoptedService(t, st, ctx)
		base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
		materializeFrom(t, st, ctx, f, base)
		if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(4*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		rec := &stmtRecorder{}
		tst := tracedStore(t, ctx, dsn, rec, 0)
		ls := mustLead(t, tst, ctx, fenceKey(), LeaderHolderScheduler)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var once sync.Once
		tst.setLeaderHooks(&leaderTestHooks{beforeFence: func(n int) {
			if n == 3 {
				once.Do(cancel)
			}
		}})
		rec.start()
		_, err := ls.RunServiceRepairSlice(cctx, time.Now().Add(5*time.Second))
		recs := rec.stop()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("answer %v, want one that wraps context.Canceled", err)
		}
		fences := 0
		for _, r := range recs {
			if isFenceStatement(r.sql) {
				fences++
			}
		}
		if fences > 3 {
			t.Fatalf("%d fence statements: a closing record was opened after the stop", fences)
		}
		var state string
		if err := st.pool.QueryRow(ctx, `SELECT state FROM service_repair_ranges WHERE service_id = $1`, f.serviceID).Scan(&state); err != nil || state != "running" {
			t.Fatalf("range state %q (%v), want running", state, err)
		}
		if _, lost := ls.Lost(); lost {
			t.Fatal("a stop lost the leadership")
		}
	})
}

// I8, a regression guard: DecideGate, outside the slice, answers a 55P03 as before — as the
// statement's own error, not as ErrGateBudgetExceeded: isStatementTimeout keeps its meaning there.
func TestDecideGateAnswersALockTimeoutAsBefore(t *testing.T) {
	st, ctx := gateStore(t)
	f := gateService(t, st, ctx, 3*time.Minute, 59_990_000, 10_000)
	gatePut(t, st, ctx, f, nil, gateDoc(nil))
	blocker := beginForTest(t, st.pool, ctx)
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, f.projectID); err != nil {
		t.Fatalf("hold the project: %v", err)
	}
	_, err := st.DecideGate(ctx, f.projectID, f.serviceID, 5*time.Second)
	_ = blocker.Rollback(ctx)
	if pgErrCode(err) != "55P03" || errors.Is(err, ErrGateBudgetExceeded) {
		t.Fatalf("DecideGate answered %v, want the 55P03 itself and not ErrGateBudgetExceeded", err)
	}
}
