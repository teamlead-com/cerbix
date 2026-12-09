package store

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0220, the owner's ruling on the review: the deletions and the hot and batch paths that the
// tenant-first lock order does not cover run their transaction again when PostgreSQL picks it as a
// deadlock victim (40P01), at most deadlockAttempts runs in all (deadlock_retry.go).
//
// Each case forces a REAL deadlock in which the path under test is the victim, with no seam in the
// product code beyond the attempt counter. A COUNTER transaction plays the other side:
//
//  1. it raises its own deadlock_timeout to 10 s and locks the row X the path reaches late;
//  2. the path starts, takes its early lock Y and queues behind the counter for X — the test waits
//     until it is queued, following pg_blocking_pids from the counter's backend;
//  3. the counter asks for Y and queues behind the path.
//
// That is a cycle. The path began waiting first and runs the deadlock check after the default 1 s;
// the counter would run its own only after 10 s, so the path is the one PostgreSQL aborts. When the
// counter's statement returns (the path's first run has rolled back), the counter rolls back too, and
// the path's second run goes through; that run is held until the counter's statement has returned,
// so it cannot take Y first and close the cycle again. Without the retry the path answers 40P01.

// deadlockCounter is the counter transaction's two statements: the late row X it holds before the
// path starts, and the path's early row Y it asks for once the path waits on it.
type deadlockCounter struct {
	first, second lockOrderHold
}

// countAttempts installs the store's attempt seam and returns the highest attempt number seen.
func countAttempts(t *testing.T, st *Store) *atomic.Int32 {
	t.Helper()
	var highest atomic.Int32
	st.deadlockAttempt = func(attempt int) {
		for {
			cur := highest.Load()
			if int32(attempt) <= cur || highest.CompareAndSwap(cur, int32(attempt)) {
				return
			}
		}
	}
	t.Cleanup(func() { st.deadlockAttempt = nil })
	return &highest
}

// forceDeadlockVictim runs the three steps above and returns what the path answered and how many runs
// it took. It fails the test when the interleaving was not forced: the path never queued behind the
// counter, or the counter, not the path, was the victim while the cycle closed in time for the
// path's deadlock check.
//
// PostgreSQL runs a waiting backend's deadlock check ONCE, deadlock_timeout after the wait began. The
// path is the victim only when the counter has begun waiting for Y before the path's check runs; a
// host that keeps the counter from sending its second statement for longer than that (the test's
// poll, the counter's round trip and its backend's start all wait for a core) lets the path's one
// check find no cycle, and the counter's own check, 10 s later, finds it and aborts the counter
// (iter-0232 round 6 gates: `the counter, not the path, was the deadlock victim: the interleaving was
// not forced`, about 1 in 300 at the gate's density). The path then ran once, unopposed, and the
// case's world is spent. That is the host's miss, answered as miss, measured on the server's own clock
// (pg_locks.waitstart of both waits against the path's deadlock_timeout); the caller runs the case
// again on a world of its own (untilTheHostKeepsUp). A counter that is the victim although it began
// waiting inside the path's deadlock_timeout is still a failure.
func forceDeadlockVictim(t *testing.T, st *Store, ctx context.Context, c deadlockCounter,
	path func(ctx context.Context) error) (pathErr error, attempts int, miss string) {
	t.Helper()
	highest := countAttempts(t, st)
	counter, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = counter.Rollback(ctx) }()
	// The path's second run starts only once the counter's second statement has returned — the
	// counter then holds both rows and waits on nothing, so the second run queues behind it and
	// goes through when it rolls back. Without this the second run raced the counter for the early
	// row Y: the first run's abort wakes the counter, but on a loaded host the retry, started at
	// once, can lock Y before the counter's backend gets a core to take it; the counter then queues
	// behind that run, which reaches X — the same cycle again, and the path, whose deadlock check
	// still fires first, is the victim a second time and runs three times (iter-0232 round 5, open
	// defect 13: `the path ran 3 time(s); a forced victim runs exactly twice`). The product's retry
	// was right to run again; the test forces ONE deadlock and must not let its own counter close a
	// second one.
	counterReturned := make(chan struct{})
	var counterOnce sync.Once
	counterDone := func() { counterOnce.Do(func() { close(counterReturned) }) }
	defer counterDone()
	countAttempt := st.deadlockAttempt
	st.deadlockAttempt = func(attempt int) {
		countAttempt(attempt)
		if attempt > 1 {
			select {
			case <-counterReturned:
			case <-ctx.Done():
			}
		}
	}
	if _, err := counter.Exec(ctx, `SET LOCAL deadlock_timeout = '10s'`); err != nil {
		t.Fatalf("set the counter's deadlock_timeout (this test requires a superuser role or the SET privilege on deadlock_timeout): %v", err)
	}
	var pid int
	if err := counter.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if tag, err := counter.Exec(ctx, c.first.sql, c.first.arg); err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("the counter's first row (%s): %v (%d rows)", c.first.sql, err, tag.RowsAffected())
	}
	done := make(chan error, 1)
	go func() { done <- path(ctx) }()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
		if !ok && err == nil {
			_ = counter.Rollback(ctx)
			t.Fatalf("the path never queued behind the counter (it answered %v): the interleaving was not forced", <-done)
		}
		t.Fatal(err)
	}
	// When the path began waiting, on the server's clock, and how long its deadlock check waits.
	var pathWait time.Time
	var pathTimeout string
	if err := st.pool.QueryRow(ctx, `
		SELECT min(waitstart), current_setting('deadlock_timeout') FROM pg_locks
		 WHERE NOT granted AND $1 = ANY (pg_blocking_pids(pid))`, pid).Scan(&pathWait, &pathTimeout); err != nil {
		t.Fatalf("read the path's wait: %v", err)
	}
	// The counter's own wait for Y, read while it waits: it is the victim only by its own check, 10 s
	// after that wait began, so a counter that is aborted has been seen waiting.
	var counterWait atomic.Pointer[time.Time]
	watching := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			var at *time.Time
			if err := st.pool.QueryRow(ctx, `SELECT min(waitstart) FROM pg_locks WHERE pid = $1 AND NOT granted`, pid).Scan(&at); err == nil && at != nil {
				counterWait.Store(at)
				return
			}
			select {
			case <-watching:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	_, err = counter.Exec(ctx, c.second.sql, c.second.arg)
	close(watching)
	<-watched
	counterDone()
	if err != nil {
		if isDeadlockError(err) {
			_ = counter.Rollback(ctx)
			pathErr = <-done
			limit := parsePgDuration(pathTimeout)
			at := counterWait.Load()
			if at != nil && limit > 0 && at.Sub(pathWait) >= limit {
				return pathErr, int(highest.Load()), fmt.Sprintf(
					"the counter began waiting %s after the path, past the path's one deadlock check at %s: the path ran unopposed (%v)",
					at.Sub(pathWait), limit, pathErr)
			}
			t.Fatalf("the counter, not the path, was the deadlock victim: the interleaving was not forced (counter waiting from %v, path from %s, path deadlock_timeout %s)",
				at, pathWait, pathTimeout)
		}
		t.Fatalf("the counter's second row (%s): %v", c.second.sql, err)
	}
	if err := counter.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	pathErr = <-done
	return pathErr, int(highest.Load()), ""
}

// raceCtx is a subtest's own budget. The waits above follow it, not a wall clock of their own.
func raceCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// assertRetriedOnce is the green half of every case: the path succeeded, and only because it ran a
// second time.
func assertRetriedOnce(t *testing.T, err error, attempts int) {
	t.Helper()
	if err != nil {
		t.Fatalf("the deadlock victim answered %v; it must run again and succeed (attempts %d)", err, attempts)
	}
	if attempts != 2 {
		t.Fatalf("the path ran %d time(s); a forced victim runs exactly twice", attempts)
	}
}

func retryCountRows(t *testing.T, st *Store, ctx context.Context, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// The five deletions: a deletion picked as the victim completes and its rows are gone.
func TestDeletionsCompleteWhenPickedAsTheDeadlockVictim(t *testing.T) {
	t.Run("DeleteProject", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "victim-project")
			// The cascade reaches the monitor holding the project; the counter holds the monitor and asks
			// for the project.
			err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
				first:  holdMonitor(m.ID),
				second: lockOrderHold{`SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, lt.project},
			}, func(ctx context.Context) error { return st.DeleteProject(ctx, lt.org, lt.project, fixtureActor) })
			if miss != "" {
				return miss
			}
			assertRetriedOnce(t, err, attempts)
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM projects WHERE id = $1`, lt.project); n != 0 {
				t.Fatal("the project is still there")
			}
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1`, m.ID); n != 0 {
				t.Fatal("the project's monitor is still there")
			}
			return ""
		})
	})

	t.Run("DeleteOrganization", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
				first:  holdProject(lt.project),
				second: lockOrderHold{`SELECT 1 FROM organizations WHERE id = $1 FOR KEY SHARE`, lt.org},
			}, func(ctx context.Context) error { return st.DeleteOrganization(ctx, lt.org, fixtureActor) })
			if miss != "" {
				return miss
			}
			assertRetriedOnce(t, err, attempts)
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM organizations WHERE id = $1`, lt.org); n != 0 {
				t.Fatal("the organization is still there")
			}
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM projects WHERE id = $1`, lt.project); n != 0 {
				t.Fatal("the organization's project is still there")
			}
			return ""
		})
	})

	t.Run("DeleteMonitorByPrincipal", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "victim-monitor")
			// The deletion locks the monitor, then its cascade reaches the schedule row.
			err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
				first:  lockOrderHold{`SELECT 1 FROM monitor_schedule WHERE monitor_id = $1 FOR UPDATE`, m.ID},
				second: lockOrderHold{`SELECT 1 FROM monitors WHERE id = $1 FOR KEY SHARE`, m.ID},
			}, func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, m.ID, lt.actor) })
			if miss != "" {
				return miss
			}
			assertRetriedOnce(t, err, attempts)
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1`, m.ID); n != 0 {
				t.Fatal("the monitor is still there")
			}
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM audit_logs WHERE action = $1`, string(MonitorAuditDelete)); n != 1 {
				t.Fatalf("%d delete audit rows, want exactly 1 — the rolled-back run must leave none", n)
			}
			return ""
		})
	})

	t.Run("DeleteService", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			svc := newLockOrderService(t, st, ctx, lt.project, "victim-service")
			if _, err := st.pool.Exec(ctx, `INSERT INTO service_bucket_ingest (service_id, project_id, bucket_start, ingest_generation)
				 VALUES ($1, $2, date_bin('1 minute', now(), 'epoch'::timestamptz), 1)`, svc.ID, lt.project); err != nil {
				t.Fatal(err)
			}
			// The deletion locks the service, then its cascade reaches the ingest row.
			err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
				first:  lockOrderHold{`SELECT 1 FROM service_bucket_ingest WHERE service_id = $1 FOR UPDATE`, svc.ID},
				second: lockOrderHold{`SELECT 1 FROM services WHERE id = $1 FOR KEY SHARE`, svc.ID},
			}, func(ctx context.Context) error { return st.DeleteService(ctx, lt.project, svc.ID, fixtureActor) })
			if miss != "" {
				return miss
			}
			assertRetriedOnce(t, err, attempts)
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM services WHERE id = $1`, svc.ID); n != 0 {
				t.Fatal("the service is still there")
			}
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM audit_logs WHERE action = 'service.deleted'`); n != 1 {
				t.Fatalf("%d delete audit rows, want exactly 1", n)
			}
			return ""
		})
	})

	t.Run("DeleteUser", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			lt := newLockOrderTenant(t, st, ctx, "")
			// The deletion locks the user, then its cascade reaches the membership.
			err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
				first:  lockOrderHold{`SELECT 1 FROM memberships WHERE user_id = $1 FOR UPDATE`, lt.user},
				second: lockOrderHold{`SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, lt.user},
			}, func(ctx context.Context) error { return st.DeleteUser(ctx, lt.user, fixtureActor) })
			if miss != "" {
				return miss
			}
			assertRetriedOnce(t, err, attempts)
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM users WHERE id = $1`, lt.user); n != 0 {
				t.Fatal("the user is still there")
			}
			if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM memberships WHERE user_id = $1`, lt.user); n != 0 {
				t.Fatal("the user's membership is still there")
			}
			return ""
		})
	})
}

// A deletion that is not a victim runs once, and an error that is not 40P01 is not retried.
func TestTheDeadlockRetryRunsNothingElseAgain(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	highest := countAttempts(t, st)
	lt := newLockOrderTenant(t, st, ctx, "")
	if err := st.DeleteProject(ctx, lt.org, lt.project, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if got := highest.Load(); got != 1 {
		t.Fatalf("an uncontended deletion ran %d times", got)
	}
	highest.Store(0)
	if err := st.DeleteProject(ctx, lt.org, lt.project, fixtureActor); err != ErrNotFound {
		t.Fatalf("a second deletion answered %v, want ErrNotFound unchanged", err)
	}
	if got := highest.Load(); got != 1 {
		t.Fatalf("ErrNotFound was retried: %d runs", got)
	}
	// A cancelled context starts no further run.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	runs := 0
	err := st.retryOnDeadlock(cancelled, func() error {
		runs++
		_, err := st.pool.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'forced' USING ERRCODE = '40P01'; END $$`)
		return err
	})
	if !isDeadlockError(err) || runs != 1 {
		t.Fatalf("under a cancelled context: %d run(s), %v; want one run and the 40P01 unchanged", runs, err)
	}
	runs = 0
	err = st.retryOnDeadlock(ctx, func() error {
		runs++
		_, err := st.pool.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'forced' USING ERRCODE = '40P01'; END $$`)
		return err
	})
	if !isDeadlockError(err) || runs != deadlockAttempts {
		t.Fatalf("a path that always deadlocks: %d run(s), %v; want %d runs and the 40P01 unchanged", runs, err, deadlockAttempts)
	}
}

// ledgerReserved is a monitor with one reserved, unconfirmed window: the state between §7.4's reserve
// and its confirm.
func ledgerReserved(t *testing.T, st *Store, ctx context.Context, slug string) (domain.Monitor, ExpectationConfirm) {
	t.Helper()
	proj := seedLedgerProject(t, st, ctx, slug)
	m := ledgerMonitor(t, st, ctx, proj, slug, 60)
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Minute)
	backdateSchedule(t, st, ctx, m.ID, due)
	if n := mustAdvance(t, st, ctx, now, ExpectationAdvance{
		MonitorID: m.ID, JobID: ledgerJobA, NextDue: now.Add(time.Minute), IntervalInForce: 60,
		CarrierGeneration: domain.LedgerMinCarrier, ExpectedDue: due,
		ExpectedRevision: m.ExecutionRevision, Region: m.Region}); n != 1 {
		t.Fatalf("reserved %d windows, want 1", n)
	}
	return m, ExpectationConfirm{MonitorID: m.ID, DueAt: due, JobID: ledgerJobA, IssuedAt: now}
}

// §2a: the confirm comes after the publish, so it must not be lost to a deadlock.
func TestConfirmExpectationsCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := ledgerStore(t)
		ctx := raceCtx(t)
		m, item := ledgerReserved(t, st, ctx, "victim-confirm")
		confirmed := -1
		// The confirm locks the schedule row, then updates the window row.
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  lockOrderHold{`SELECT 1 FROM expected_runs WHERE monitor_id = $1 FOR UPDATE`, m.ID},
			second: lockOrderHold{`SELECT 1 FROM monitor_schedule WHERE monitor_id = $1 FOR UPDATE`, m.ID},
		}, func(ctx context.Context) error {
			n, err := st.ConfirmExpectations(ctx, item.IssuedAt, []ExpectationConfirm{item})
			confirmed = n
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if confirmed != 1 {
			t.Fatalf("confirmed %d windows, want 1", confirmed)
		}
		if w := readWindows(t, st, ctx, m.ID); len(w) != 1 || w[0].IssuedAt == nil {
			t.Fatalf("the window is not issued after the retried confirm: %+v", w)
		}
		if s := readSchedule(t, st, ctx, m.ID); s.LastIssuedAt == nil {
			t.Fatal("the schedule's last_issued_at did not move")
		}
		return ""
	})
}

// §2a: the confirm takes the schedule row before the window row, the order a monitor's deletion
// cascades in (monitor_schedule, then expected_runs). The deletion queues at the schedule row behind a
// holder; the confirm starts and queues too. In the old order the confirm already held the window row
// the deletion's cascade reaches next: 40P01, and one of them had to run again. Now the confirm queues
// holding nothing, the deletion commits, and neither runs twice.
func TestConfirmExpectationsTakesTheScheduleBeforeTheWindowLikeAMonitorDeletion(t *testing.T) {
	st, _ := ledgerStore(t)
	ctx := raceCtx(t)
	m, item := ledgerReserved(t, st, ctx, "order-confirm")
	lt := newLockOrderTenant(t, st, ctx, m.ProjectID)
	highest := countAttempts(t, st)
	confirmed := -1
	werr, derr := forceDeletionRace(t, st, ctx,
		lockOrderHold{`SELECT 1 FROM monitor_schedule WHERE monitor_id = $1 FOR UPDATE`, m.ID},
		func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, m.ID, lt.actor) },
		func(ctx context.Context) error {
			n, err := st.ConfirmExpectations(ctx, item.IssuedAt, []ExpectationConfirm{item})
			confirmed = n
			return err
		})
	if werr != nil || derr != nil {
		t.Fatalf("confirm %v; deletion %v", werr, derr)
	}
	if got := highest.Load(); got != 1 {
		t.Fatalf("a path ran %d times: the confirm and the deletion still deadlock, and only the retry hid it", got)
	}
	if confirmed != 0 {
		t.Fatalf("the confirm after the deletion confirmed %d windows, want 0", confirmed)
	}
	if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1`, m.ID); n != 0 {
		t.Fatal("the monitor is still there")
	}
}

// §2b: the reserve holds the schedule row, and its inserts' foreign-key check then asks for the
// monitor FOR KEY SHARE — the reverse of a monitor deletion.
func TestReserveExpectationsCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := ledgerStore(t)
		ctx := raceCtx(t)
		proj := seedLedgerProject(t, st, ctx, "victim-reserve")
		m := ledgerMonitor(t, st, ctx, proj, "victim-reserve", 60)
		now := time.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Minute)
		backdateSchedule(t, st, ctx, m.ID, due)
		item := ExpectationAdvance{MonitorID: m.ID, JobID: ledgerJobA, NextDue: now.Add(time.Minute), IntervalInForce: 60,
			CarrierGeneration: domain.LedgerMinCarrier, ExpectedDue: due, ExpectedRevision: m.ExecutionRevision,
			Region: m.Region, ReservedAt: now}
		var reserved []ExpectationReservation
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdMonitor(m.ID),
			second: lockOrderHold{`SELECT 1 FROM monitor_schedule WHERE monitor_id = $1 FOR UPDATE`, m.ID},
		}, func(ctx context.Context) error {
			r, _, err := st.ReserveExpectations(ctx, now, []ExpectationAdvance{item})
			reserved = r
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if len(reserved) != 1 || reserved[0].MonitorID != m.ID || !reserved[0].DueAt.Equal(due) {
			t.Fatalf("the retried reserve returned %+v, want the one window it was given", reserved)
		}
		if w := readWindows(t, st, ctx, m.ID); len(w) != 1 || w[0].JobID == nil || *w[0].JobID != ledgerJobA {
			t.Fatalf("windows after the retried reserve: %+v", w)
		}
		if s := readSchedule(t, st, ctx, m.ID); !s.NextDueAt.Equal(item.NextDue) {
			t.Fatalf("next_due_at %s, want %s", s.NextDueAt, item.NextDue)
		}
		return ""
	})
}

// §2b: the rollup's DELETE holds the daily rows, and its INSERT's foreign-key check then asks for the
// monitor — the reverse of a monitor deletion, which holds the monitor and cascades into them.
func TestRollupDailyAvailabilityCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		lt := newLockOrderTenant(t, st, ctx, "")
		m := newLockOrderMonitor(t, st, ctx, lt.project, "victim-rollup")
		today := time.Now().UTC().Truncate(24 * time.Hour)
		from := today.Add(-24 * time.Hour)
		for i, up := range []bool{true, false, true} {
			if err := st.InsertHeartbeat(ctx, domain.Heartbeat{MonitorID: m.ID, Ts: from.Add(time.Duration(10+i) * time.Hour), Up: up}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.RollupDailyAvailability(ctx, from, today); err != nil {
			t.Fatal(err)
		}
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdMonitor(m.ID),
			second: lockOrderHold{`SELECT 1 FROM heartbeats_daily WHERE monitor_id = $1 FOR UPDATE`, m.ID},
		}, func(ctx context.Context) error { return st.RollupDailyAvailability(ctx, from, today) })
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		var up, total int64
		if err := st.pool.QueryRow(ctx, `SELECT up, total FROM heartbeats_daily WHERE monitor_id = $1`, m.ID).Scan(&up, &total); err != nil {
			t.Fatalf("the daily row after the retried rollup: %v", err)
		}
		if up != 2 || total != 3 {
			t.Fatalf("daily row %d/%d, want 2/3", up, total)
		}
		return ""
	})
}

// §2b: the agent's backfill (POST /api/v1/agent/backfill) holds the monitor FOR KEY SHARE (the
// heartbeat insert's foreign key), and for a monitor in a service's SLI its ingest mark then asks for
// the service FOR KEY SHARE — the reverse of a deletion that cascades into services before monitors.
func TestRecordHistoricalResultsCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := declStore(t)
		ctx := raceCtx(t)
		f, m := declaredService(t, st, ctx)
		var effective time.Time
		if err := st.pool.QueryRow(ctx, `SELECT max(effective_at) FROM service_definition_revisions
			 WHERE service_id = $1 AND state = 'effective'`, f.serviceID).Scan(&effective); err != nil {
			t.Fatal(err)
		}
		ts := effective.Add(10 * time.Second)
		if ts.After(time.Now().Add(4 * time.Minute)) {
			t.Fatalf("the declaration takes effect at %s, too far ahead for a backfilled result", effective)
		}
		var inserted int
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdRow("services", f.serviceID),
			second: holdMonitor(m.ID),
		}, func(ctx context.Context) error {
			n, _, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{{MonitorID: m.ID, Ts: ts, Up: true}})
			inserted = n
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if inserted != 1 {
			t.Fatalf("the retried backfill inserted %d rows, want 1", inserted)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM heartbeats WHERE monitor_id = $1 AND ts = $2`, m.ID, ts); n != 1 {
			t.Fatalf("%d heartbeats at the backfilled instant, want 1", n)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM service_bucket_ingest WHERE service_id = $1`, f.serviceID); n != 1 {
			t.Fatalf("%d ingest marks, want 1 — the mark commits with the heartbeat", n)
		}
		return ""
	})
}

// §2d: EnqueueDueSLAReports locks its projects in id order. The projects are laid out so that the
// heap returns the higher id first; a holder keeps the lower id and then asks for the higher one. In
// heap order the batch held the higher id and waited for the lower: 40P01 (this batch is not
// retried). In id order the batch waits for the lower id holding nothing.
func TestEnqueueDueSLAReportsLocksProjectsInIDOrder(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		org, err := st.CreateOrganization(ctx, "sla-order", "SLA order")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, slug := range []string{"sla-a", "sla-b"} {
			p, err := st.CreateProject(ctx, org.ID, slug, slug)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, p.ID)
		}
		lo, hi := ids[0], ids[1]
		if hi < lo {
			lo, hi = hi, lo
		}
		// Updated higher first: the new row versions sit in the heap in that order.
		for _, id := range []string{hi, lo} {
			if _, err := st.pool.Exec(ctx, `UPDATE projects SET sla_report_weekly = true WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		var first string
		if err := st.pool.QueryRow(ctx, `SELECT id::text FROM projects WHERE sla_report_weekly LIMIT 1`).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if first != hi {
			t.Fatalf("the heap returns %s first, not the higher id %s: the layout this case needs did not hold", first, hi)
		}
		n := -1
		err, _, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdProject(lo),
			second: holdProject(hi),
		}, func(ctx context.Context) error {
			var err error
			n, err = st.EnqueueDueSLAReports(ctx)
			return err
		})
		if miss != "" {
			return miss
		}
		if err != nil {
			t.Fatalf("the SLA batch answered %v", err)
		}
		if n != 2 {
			t.Fatalf("enqueued %d reports, want 2", n)
		}
		return ""
	})
}

// resultRevision is the monitor's current execution_revision, the one a scheduled result must carry.
func resultRevision(t *testing.T, st *Store, ctx context.Context, monitorID string) int64 {
	t.Helper()
	var rev int64
	if err := st.pool.QueryRow(ctx, `SELECT execution_revision FROM monitors WHERE id = $1`, monitorID).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	return rev
}

// governingFrom is the effective_at of the service's first declaration: a heartbeat at or after it
// falls in a minute that declaration governs.
func governingFrom(t *testing.T, st *Store, ctx context.Context, serviceID string) time.Time {
	t.Helper()
	var at time.Time
	if err := st.pool.QueryRow(ctx, `SELECT min(effective_at) FROM service_definition_revisions
		 WHERE service_id = $1 AND state = 'effective'`, serviceID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// The hot result paths (iter-0220, the owner's ruling on review round 2): recording a result holds
// the monitor FOR UPDATE and, for a monitor in a service's SLI, then key-shares the service (the
// ingest mark's foreign key). The counter holds the service and asks for the monitor.
func TestRecordScheduledResultCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := declStore(t)
		ctx := raceCtx(t)
		f, m := declaredService(t, st, ctx)
		ts := governingFrom(t, st, ctx, f.serviceID).Add(10 * time.Second)
		hb := domain.Heartbeat{MonitorID: m.ID, Ts: ts, Up: true, ExecutionRevision: resultRevision(t, st, ctx, m.ID)}
		var out ResultOutcome
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdRow("services", f.serviceID),
			second: holdMonitor(m.ID),
		}, func(ctx context.Context) error {
			var err error
			out, err = st.RecordScheduledResult(ctx, hb)
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if !out.Inserted || !out.Applied {
			t.Fatalf("the retried result answered %+v, want it inserted and applied", out)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM heartbeats WHERE monitor_id = $1 AND ts = $2`, m.ID, ts); n != 1 {
			t.Fatalf("%d heartbeats at the result's instant, want 1", n)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM service_bucket_ingest WHERE service_id = $1`, f.serviceID); n != 1 {
			t.Fatalf("%d ingest marks, want 1 — the mark commits with the heartbeat", n)
		}
		return ""
	})
}

func TestRecordPushResultCompletesWhenPickedAsTheDeadlockVictim(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		lt := newLockOrderTenant(t, st, ctx, "")
		push, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: "victim-push",
			Type: domain.MonitorPush, IntervalSeconds: 60, FailureThreshold: 1, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		svc := newLockOrderService(t, st, ctx, lt.project, "victim-push")
		if _, _, err := st.PutServiceDeclaration(ctx, lt.project, svc.ID, domain.ServiceDeclaration{
			Monitors: []string{push.ID}, SLI: []string{push.ID}}, 0, DeclarationOptions{CreatedBy: "op"}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		receivedAt := governingFrom(t, st, ctx, svc.ID).Add(10 * time.Second)
		var out ResultOutcome
		err, attempts, miss := forceDeadlockVictim(t, st, ctx, deadlockCounter{
			first:  holdRow("services", svc.ID),
			second: holdMonitor(push.ID),
		}, func(ctx context.Context) error {
			var err error
			out, err = st.RecordPushResult(ctx, push.ID, false, "missed", receivedAt, time.Time{})
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if !out.Inserted || !out.Applied || out.Cur != domain.StatusDown {
			t.Fatalf("the retried ping answered %+v, want it inserted and applied as down", out)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM heartbeats WHERE monitor_id = $1 AND ts = $2`, push.ID, receivedAt); n != 1 {
			t.Fatalf("%d heartbeats at the ping's instant, want 1", n)
		}
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM service_bucket_ingest WHERE service_id = $1`, svc.ID); n != 1 {
			t.Fatalf("%d ingest marks, want 1", n)
		}
		// One transition, one event: the rolled-back run's outbox row went with it.
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM outbox_events WHERE topic = $1 AND payload->>'monitor_id' = $2`,
			domain.TopicMonitorTransition, push.ID); n != 1 {
			t.Fatalf("%d transition events, want exactly 1", n)
		}
		return ""
	})
}
