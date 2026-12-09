package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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

// inTheSecondBatch answers form in place of the first statement of the second transaction when that
// transaction is a batch — not when it is a closing write. A first batch that left no slice behind
// makes the run release the range right after it, and the release is then the second transaction;
// a script that answered for it scripted the wrong statement (iter-0232 round 6 gates, at density:
// `a batch refused in flight after progress answered store: release repair range: ERROR: injected
// 55P03`). The caller checks that form ran.
func inTheSecondBatch(form func(ctx context.Context) error) func(ctx context.Context, tx, stmt int, sql string) error {
	return func(ctx context.Context, tx, stmt int, sql string) error {
		if tx == 2 && stmt == 1 && !strings.Contains(sql, "UPDATE service_repair_ranges") {
			return form(ctx)
		}
		return nil
	}
}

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

// closingWriteMiss is the miss of a cell whose closing lifecycle write — the release, completion,
// failure or unrecomputable mark that follows the batch under test — was refused for its own
// budget, "" otherwise. That write runs in a transaction of its own under the product's 100 ms cap
// (lifecycleWriteBound, standaloneLifecycle), and refusing it is the product's answer on a host that
// does not fit it there: the range stays running for its lease. A cell refused that way never showed
// what it asserts — how the batch's answer was classified and what the write records — so it runs
// again on a range of its own (untilTheHostKeepsUp). A code that classifies wrongly answers
// something else and fails the first attempt; one whose closing write cannot fit misses every one.
//
// After the batch's own client deadline the write cannot even start on the batch's connection: the
// batch's rollback runs on its ended context, so pgx closes that connection (the pool goes from 3
// connections to 2), and the write's BEGIN takes another one, idle through the batch's two
// seconds, which pgxpool pings before handing it out (idle over 1 s) — a round trip more inside the
// same 100 ms. Measured under ten `yes`: that release took 29–110 ms and was refused 2 times in 8,
// the releases after a 57014 or a 55P03, on the batch's own connection, 4–71 ms (iter-0232 round 5,
// open defect 11: `release repair range: store: slice budget exhausted`, and `… begin lifecycle
// write: timeout: context deadline exceeded`).
// leavingAFreshConnection is form, after which the cell's pool holds a connection used a moment
// ago. In the client-deadline form the scripted batch waits out its deadline — two seconds in which
// the cell's pool, unlike a live service's, is idle — and its rollback then closes its connection,
// so the closing write took a connection idle for the whole wait, which pgxpool pings first: one
// round trip more inside the write's 100 ms. At the gate's density that alone made twenty attempts
// in a row miss (iter-0232 round 6 gates: `leaderfence_repair_internal_test.go:160` and `:187`,
// `every one of 20 attempts missed`). The query runs before the batch answers, so before the write's
// deadline is fixed; the pool hands out its most recently used connection first.
func (c *repairCell) leavingAFreshConnection(form func(ctx context.Context) error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		err := form(ctx)
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = c.st.pool.Exec(fctx, `SELECT 1`)
		return err
	}
}

func closingWriteMiss(err error) string {
	if isLifecycleWriteRefusal(err) {
		return fmt.Sprintf("the closing lifecycle write was refused for its %s budget on this host: %v", lifecycleWriteBound, err)
	}
	return ""
}

// failAgain answers err, or — when err is a failure record the host refused for its 100 ms cap — the
// answer of the same record made again on the same range, for the same cause, until the host fits
// it. The run's answer says that it chose the failure record (its prefix); the record is what the
// cell asserts on. A fresh cell per refused record missed eleven times in a row at the gate's
// density (iter-0232 round 6 gates). A refused record can still have committed — the client net
// fired after the server's COMMIT — and making it again would count a second attempt (`attempts:2`,
// at density): such a run answered the refusal for a record that was written, which is the host's
// miss, answered as miss.
func (c *repairCell) failAgain(t *testing.T, err, cause error) (error, string) {
	t.Helper()
	ctx := sliceLoopContext(t)
	for n := 1; isLifecycleWriteRefusal(err) && strings.HasPrefix(err.Error(), "store: fail repair range:"); n++ {
		if ctx.Err() != nil {
			t.Fatalf("the failure record never fit in %d attempts: %v", n, err)
		}
		if cause == nil {
			t.Fatalf("a failure record without the batch's refusal: %v", err)
		}
		// A record cut by its client net may still be running on the server, and commit after any read
		// of the row here: the record made again then counts a second attempt (`attempts:2` after
		// `failure record 6 was refused …: timeout: context deadline exceeded` and a seventh that fit,
		// iter-0232 round 6 gates). Only a record refused before it was sent, or rolled back by the
		// server's own bound, is surely unwritten; a cut one is the host's miss.
		if errors.Is(err, context.DeadlineExceeded) {
			return err, fmt.Sprintf("the failure record was cut by its client net and may still commit on the server: %v", err)
		}
		if got := c.row(t); got.attempts > 0 {
			return err, fmt.Sprintf("the refused failure record had committed on this host (attempts %d): %v", got.attempts, err)
		}
		t.Logf("failure record %d was refused for its %s budget on this host, again: %v", n, lifecycleWriteBound, err)
		r := c.r
		if e := c.st.pool.QueryRow(ctx, `SELECT COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id = $1`, r.ID).
			Scan(&r.Cursor); e != nil && !noRows(e) {
			t.Fatalf("read the durable cursor: %v", e)
		}
		err = c.st.failRepairRange(ctx, c.db, r, r.Cursor, cause, standaloneLifecycle.writeDeadline(time.Now()))
	}
	return err, ""
}

// closeAgain answers err, or — when err is a release or a completion the host refused for its 100 ms
// cap — the answer of the same write made again on the same range until the host fits it. The run's
// answer already says which write it chose (its prefix); runRepairRangeOn with the slice spent goes
// straight to a release at the range's durable cursor, and with the cursor at the range's end
// straight to a completion, which are those writes. A fresh cell per refused write needed twenty
// attempts in a row to fit at least once, and at the gate's density that failed (`every one of 20
// attempts missed`, iter-0232 round 6 gates); the writes repeat here on a context that only stops a
// hang. A failure record is not repeated this way: a spent slice releases.
func (c *repairCell) closeAgain(t *testing.T, err error) error {
	t.Helper()
	ctx := sliceLoopContext(t)
	for n := 1; isLifecycleWriteRefusal(err); n++ {
		complete := strings.HasPrefix(err.Error(), "store: complete repair range:")
		if !complete && !strings.HasPrefix(err.Error(), "store: release repair range:") {
			return err
		}
		if ctx.Err() != nil {
			t.Fatalf("the closing write never fit in %d attempts: %v", n, err)
		}
		t.Logf("closing write %d was refused for its %s budget on this host, again: %v", n, lifecycleWriteBound, err)
		r := c.r
		if complete {
			r.Cursor = r.To
		} else if e := c.st.pool.QueryRow(ctx, `SELECT COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id = $1`, r.ID).
			Scan(&r.Cursor); e != nil && !noRows(e) {
			t.Fatalf("read the durable cursor: %v", e)
		}
		err = c.st.runRepairRangeOn(ctx, c.db, r, time.Now(), standaloneLifecycle)
	}
	return err
}

// I8: a batch refused in flight after progress — 57014, 55P03 or the batch's own client deadline —
// releases the range at its cursor with no attempt and no backoff, and the slice answers no error.
// On 1840985f only 57014 did; a 55P03 and a client deadline failed the range.
func TestABatchRefusedInFlightAfterProgressReleasesTheRange(t *testing.T) {
	for _, f := range inFlightForms {
		t.Run(f.name, func(t *testing.T) {
			untilTheHostKeepsUp(t, func(int) string {
				c := newRepairCell(t, 4)
				before := c.row(t)
				// The refusal is scripted into the second transaction, the batch after the first one
				// committed. A host that refused the first batch itself made the closing write the second
				// transaction, and the script answered for it (iter-0232 round 6 gates, at density:
				// `answered store: release repair range: ERROR: injected 55P03`): the case's progress
				// never happened, and the attempt is the host's.
				var progressed atomic.Bool
				c.db.onCommit = func(n int) {
					if n == 1 {
						progressed.Store(true)
					}
				}
				var refused atomic.Bool
				form := c.leavingAFreshConnection(f.form)
				c.db.onStatement = inTheSecondBatch(func(ctx context.Context) error {
					refused.Store(true)
					return form(ctx)
				})
				err := c.run(c.ctx, 2*time.Second)
				if !progressed.Load() {
					return fmt.Sprintf("the first batch did not commit on this host: %v", err)
				}
				if !refused.Load() {
					return fmt.Sprintf("the second batch sent no statement on this host (its slice was spent): %v", err)
				}
				err = c.closeAgain(t, err)
				if err != nil {
					t.Fatalf("a batch refused in flight after progress answered %v, want no error", err)
				}
				got := c.row(t)
				if got.state != "pending" || got.attempts != 0 || !got.nextAttempt.Equal(before.nextAttempt) {
					t.Fatalf("range %+v after the refusal, want pending with no attempt and no backoff (next attempt %s)", got, before.nextAttempt)
				}
				return ""
			})
		})
	}
}

// I8: the first batch of one bucket refused in flight fails the range, as today (D-0267's
// limitation); the slice is an error, not a budget refusal, and its answer still carries the
// server's error. On 1840985f the answer carried no marker and read as a budget refusal.
func TestAFirstBucketRefusedInFlightFailsTheRange(t *testing.T) {
	for _, f := range inFlightForms {
		t.Run(f.name, func(t *testing.T) {
			untilTheHostKeepsUp(t, func(int) string {
				c := newRepairCell(t, 4)
				var refusal error
				form := c.leavingAFreshConnection(f.form)
				c.db.onStatement = refuseAt(1, func(ctx context.Context) error {
					refusal = form(ctx)
					return refusal
				})
				err, miss := c.failAgain(t, c.run(c.ctx, 2*time.Second), refusal)
				if miss != "" {
					return miss
				}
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
				return ""
			})
		})
	}
}

// I8, a regression guard: a first batch of one bucket refused BEFORE a statement — the envelope
// found no time left and sent nothing — releases the range with no attempt.
func TestAFirstBucketRefusedBeforeAStatementReleasesTheRange(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		c := newRepairCell(t, 4)
		c.db.onStatement = refuseAt(1, answer(errSliceBudget))
		err := c.closeAgain(t, c.run(c.ctx, 2*time.Second))
		if err != nil {
			t.Fatalf("a batch refused before a statement answered %v, want no error", err)
		}
		if got := c.row(t); got.state != "pending" || got.attempts != 0 {
			t.Fatalf("range %+v, want released with no attempt", got)
		}
		return ""
	})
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
	untilTheHostKeepsUp(t, func(int) string {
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
		if miss := closingWriteMiss(err); miss != "" {
			return miss
		}
		if err == nil || IsSliceBudgetRefusal(err) || !strings.HasPrefix(err.Error(), "store: fail repair range:") {
			t.Fatalf("answer %v, want an error under the failing record's prefix", err)
		}
		return ""
	})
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
	// Each case's closing write runs under the 100 ms cap: one the host refused is made again on the
	// same range until it fits (closeAgain).
	noError := func(t *testing.T, c *repairCell, err error) string {
		t.Helper()
		if err = c.closeAgain(t, err); err != nil {
			t.Fatalf("answer %v, want none", err)
		}
		return ""
	}
	t.Run("completion", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 1)
			// The completion follows the one batch; a host that refused the batch made the second
			// transaction a failing record instead (iter-0232 round 6 gates, at density: `answer store:
			// fail repair range: store: begin lifecycle write: context deadline exceeded, want none`),
			// and the case was never met.
			var committed atomic.Bool
			c.db.onCommit = func(n int) {
				if n == 1 {
					committed.Store(true)
				}
			}
			c.db.onBegin = gone(c, t, 2)
			err := c.run(c.ctx, 2*time.Second)
			if !committed.Load() {
				return fmt.Sprintf("the batch did not commit on this host: %v", err)
			}
			return noError(t, c, err)
		})
	})
	// The first batch must commit inside the slice for the remainder to be spent after it. At the
	// gate's density a first batch of one bucket did not fit 600 ms: it was refused in flight, its
	// failing record found the range gone, and the run answered the batch's refusal (iter-0232 round 6
	// gates: `answer timeout: context deadline exceeded, want none`, also 57014 at `compute
	// sealed_through`, `read clock`, `re-read maintenance generation`, `advance cursor`). An attempt
	// whose first batch did not commit never reached the release under test and is the host's miss;
	// the slice is 2 s so that a loaded host meets the release.
	t.Run("release for a spent remainder", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 4)
			const within = 2 * time.Second
			deadline := time.Now().Add(within)
			var committed atomic.Bool
			c.db.onCommit = func(n int) {
				if n == 1 {
					committed.Store(true)
					time.Sleep(time.Until(deadline))
				}
			}
			c.db.onBegin = gone(c, t, 2)
			err := c.st.runRepairRangeOn(c.ctx, c.db, c.r, deadline, standaloneLifecycle)
			if !committed.Load() && IsSliceBudgetRefusal(err) {
				return fmt.Sprintf("the first batch did not commit inside the %s slice on this host: %v", within, err)
			}
			return noError(t, c, err)
		})
	})
	t.Run("release after a batch refused for its budget", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 4)
			c.db.onStatement = refuseAt(1, answer(errSliceBudget))
			c.db.onBegin = gone(c, t, 2)
			return noError(t, c, c.run(c.ctx, 2*time.Second))
		})
	})
	t.Run("release after a superseded range", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 4)
			c.db.onStatement = refuseAt(1, answer(ErrRangeSuperseded))
			c.db.onBegin = gone(c, t, 2)
			return noError(t, c, c.run(c.ctx, 2*time.Second))
		})
	})
}

// expiringContext is a caller's context whose deadline arrives when the test says so: Done closes
// and Err answers context.DeadlineExceeded once expire is called, as a context.WithTimeout does when
// its time is up. Values come from its parent.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext(parent context.Context) *expiringContext {
	return &expiringContext{Context: parent, done: make(chan struct{})}
}

func (c *expiringContext) expire() { c.once.Do(func() { close(c.done) }) }

func (c *expiringContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// I8, the stop: the repair's caller's context ends — cancelled in one case, expired in the other —
// while a batch runs. The repair writes no closing record, leaves the range running for its lease,
// and answers an error that wraps the context's. On 1840985f it sent a closing record on the ended
// context.
//
// Both stops are scripted into the second transaction, the batch after the first one committed. A
// host that refused the first batch itself made a closing record the second transaction, so the stop
// fell on that record or on nothing (iter-0232 round 6 gates, at density: `answer store: fail repair
// range: store: begin lifecycle write: timeout: context deadline exceeded, want one that wraps
// context.Canceled`): such an attempt never ran the case and is the host's miss. So is one whose
// first batch spent the slice, so that the second was refused before its first statement and the
// stop never came (`answer <nil>, want one that wraps context.Canceled`).
func TestARepairWhoseCallerStoppedWritesNoClosingRecord(t *testing.T) {
	progressedFirst := func(c *repairCell) *atomic.Bool {
		var progressed atomic.Bool
		c.db.onCommit = func(n int) {
			if n == 1 {
				progressed.Store(true)
			}
		}
		return &progressed
	}
	t.Run("cancelled", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 4)
			progressed := progressedFirst(c)
			ctx, cancel := context.WithCancel(c.ctx)
			defer cancel()
			var stopped atomic.Bool
			c.db.onStatement = inTheSecondBatch(func(context.Context) error {
				stopped.Store(true)
				cancel()
				return fmt.Errorf("store: key-share the tenant: %w", context.Canceled)
			})
			err := c.run(ctx, 2*time.Second)
			if !progressed.Load() {
				return fmt.Sprintf("the first batch did not commit on this host: %v", err)
			}
			if !stopped.Load() {
				return fmt.Sprintf("the second batch sent no statement on this host (its slice was spent): %v", err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("answer %v, want one that wraps context.Canceled", err)
			}
			if n := c.db.beginCount(); n != 2 {
				t.Fatalf("%d transactions were begun, want the two batches and no closing record", n)
			}
			if got := c.row(t); got.state != "running" || got.attempts != 0 {
				t.Fatalf("range %+v, want running for its lease", got)
			}
			return ""
		})
	})
	// The caller's context expires while the SECOND batch runs. It was a 500 ms timeout from the
	// call, which assumed the first batch committed inside it; at the gate's density the first batch
	// did not, the stop came in it, and the run began one transaction (iter-0232 round 6 gates:
	// `1 transactions were begun, want the two batches and no closing record`). The context now
	// expires at the second batch's first statement, the moment the case is about, whatever the host
	// took to get there; it answers context.DeadlineExceeded as a deadline does.
	t.Run("expired", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			c := newRepairCell(t, 4)
			progressed := progressedFirst(c)
			ctx := newExpiringContext(c.ctx)
			var stopped atomic.Bool
			c.db.onStatement = inTheSecondBatch(func(bctx context.Context) error {
				stopped.Store(true)
				ctx.expire()
				<-bctx.Done()
				return fmt.Errorf("timeout: %w", bctx.Err())
			})
			err := c.run(ctx, 5*time.Second)
			if !progressed.Load() {
				return fmt.Sprintf("the first batch did not commit on this host: %v", err)
			}
			if !stopped.Load() {
				return fmt.Sprintf("the second batch sent no statement on this host (its slice was spent): %v", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("answer %v, want one that wraps context.DeadlineExceeded", err)
			}
			if n := c.db.beginCount(); n != 2 {
				t.Fatalf("%d transactions were begun, want the two batches and no closing record", n)
			}
			if got := c.row(t); got.state != "running" || got.attempts != 0 {
				t.Fatalf("range %+v, want running for its lease", got)
			}
			return ""
		})
	})
	// The stop under test is met at fence 3, the second batch's. On a loaded host the slice can end
	// before it: the claim, fence 1, runs under the product's 100 ms cap (lifecycleWriteBound) and is
	// refused for its budget at its statement or its commit — the slice then answers that refusal
	// ("store: slice budget exhausted", "store: claim repair range: …"; iter-0232 round 5, open
	// defect 12) and the caller's cancellation was never observed. That attempt says nothing about
	// the code and runs again. The attempts share one world: the queue is re-armed between them
	// (rearmRepairQueue, which also waits for a refused claim's backend) and its cursor put back, so
	// every attempt has the range's four buckets ahead of it and a fence 3 to reach; the fence count
	// is the attempt's own; they run on a context that only stops a hang, as untilWithinBudget does
	// for every other step under the 100 ms cap.
	//
	// What an attempt reached is read from what it sent, not from its timing: the recorder sees
	// every fence statement the traced store sent. A slice that met the stop must answer it — the
	// three fence statements of the claim, the first batch and the stopped one sent, none after: a
	// code that writes a closing record or answers anything else fails the first attempt that meets
	// it. A slice that did not meet it is the host's miss only when it shows the miss: a refusal for
	// its budget, or a nil answer whose two fence statements were the claim and the closing record
	// of a range released untouched (the first batch refused before it sent anything, or no time
	// left for it). Any other answer without the stop — a slice that sent no fence statement, a
	// range completed or failed — is the code's, and fails at once (iter-0232 round 7: a nil answer
	// was taken for a miss whatever the slice sent, and a slice that called no fence at all skipped
	// after five minutes). Five minutes of misses is a failure too: a host on which no claim fits
	// in that time is no host this suite can judge the stop on, and a skip would hide a code that
	// never reaches it.
	t.Run("the fenced slice hands it up", func(t *testing.T) {
		st, setupCtx, dsn := fenceStore(t)
		ctx := sliceLoopContext(t)
		f := adoptedService(t, st, setupCtx)
		base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
		materializeFrom(t, st, setupCtx, f, base)
		if err := st.EnqueueRepairRange(setupCtx, f.projectID, f.serviceID, base, base.Add(4*time.Minute), ReasonBackfill); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		snap, err := snapshotRepairQueue(ctx, st)
		if err != nil {
			t.Fatalf("snapshot the repair queue: %v", err)
		}
		if len(snap) != 1 {
			t.Fatalf("%d queued ranges, want the one this test enqueued", len(snap))
		}
		var rangeID string
		var cursor0 *time.Time
		var from0 time.Time
		if err := st.pool.QueryRow(ctx,
			`SELECT id, cursor_at, COALESCE(cursor_at, range_start) FROM service_repair_ranges`).Scan(&rangeID, &cursor0, &from0); err != nil {
			t.Fatalf("read the range: %v", err)
		}
		rec := &stmtRecorder{}
		tst := tracedStore(t, ctx, dsn, rec, 0)
		ls := leadWithinItsBound(t, tst, ctx, LeaderHolderScheduler)
		const missFor, hangAfter = 5 * time.Minute, 2 * time.Minute
		began := time.Now()
		for try := 1; ; try++ {
			if time.Since(began) > missFor {
				t.Fatalf("in %s and %d attempts no attempt on this host reached fence 3, the stop under test, each one refused for its budget before it",
					time.Since(began).Round(time.Second), try-1)
			}
			if try > 1 {
				if err := rearmRepairQueue(ctx, st, snap); err != nil {
					t.Fatalf("re-arm the repair queue: %v", err)
				}
				// A miss may have committed a batch before its budget ran out; the cursor goes back
				// with the rest, so the range never runs short of the batches fence 3 needs.
				if _, err := st.pool.Exec(ctx, `UPDATE service_repair_ranges SET cursor_at = $2 WHERE id = $1`, rangeID, cursor0); err != nil {
					t.Fatalf("put the cursor back: %v", err)
				}
			}
			cctx, cancel := context.WithCancel(ctx)
			var stopped atomic.Bool
			first := tst.sh().fenceCount.Load()
			tst.setLeaderHooks(&leaderTestHooks{beforeFence: func(n int) {
				if int64(n)-first == 3 && stopped.CompareAndSwap(false, true) {
					cancel()
				}
			}})
			rec.start()
			attempt := time.Now()
			worked, err := ls.RunServiceRepairSlice(cctx, time.Now().Add(5*time.Second))
			recs := rec.stop()
			cancel()
			if took := time.Since(attempt); took > hangAfter {
				t.Fatalf("attempt %d took %s: a slice under a 5 s deadline hung (answer %v)", try, took, err)
			}
			fences := 0
			for _, r := range recs {
				if isFenceStatement(r.sql) {
					fences++
				}
			}
			hooked := tst.sh().fenceCount.Load() - first
			if !stopped.Load() {
				switch {
				case err != nil && (isBudgetRefusal(err) || IsSliceBudgetRefusal(err) || pgErrCode(err) == "55P03"):
					// The claim refused for its 100 ms, or the first batch of one bucket refused in
					// flight and its range failed or released, the closing record maybe refused too
					// (`answer store: fail repair range: store: slice budget exhausted, want one that
					// wraps context.Canceled`, round 6 gates): the host's answer, not the stop's.
					t.Logf("attempt %d: refused for its budget before fence 3 (%d fence statements), again: %v", try, fences, err)
					continue
				case err == nil:
					if miss := releasedBeforeTheFirstBatch(ctx, st, rangeID, from0, snap[0].attempts, worked, fences, hooked); miss != "" {
						t.Fatalf("attempt %d answered nil without meeting the stop at fence 3: %s", try, miss)
					}
					t.Logf("attempt %d: the claim and the release of an untouched range, no batch, again", try)
					continue
				}
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("answer %v (stop met: %v, %d fence statements), want one that wraps context.Canceled", err, stopped.Load(), fences)
			}
			if fences != 3 || hooked != 3 {
				t.Fatalf("%d fence statements sent and %d fenced openings, want 3 of each: the claim, the first batch and the stopped one, no closing record after it",
					fences, hooked)
			}
			var state string
			if err := st.pool.QueryRow(ctx, `SELECT state FROM service_repair_ranges WHERE service_id = $1`, f.serviceID).Scan(&state); err != nil || state != "running" {
				t.Fatalf("range state %q (%v), want running", state, err)
			}
			if _, lost := ls.Lost(); lost {
				t.Fatal("a stop lost the leadership")
			}
			return
		}
	})
}

// releasedBeforeTheFirstBatch is "" when a slice that answered nil without the stop shows that its
// budget ended it before fence 3: it claimed the range (fence 1) and its closing record released it
// (fence 2), untouched — pending, its attempts unchanged and its cursor where it was — so no batch
// committed and none sent its fence. Anything else is said: what the slice did instead.
func releasedBeforeTheFirstBatch(ctx context.Context, st *Store, rangeID string, from0 time.Time, attempts0 int,
	worked bool, fences int, hooked int64) string {
	if !worked {
		return "it claimed nothing from a queue that held a claimable range"
	}
	if fences != 2 || hooked != 2 {
		return fmt.Sprintf("it sent %d fence statements in %d fenced openings, where a slice its budget stopped before the first batch sends 2: the claim and the release", fences, hooked)
	}
	var state string
	var attempts int
	var cursor time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT state, attempts, COALESCE(cursor_at, range_start) FROM service_repair_ranges WHERE id = $1`, rangeID).
		Scan(&state, &attempts, &cursor); err != nil {
		return fmt.Sprintf("the range could not be read: %v", err)
	}
	if state != "pending" || attempts != attempts0 || !cursor.Equal(from0) {
		return fmt.Sprintf("its range is %s with %d attempts and its cursor at %s (from %s), not released untouched",
			state, attempts, cursor.UTC().Format(time.RFC3339), from0.UTC().Format(time.RFC3339))
	}
	return ""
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
	// The budget leaves the lock bound room to speak first. Inside DecideGate a statement's lock bound is
	// min(what is left, repairLockTimeout = 3 s) and its client deadline is the budget itself; with a
	// 5 s budget a host that spent two seconds before the tenant's key-share left both at the same
	// instant, and the client net cut first (iter-0232 round 6 gates: `DecideGate answered store: gate
	// decision budget exceeded: store: key-share the tenant: timeout: context deadline exceeded`). The
	// test is about which answer a server lock timeout gives, so it gives the 3 s lock bound a budget it
	// cannot reach on any host this suite runs on.
	_, err := st.DecideGate(ctx, f.projectID, f.serviceID, 30*time.Second)
	_ = blocker.Rollback(ctx)
	if pgErrCode(err) != "55P03" || errors.Is(err, ErrGateBudgetExceeded) {
		t.Fatalf("DecideGate answered %v, want the 55P03 itself and not ErrGateBudgetExceeded", err)
	}
}
