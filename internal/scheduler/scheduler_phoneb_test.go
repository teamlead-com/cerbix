package scheduler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// instanceRoute is the instance's inbound route: a callback on it records the rows sent through the
// instance's account (FR-041c, domain.TelephonyRoute.Covers).
var instanceRoute = domain.TelephonyRoute{Scope: domain.TelephonyRouteScopeInstance}

// FR-041b §5.2, §5.4, R16, R25: the leader's voice-retry pass (every 5 s) and the pass that closes
// ACK codes past 24 hours (every 5 minutes).

type fakeRetrier struct {
	calls int32
	rows  int
	err   error
}

func (f *fakeRetrier) RetryDuePhoneCalls(context.Context) (int, error) {
	atomic.AddInt32(&f.calls, 1)
	return f.rows, f.err
}

func TestRunPhonePassesClosesCodes(t *testing.T) {
	fs := &fakeStore{}
	s := New(fs, nil, testLogger())
	var last phonePasses
	t0 := time.Date(2026, 11, 17, 3, 0, 0, 0, time.UTC)
	steps := []struct {
		at   time.Duration
		want int32
	}{{0, 1}, {4 * time.Minute, 1}, {5 * time.Minute, 2}, {9 * time.Minute, 2}, {10 * time.Minute, 3}}
	for _, st := range steps {
		s.runPhonePasses(context.Background(), t0.Add(st.at), &last)
		if got := atomic.LoadInt32(&fs.phoneAckCloses); got != st.want {
			t.Fatalf("after +%s: code passes = %d; want %d", st.at, got, st.want)
		}
	}
	if fs.phoneAckAge != domain.PhoneAckCodeTTL {
		t.Errorf("code pass age %s; want the 24 h limit", fs.phoneAckAge)
	}
	// A failing code pass does not stop the others.
	fs = &fakeStore{phoneAckErr: errors.New("planted")}
	last = phonePasses{}
	New(fs, nil, testLogger()).runPhonePasses(context.Background(), t0, &last)
	if atomic.LoadInt32(&fs.phoneAckCloses) != 1 || atomic.LoadInt32(&fs.phoneStaleCloses) != 1 ||
		atomic.LoadInt32(&fs.phoneVerificationPurges) != 1 || atomic.LoadInt32(&fs.phoneDeliveryPurges) != 1 {
		t.Fatal("a failing code pass stopped another pass")
	}
}

// The retry loop: first pass at once, then one pass per tick; a failing retrier keeps being called; passes
// never overlap even when one outlasts the tick (single flight). The tick source is a channel the test
// drives and every pass waits on a gate the test opens, so nothing here depends on the clock. The test
// runs in a synctest bubble: synctest.Wait returns once every goroutine of the bubble is durably
// blocked, so "a tick offered while a pass runs is not taken" is decided, not sampled — a loop that
// waited for the next tick while its pass ran would have taken it by then.
func TestPhoneRetryLoopCadenceAndSingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls, inflight, maxInflight int32
		entered := make(chan struct{})
		gate := make(chan struct{})
		r := retrierFunc(func(context.Context) (int, error) {
			n := atomic.AddInt32(&inflight, 1)
			for {
				m := atomic.LoadInt32(&maxInflight)
				if n <= m || atomic.CompareAndSwapInt32(&maxInflight, m, n) {
					break
				}
			}
			atomic.AddInt32(&calls, 1)
			entered <- struct{}{}
			<-gate // the pass outlasts any number of ticks until the test opens the gate
			atomic.AddInt32(&inflight, -1)
			return 0, errors.New("planted")
		})
		ticks := make(chan time.Time) // unbuffered: a send completes only when the loop is waiting for a tick
		s := New(&fakeStore{}, nil, testLogger()).WithPhoneRetry(r)
		s.phoneRetryTicks = ticks
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); s.phoneRetryLoop(ctx) }()
		wait := func(ch <-chan struct{}, what string) {
			t.Helper()
			select {
			case <-ch:
			case <-time.After(10 * time.Second): // the bubble's clock: it moves only when everything is stuck
				t.Fatalf("timed out waiting for %s", what)
			}
		}

		wait(entered, "the first pass, which runs at once")
		const passes = 4
		for want := int32(2); want <= passes; want++ {
			// A tick offered while a pass runs is not taken: no second pass starts (single flight).
			sent := make(chan struct{})
			go func() { ticks <- time.Time{}; close(sent) }()
			synctest.Wait() // the pass waits on its gate and the sender on its tick, or the loop took the tick
			select {
			case <-sent:
				t.Fatalf("a tick was taken while pass %d was running", want-1)
			default:
			}
			if c := atomic.LoadInt32(&calls); c != want-1 {
				t.Fatalf("%d passes started while pass %d ran", c, want-1)
			}
			gate <- struct{}{} // pass want-1 ends, failing: the loop goes on
			wait(sent, "the loop to take the tick")
			wait(entered, "the pass the tick starts")
			if c := atomic.LoadInt32(&calls); c != want {
				t.Fatalf("after %d ticks the retrier was called %d times, want %d", want-1, c, want)
			}
		}
		cancel()
		gate <- struct{}{}
		wait(done, "the loop to stop on cancellation")
		if c := atomic.LoadInt32(&calls); c != passes {
			t.Fatalf("retrier called %d times, want %d", c, passes)
		}
		if m := atomic.LoadInt32(&maxInflight); m != 1 {
			t.Fatalf("%d passes ran at once; want one", m)
		}
	})
}

type retrierFunc func(context.Context) (int, error)

func (f retrierFunc) RetryDuePhoneCalls(ctx context.Context) (int, error) { return f(ctx) }

// Step-down: the leadership's context cancels the retry pass and lead joins it before Run contends
// again — a deposed leader places no call after a successor may have taken over.
func TestPhoneRetryStopsAndIsJoinedOnStepDown(t *testing.T) {
	var started, exits, electionsAtExit int32
	var fs *fakeStore
	r := retrierFunc(func(ctx context.Context) (int, error) {
		atomic.AddInt32(&started, 1)
		<-ctx.Done()
		time.Sleep(60 * time.Millisecond) // a slow wind-down: Run must still wait for it
		atomic.StoreInt32(&electionsAtExit, atomic.LoadInt32(&fs.elections))
		atomic.AddInt32(&exits, 1)
		return 0, ctx.Err()
	})
	fs = &fakeStore{leader: true, checkHeld: func() (bool, error) { return atomic.LoadInt32(&started) == 0, nil }}
	s := New(fs, dispatch.NewInProc(1), testLogger()).WithPhoneRetry(r)
	s.tick = 15 * time.Millisecond
	s.retry = 15 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	deadline := time.After(3 * time.Second)
	for atomic.LoadInt32(&exits) == 0 || atomic.LoadInt32(&fs.elections) < 2 {
		select {
		case <-deadline:
			t.Fatalf("started %d, exited %d, elections %d: the retry pass was not cancelled on step-down",
				atomic.LoadInt32(&started), atomic.LoadInt32(&exits), atomic.LoadInt32(&fs.elections))
		case <-time.After(10 * time.Millisecond):
		}
	}
	if e := atomic.LoadInt32(&electionsAtExit); e != 1 {
		t.Fatalf("the retry pass wound down after election %d; want it joined before Run re-contended", e)
	}
}

// A provider that never answers must not hold the tick: a due monitor is still published.
func TestBlockedPhoneRetryDoesNotStallDispatch(t *testing.T) {
	r := retrierFunc(func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	fs := &fakeStore{leader: true, monitors: []domain.Monitor{
		{ID: "m1", Type: domain.MonitorHTTP, Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true}}}
	disp := dispatch.NewInProc(8)
	s := New(fs, disp, testLogger()).WithPhoneRetry(r)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	select {
	case d := <-disp.Jobs():
		if d.Job.Monitor.ID != "m1" {
			t.Fatalf("published %q; want m1", d.Job.Monitor.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no job published while the voice retry was blocked: the retry pass stalls the leader tick")
	}
}

// leaderRetrier is a leader's retry pass over the real store, as the notifier runs it up to the call:
// it claims every due parent (committed, before any call) and, when dies is set, goes no further — the
// process that placed the call is gone before it records an answer.
type leaderRetrier struct {
	st     *store.Store
	claims []domain.PhoneRetryClaim
	sawDue int
}

func (l *leaderRetrier) RetryDuePhoneCalls(ctx context.Context) (int, error) {
	due, err := l.st.DuePhoneRetries(ctx, 25)
	if err != nil {
		return 0, err
	}
	l.sawDue += len(due)
	for _, d := range due {
		ts, err := l.st.PhoneTargets(ctx, []string{d.ChannelID})
		if err != nil || len(ts) != 1 {
			return 0, errors.New("targets")
		}
		c, err := l.st.ClaimPhoneRetry(ctx, d.ParentID, ts[0], domain.PhoneProviderUsed{})
		if err != nil {
			return 0, err
		}
		l.claims = append(l.claims, c)
	}
	return len(l.claims), nil
}

// P8 across a leader change: leader A claims the due retry (committed before the call) and dies with the
// call in flight; leader B finds nothing due and can never claim the parent again; the child A left
// `sending` is closed outcome_unknown by the stale pass (D33), the only way an unanswered call ends.
func TestPhoneRetryOnLeaderChange(t *testing.T) {
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the scheduler integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dsn := probeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}

	// The world: telephony on under Twilio, Ada with a verified number and a voice channel of her own,
	// a monitor that opens its incident automatically, an open incident and a call to Ada that went
	// unanswered, its retry due.
	exec(`INSERT INTO instance_settings (id) VALUES (true) ON CONFLICT (id) DO NOTHING`)
	exec(`UPDATE instance_settings SET telephony_enabled = true, telephony_provider = 'twilio' WHERE id = true`)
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
	ada, err := st.CreateLocalUser(ctx, "ada@example.com", "Ada", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectMembership(ctx, proj.ID, ada.ID, domain.RoleEditor, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	const number = "+905551236869"
	_, code, err := st.SetUserPhone(ctx, ada.ID, number, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.VerifyUserPhone(ctx, ada.ID, code, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	ch, err := st.CreatePhoneChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelVoice,
		Name: "voice ada", Recipient: domain.PhoneRecipientUser, RecipientUserID: ada.ID, Enabled: true}, "",
		store.AuditActor{ActorUserID: admin.ID, Label: "admin@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	mon, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "api",
		Type: domain.MonitorHTTP, Target: "https://api.example.com/", IntervalSeconds: 30, Region: "core", Enabled: true}, store.MonitorLinks{},
		store.AuditActor{ActorUserID: admin.ID, Label: "admin@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	// In its first outage, the sequence the DOWN below carries (D32 revision 14).
	exec(`UPDATE monitors SET auto_incident = true, state_sequence = 1 WHERE id = $1`, mon.ID)
	if _, err := testdb.OpenAutoIncident(ctx, pool, st, domain.Incident{ProjectID: proj.ID, MonitorID: mon.ID, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "monitor reported down", "system"); err != nil {
		t.Fatal(err)
	}
	var eventID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	res, err := st.ReservePhoneDelivery(ctx, domain.PhoneReserveInput{ProjectID: proj.ID, ChannelID: ch.ID,
		OutboxEventID: eventID, Kind: domain.ChannelVoice, AlertKind: domain.PhoneAlertMonitorDown,
		MonitorID: mon.ID, MonitorSeq: 1, UserID: ada.ID, Number: number})
	if err != nil || res.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve the first call: %+v %v", res, err)
	}
	parent := res.ID
	if err := st.FinishPhoneDelivery(ctx, parent, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201,
		Ref: "callref-" + parent[:8]}); err != nil {
		t.Fatal(err)
	}
	cb, err := st.RecordPhoneCallback(ctx, parent, instanceRoute, domain.PhoneCallback{Status: "no-answer"})
	if err != nil || !cb.RetryScheduled {
		t.Fatalf("no-answer callback: %+v %v", cb, err)
	}
	exec(`UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, parent)

	// Leader A: claims, and dies before the call is answered.
	a := &leaderRetrier{st: st}
	New(NewStoreAdapter(st), nil, testLogger()).WithPhoneRetry(a).retryPhoneCalls(ctx)
	if len(a.claims) != 1 || a.claims[0].Status != domain.PhoneRetryProceed || a.claims[0].ChildID == "" {
		t.Fatalf("leader A's claim = %+v; want one Proceed", a.claims)
	}
	child := a.claims[0].ChildID
	reasonOf := func(id string) string {
		t.Helper()
		var r string
		if err := pool.QueryRow(ctx, `SELECT reason FROM phone_deliveries WHERE id = $1`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := reasonOf(child); r != domain.PhoneReasonSending {
		t.Fatalf("the child is %q after A died; want sending", r)
	}

	// Leader B takes over: the parent is not due again, and a claim by id is refused.
	b := &leaderRetrier{st: st}
	sb := New(NewStoreAdapter(st), nil, testLogger()).WithPhoneRetry(b)
	sb.retryPhoneCalls(ctx)
	if b.sawDue != 0 || len(b.claims) != 0 {
		t.Fatalf("leader B saw %d due retries and claimed %d; want none", b.sawDue, len(b.claims))
	}
	ts, err := st.PhoneTargets(ctx, []string{ch.ID})
	if err != nil || len(ts) != 1 {
		t.Fatalf("targets: %v %v", ts, err)
	}
	if again, err := st.ClaimPhoneRetry(ctx, parent, ts[0], domain.PhoneProviderUsed{}); err != nil || again.Status != domain.PhoneRetryNotClaimed {
		t.Fatalf("B claiming the parent again = %+v %v; want NotClaimed", again, err)
	}
	var kids int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM phone_deliveries WHERE retry_of = $1`, parent).Scan(&kids); err != nil || kids != 1 {
		t.Fatalf("children of the parent: %d %v; want exactly one", kids, err)
	}

	// The call A left in flight is not answered: past the stale limit B's pass closes it outcome_unknown.
	exec(`UPDATE phone_deliveries SET updated_at = now() - interval '5 minutes' WHERE id = $1`, child)
	sb.runPhonePasses(ctx, time.Now(), &phonePasses{})
	if r := reasonOf(child); r != domain.PhoneReasonOutcomeUnknown {
		t.Fatalf("the child is %q after B's stale pass; want outcome_unknown", r)
	}
	if r := reasonOf(parent); r != domain.PhoneReasonSent {
		t.Fatalf("the parent is %q; want it untouched (sent)", r)
	}
}

// probeDatabase creates a database of this test's own beside the one the gate names and returns its DSN,
// migrated and dropped (with a fresh context) at cleanup. The store suite truncates and writes on the
// gate's database, and so does every package that shares it in `make race-both`: this test must not.
func probeDatabase(ctx context.Context, t *testing.T, gate string) string {
	t.Helper()
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	admin, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered before the stops below (D-0294), and before the drop's Cleanup, which runs first.
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_scheduler_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create probe database %s (requires CREATEDB): %v", name, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := admin.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop probe database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

// FR-041c code review P2-3: each pass of the retry loop is bounded by domain.PhoneRetryPassTimeout —
// the time a retry closed in the pass needs to hand its row to an email fallback — not by a database
// sub-cadence. The bubble's clock stands still, so the deadline the pass sees is the bound exactly.
func TestPhoneRetryLoopBoundIsTheRetryPassTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var left time.Duration
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := retrierFunc(func(pass context.Context) (int, error) {
			deadline, ok := pass.Deadline()
			if !ok {
				t.Error("the retry pass has no deadline")
			}
			left = time.Until(deadline)
			cancel()
			return 0, nil
		})
		s := New(&fakeStore{}, nil, testLogger()).WithPhoneRetry(r)
		s.phoneRetryTicks = make(chan time.Time)
		s.phoneRetryLoop(ctx)
		if left != domain.PhoneRetryPassTimeout {
			t.Fatalf("the retry pass had %s; want domain.PhoneRetryPassTimeout (%s)", left, domain.PhoneRetryPassTimeout)
		}
	})
}
