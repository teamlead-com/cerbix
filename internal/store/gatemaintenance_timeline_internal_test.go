package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// D10 — the ONE timeline of a pass, measured from passStart: creation [0, 12 s), removal
// [12 s, 27 s), release proof [27 s, 30 s]. Slices are enforced PER STATEMENT as a wall bound.
// These tests use the real clock where a statement must really block and an offset or fake
// clock where only the position in the timeline matters.

// stageLog records every hook invocation with its wall time and the session's bounds.
type stageLog struct {
	mu      sync.Mutex
	entries []stageEntry
}

type stageEntry struct {
	stage string
	at    time.Time
	st    time.Duration // statement_timeout in force, when read
	lt    time.Duration // lock_timeout in force, when read
}

func (l *stageLog) add(e stageEntry) {
	l.mu.Lock()
	l.entries = append(l.entries, e)
	l.mu.Unlock()
}

func (l *stageLog) snapshot() []stageEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]stageEntry(nil), l.entries...)
}

func (l *stageLog) first(prefix string) (stageEntry, bool) {
	for _, e := range l.snapshot() {
		if strings.HasPrefix(e.stage, prefix) {
			return e, true
		}
	}
	return stageEntry{}, false
}

func (l *stageLog) last(prefix string) (stageEntry, bool) {
	var out stageEntry
	found := false
	for _, e := range l.snapshot() {
		if strings.HasPrefix(e.stage, prefix) {
			out, found = e, true
		}
	}
	return out, found
}

// showBounds reads the bounds the pass set for the statement about to run, on the pass's own
// connection or transaction — the mechanism, not the code's arithmetic. One round trip: every one
// the hook adds sits between the bounds' derivation and the statement they bound, and on a loaded
// host it moved the statement's server bound past the client net (iter-0232 round 6 gates).
func showBounds(ctx context.Context, conn dbConn) (st, lt time.Duration, err error) {
	var s, l string
	if err := conn.QueryRow(ctx, `SELECT current_setting('statement_timeout'), current_setting('lock_timeout')`).Scan(&s, &l); err != nil {
		return 0, 0, err
	}
	return parsePgDuration(s), parsePgDuration(l), nil
}

// parsePgDuration parses SHOW's "10s" / "1500ms" / "0" spellings.
func parsePgDuration(s string) time.Duration {
	if s == "0" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return -1
	}
	return d
}

// recordingHooks logs every stage with the bounds in force. A stage's time is read when the hook is
// called, before the bounds are read: the statement's bounds were derived before the hook, and that
// read's round trip on a loaded host is not part of where the statement stands in the timeline.
func recordingHooks(log *stageLog) *gateMaintenanceHooks {
	return &gateMaintenanceHooks{beforeStatement: func(ctx context.Context, stage string, conn dbConn) error {
		at := time.Now()
		st, lt, err := showBounds(ctx, conn)
		if err != nil {
			return err
		}
		log.add(stageEntry{stage: stage, at: at, st: st, lt: lt})
		return nil
	}}
}

// §7 — create_max = 8 with EVERY attach blocked behind a held lock, including one started inside
// the last 2 s before the 12 s boundary: that attach is refused by its CLAMPED timeout at the
// boundary (not a full 2 s after it started), the first removal statement begins by t = 12 s (+ one
// tick of slack), and an eligible detach completes in the same pass once the lock is gone.
//
// Where the attaches fall in the slice is the host's: each blocked attach spends its 2 s
// lock_timeout, and each day's create and inspection what the host takes. On a loaded host the last
// attach began 2.12 s, 2.27 s and 2.81 s before the boundary — with the full 2 s it was owed — and
// the next day's create left too little slice for another attach, so no attach showed the clamp
// (iter-0232 round 5, open defect 10). The test now places one: when the day's shape check, the
// last statement before its attach, finds between 2 s and 4 s of creation slice left — this attach
// would end with less than 2 s left, too little for the next day's create and attach on a loaded
// host — the hook holds the pass until 1.5 s are left, so this attach starts inside the last 2 s. An
// attempt whose last attach still began 2 s or more before the boundary, in which no attach started,
// or whose statement the client net cut before the server's bound spoke (netFirst), is the host's
// miss (untilTheHostKeepsUp); a code that does not clamp fails on the first attempt that places one.
// What fits in the slice is not asserted — each attach is: refused by its own server bound, and the
// last one's bound equal to the remainder when it was derived (iter-0232 round 6 gates).
func TestGateMaintCreationEndsAtTheBoundaryAndRemovalBeginsByIt(t *testing.T) {
	const placedAt = 1500 * time.Millisecond // creation slice left when the placed attach starts
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := gateMaintStore(t)
		today := gateToday(t, st, ctx)
		for i := 1; i <= 7; i++ {
			dropGateDay(t, st, ctx, today.AddDate(0, 0, i))
		}
		eligible := today.AddDate(0, 0, -9)
		plantGateDay(t, st, ctx, eligible, "attached", nil)
		// SHARE UPDATE EXCLUSIVE on the parent conflicts with ATTACH (and DETACH) but not with the
		// standalone CREATE … LIKE (ACCESS SHARE) nor with decision inserts (ROW EXCLUSIVE).
		release := holdLock(t, st, ctx, "SHARE UPDATE EXCLUSIVE", "service_gate_decisions")

		log := &stageLog{}
		record := recordingHooks(log).beforeStatement
		cfg := gateMaintCfg
		cfg.CreateMax = 8
		m := &gateMetricsFake{}
		passStart := time.Now()
		createEnd := passStart.Add(gateCreationSlice)
		// The hook runs on the pass's own goroutine, one stage at a time. It measures how long the host
		// takes from an attach's start to the next day's shape check beyond the attach's own 2 s (the
		// day's create and inspection), and holds the pass at a shape check whose attach would be the
		// last one to start: when what is left after this attach and the next day's create, as slow as
		// the slowest seen, could not start another attach with a second to spare. A fixed window of
		// 2–4 s left missed on a host whose creates took over a second each (iter-0232 round 6 gates).
		var stages []string
		placed := false
		var attachStarted time.Time
		var between time.Duration // the slowest create and inspection seen between two attaches
		hooks := &gateMaintenanceHooks{beforeStatement: func(ctx context.Context, stage string, conn dbConn) error {
			n := len(stages)
			if stage == "shape" && !placed && n >= 2 && stages[n-1] == "survey" && strings.HasPrefix(stages[n-2], "create") {
				if !attachStarted.IsZero() {
					if d := time.Since(attachStarted) - gateLockTimeoutMax; d > between {
						between = d
					}
				}
				if left := time.Until(createEnd); left >= gateLockTimeoutMax && left-gateLockTimeoutMax-between*3/2 < time.Second {
					placed = true
					time.Sleep(left - placedAt)
				}
			}
			if stage == "attach" {
				attachStarted = time.Now()
			}
			stages = append(stages, stage)
			return record(ctx, stage, conn)
		}}
		go func() {
			time.Sleep(gateCreationSlice - time.Since(passStart))
			release() // the blocker leaves exactly at the boundary
		}()
		rep, _, err := st.runGateLedgerMaintenancePass(ctx, passStart, cfg, time.Now, m, hooks)
		ended := time.Since(passStart)
		entries := log.snapshot()
		last := -1 // the last attach statement, by exact stage
		for i, e := range entries {
			if e.stage == "attach" {
				last = i
			}
		}
		if last < 0 {
			// Nothing in the creation slice reached an attach: the preamble and the first day's create
			// spent it. A code that never attaches misses every attempt.
			return fmt.Sprintf("no attach started in the creation slice on this host (pass: %v; stages: %s)", err, strings.Join(stages, " "))
		}
		lastAttach := entries[last]
		// The client net cut a statement before its server bound spoke, and the session's connection
		// closed with it: the bound is derived before the transaction's two SET LOCAL round trips, so on
		// a host that delays them past the net's 100 ms the server's bound starts later than the net's.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errGateSessionDead) {
			return netFirst(time.Since(lastAttach.at), err)
		}
		if err != nil {
			t.Fatalf("pass: %v", err)
		}
		if ended > gateWorkDeadline+gateReleaseBudget {
			t.Fatalf("pass lifecycle took %s", ended)
		}
		// Every attach was blocked and refused by a server bound, in order, except a last one that may
		// slip through as the blocker leaves at the boundary. An attach that started with more than 2 s
		// left had lock_timeout 2 s under a larger statement_timeout, so its refusal is lock_timeout; one
		// that started inside the last 2 s has both bounds equal to the remainder, and either may speak.
		// How many attaches fit in the 12 s is the host's (iter-0232 round 6 gates: `only 2 attaches were
		// refused by lock_timeout` where the test had asked for three); that each one was refused by its
		// bound is not.
		var attaches []stageEntry
		for _, e := range entries {
			if e.stage == "attach" {
				attaches = append(attaches, e)
			}
		}
		var refusals []string
		for _, f := range rep.Failures {
			if strings.HasPrefix(f, "attach: ") {
				refusals = append(refusals, f)
			}
		}
		if len(refusals) < len(attaches)-1 || len(refusals) > len(attaches) {
			t.Fatalf("%d attaches ran and %d were refused, want every one but possibly the last: %v", len(attaches), len(refusals), refusals)
		}
		unclamped := 0
		for i, a := range attaches[:len(refusals)] {
			if a.lt < gateLockTimeoutMax {
				if !strings.HasPrefix(refusals[i], "attach: lock_timeout: ") && !strings.HasPrefix(refusals[i], "attach: statement_timeout: ") {
					t.Fatalf("attach %d (lock_timeout %s, statement_timeout %s) was refused by %q, want its server bound", i, a.lt, a.st, refusals[i])
				}
				continue
			}
			unclamped++
			if !strings.HasPrefix(refusals[i], "attach: lock_timeout: ") {
				t.Fatalf("attach %d (lock_timeout %s under statement_timeout %s) was refused by %q, want lock_timeout", i, a.lt, a.st, refusals[i])
			}
		}
		if unclamped == 0 {
			return fmt.Sprintf("no attach started with more than %s of creation slice left on this host", gateLockTimeoutMax)
		}
		if at := lastAttach.at.Sub(passStart); at >= gateCreationSlice {
			t.Fatalf("an attach STARTED at %s, past the creation boundary", at)
		}
		remainingAtStart := gateCreationSlice - lastAttach.at.Sub(passStart)
		if remainingAtStart >= gateLockTimeoutMax {
			var after []string
			for _, e := range entries[last+1:] {
				after = append(after, fmt.Sprintf("%s@%s", e.stage, e.at.Sub(passStart).Round(time.Millisecond)))
			}
			return fmt.Sprintf("the last attach began %s before the boundary (placed: %v): no attach started inside the last %s; after it: %s",
				remainingAtStart, placed, gateLockTimeoutMax, strings.Join(after, " "))
		}
		// Its bounds were clamped to the remainder: statement_timeout = remaining (< 2 s here), and
		// lock_timeout = min(2 s, that) — so the refusal landed at the boundary, not 2 s after start.
		// The remainder is read when the bounds are derived, after the stage logged before the attach
		// and before the attach's own hook, so statement_timeout lies between what was left at those
		// two instants (whole milliseconds: 1 ms below the later one at most). A fixed tolerance past
		// the hook's reading carried the two SET LOCAL round trips and failed at the gate's density
		// (`last attach started with 1.44938475s left had statement_timeout 1.724s / lock_timeout
		// 1.724s`: the bounds were derived 275 ms before the hook).
		before := entries[last-1]
		if hi, lo := gateCreationSlice-before.at.Sub(passStart), remainingAtStart-time.Millisecond; lastAttach.st > hi || lastAttach.st < lo {
			t.Fatalf("last attach had statement_timeout %s / lock_timeout %s, want the remainder when its bounds were derived: between %s (left at its hook, less 1 ms) and %s (left at %s before it)",
				lastAttach.st, lastAttach.lt, lo, hi, before.stage)
		}
		if lastAttach.lt >= gateLockTimeoutMax || lastAttach.lt != lastAttach.st {
			t.Fatalf("the last attach ran with lock_timeout %s / statement_timeout %s at %s before the boundary, want both the remainder",
				lastAttach.lt, lastAttach.st, remainingAtStart)
		}
		// The first removal-phase statement — the eligible day's inspection — is the first statement
		// after that attach, and it began by 12 s + tick.
		if last+1 >= len(entries) {
			t.Fatal("no removal-phase statement ran")
		}
		removalStart := entries[last+1]
		if strings.HasPrefix(removalStart.stage, "create") || strings.HasPrefix(removalStart.stage, "attach") {
			t.Fatalf("a creation statement (%s) ran after the last attach", removalStart.stage)
		}
		if at := removalStart.at.Sub(passStart); at > gateCreationSlice+time.Second {
			t.Fatalf("the first removal statement (%s) began at %s, want by 12 s (+ one tick)", removalStart.stage, at)
		}
		if rep.Detached != 1 {
			t.Fatalf("the eligible detach did not complete in the same pass: detached=%d failures=%v", rep.Detached, rep.Failures)
		}
		if c := gateLookup(t, st, ctx, eligible); c.attached || c.state != "detached" {
			t.Fatalf("eligible day: %+v", c)
		}
		// Creation reached days under the blocker: at least most attaches were refused (a single one
		// may slip through as the blocker releases at the boundary). The next pass converges the whole
		// horizon with no refusals.
		if rep.Created == 0 {
			t.Fatalf("no day was created under the blocker: %+v", rep)
		}
		// Passes without the blocker converge the horizon and refuse nothing. How many days one pass's
		// 12 s creation slice finishes is the host's (iter-0232 round 6 gates: `today+7 not attached after
		// convergence`, `converging pass: … timeout`), so passes run until it converges; a pass cut by
		// its client net ends there, and the next goes on. Ten passes only stop a code that never
		// converges.
		converged := func() bool {
			for i := 1; i <= 7; i++ {
				if c := gateLookup(t, st, ctx, today.AddDate(0, 0, i)); !c.attached || c.state != "attached" {
					return false
				}
			}
			return true
		}
		for pass := 1; !converged(); pass++ {
			if pass > 10 {
				t.Fatalf("the horizon did not converge in 10 passes without the blocker")
			}
			crep, _, err := runGatePass(t, st, ctx, cfg, nil, m, nil)
			if len(crep.Refusals) > 0 {
				t.Fatalf("converging pass %d refused days: %v", pass, crep.Refusals)
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errGateSessionDead) {
				t.Fatalf("converging pass %d: %v", pass, err)
			}
		}
		gateRegistryAgreesWithCatalog(t, st, ctx)
		return ""
	})
}

// §7 — a whole create transaction completes with a fake clock advanced 2 s between EVERY
// statement; each statement's statement_timeout equals the remaining slice (capped at 10 s) and
// its lock_timeout = min(2 s, that). The mutation that admits by the SUM of the two timers refuses
// the second statement (remaining 10 s < 10 s + 2 s) and fails this test.
func TestGateMaintCreateTransactionBoundsTrackTheRemainingSlice(t *testing.T) {
	st, ctx := gateMaintStore(t)
	today := gateToday(t, st, ctx)
	dropGateDay(t, st, ctx, today.AddDate(0, 0, 7))
	clock := newFakeClock(time.Now())
	passStart := clock.Now()
	log := &stageLog{}
	hooks := &gateMaintenanceHooks{beforeStatement: func(ctx context.Context, stage string, conn dbConn) error {
		if !strings.HasPrefix(stage, "create") || stage == "create.probe" {
			return nil
		}
		st, lt, err := showBounds(ctx, conn)
		if err != nil {
			return err
		}
		log.add(stageEntry{stage: stage, at: clock.Now(), st: st, lt: lt})
		clock.Advance(2 * time.Second) // the clock moves between statements, never during one
		return nil
	}}
	cfg := gateMaintCfg
	cfg.CreateMax = 1
	rep, _, err := st.runGateLedgerMaintenancePass(ctx, passStart, cfg, clock.Now, &gateMetricsFake{}, hooks)
	if err != nil || rep.Created != 1 || rep.Attached != 1 {
		t.Fatalf("created=%d attached=%d err=%v failures=%v", rep.Created, rep.Attached, err, rep.Failures)
	}
	want := []struct {
		stage string
		st    time.Duration
	}{
		{"create", 10 * time.Second},        // remaining 12 → capped at 10
		{"create.index", 10 * time.Second},  // remaining 10
		{"create.insert", 8 * time.Second},  // remaining 8
		{"create.comment", 6 * time.Second}, // remaining 6
		{"create.commit", 4 * time.Second},  // remaining 4
	}
	got := log.snapshot()
	if len(got) != len(want) {
		t.Fatalf("create transaction ran %d bounded statements, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.stage != w.stage {
			t.Fatalf("statement %d is %q, want %q", i, g.stage, w.stage)
		}
		if g.st != w.st {
			t.Errorf("%s: statement_timeout %s, want %s (the remaining slice, capped at 10 s)", w.stage, g.st, w.st)
		}
		if g.lt != gateLockTimeoutMax {
			t.Errorf("%s: lock_timeout %s, want min(2 s, statement_timeout) = 2 s", w.stage, g.lt)
		}
	}
	if c := gateLookup(t, st, ctx, today.AddDate(0, 0, 7)); !c.attached {
		t.Fatalf("today+7 after the pass: %+v", c)
	}
}

// §7 — a statement blocked AT the boundary is bounded by the slice: its transaction is rolled back
// by t = 12 s (server bound first, the context net one tolerance behind), the day stays
// `created` standalone, and the pass's connection stays live for the removal that follows.
func TestGateMaintStatementBlockedAtTheBoundaryIsRolledBackBy12s(t *testing.T) {
	// A pass the client net cut — its context deadline, one tolerance behind the server's bound,
	// ended the attach before the server answered, and the session's connection closed with it — is
	// the host's miss, run again on a world of its own (untilTheHostKeepsUp, netFirst): on a loaded
	// host a backend that waits for a core lets its statement_timeout fire late. A code without the
	// server bound has the net cut first on every attempt and fails (iter-0232 round 3, the count=200
	// run under load: `pass: store: gate maintenance attach: timeout: context deadline exceeded`).
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := gateMaintStore(t)
		today := gateToday(t, st, ctx)
		dropGateDay(t, st, ctx, today.AddDate(0, 0, 7))
		eligible := today.AddDate(0, 0, -9)
		plantGateDay(t, st, ctx, eligible, "attached", nil)
		// passStart 10.5 s ago: the creation slice has 1.5 s left; the attach blocks behind SUE on
		// the parent, released exactly at the boundary so removal can run on the live connection.
		clock := offsetClock(10500 * time.Millisecond)
		release := holdLock(t, st, ctx, "SHARE UPDATE EXCLUSIVE", "service_gate_decisions")
		passStart := clock().Add(-10500 * time.Millisecond)
		// The attach's own transaction: the pass's backend and the moment that transaction began, read on
		// the pass's connection inside it, just before the ATTACH (iter-0232 round 3 item 31). The wait
		// below is bound to them; a statement of the same text on any other backend — another test,
		// another process on this database — is not this attach.
		type attachTx struct {
			pid   int
			start time.Time
			sent  time.Time // when the hook ran, on this host's clock
		}
		attachAt := make(chan attachTx, 1)
		hooks := &gateMaintenanceHooks{beforeStatement: func(ctx context.Context, stage string, conn dbConn) error {
			if stage == "attach" {
				a := attachTx{sent: time.Now()}
				if err := conn.QueryRow(ctx, `SELECT pg_backend_pid(), xact_start FROM pg_stat_activity WHERE pid = pg_backend_pid()`).
					Scan(&a.pid, &a.start); err != nil {
					return err
				}
				select {
				case attachAt <- a:
				default:
				}
			}
			return nil
		}}
		m := &gateMetricsFake{}
		done := make(chan struct{})
		var rep GateMaintenanceReport
		var perr error
		go func() {
			defer close(done)
			rep, _, perr = st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock, m, hooks)
		}()
		var attach attachTx
		select {
		case attach = <-attachAt:
		case <-time.After(5 * time.Second):
			t.Fatal("the attach never started")
		}
		// By the boundary (+ net + scheduling) the attach's transaction is gone: its backend is in no
		// transaction, or in a later one.
		waitFor(t, 5*time.Second, "the blocked ATTACH to be rolled back", func() bool {
			var open bool
			if err := st.pool.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND xact_start = $2)`,
				attach.pid, attach.start).Scan(&open); err != nil {
				t.Fatal(err)
			}
			return !open
		})
		if c := gateLookup(t, st, ctx, today.AddDate(0, 0, 7)); c.attached || c.state != "created" {
			t.Fatalf("the blocked attach's day: %+v, want standalone + created (rolled back)", c)
		}
		release() // removal, on the live connection, now completes the detach
		<-done
		if errors.Is(perr, context.DeadlineExceeded) {
			return netFirst(time.Since(attach.sent), perr)
		}
		if perr != nil {
			t.Fatalf("pass: %v", perr)
		}
		if rep.Attached != 0 || m.get("lock_timeout")+m.get("statement_timeout") < 1 {
			t.Fatalf("the boundary refusal: counts=%v attached=%d failures=%v", m.counts, rep.Attached, rep.Failures)
		}
		if rep.Detached != 1 {
			t.Fatalf("removal did not proceed on the live connection after the boundary: detached=%d failures=%v", rep.Detached, rep.Failures)
		}
		return ""
	})
}

// §7 — the client context deadline is the net behind the server bound: a statement whose issue is
// delayed past the boundary (the hook holds it) is refused by the transaction's context deadline,
// its transaction rolled back, and the pass continues on a live connection.
func TestGateMaintContextNetCancelsAStatementIssuedPastTheBoundary(t *testing.T) {
	st, ctx := gateMaintStore(t)
	today := gateToday(t, st, ctx)
	dropGateDay(t, st, ctx, today.AddDate(0, 0, 7))
	eligible := today.AddDate(0, 0, -9)
	plantGateDay(t, st, ctx, eligible, "attached", nil)
	clock := offsetClock(11 * time.Second) // 1 s of creation slice left
	passStart := clock()
	hooks := &gateMaintenanceHooks{beforeStatement: func(ctx context.Context, stage string, _ dbConn) error {
		if stage == "attach" {
			<-ctx.Done() // hold the statement until the transaction's own deadline has passed
		}
		return nil
	}}
	m := &gateMetricsFake{}
	rep, _, err := st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock, m, hooks)
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if rep.Attached != 0 || m.get("error") != 1 {
		t.Fatalf("attached=%d counts=%v failures=%v; want the attach refused by its context deadline", rep.Attached, m.counts, rep.Failures)
	}
	if c := gateLookup(t, st, ctx, today.AddDate(0, 0, 7)); c.attached || c.state != "created" {
		t.Fatalf("day after the cancelled attach: %+v", c)
	}
	if rep.Detached != 1 {
		t.Fatalf("the pass did not go on to removal on its live connection: %+v", rep)
	}
}

// §7 — with fewer than 500 ms of slice left no statement is started: creation issues nothing at
// t = 11.6 s (removal still runs), and at t = 26.6 s the pass issues no work statement at all.
func TestGateMaintNoStatementStartsWithLessThan500ms(t *testing.T) {
	st, ctx := gateMaintStore(t)
	today := gateToday(t, st, ctx)
	dropGateDay(t, st, ctx, today.AddDate(0, 0, 7))
	plantGateDay(t, st, ctx, today.AddDate(0, 0, -9), "attached", nil)

	log := &stageLog{}
	clock := newFakeClock(time.Now())
	passStart := clock.Now()
	clock.Advance(11600 * time.Millisecond)
	rep, _, err := st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock.Now, &gateMetricsFake{}, recordingHooks(log))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range log.snapshot() {
		if strings.HasPrefix(e.stage, "create") || strings.HasPrefix(e.stage, "attach") {
			t.Fatalf("a creation statement (%s) started with 400 ms of slice left", e.stage)
		}
	}
	if rep.CreationSkipped || rep.Created != 0 || rep.Detached != 1 {
		t.Fatalf("at 11.6 s: %+v (creation open but nothing startable; removal runs)", rep)
	}

	resetGateLedger(t, st, ctx)
	plantGateDay(t, st, ctx, today.AddDate(0, 0, -9), "attached", nil)
	log = &stageLog{}
	clock = newFakeClock(time.Now())
	passStart = clock.Now()
	clock.Advance(26600 * time.Millisecond)
	rep, acquired, err := st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock.Now, &gateMetricsFake{}, recordingHooks(log))
	if err != nil || !acquired {
		t.Fatalf("late pass: acquired=%v err=%v", acquired, err)
	}
	if n := len(log.snapshot()); n != 0 {
		t.Fatalf("%d work statements started with 400 ms before the work deadline", n)
	}
	if !rep.CreationSkipped || !rep.RemovalSkipped || rep.GaugesValid {
		t.Fatalf("at 26.6 s: %+v, want cleanup only", rep)
	}
	if c := gateLookup(t, st, ctx, today.AddDate(0, 0, -9)); !c.attached {
		t.Fatal("removal acted with no slice left")
	}
	waitGateLockFree(t, st, ctx)
}

// §7 — pool.Acquire delayed to t = 13 s: creation is skipped, the first removal statement begins
// immediately, cleanup ends by passStart + 30 s. Delayed to t = 26.8 s: no work statement, cleanup
// by 30 s. Real time under an offset clock, so the deadlines are measured, not simulated.
func TestGateMaintLateAcquisitionSkipsCreationAndStillEndsBy30s(t *testing.T) {
	st, ctx := gateMaintStore(t)
	today := gateToday(t, st, ctx)
	dropGateDay(t, st, ctx, today.AddDate(0, 0, 7))
	plantGateDay(t, st, ctx, today.AddDate(0, 0, -9), "attached", nil)

	// passStart is 13 s "ago" on the offset clock; the acquisition itself is immediate.
	clock := offsetClock(13 * time.Second)
	passStart := clock().Add(-13 * time.Second)
	t0 := time.Now()
	log := &stageLog{}
	rep, acquired, err := st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock, &gateMetricsFake{}, recordingHooks(log))
	ended := clock()
	if err != nil || !acquired {
		t.Fatalf("acquired=%v err=%v", acquired, err)
	}
	if !rep.CreationSkipped || rep.Created != 0 {
		t.Fatalf("creation ran at t = 13 s: %+v", rep)
	}
	first, ok := log.first("rebind")
	if !ok || first.at.Sub(t0) > time.Second {
		t.Fatalf("the first removal-phase statement did not begin immediately: %+v (t0 %s)", first, t0)
	}
	if rep.Detached != 1 {
		t.Fatalf("removal did not run: %+v", rep)
	}
	if ended.Sub(passStart) > GatePassLifecycle {
		t.Fatalf("cleanup ended %s after passStart", ended.Sub(passStart))
	}

	resetGateLedger(t, st, ctx)
	plantGateDay(t, st, ctx, today.AddDate(0, 0, -9), "attached", nil)
	clock = offsetClock(26800 * time.Millisecond)
	passStart = clock().Add(-26800 * time.Millisecond)
	log = &stageLog{}
	rep, acquired, err = st.runGateLedgerMaintenancePass(ctx, passStart, gateMaintCfg, clock, &gateMetricsFake{}, recordingHooks(log))
	ended = clock()
	if err != nil || !acquired {
		t.Fatalf("acquired=%v err=%v", acquired, err)
	}
	if len(log.snapshot()) != 0 || !rep.RemovalSkipped {
		t.Fatalf("work statements at t = 26.8 s: %+v / %+v", log.snapshot(), rep)
	}
	if ended.Sub(passStart) > GatePassLifecycle {
		t.Fatalf("cleanup ended %s after passStart", ended.Sub(passStart))
	}
	waitGateLockFree(t, st, ctx)
}

// §7 — a pass whose removal spends the FULL [12 s, 27 s) (many eligible detaches, each refused by
// lock_timeout behind a SHARE UPDATE EXCLUSIVE holder on the parent — the lock DETACH …
// CONCURRENTLY itself needs) and whose RESET blackholes measures ≤ 30 s from passStart to the end
// of cleanup — the declared total, not the cleanup alone.
func TestGateMaintFullRemovalSliceAndResetBlackholeFitThirtySeconds(t *testing.T) {
	st, ctx := gateMaintStore(t)
	today := gateToday(t, st, ctx)
	for i := 0; i < 8; i++ {
		plantGateDay(t, st, ctx, today.AddDate(0, 0, -30+i), "attached", nil)
	}
	// SUE on the parent lets each shape read (ACCESS SHARE on a child) through but blocks the
	// DETACH … CONCURRENTLY, so every eligible day burns a full lock_timeout at its detach.
	holdLock(t, st, ctx, "SHARE UPDATE EXCLUSIVE", "service_gate_decisions")
	var pid int
	var pidOnce sync.Once
	hooks := &gateMaintenanceHooks{
		beforeStatement: func(ctx context.Context, stage string, conn dbConn) error {
			var err error
			pidOnce.Do(func() { pid, err = backendPidOf(ctx, conn) })
			return err
		},
		beforeRelease: func(ctx context.Context, _ *pgxpool.Conn) error {
			<-ctx.Done() // the RESET never answers: the hook sits on the release context until it expires
			return ctx.Err()
		},
	}
	cfg := gateMaintCfg
	cfg.PurgeMaxPartitions = 8
	m := &gateMetricsFake{}
	// The offset clock makes the pass BELIEVE it is 11 s in, so the removal slice it sees is the
	// tight [12 s, 27 s) worth ~16 s of clock budget — filled by eight 2 s lock_timeout refusals,
	// which is how removal reaches the 27 s boundary rather than exhausting its days early. Real
	// wall time is what the ≤ 30 s bound is measured in.
	clock := offsetClock(11 * time.Second)
	passStart := clock().Add(-11 * time.Second)
	start := time.Now()
	rep, acquired, err := st.runGateLedgerMaintenancePass(ctx, passStart, cfg, clock, m, hooks)
	total := time.Since(start)
	if !acquired {
		t.Fatal("not acquired")
	}
	if total > GatePassLifecycle+300*time.Millisecond {
		t.Fatalf("lifecycle measured %s from passStart to cleanup end, want ≤ 30 s", total)
	}
	if err == nil || !strings.Contains(err.Error(), "release unproven") {
		t.Fatalf("a blackholed RESET must end in an unproven release: %v", err)
	}
	// Six or more 2 s refusals is ~12 s of the 15 s removal slice: removal spent the slice on
	// refusals rather than finishing its days, which is the point of the timeline.
	if m.get("lock_timeout") < 6 {
		t.Fatalf("only %d lock_timeout refusals in the removal slice: %v", m.get("lock_timeout"), rep.Failures)
	}
	waitFor(t, 5*time.Second, "the poisoned backend to be gone", func() bool { return !backendAlive(t, st, ctx, pid) })
	waitGateLockFree(t, st, ctx)
}
