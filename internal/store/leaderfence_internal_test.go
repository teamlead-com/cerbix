package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-049 / NFR-042 (func-leader-epoch-fence): the lock and the fenced work on two connections, the
// work fenced by an epoch written at acquisition. The tests are named for the invariant of §5 they
// prove; the repair's classification (D4, I8) is in leaderfence_repair_internal_test.go and the
// source-level rule (I2, I3) in leaderfence_source_internal_test.go.

// I1, the defect: a slice whose statements are refused for their budget — here every message the
// session sends is 30 ms late, so the claim's client deadline fires — costs the slice and its work
// connection, never the advisory lock. On 1840985f the work ran on the lock's own connection, and the
// client deadline closed it: the lock was lost in 20 of 20 slices.
//
// D-0296 round 2, P2-1: the test proves that it reached the mechanism, not only that the lock
// survived. A slice without the delay first records the work connection's backend; across the 20
// delayed slices at least one is refused for its budget and that first work backend is gone — the
// client deadline closed its socket; the 21st slice commits on a backend that is neither the lock's
// nor that first work connection's. With a tolerance large enough that the server's own bound always
// answers first, nothing closes the work connection, and the test fails.
func TestASlowClaimCostsTheSliceNotTheLeadership(t *testing.T) {
	st, ctx, dsn := fenceStore(t)
	proxy, pdsn := startProxy(t, dsn)
	rec := &stmtRecorder{}
	slow := tracedStore(t, ctx, pdsn, rec, 0)

	key := fenceKey()
	ls := mustLead(t, slow, ctx, key, LeaderHolderScheduler)
	lockPID, err := lockHolderPID(ctx, st.pool, key)
	if err != nil || lockPID == 0 {
		t.Fatalf("the lock's backend: pid=%d err=%v", lockPID, err)
	}

	// One slice without the delay: the backend of the work connection the scheduler then keeps.
	firstWorkPID := committedSliceBackend(t, ctx, ls, rec, "the first slice")
	if int(firstWorkPID) == lockPID {
		t.Fatalf("the first slice committed on the lock's own backend %d", lockPID)
	}

	lost, budget := 0, 0
	for i := 0; i < 20; i++ {
		proxy.setDelay(30 * time.Millisecond)
		_, serr := ls.RunServiceRepairSlice(ctx, time.Now().Add(250*time.Millisecond))
		proxy.setDelay(0)
		if IsSliceBudgetRefusal(serr) {
			budget++
		} else if serr != nil {
			t.Logf("slice %d answered %v, not a budget refusal", i, serr)
		}
		pid, err := lockHolderPID(ctx, st.pool, key)
		if err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if pid != lockPID {
			lost++
			t.Logf("slice %d: the lock of %d is held by backend %d, want %d (the slice answered %v)", i, key, pid, lockPID, serr)
			continue
		}
		if reason, gone := ls.Lost(); gone {
			lost++
			t.Logf("slice %d: the session reports itself lost (%s) after %v", i, reason, serr)
		}
	}
	if lost > 0 {
		t.Fatalf("the leadership was lost after %d of 20 slices with a 30 ms delay in front of the claim", lost)
	}
	if budget == 0 {
		t.Fatal("none of the 20 slices with a 30 ms delay was refused for its budget: the test did not reach the mechanism it guards")
	}
	if !backendGone(t, ctx, st, firstWorkPID, 5*time.Second) {
		t.Fatalf("the first work connection's backend %d is still alive after %d budget refusals: no client deadline closed a work connection", firstWorkPID, budget)
	}

	// The 21st slice, without the delay, runs and commits on a work connection: a backend other than
	// the lock's and other than the first work connection's, which a client deadline closed.
	committedOn := committedSliceBackend(t, ctx, ls, rec, "the slice after the slow ones")
	if int(committedOn) == lockPID {
		t.Fatalf("the slice committed on the lock's own backend %d", lockPID)
	}
	if committedOn == firstWorkPID {
		t.Fatalf("the slice after the slow ones committed on the first work connection's backend %d, which a budget refusal should have closed", firstWorkPID)
	}
	if pid, err := lockHolderPID(ctx, st.pool, key); err != nil {
		t.Fatalf("read the lock holder: %v", err)
	} else if pid != lockPID {
		t.Fatalf("after the 21st slice the lock is held by %d, want %d", pid, lockPID)
	}
}

// committedSliceBackend runs an empty repair slice of ls without a delay — again, up to five times,
// while a loaded host refuses it for its budget — and answers the backend its transaction committed on.
func committedSliceBackend(t *testing.T, ctx context.Context, ls *heldSession, rec *stmtRecorder, what string) uint32 {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		rec.start()
		worked, err := ls.RunServiceRepairSlice(ctx, time.Now().Add(time.Second))
		recs := rec.stop()
		if worked {
			t.Fatalf("%s: an empty queue answered work (err %v)", what, err)
		}
		if err != nil {
			if IsSliceBudgetRefusal(err) {
				t.Logf("%s, attempt %d: refused for its budget on a loaded host, again: %v", what, attempt, err)
				continue
			}
			t.Fatalf("%s: %v", what, err)
		}
		txs, _ := transactions(recs)
		for _, tx := range txs {
			if tx.end != nil && strings.EqualFold(tx.end.sql, "commit") && tx.end.err == nil {
				return tx.pid
			}
		}
		t.Fatalf("%s answered no error and committed nothing: %+v", what, recs)
	}
	t.Fatalf("%s: no attempt committed", what)
	return 0
}

// backendGone waits until no backend pid is alive, as pg_stat_activity seen from st reports it: a
// closed socket ends its backend when the server sees the close, which is not at once.
func backendGone(t *testing.T, ctx context.Context, st *Store, pid uint32, within time.Duration) bool {
	t.Helper()
	until := time.Now().Add(within)
	for {
		var n int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, int64(pid)).Scan(&n); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if n == 0 {
			return true
		}
		if time.Now().After(until) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// boundsIn parses the SET LOCAL bounds statement of a fenced opening: name → milliseconds.
var setLocalRe = regexp.MustCompile(`(?i)SET LOCAL\s+([a-z_]+)\s*=\s*'?([0-9]+)`)

func boundsIn(sql string) map[string]int64 {
	out := map[string]int64{}
	for _, m := range setLocalRe.FindAllStringSubmatch(sql, -1) {
		n, _ := strconv.ParseInt(m[2], 10, 64)
		out[strings.ToLower(m[1])] = n
	}
	return out
}

// fencedKind names what a recorded transaction is by its first statement of work after the fence:
// the first statement after it that is not a SET LOCAL. The slice envelope (deadlineTx.ensureBounds)
// sends the bounds again in front of a statement once the remainder has drifted below the bound in
// force (D-0159) — on a loaded host in front of the claim's UPDATE, a batch's first read, the forward
// pass's clock or a closing record — and read by index such a transaction was "other" (iter-0232
// round 3 item 30). Whether the opening is ONE bounds statement and then the fence is checked by
// the caller on stmts[0] and stmts[1], not here.
func fencedKind(tx recordedTx) string {
	if strings.Contains(strings.ToLower(tx.begin.sql), "repeatable read") {
		for _, s := range tx.stmts {
			if strings.Contains(s.sql, "sla_targets t") {
				return "burn"
			}
		}
		return "alert"
	}
	first := ""
	for i := 2; i < len(tx.stmts); i++ {
		if !isSetLocal(tx.stmts[i].sql) {
			first = tx.stmts[i].sql
			break
		}
	}
	switch {
	case first == "":
		return "other"
	case strings.Contains(first, "SET state = 'running'"):
		return "claim"
	case strings.Contains(first, "file_provider_quota"):
		return "apply"
	case strings.Contains(first, "FROM projects p JOIN organizations o"):
		return "attempt"
	case strings.Contains(first, "UPDATE file_provider_bundles SET status"):
		return "attempt_by_path"
	case strings.TrimSpace(first) == "SELECT statement_timestamp()":
		return "advance"
	case strings.Contains(first, "FOR KEY SHARE OF o, p"):
		return "batch"
	case strings.Contains(first, "UPDATE service_repair_ranges"):
		return "lifecycle"
	}
	return "other"
}

// refusedBeforeItsFence reports whether tx is an opening its budget ended before the fence: no
// fence statement, at most one statement and that one a SET LOCAL, and no COMMIT. Such a
// transaction sent nothing but bounds, so I3 ("nothing before the fence but one SET LOCAL") holds
// for it; it did no work to fence.
func refusedBeforeItsFence(tx recordedTx) bool {
	if tx.end != nil && strings.EqualFold(strings.TrimSpace(tx.end.sql), "commit") {
		return false
	}
	switch len(tx.stmts) {
	case 0:
		return true
	case 1:
		return isSetLocal(tx.stmts[0].sql)
	}
	return false
}

// iter-0232 round 3: an opening refused for its budget before its fence is no I3 violation, and
// nothing else is taken for one. The count=200 run under load failed
// TestFencedWorkRunsOnlyOnTheWorkConnectionBehindItsFence with `I3: a other transaction on backend
// 3022 opens with ["SET LOCAL statement_timeout = 99; …"], want one SET LOCAL statement and then the
// fence` and `… opens with []`: a claim's or a batch's window that ended before its fence.
func TestARefusedOpeningIsNotAnI3Violation(t *testing.T) {
	const opening = "SET LOCAL statement_timeout = 99; SET LOCAL lock_timeout = 99; SET LOCAL idle_in_transaction_session_timeout = 5000"
	tx := func(end string, stmts ...string) recordedTx {
		r := recordedTx{begin: stmtRecord{sql: "begin"}}
		for _, s := range stmts {
			r.stmts = append(r.stmts, stmtRecord{sql: s})
		}
		if end != "" {
			r.end = &stmtRecord{sql: end}
		}
		return r
	}
	for _, c := range []struct {
		name string
		tx   recordedTx
		want bool
	}{
		{"begin, rollback", tx("rollback"), true},
		{"begin, no end recorded", tx(""), true},
		{"begin, bounds, rollback", tx("rollback", opening), true},
		{"begin, bounds, no end recorded", tx("", opening), true},
		{"begin, commit", tx("commit"), false},
		{"begin, bounds, commit", tx("commit", opening), false},
		{"work with no bounds", tx("rollback", "UPDATE service_repair_ranges SET state = 'running'"), false},
		{"bounds, then work with no fence", tx("rollback", opening, "UPDATE service_repair_ranges SET state = 'running'"), false},
		{"two bounds statements", tx("rollback", opening, opening), false},
		{"bounds and the fence", tx("rollback", opening, fenceSQLPrefix), false},
	} {
		if got := refusedBeforeItsFence(c.tx); got != c.want {
			t.Errorf("%s: refusedBeforeItsFence = %v, want %v", c.name, got, c.want)
		}
	}
}

// iter-0232 round 3 item 30: a transaction is named by its first statement of work, also when the
// slice envelope sent its bounds again in front of it (deadlineTx.ensureBounds re-issues them once
// the remainder drifts below the bound in force — on a loaded host before the claim's UPDATE, the
// batch's first read, the forward pass's clock or a closing record). A statement of no kind after
// the fence still names the transaction "other", and so does an opening with no work after it.
func TestFencedKindLooksPastAReissuedBound(t *testing.T) {
	const (
		opening = "SET LOCAL statement_timeout = 99; SET LOCAL lock_timeout = 99; SET LOCAL idle_in_transaction_session_timeout = 5000"
		again   = "SET LOCAL statement_timeout = 58; SET LOCAL lock_timeout = 58"
	)
	tx := func(work ...string) recordedTx {
		r := recordedTx{begin: stmtRecord{sql: "begin"}}
		for _, s := range append([]string{opening, fenceSQLPrefix}, work...) {
			r.stmts = append(r.stmts, stmtRecord{sql: s})
		}
		return r
	}
	for _, c := range []struct {
		name string
		tx   recordedTx
		want string
	}{
		{"claim", tx(again, "UPDATE service_repair_ranges\n\t\t    SET state = 'running', updated_at = now()"), "claim"},
		{"claim twice re-bounded", tx(again, again, "UPDATE service_repair_ranges SET state = 'running'"), "claim"},
		{"batch", tx(again, "SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id WHERE p.id = $1 FOR KEY SHARE OF o, p"), "batch"},
		{"advance", tx(again, "SELECT statement_timestamp()"), "advance"},
		{"lifecycle", tx(again, "UPDATE service_repair_ranges SET state = 'complete'"), "lifecycle"},
		{"claim, not re-bounded", tx("UPDATE service_repair_ranges SET state = 'running'"), "claim"},
		{"no kind", tx(again, "SELECT 42"), "other"},
		{"no work", tx(again), "other"},
		{"opening only", tx(), "other"},
	} {
		if got := fencedKind(c.tx); got != c.want {
			t.Errorf("%s: fencedKind = %q, want %q", c.name, got, c.want)
		}
	}
}

// I2, I3, I7 (the recorder), I12 (the bounds in one round trip): every transaction a session method
// opens on a work connection — a slice's claim, batches, closing record and forward pass, both
// evaluations, a file apply and both attempt records — sends nothing before its fence statement
// but ONE statement of SET LOCAL bounds, and that statement carries all three bounds with the
// values of D3; nothing at all runs on a lock connection while the work runs. On 1840985f every one
// of these ran on the lock connection, with no fence.
func TestFencedWorkRunsOnlyOnTheWorkConnectionBehindItsFence(t *testing.T) {
	st, ctx, dsn := fenceStore(t)
	f := burnAlertService(t, st, ctx, oneBurnRule)
	plantBurn(t, st, ctx, f, 5, minute/60)
	base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(3*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `
		INSERT INTO file_provider_bundles (provider_id, org_id, project_id, source_path, status, last_error, attempted_at)
		SELECT 'platform', p.org_id, p.id, 'p.yaml', 'applied', '', now() FROM projects p WHERE p.id = $1`, f.projectID); err != nil {
		t.Fatalf("bundle row: %v", err)
	}

	rec := &stmtRecorder{}
	tst := tracedStore(t, ctx, dsn, rec, 0)
	key := fenceKey()
	sched := mustLead(t, tst, ctx, key, LeaderHolderScheduler)
	prov := mustLead(t, tst, ctx, key+1, LeaderHolderFileProvider)
	lockPIDs := map[uint32]bool{}
	for _, k := range []int64{key, key + 1} {
		pid, err := lockHolderPID(ctx, st.pool, k)
		if err != nil || pid == 0 {
			t.Fatalf("lock backend of %d: %d %v", k, pid, err)
		}
		lockPIDs[uint32(pid)] = true
	}

	rec.start()
	// The slices run until the service's work is drained: the range closed and a forward pass that
	// found nothing more. Ten slices were a throughput figure of an idle host; on a loaded one a
	// refused claim, batch or closing write leaves the range running under its 60 s lease, or backed
	// off, and the next slices find nothing to claim — the batch and the closing record were then
	// "not recorded" although nothing was wrong (iter-0232 round 3, the count=200 run under load).
	// Making such a range claimable now stands in for the clock, as progressingRepairSlice does; the
	// bound only stops a hang.
	loopCtx := sliceLoopContext(t)
	for i := 0; ; i++ {
		if i >= maxRepairSliceTries {
			t.Fatalf("the service's work did not drain in %d slices", i)
		}
		worked, err := sched.RunServiceSlice(loopCtx, time.Now().Add(2*time.Second))
		if err != nil && !IsSliceBudgetRefusal(err) {
			t.Logf("slice %d: %v", i, err)
		}
		if worked || err != nil {
			continue
		}
		tag, err := st.pool.Exec(loopCtx, `
			UPDATE service_repair_ranges
			   SET lease_expires_at = now() - interval '1 second', next_attempt_at = now()
			 WHERE service_id = $1 AND state IN ('pending', 'running')`, f.serviceID)
		if err != nil {
			t.Fatalf("make the open range claimable: %v", err)
		}
		if tag.RowsAffected() == 0 {
			break
		}
	}
	if _, err := sched.EvaluateServiceAlerts(ctx, evalCadence); err != nil {
		t.Fatalf("alert evaluation: %v", err)
	}
	if _, err := sched.EvaluateServiceBurnAlerts(ctx, burnCadence); err != nil {
		t.Fatalf("burn evaluation: %v", err)
	}
	bundle := "format: 1\norganization: acme\nproject: payments\nmonitors:\n  a: {name: A, type: http, target: https://a}\n"
	if _, err := prov.ApplyFileManagedBundle(ctx, "platform", mustDecodeStore(t, bundle), "p.yaml", 0, 0, true); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := prov.RecordBundleAttempt(ctx, "platform", "acme", "payments", "p.yaml", "rejected", "max_managed_monitors"); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if err := prov.RecordBundleAttemptByPath(ctx, "platform", "p.yaml", "error", "decode"); err != nil {
		t.Fatalf("attempt by path: %v", err)
	}
	recs := rec.stop()

	for _, r := range recs {
		if lockPIDs[r.pid] {
			t.Errorf("I2: %q ran on a lock connection (backend %d)", r.sql, r.pid)
		}
	}
	txs, outside := transactions(recs)
	for _, r := range outside {
		t.Errorf("I3: %q ran on a work connection outside a transaction", r.sql)
	}
	seen := map[string]int{}
	for _, tx := range txs {
		// An opening refused for its budget before its fence — the BEGIN alone, or the BEGIN and its
		// one bounds statement, then no COMMIT — sent nothing but bounds; I3 holds for it. On a loaded
		// host a claim's or a batch's window ends there (iter-0232 round 3, the count=200 run under
		// load). Anything more without the fence, or a COMMIT, is still a violation below.
		if refusedBeforeItsFence(tx) {
			seen["refused before its fence"]++
			continue
		}
		kind := fencedKind(tx)
		seen[kind]++
		if len(tx.stmts) < 2 || !isSetLocal(tx.stmts[0].sql) || !isFenceStatement(tx.stmts[1].sql) {
			var head []string
			for i, s := range tx.stmts {
				if i == 3 {
					break
				}
				head = append(head, s.sql)
			}
			t.Errorf("I3: a %s transaction on backend %d opens with %q, want one SET LOCAL statement and then the fence", kind, tx.pid, head)
			continue
		}
		b := boundsIn(tx.stmts[0].sql)
		stm, lk, idle := b["statement_timeout"], b["lock_timeout"], b["idle_in_transaction_session_timeout"]
		if stm <= 0 || lk <= 0 || idle <= 0 {
			t.Errorf("I7: a %s transaction's one bounds statement %q does not set all three bounds", kind, tx.stmts[0].sql)
			continue
		}
		switch kind {
		case "claim", "batch", "lifecycle", "advance":
			if idle != 5000 || stm > 2000 || lk > stm {
				t.Errorf("D3: a %s transaction is bounded %d/%d/%d ms, want the envelope's (≤ the slice) and idle 5000", kind, stm, lk, idle)
			}
		case "alert", "burn":
			if stm != lk || stm > 30000 || stm < 29000 || idle != 5000 {
				t.Errorf("D3: an %s evaluation is bounded %d/%d/%d ms, want ~30000/same/5000", kind, stm, lk, idle)
			}
		case "apply":
			if stm != 20000 || lk != 10000 || idle != 30000 {
				t.Errorf("D3: the apply is bounded %d/%d/%d ms, want 20000/10000/30000", stm, lk, idle)
			}
		case "attempt", "attempt_by_path":
			if stm != 5000 || lk != 3000 || idle != 30000 {
				t.Errorf("D3: an %s is bounded %d/%d/%d ms, want 5000/3000/30000", kind, stm, lk, idle)
			}
		}
		for _, s := range tx.stmts[2:] {
			if strings.Contains(s.sql, "statement_timestamp()") && (kind == "alert" || kind == "burn") {
				t.Errorf("I18: the %s evaluation sent a clock statement of its own: %q", kind, s.sql)
			}
		}
	}
	for _, kind := range []string{"claim", "batch", "lifecycle", "advance", "alert", "burn", "apply", "attempt", "attempt_by_path"} {
		if seen[kind] == 0 {
			t.Errorf("no %s transaction was recorded (seen %v)", kind, seen)
		}
	}
}

// I4, READ COMMITTED, the first order: the predecessor's fenced transaction is open; its lock
// connection is closed; the successor's acquisition waits for that transaction; the predecessor
// commits; only then does the successor return, with the next epoch; and the predecessor's next
// transaction is refused as a lost leadership. On 1840985f the transaction ran on the lock's
// connection and died with it, and the successor waited for nothing.
func TestASuccessorWaitsForThePredecessorsOpenTransaction(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	key := fenceKey()
	pred := mustLead(t, st, ctx, key, LeaderHolderFileProvider)
	lockPID, err := lockHolderPID(ctx, st.pool, key)
	if err != nil || lockPID == 0 {
		t.Fatalf("lock backend: %d %v", lockPID, err)
	}
	before := epochOf(t, ctx, st, key)

	tx, err := pred.beginFencedForTest(ctx)
	if err != nil {
		t.Fatalf("open a fenced transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("work inside it: %v", err)
	}

	if _, err := st.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, lockPID); err != nil {
		t.Fatalf("close the lock connection: %v", err)
	}
	succ := contendInBackground(t, st, ctx, key, LeaderHolderScheduler, 15*time.Second)
	waitForQueryLockWait(t, ctx, st, backendPID(t, ctx, tx), "INSERT INTO leader_epochs")
	select {
	case r := <-succ:
		t.Fatalf("the successor returned (ok=%v err=%v) while the predecessor's transaction was open", r.ok, r.err)
	default:
	}
	// The transaction stays open a while with the successor parked behind it: a successor that stops
	// waiting returns inside this window, before the commit is sent, and the comparison below fails.
	time.Sleep(successorHold)
	// The instant is taken BEFORE the commit is sent, not after Commit returns: the successor wakes
	// when the server commits, which is before the committing goroutine hears the answer, so an
	// instant taken after Commit races the successor's own clock read by construction (iter-0232).
	// The server cannot commit before the commit is sent, so a successor that waited returns after
	// this instant on every schedule; one that returned before it returned while the transaction was
	// certainly open.
	sent := time.Now()
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("the predecessor's transaction, opened in its epoch, could not commit: %v", err)
	}
	r := <-succ
	if r.err != nil || !r.ok {
		t.Fatalf("the successor: ok=%v err=%v", r.ok, r.err)
	}
	if r.at.Before(sent) {
		t.Fatalf("the successor returned at %s, before the predecessor's commit was sent at %s", r.at, sent)
	}
	if got := epochOf(t, ctx, st, key); got != before+1 {
		t.Fatalf("the successor's epoch is %d, want %d", got, before+1)
	}
	if _, err := pred.beginFencedForTest(ctx); !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("the predecessor's next fenced transaction answered %v, want ErrLeadershipLost", err)
	}
	if reason, lost := pred.Lost(); !lost || reason != LeadershipLostEpoch {
		t.Fatalf("Lost() = %q %v, want %q true", reason, lost, LeadershipLostEpoch)
	}
}

type contended struct {
	ls  *LeaderSession
	ok  bool
	err error
	at  time.Time // taken after the acquisition returned
}

// successorHold is how long a test keeps the old epoch's transaction open once the successor is
// seen parked behind it. It is far below the 2 s lock_timeout of the successor's increment, and a
// correct successor waits however long the hold is (a timed-out increment is contended again and
// parks again); the hold only gives a successor that stops waiting the time to return while the
// transaction is open.
const successorHold = 200 * time.Millisecond

// contendInBackground contends for key until it wins or within runs out — a failed acquisition (a
// refused increment) is contended again, as a holder does at its retry cadence; the won session is
// released in t.Cleanup.
func contendInBackground(t *testing.T, st *Store, ctx context.Context, key int64, holder LeaderHolder, within time.Duration) <-chan contended {
	t.Helper()
	out := make(chan contended, 1)
	var mu sync.Mutex
	var won *LeaderSession
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if won != nil {
			won.Release()
		}
	})
	go func() {
		until := time.Now().Add(within)
		for {
			ls, ok, err := st.TryBecomeLongLivedLeader(ctx, key, holder)
			if ok {
				mu.Lock()
				won = ls
				mu.Unlock()
			}
			if ok || time.Now().After(until) {
				out <- contended{ls: ls, ok: ok, err: err, at: time.Now()}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return out
}

// incrementSQL is the increment of D2, run by a test in a transaction of its own so that it can hold
// the row while the predecessor's fence statement arrives.
const incrementSQL = `INSERT INTO leader_epochs (lock_key, epoch) VALUES ($1, 1)
ON CONFLICT (lock_key) DO UPDATE
   SET epoch = leader_epochs.epoch + 1, acquired_at = now()
RETURNING epoch`

// I4, READ COMMITTED, the second order: the predecessor's fence statement arrives while a
// successor's increment holds the row; when the increment commits, the fence statement finds no
// row, and the opening answers ErrLeadershipLost. On 1840985f there was no fence statement.
func TestAFenceThatMeetsAnIncrementFindsNoRow(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	key := fenceKey()
	pred := mustLead(t, st, ctx, key, LeaderHolderFileProvider)

	inc := beginForTest(t, st.pool, ctx)
	var next int64
	if err := inc.QueryRow(ctx, incrementSQL, key).Scan(&next); err != nil {
		t.Fatalf("the successor's increment: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		tx, err := pred.beginFencedForTest(ctx)
		if err == nil {
			_ = tx.Rollback(context.Background())
		}
		done <- err
	}()
	waitForQueryLockWait(t, ctx, st, backendPID(t, ctx, inc), "SELECT statement_timestamp() FROM leader_epochs")
	if err := inc.Commit(ctx); err != nil {
		t.Fatalf("commit the increment: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("the fence statement that met the increment answered %v, want ErrLeadershipLost", err)
	}
	if reason, lost := pred.Lost(); !lost || reason != LeadershipLostEpoch {
		t.Fatalf("Lost() = %q %v, want %q true", reason, lost, LeadershipLostEpoch)
	}
}

// I4, I5, REPEATABLE READ: an evaluation's fence statement that meets a successor's increment
// answers 40001, which on that statement is a moved epoch: the evaluation answers ErrLeadershipLost,
// and the session is lost. On 1840985f the evaluation had no fence and committed.
func TestAnEvaluationThatMeetsAnIncrementIsALostLeadership(t *testing.T) {
	for _, which := range []string{"alerts", "burn"} {
		t.Run(which, func(t *testing.T) {
			st, ctx, _ := fenceStore(t)
			key := fenceKey()
			pred := mustLead(t, st, ctx, key, LeaderHolderScheduler)

			inc := beginForTest(t, st.pool, ctx)
			var next int64
			if err := inc.QueryRow(ctx, incrementSQL, key).Scan(&next); err != nil {
				t.Fatalf("the successor's increment: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				var err error
				if which == "alerts" {
					_, err = pred.EvaluateServiceAlerts(ctx, evalCadence)
				} else {
					_, err = pred.EvaluateServiceBurnAlerts(ctx, burnCadence)
				}
				done <- err
			}()
			waitForQueryLockWait(t, ctx, st, backendPID(t, ctx, inc), "SELECT statement_timestamp() FROM leader_epochs")
			if err := inc.Commit(ctx); err != nil {
				t.Fatalf("commit the increment: %v", err)
			}
			if err := <-done; !errors.Is(err, ErrLeadershipLost) {
				t.Fatalf("the evaluation answered %v, want ErrLeadershipLost", err)
			}
			if reason, lost := pred.Lost(); !lost || reason != LeadershipLostEpoch {
				t.Fatalf("Lost() = %q %v, want %q true", reason, lost, LeadershipLostEpoch)
			}
		})
	}
}

// I5, the session: a fenced call after the epoch moved answers ErrLeadershipLost and marks the
// session lost with reason epoch; from then on every fenced call is refused without a statement.
// A lock connection closed locally is a lost session too, before any Check. On 1840985f nothing
// was refused.
func TestALostSessionRefusesWithoutAStatement(t *testing.T) {
	t.Run("epoch", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		rec := &stmtRecorder{}
		tst := tracedStore(t, ctx, dsn, rec, 0)
		key := fenceKey()
		ls := mustLead(t, tst, ctx, key, LeaderHolderScheduler)
		moveEpoch(t, ctx, st, key)

		if _, err := ls.RunServiceSlice(ctx, time.Now().Add(time.Second)); !errors.Is(err, ErrLeadershipLost) {
			t.Fatalf("a slice after the epoch moved answered %v, want ErrLeadershipLost", err)
		}
		if reason, lost := ls.Lost(); !lost || reason != LeadershipLostEpoch {
			t.Fatalf("Lost() = %q %v, want %q true", reason, lost, LeadershipLostEpoch)
		}
		rec.start()
		calls := map[string]error{}
		_, calls["RunServiceSlice"] = ls.RunServiceSlice(ctx, time.Now().Add(time.Second))
		_, calls["RunServiceRepairSlice"] = ls.RunServiceRepairSlice(ctx, time.Now().Add(time.Second))
		_, calls["EvaluateServiceAlerts"] = ls.EvaluateServiceAlerts(ctx, evalCadence)
		_, calls["EvaluateServiceBurnAlerts"] = ls.EvaluateServiceBurnAlerts(ctx, burnCadence)
		calls["RecordBundleAttempt"] = ls.RecordBundleAttempt(ctx, "platform", "acme", "payments", "p.yaml", "error", "x")
		calls["RecordBundleAttemptByPath"] = ls.RecordBundleAttemptByPath(ctx, "platform", "p.yaml", "error", "x")
		_, calls["ApplyFileManagedBundle"] = ls.ApplyFileManagedBundle(ctx, "platform",
			mustDecodeStore(t, "format: 1\norganization: acme\nproject: payments\nmonitors: {}\n"), "p.yaml", 0, 0, true)
		recs := rec.stop()
		for name, err := range calls {
			if !errors.Is(err, ErrLeadershipLost) {
				t.Errorf("%s on a lost session answered %v, want ErrLeadershipLost", name, err)
			}
		}
		if len(recs) != 0 {
			t.Fatalf("a lost session sent %d statements, want none: %+v", len(recs), recs)
		}
	})
	t.Run("lock connection closed", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		rec := &stmtRecorder{}
		tst := tracedStore(t, ctx, dsn, rec, 0)
		key := fenceKey()
		ls := mustLead(t, tst, ctx, key, LeaderHolderFileProvider)
		ls.closeLockConnForTest()
		if reason, lost := ls.Lost(); !lost || reason != LeadershipLostLockConnectionClosed {
			t.Fatalf("Lost() = %q %v, want %q true", reason, lost, LeadershipLostLockConnectionClosed)
		}
		rec.start()
		err := ls.RecordBundleAttemptByPath(ctx, "platform", "p.yaml", "error", "x")
		recs := rec.stop()
		if !errors.Is(err, ErrLeadershipLost) || len(recs) != 0 {
			t.Fatalf("a fenced call after the lock connection closed answered %v after %d statements, want ErrLeadershipLost and none", err, len(recs))
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
	})
}

// I5, the repair: a moved epoch met by a batch's fence, or by the fence of a closing record — a
// release, a completion, a failure — answers ErrLeadershipLost whatever the batch answered, sends
// no further statement, and fails nothing: the range stays running for its lease. On 1840985f there
// was no fence to meet.
func TestARepairStopsAtALostLeadership(t *testing.T) {
	cases := []struct {
		name string
		// moveAt is the fence (1-based) in front of which the epoch moves: 1 the claim's, 2 the
		// first batch's, 3 the closing record's.
		moveAt int
		// prepare runs in front of the second fence, before the batch, to make the batch end the way
		// the case needs.
		prepare func(t *testing.T, ctx context.Context, st *Store, f declFixture)
		buckets int
		// failBuckets makes every bucket write of the batch fail for a reason other than its budget.
		failBuckets bool
	}{
		{name: "batch", moveAt: 2, buckets: 3},
		{name: "completion", moveAt: 3, buckets: 1},
		{name: "release after a superseded batch", moveAt: 3, buckets: 3,
			prepare: func(t *testing.T, ctx context.Context, st *Store, f declFixture) {
				if _, err := st.pool.Exec(ctx, `
					INSERT INTO project_maintenance_generation (project_id, generation) VALUES ($1, 1)
					ON CONFLICT (project_id) DO UPDATE SET generation = project_maintenance_generation.generation + 1`,
					f.projectID); err != nil {
					t.Errorf("bump the maintenance generation: %v", err)
				}
			}},
		{name: "failure after a failing batch", moveAt: 3, buckets: 3, failBuckets: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			untilTheHostKeepsUp(t, func(int) string {
				return repairStopsAtALostLeadership(t, tc.moveAt, tc.buckets, tc.failBuckets, tc.prepare)
			})
		})
	}
}

// repairStopsAtALostLeadership is one attempt of a case of TestARepairStopsAtALostLeadership, on a
// world of its own: "" when it is the verdict, the host's miss otherwise.
//
// iter-0232 round 3 item 30: the attempt is a verdict only when the fence under test was MET — the
// statement sent and answered by the server, behind the moved epoch, in the transaction the case is
// about. On a loaded host the slice can end before that: the claim's 100 ms (lifecycleWriteBound) is
// refused for its budget at its commit, so fence 3 is never sent ("the slice answered store: slice
// budget exhausted, want ErrLeadershipLost"); the hook's moveEpoch outlasts a closing record's window,
// so the fence is cut by its client deadline before the server answers; or a batch's opening is
// refused before its fence, so the fence the hook numbers moveAt opens another transaction. None of
// these says anything about the code — the epoch was never met — and each is run again. A fence that
// the server answered must be answered as ErrLeadershipLost, never as a budget refusal, with nothing
// but the rollback after it and the range left running: a code that takes the moved epoch for
// anything else fails the first attempt that meets it.
func repairStopsAtALostLeadership(t *testing.T, moveAt, buckets int, failBuckets bool,
	prepare func(t *testing.T, ctx context.Context, st *Store, f declFixture)) string {
	t.Helper()
	st, ctx, dsn := fenceStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Minute)
	materializeFrom(t, st, ctx, f, base)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(time.Duration(buckets)*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var rid string
	if err := st.pool.QueryRow(ctx, `SELECT id FROM service_repair_ranges WHERE service_id = $1`, f.serviceID).Scan(&rid); err != nil {
		t.Fatalf("range: %v", err)
	}
	if failBuckets {
		bucketWriteTrigger(t, st, ctx, f.serviceID, `RAISE EXCEPTION 'iter0231 forced batch failure'`)
	}
	rec := &stmtRecorder{}
	tst := tracedStore(t, ctx, dsn, rec, 0)
	key := fenceKey()
	ls := mustLead(t, tst, ctx, key, LeaderHolderScheduler)
	tst.setLeaderHooks(&leaderTestHooks{beforeFence: func(n int) {
		if n == 2 && prepare != nil {
			prepare(t, ctx, st, f)
		}
		if n == moveAt {
			moveEpoch(t, ctx, st, key)
		}
	}})
	rec.start()
	_, err := ls.RunServiceRepairSlice(ctx, time.Now().Add(5*time.Second))
	recs := rec.stop()

	// The fence under test: the moveAt-th fence statement, and the transactions opened up to it.
	refused, fences, begins := -1, 0, 0
	for i, r := range recs {
		if isBegin(r.sql) {
			begins++
		}
		if isFenceStatement(r.sql) {
			if fences++; fences == moveAt {
				refused = i
				break
			}
		}
	}
	switch {
	case refused < 0 && IsSliceBudgetRefusal(err):
		return fmt.Sprintf("the slice ended for its budget before it sent fence %d: %v", moveAt, err)
	case refused < 0:
		t.Fatalf("no fence statement %d was recorded and the slice answered %v: %+v", moveAt, err, recs)
	case !answeredByServer(recs[refused].err) && IsSliceBudgetRefusal(err):
		return fmt.Sprintf("fence %d was cut by its client deadline before the server answered it (%v); the slice answered %v",
			moveAt, recs[refused].err, err)
	case begins != moveAt:
		return fmt.Sprintf("an opening was refused before its fence, so fence %d is that of transaction %d, not of the one the case is about; the slice answered %v",
			moveAt, begins, err)
	}

	if !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("the slice answered %v, want ErrLeadershipLost", err)
	}
	if IsSliceBudgetRefusal(err) {
		t.Fatalf("a lost leadership was taken for a budget refusal: %v", err)
	}
	// After the refused fence statement nothing but its rollback.
	for _, r := range recs[refused+1:] {
		if !strings.EqualFold(strings.TrimSpace(r.sql), "rollback") {
			t.Errorf("after the refused fence statement the session sent %q", r.sql)
		}
	}
	var state, lastErr string
	var attempts int
	err = st.pool.QueryRow(ctx, `SELECT state, last_error, attempts FROM service_repair_ranges WHERE id = $1`, rid).
		Scan(&state, &lastErr, &attempts)
	if err != nil {
		t.Fatalf("read range: %v", err)
	}
	if attempts != 0 || state == "error" {
		t.Fatalf("the range was failed after a lost leadership: state=%s attempts=%d last_error=%q", state, attempts, lastErr)
	}
	if state != "running" {
		t.Fatalf("the range is %s, want running — left to its lease", state)
	}
	return ""
}

// answeredByServer reports whether a recorded statement's outcome came from the server: no error,
// or the server's own error. A statement whose client deadline cut it before the answer — or that
// was never sent because that deadline had already passed — carries the client's error.
func answeredByServer(err error) bool {
	var pe *pgconn.PgError
	return err == nil || errors.As(err, &pe)
}

// I6: acquisitions and releases of one key, from many goroutines at once, return strictly growing
// epochs. On 1840985f there was no epoch.
func TestEpochsGrowStrictlyUnderConcurrentAcquisitions(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	key := fenceKey()
	var mu sync.Mutex
	var seen []int64
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for won := 0; won < 4; {
				ls, ok, err := st.TryBecomeLongLivedLeader(ctx, key, LeaderHolderFileProvider)
				if err != nil {
					errs <- err
					return
				}
				if !ok {
					time.Sleep(time.Millisecond)
					continue
				}
				var e int64
				qerr := st.pool.QueryRow(ctx, `SELECT epoch FROM leader_epochs WHERE lock_key = $1`, key).Scan(&e)
				mu.Lock()
				seen = append(seen, e)
				mu.Unlock()
				ls.Release()
				if qerr != nil {
					errs <- qerr
					return
				}
				won++
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("acquisition: %v", err)
	}
	if len(seen) != 24 {
		t.Fatalf("%d acquisitions, want 24", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("epochs in the order the holders read them: %v — not strictly growing at %d", seen, i)
		}
	}
}

// I6, I15: an acquisition whose increment fails, whose increment times out, or whose lock
// statement's answer is lost after the server granted it returns no session, leaves the advisory lock
// free, and leaves no connection in the pool that holds it or a setting of this feature. On
// 1840985f there was no increment to fail, and a session was returned.
func TestAFailedAcquisitionLeavesNothingBehind(t *testing.T) {
	t.Run("the increment fails", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		st.setLeaderHooks(&leaderTestHooks{acquisitionSQL: func(step, _, sql string) string {
			if step == "increment" {
				return `SELECT 1/0`
			}
			return sql
		}})
		ls, ok, err := longLivedLeaderForTest(t, st, ctx, key, LeaderHolderScheduler)
		if ok || err == nil || ls != nil {
			t.Fatalf("an acquisition whose increment failed answered ok=%v err=%v", ok, err)
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after a failed increment")
	})
	t.Run("the increment times out", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		moveEpoch(t, ctx, st, key) // the row exists, so the blocker can hold it
		blocker := beginForTest(t, st.pool, ctx)
		if _, err := blocker.Exec(ctx, `SELECT 1 FROM leader_epochs WHERE lock_key = $1 FOR UPDATE`, key); err != nil {
			t.Fatalf("hold the row: %v", err)
		}
		start := time.Now()
		ls, ok, err := longLivedLeaderForTest(t, st, ctx, key, LeaderHolderScheduler)
		elapsed := time.Since(start)
		_ = blocker.Rollback(ctx)
		if ok || err == nil || ls != nil {
			t.Fatalf("an acquisition whose increment waited past its bound answered ok=%v err=%v", ok, err)
		}
		// The lock connection's session bounds are 2 s each (D5); with the two equal the server
		// reports the wait as either code, at 2 s.
		if code := pgErrCode(err); code != "55P03" && code != "57014" {
			t.Fatalf("the increment answered %v, want its 2 s server bound (55P03 or 57014)", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("the refused increment took %v, want about 2 s", elapsed)
		}
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after a timed-out increment")
	})
	t.Run("the lock statement's answer is lost", func(t *testing.T) {
		st, ctx, dsn := fenceStore(t)
		key := fenceKey()
		st.setLeaderHooks(&leaderTestHooks{acquisitionSQL: func(step, _, sql string) string {
			if step == "lock" {
				return `SELECT pg_try_advisory_lock($1) FROM pg_sleep(0.3)`
			}
			return sql
		}})
		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		ls, ok, err := longLivedLeaderForTest(t, st, short, key, LeaderHolderScheduler)
		cancel()
		if ok || err == nil || ls != nil {
			t.Fatalf("an acquisition whose lock answer was lost answered ok=%v err=%v", ok, err)
		}
		st.setLeaderHooks(nil)
		time.Sleep(400 * time.Millisecond) // the server grants the lock after the client gave up
		waitLockFree(t, ctx, st, key, 5*time.Second)
		assertPoolClean(t, ctx, st, dsn, "after a lost lock answer")
	})
}

// I7, a predecessor frozen between two statements of a fenced transaction: its lock connection is
// gone and its transaction stays open without a statement. The server ends that transaction at its
// idle bound, and the successor — contending again after each refused increment — leads within the
// idle bound, its own 2 s lock bound and one retry. (Green on 1840985f, where the work died with the
// lock connection and nothing outlived it: this test guards the bound the split makes necessary.)
func TestAFrozenPredecessorHoldsItsSuccessorNoLongerThanItsIdleBound(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	key := fenceKey()
	pred := mustLead(t, st, ctx, key, LeaderHolderScheduler)
	lockPID, err := lockHolderPID(ctx, st.pool, key)
	if err != nil {
		t.Fatalf("read the lock holder lockPID: %v", err)
	}
	tx, err := pred.beginFencedForTest(ctx)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := st.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, lockPID); err != nil {
		t.Fatalf("close the lock connection: %v", err)
	}
	waitLockFree(t, ctx, st, key, 5*time.Second)
	start := time.Now()
	r := <-contendInBackground(t, st, ctx, key, LeaderHolderFileProvider, 15*time.Second)
	if !r.ok {
		t.Fatalf("the successor did not lead in 15 s: %v", r.err)
	}
	if waited := r.at.Sub(start); waited > 9*time.Second {
		t.Fatalf("the successor led after %v, want within the idle bound (5 s), its lock bound (2 s) and one retry", waited)
	}
}

// I7, a predecessor blocked inside a statement: an evaluation's and an attempt record's statement
// end at their own server bound, answered by the server, not by the client. On 1840985f neither had
// a server bound.
//
// iter-0232 round 3 item 30: the evaluation's bounds are set once, at its opening (D3, §10 item 12):
// a statement bound of what is left of the caller's 1.5 s less the 25 ms tolerance, the client's
// deadline that tolerance later. The server therefore speaks first only for a statement that BEGINS
// with its whole bound left — within the tolerance of the opening (func-leader-epoch-fence §5). The
// blocked statement here is the evaluation's lock of the alert configuration, several statements
// after the opening; on a loaded host those took more than 25 ms, the server's bound reached past the
// client's deadline, and the client cut it ("store: linearize alert config: timeout: context deadline
// exceeded after 1.500208833s"). Such an attempt cannot show the property and is the host's miss
// (netFirst), run again on a world of its own; a code without the server bound has the client cut
// first on every attempt and fails. Any other answer is fatal at once.
//
// What runs before the blocked statement is the host's share of those 25 ms, so the attempt keeps
// it to the statements themselves: one evaluation without the blocker runs first, and the measured
// one finds the session's work connection open (a scheduler session keeps it, endWork) with every
// statement of the evaluation already prepared on it — no connect, no Parse round trip. The blocker
// then key-shares the service row, which the evaluation's lock of the alert configuration (FOR
// UPDATE) waits behind, as the first round's blocker did through its foreign key.
func TestABlockedEvaluationAndAttemptRecordEndAtTheirServerBound(t *testing.T) {
	t.Run("evaluation", func(t *testing.T) {
		untilTheHostKeepsUp(t, func(int) string {
			st, ctx, _ := fenceStore(t)
			f := burnAlertService(t, st, ctx, oneBurnRule)
			plantBurn(t, st, ctx, f, 5, minute/60)
			ls := mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
			if _, err := ls.EvaluateServiceBurnAlerts(ctx, burnCadence); err != nil {
				t.Fatalf("the evaluation without the blocker: %v", err)
			}
			blocker := beginForTest(t, st.pool, ctx)
			if _, err := blocker.Exec(ctx, `SELECT 1 FROM services WHERE id = $1 FOR KEY SHARE`, f.serviceID); err != nil {
				t.Fatalf("blocker: %v", err)
			}
			defer blocker.Rollback(context.Background()) //nolint:errcheck // the attempt's own blocker
			callCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := ls.EvaluateServiceBurnAlerts(callCtx, burnCadence)
			elapsed := time.Since(start)
			code := pgErrCode(err)
			if code == "" && (errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err)) {
				return netFirst(elapsed, err)
			}
			if code != "55P03" && code != "57014" {
				t.Fatalf("the blocked evaluation answered %v after %v, want the server's own bound (55P03 or 57014)", err, elapsed)
			}
			return overran("the blocked evaluation", elapsed, 1500*time.Millisecond)
		})
	})
	t.Run("attempt record", func(t *testing.T) {
		st, ctx, _ := fenceStore(t)
		org, err := st.CreateOrganization(ctx, "acme", "Acme")
		if err != nil {
			t.Fatalf("CreateOrganization: %v", err)
		}
		proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if _, err := st.pool.Exec(ctx, `
			INSERT INTO file_provider_bundles (provider_id, org_id, project_id, source_path, status, last_error, attempted_at)
			VALUES ('platform', $1, $2, 'p.yaml', 'applied', '', now())`, org.ID, proj.ID); err != nil {
			t.Fatalf("bundle row: %v", err)
		}
		ls := mustLead(t, st, ctx, fenceKey(), LeaderHolderFileProvider)
		blocker := beginForTest(t, st.pool, ctx)
		if _, err := blocker.Exec(ctx, `UPDATE file_provider_bundles SET status = 'applied' WHERE source_path = 'p.yaml'`); err != nil {
			t.Fatalf("blocker: %v", err)
		}
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		start := time.Now()
		err = ls.RecordBundleAttemptByPath(callCtx, "platform", "p.yaml", "error", "x")
		elapsed := time.Since(start)
		if code := pgErrCode(err); code != "55P03" {
			t.Fatalf("the blocked attempt record answered %v after %v, want its 3 s lock bound (55P03)", err, elapsed)
		}
		if elapsed < 2500*time.Millisecond || elapsed > 4*time.Second {
			t.Fatalf("the blocked attempt record ended after %v, want about its 3 s lock bound", elapsed)
		}
	})
}

// I13, a regression guard: a session of one key holding a fenced transaction open does not make a
// session of another key wait — for its acquisition, a fenced transaction or its release.
func TestTwoKeysDoNotWaitOnEachOther(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	a := mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
	tx, err := a.beginFencedForTest(ctx)
	if err != nil {
		t.Fatalf("open a's transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	start := time.Now()
	b := mustLead(t, st, ctx, fenceKey()+7, LeaderHolderFileProvider)
	btx, err := b.beginFencedForTest(ctx)
	if err != nil {
		t.Fatalf("b's transaction: %v", err)
	}
	if err := btx.Commit(ctx); err != nil {
		t.Fatalf("b's commit: %v", err)
	}
	b.Release()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a session of another key took %v while a's transaction was open", elapsed)
	}
}

// I17: on a TCP connection the lock connection's session carries the four keepalive settings. A
// setting the server refuses as unsupported (SQLSTATE 22023, here forced by an out-of-range value)
// still yields a leader, one WARN for that setting and the other three in force; a second
// acquisition in the same process does not log it again; all four refused still yield a leader. On
// 1840985f the lock's session carried no keepalive.
func TestTheLockConnectionCarriesTheKeepalive(t *testing.T) {
	keepalive := func(t *testing.T, ctx context.Context, ls *heldSession) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, name := range []string{"tcp_keepalives_idle", "tcp_keepalives_interval", "tcp_keepalives_count", "tcp_user_timeout"} {
			var v string
			if err := ls.conn.QueryRow(ctx, `SELECT current_setting($1)`, name).Scan(&v); err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			out[name] = v
		}
		return out
	}
	tcpOnly := func(t *testing.T, ctx context.Context, st *Store) {
		t.Helper()
		var tcp bool
		if err := st.pool.QueryRow(ctx, `SELECT inet_server_addr() IS NOT NULL`).Scan(&tcp); err != nil {
			t.Fatalf("transport: %v", err)
		}
		if !tcp {
			t.Skip("the test database is reached over a Unix socket: the keepalive has no effect there")
		}
	}
	want := map[string]string{"tcp_keepalives_idle": "5", "tcp_keepalives_interval": "2", "tcp_keepalives_count": "3", "tcp_user_timeout": "10000"}

	t.Run("in force", func(t *testing.T) {
		st, ctx, _ := fenceStore(t)
		tcpOnly(t, ctx, st)
		ls := mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
		if got := keepalive(t, ctx, ls); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("the lock connection's keepalive is %v, want %v", got, want)
		}
	})
	t.Run("one refused", func(t *testing.T) {
		st, ctx, _ := fenceStore(t)
		tcpOnly(t, ctx, st)
		logger, logs := capturedLogger()
		st.WithLogger(logger)
		st.setLeaderHooks(&leaderTestHooks{acquisitionSQL: func(step, name, sql string) string {
			if step == "keepalive" && name == "tcp_keepalives_count" {
				return `SET tcp_keepalives_count = -1`
			}
			return sql
		}})
		ls := mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
		got := keepalive(t, ctx, ls)
		for name, v := range want {
			if name != "tcp_keepalives_count" && got[name] != v {
				t.Errorf("%s = %s, want %s: a refused setting must not skip the others", name, got[name], v)
			}
		}
		ev := logs.events("leader_keepalive_unsupported")
		if len(ev) != 1 || ev[0].level != slog.LevelWarn || ev[0].attrs["setting"] != "tcp_keepalives_count" {
			t.Fatalf("leader_keepalive_unsupported events: %+v, want one WARN naming tcp_keepalives_count", ev)
		}
		ls.Release()
		again := mustLead(t, st, ctx, fenceKey(), LeaderHolderFileProvider)
		again.Release()
		if n := len(logs.events("leader_keepalive_unsupported")); n != 1 {
			t.Fatalf("a second acquisition in the same process logged the refused setting again (%d events)", n)
		}
	})
	t.Run("all four refused", func(t *testing.T) {
		st, ctx, _ := fenceStore(t)
		tcpOnly(t, ctx, st)
		logger, logs := capturedLogger()
		st.WithLogger(logger)
		st.setLeaderHooks(&leaderTestHooks{acquisitionSQL: func(step, name, sql string) string {
			if step == "keepalive" {
				return "SET " + name + " = -1"
			}
			return sql
		}})
		mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
		if n := len(logs.events("leader_keepalive_unsupported")); n != 4 {
			t.Fatalf("%d leader_keepalive_unsupported events, want one for each of the four settings", n)
		}
	})
}

// I18: an evaluation's instant is its fence statement's clock. The fence statement is delayed by a
// hook after the BEGIN, so the transaction's start and the statement's clock differ; the latch the
// evaluation writes carries the fence statement's clock. On 1840985f the instant came from a clock
// statement of the evaluation's own.
func TestAnEvaluationsInstantIsItsFenceClock(t *testing.T) {
	st, ctx, _ := fenceStore(t)
	f := alertingService(t, st, ctx)
	setMemberHealth(t, st, ctx, f, true)
	ls := mustLead(t, st, ctx, fenceKey(), LeaderHolderScheduler)
	var mu sync.Mutex
	var clock time.Time
	st.setLeaderHooks(&leaderTestHooks{
		beforeFence: func(int) { time.Sleep(150 * time.Millisecond) },
		fenceClock: func(c time.Time) {
			mu.Lock()
			clock = c
			mu.Unlock()
		},
	})
	if _, err := ls.EvaluateServiceAlerts(ctx, evalCadence); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	var evaluatedAt time.Time
	if err := st.pool.QueryRow(ctx, `SELECT evaluated_at FROM service_alert_state WHERE service_id = $1`, f.serviceID).Scan(&evaluatedAt); err != nil {
		t.Fatalf("read the latch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if clock.IsZero() {
		t.Fatal("no fence statement answered a clock")
	}
	if !evaluatedAt.Equal(clock) {
		t.Fatalf("evaluated_at %s, want the fence statement's clock %s", evaluatedAt.UTC().Format(time.RFC3339Nano), clock.UTC().Format(time.RFC3339Nano))
	}
}

// D3: an evaluation runs under a server bound of what is left of its caller's deadline less the
// tolerance, at most 30 s, and a client deadline the tolerance later; with less than the tolerance
// plus 1 ms left it is refused with the caller's deadline error before any statement and takes no
// work connection. On 1840985f the evaluation had no server bound and ran on the caller's context.
func TestEvaluationBoundsFollowTheCallersDeadline(t *testing.T) {
	_, ctx, dsn := fenceStore(t)
	rec := &stmtRecorder{}
	tst := tracedStore(t, ctx, dsn, rec, 0)
	ls := mustLead(t, tst, ctx, fenceKey(), LeaderHolderScheduler)

	t.Run("too little left", func(t *testing.T) {
		acquired := tst.pool.Stat().AcquireCount()
		short, cancel := context.WithTimeout(ctx, schedulingTolerance)
		defer cancel()
		rec.start()
		_, err := ls.EvaluateServiceAlerts(short, evalCadence)
		recs := rec.stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("an evaluation with %v left answered %v, want the caller's deadline error", schedulingTolerance, err)
		}
		if len(recs) != 0 {
			t.Fatalf("it sent %d statements, want none", len(recs))
		}
		if got := tst.pool.Stat().AcquireCount(); got != acquired {
			t.Fatalf("it took %d work connections, want none", got-acquired)
		}
		if _, lost := ls.Lost(); lost {
			t.Fatal("a refused evaluation lost the leadership")
		}
	})
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{"no deadline", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }},
		{"a longer deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 2*time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cctx, cancel := tc.ctx()
			defer cancel()
			rec.start()
			start := time.Now()
			if _, err := ls.EvaluateServiceBurnAlerts(cctx, burnCadence); err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			recs := rec.stop()
			txs, _ := transactions(recs)
			if len(txs) != 1 || len(txs[0].stmts) < 3 {
				t.Fatalf("recorded %d transactions: %+v", len(txs), recs)
			}
			b := boundsIn(txs[0].stmts[0].sql)
			if b["statement_timeout"] != 30000 || b["lock_timeout"] != 30000 {
				t.Fatalf("server bounds %v, want 30000 ms each", b)
			}
			for _, s := range txs[0].stmts[2:] {
				if s.deadline.IsZero() {
					t.Fatalf("%q ran with no client deadline", s.sql)
				}
				if d := s.deadline.Sub(start); d < 30*time.Second || d > 30*time.Second+schedulingTolerance+time.Second {
					t.Fatalf("%q ran under a client deadline %v after the call, want 30 s plus the tolerance", s.sql, d)
				}
			}
		})
	}
}

// D2: the claim's bounds statement does not answer — the connection freezes on it — and the claim
// still ends within its flat bound (D-0159), at the claim's deadline itself: until the bounds are in
// force the opening runs under the server bound, without a tolerance. The leadership survives it.
func TestAClaimWhoseBoundsStatementDoesNotAnswerEndsWithinItsFlatBound(t *testing.T) {
	st, ctx, dsn := fenceStore(t)
	proxy, pdsn := startProxy(t, dsn)
	slow := tracedStore(t, ctx, pdsn, nil, 0)
	key := fenceKey()
	ls := mustLead(t, slow, ctx, key, LeaderHolderScheduler)
	lockPID, err := lockHolderPID(ctx, st.pool, key)
	if err != nil {
		t.Fatalf("read the lock holder lockPID: %v", err)
	}

	proxy.freezeOn("SET LOCAL statement_timeout")
	start := time.Now()
	_, err = ls.RunServiceRepairSlice(ctx, time.Now().Add(250*time.Millisecond))
	elapsed := time.Since(start)
	proxy.thawAll()
	if err == nil {
		t.Fatal("a claim whose bounds never answered reported success")
	}
	if !IsSliceBudgetRefusal(err) {
		t.Fatalf("the claim answered %v, want a budget refusal", err)
	}
	if limit := lifecycleWriteBound + schedulingTolerance + 50*time.Millisecond; elapsed > limit {
		t.Fatalf("the claim took %v, past its flat bound %v", elapsed, lifecycleWriteBound+schedulingTolerance)
	}
	if pid, err := lockHolderPID(ctx, st.pool, key); err != nil {
		t.Fatalf("read the lock holder: %v", err)
	} else if pid != lockPID {
		t.Fatalf("the lock is held by %d after the frozen claim, want %d", pid, lockPID)
	}
}

// D7: migration 00125 creates leader_epochs exactly as D2 states, and its Down drops it.
func TestLeaderEpochsMigrationUpAndDown(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "epochs", 124)
	defer cleanup()
	exists := func() bool {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_class WHERE relname = 'leader_epochs' AND relkind = 'r'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if exists() {
		t.Fatal("leader_epochs exists before 00125")
	}
	if err := goose.UpToContext(ctx, db, "migrations", 125); err != nil {
		t.Fatalf("up to 125: %v", err)
	}
	if !exists() {
		t.Fatal("00125 did not create leader_epochs")
	}
	rows, err := db.QueryContext(ctx, `
		SELECT column_name, data_type, is_nullable, COALESCE(column_default, '')
		  FROM information_schema.columns WHERE table_name = 'leader_epochs' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var name, typ, null, def string
		if err := rows.Scan(&name, &typ, &null, &def); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, fmt.Sprintf("%s %s %s %s", name, typ, null, def))
	}
	_ = rows.Close()
	want := []string{"lock_key bigint NO ", "epoch bigint NO ", "acquired_at timestamp with time zone NO now()"}
	if fmt.Sprint(cols) != fmt.Sprint(want) {
		t.Fatalf("columns %q, want %q", cols, want)
	}
	var pk string
	if err := db.QueryRowContext(ctx, `
		SELECT string_agg(a.attname, ',') FROM pg_index i
		  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		 WHERE i.indrelid = 'leader_epochs'::regclass AND i.indisprimary`).Scan(&pk); err != nil || pk != "lock_key" {
		t.Fatalf("primary key %q (%v), want lock_key", pk, err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 124); err != nil {
		t.Fatalf("down to 124: %v", err)
	}
	if exists() {
		t.Fatal("the Down left leader_epochs")
	}
}

// epochProbeStore opens a store on a probe database migrated to version.
func epochProbeStore(t *testing.T, label string, version int64) (*Store, context.Context, string) {
	t.Helper()
	st, ctx := serviceSchemaStore(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, label, version)
	t.Cleanup(cleanup)
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	pdsn := probeDSN(t, name)
	probe := tracedStore(t, ctx, pdsn, nil, 0)
	return probe, ctx, pdsn
}

// D7: a new binary on a schema without the table does not lead: its acquisition fails at the
// increment, leaves the lock free and returns no session. On 1840985f it led.
func TestANodeWithoutTheEpochTableDoesNotLead(t *testing.T) {
	probe, ctx, pdsn := epochProbeStore(t, "noepochs", 124)
	key := fenceKey()
	ls, ok, err := longLivedLeaderForTest(t, probe, ctx, key, LeaderHolderScheduler)
	if ok || err == nil || ls != nil {
		t.Fatalf("a node on a schema without leader_epochs answered ok=%v err=%v", ok, err)
	}
	if pgErrCode(err) != "42P01" {
		t.Fatalf("the acquisition answered %v, want the missing table (42P01)", err)
	}
	waitLockFree(t, ctx, probe, key, 5*time.Second)
	assertPoolClean(t, ctx, probe, pdsn, "after an acquisition without the table")
}

// D7: a leader whose table is dropped under it — a Down migration run against the rule — is
// refused at its next fence statement (42P01, a lost leadership) and fails its next Check. On
// 1840985f the work went on.
func TestALeaderWhoseEpochTableIsDroppedStepsDown(t *testing.T) {
	probe, ctx, _ := epochProbeStore(t, "dropepochs", 125)
	worker := mustLead(t, probe, ctx, fenceKey(), LeaderHolderScheduler)
	idle := mustLead(t, probe, ctx, fenceKey()+3, LeaderHolderFileProvider)
	if _, err := probe.pool.Exec(ctx, `DROP TABLE leader_epochs`); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, err := worker.EvaluateServiceAlerts(ctx, evalCadence); !errors.Is(err, ErrLeadershipLost) {
		t.Fatalf("a fenced call without the table answered %v, want ErrLeadershipLost", err)
	}
	if reason, lost := worker.Lost(); !lost || reason != LeadershipLostEpoch {
		t.Fatalf("Lost() = %q %v, want %q", reason, lost, LeadershipLostEpoch)
	}
	held, err := idle.Check(ctx)
	if held && err == nil {
		t.Fatal("Check of a holder whose table is gone still answered held")
	}
	if reason, lost := idle.Lost(); !lost || reason != LeadershipLostCheckFailed {
		t.Fatalf("Lost() after the failed Check = %q %v, want %q", reason, lost, LeadershipLostCheckFailed)
	}
}

// A pass-scoped session (gate-ledger maintenance, audit retention) keeps its one connection and runs
// no fenced work: a fenced call on it is refused without a statement, never run on the lock's
// connection (I2).
func TestAPassScopedSessionRunsNoFencedWork(t *testing.T) {
	_, ctx, dsn := fenceStore(t)
	rec := &stmtRecorder{}
	tst := tracedStore(t, ctx, dsn, rec, 0)
	ls, ok, err := leaderSessionForTest(t, tst, ctx, fenceKey())
	if err != nil || !ok {
		t.Fatalf("pass-scoped session: ok=%v err=%v", ok, err)
	}
	rec.start()
	_, err = ls.RunServiceRepairSlice(ctx, time.Now().Add(time.Second))
	recs := rec.stop()
	if err == nil || len(recs) != 0 {
		t.Fatalf("a fenced call on a pass-scoped session answered %v after %d statements, want a refusal and none", err, len(recs))
	}
}

// I11, a regression guard: a pass-scoped session sends its lock and its Check on one connection,
// the Check unchanged.
func TestPassScopedSessionsKeepOneConnectionAndTheirCheck(t *testing.T) {
	_, ctx, dsn := fenceStore(t)
	rec := &stmtRecorder{}
	tst := tracedStore(t, ctx, dsn, rec, 0)
	rec.start()
	ls, ok, err := leaderSessionForTest(t, tst, ctx, fenceKey())
	if err != nil || !ok {
		t.Fatalf("pass-scoped session: ok=%v err=%v", ok, err)
	}
	held, err := ls.Check(ctx)
	if err != nil || !held {
		t.Fatalf("Check: %v %v", held, err)
	}
	ls.Release()
	recs := rec.stop()
	const check = `SELECT EXISTS(
		   SELECT 1 FROM pg_locks
		   WHERE locktype = 'advisory' AND granted
		     AND pid = pg_backend_pid()
		     AND objsubid = 1
		     AND ((classid::bigint << 32) | objid::bigint) = $1
		 )`
	want := []string{`SELECT pg_try_advisory_lock($1)`, check, `SELECT pg_advisory_unlock($1)`}
	if len(recs) != len(want) {
		t.Fatalf("a pass-scoped session sent %d statements, want %d: %+v", len(recs), len(want), recs)
	}
	for i, r := range recs {
		if r.pid != recs[0].pid {
			t.Fatalf("statement %d ran on backend %d, the session's is %d", i, r.pid, recs[0].pid)
		}
		if strings.Join(strings.Fields(r.sql), " ") != strings.Join(strings.Fields(want[i]), " ") {
			t.Fatalf("statement %d is %q, want %q", i, r.sql, want[i])
		}
	}
}

// keep domain imported for fixtures this file may grow.
var _ = domain.CanonicalBucket
var _ pgx.Tx
