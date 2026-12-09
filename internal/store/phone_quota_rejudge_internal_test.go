package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.1 "A changed limit is judged anew" (code review P2-1) and §4.1's upper bound (P2-2): a
// save that changes a limit clears, in its own transaction, what this month's counters of that scope and
// kind remember of the old one — the refusal's mark, and a warning the usage does not reach under the new
// limit — for the instance's pair on the instance's counter, for the instance's per-project pair on every
// project that sends through the instance's provider, and for a block's own pair on its project only; a
// save that changes no limit resets nothing. A limit at the top of its range neither overflows the 80 %
// test nor the reservation.

// saveInstanceQuota saves the instance's group through SaveTelephonySettings with its four limits set
// to the given values, everything else as stored.
func (w quotaWorld) saveInstanceQuota(t *testing.T, sms, minutes, projectSMS, projectMinutes *int) {
	t.Helper()
	inst, err := w.st.GetTelephonySettings(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	inst.QuotaSMSSegments, inst.QuotaCallMinutes = sms, minutes
	inst.ProjectQuotaSMSSegments, inst.ProjectQuotaCallMinutes = projectSMS, projectMinutes
	if err := w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatalf("instance save: %v", err)
	}
}

// claimed claims every warning due now, as the leader's pass does.
func (w quotaWorld) claimed(t *testing.T) []domain.PhoneQuotaWarning {
	t.Helper()
	ws, err := claimAllPhoneQuotaWarnings(w.st, w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// wantMarks fails unless the counter's warned and refusal mark are as given (warned 0: NULL).
func (w quotaWorld) wantMarks(t *testing.T, what, scope, project, kind string, warned int, refused bool) {
	t.Helper()
	c := w.counter(t, scope, project, kind)
	got := 0
	if c.warned != nil {
		got = *c.warned
	}
	if !c.exists || got != warned || c.refused != refused {
		t.Fatalf("%s: counter exists %v, warned %v, refused %v; want warned %d, refused %v",
			what, c.exists, c.warned, c.refused, warned, refused)
	}
}

// wantOneWarning fails unless ws is exactly one warning of scope, kind, level and limit.
func wantOneWarning(t *testing.T, what string, ws []domain.PhoneQuotaWarning, scope, kind string, level int, limit int64) {
	t.Helper()
	if len(ws) != 1 || ws[0].Scope != scope || ws[0].Kind != kind || ws[0].Level != level || ws[0].Limit != limit {
		t.Fatalf("%s: warnings %+v; want one %s %s at %d %% of %d", what, ws, scope, kind, level, limit)
	}
}

// The reviewer's scenario (P2-1): a limit of 10 is reached and a message refused (O4: the 100 %
// warning); the limit is raised to 1,000. No "the limit is reached" mail follows — neither when the
// pass had not yet run before the raise, nor afterwards — and the new limit's two warnings go out at
// its own 80 % and 100 %, once each.
func TestPhoneQuotaRaisedLimitIsJudgedAnew(t *testing.T) {
	t.Run("the refusal not yet mailed", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, qn(10), nil, nil, nil)
		w.preset(t, qI, "", qSMS, 10)
		w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
		w.wantMarks(t, "refused under 10", qI, "", qSMS, 0, true)

		w.saveInstanceQuota(t, qn(1000), nil, nil, nil)
		w.wantMarks(t, "raised to 1000", qI, "", qSMS, 0, false)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("the pass after the raise mailed %+v; a refusal under 10 is no news under 1000", ws)
		}
		w.preset(t, qI, "", qSMS, 800)
		wantOneWarning(t, "80 % of 1000", w.claimed(t), qI, qSMS, 80, 1000)
		w.preset(t, qI, "", qSMS, 1000)
		wantOneWarning(t, "100 % of 1000", w.claimed(t), qI, qSMS, 100, 1000)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("mailed twice: %+v", ws)
		}
	})
	t.Run("the refusal mailed", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, qn(10), nil, nil, nil)
		w.preset(t, qI, "", qSMS, 10)
		w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
		wantOneWarning(t, "the refusal under 10", w.claimed(t), qI, qSMS, 100, 10)

		w.saveInstanceQuota(t, qn(1000), nil, nil, nil)
		w.wantMarks(t, "raised to 1000", qI, "", qSMS, 0, false)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("the pass after the raise mailed %+v", ws)
		}
		w.preset(t, qI, "", qSMS, 799)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("below 80 %% of 1000: %+v", ws)
		}
		w.preset(t, qI, "", qSMS, 800)
		wantOneWarning(t, "80 % of 1000", w.claimed(t), qI, qSMS, 80, 1000)
		w.preset(t, qI, "", qSMS, 1000)
		wantOneWarning(t, "100 % of 1000", w.claimed(t), qI, qSMS, 100, 1000)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("mailed twice: %+v", ws)
		}
	})
	t.Run("a raise that keeps the usage above 80 percent", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, nil, qn(100), nil, nil)
		w.preset(t, qI, "", qMin, 100)
		wantOneWarning(t, "100 % of 100", w.claimed(t), qI, qMin, 100, 100)
		w.saveInstanceQuota(t, nil, qn(125), nil, nil) // 100 >= 80 % of 125, < 125
		w.wantMarks(t, "raised to 125", qI, "", qMin, 80, false)
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("the 80 %% of 125 was already reached and mailed: %+v", ws)
		}
		w.preset(t, qI, "", qMin, 125)
		wantOneWarning(t, "100 % of 125", w.claimed(t), qI, qMin, 100, 125)
	})
}

// A lowered limit: a warning the usage still reaches under the new limit stays, one it now reaches is
// due once — never a second copy of one already sent.
func TestPhoneQuotaLoweredLimitIsJudgedAnew(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(1000), qn(100), nil, nil)
	w.preset(t, qI, "", qSMS, 850)
	w.preset(t, qI, "", qMin, 100)
	ws := w.claimed(t)
	if len(ws) != 2 {
		t.Fatalf("warnings under 1000 and 100: %+v", ws)
	}

	// SMS 850 of 1000 warned 80 → lowered to 100: 80 stays, 100 is now due once.
	// Minutes 100 of 100 warned 100 → lowered to 50: 100 stays, nothing is due.
	w.saveInstanceQuota(t, qn(100), qn(50), nil, nil)
	w.wantMarks(t, "sms lowered to 100", qI, "", qSMS, 80, false)
	w.wantMarks(t, "minutes lowered to 50", qI, "", qMin, 100, false)
	wantOneWarning(t, "100 % of the lowered 100", w.claimed(t), qI, qSMS, 100, 100)
	if ws := w.claimed(t); len(ws) != 0 {
		t.Fatalf("mailed twice: %+v", ws)
	}

	// Lowered below the usage while nothing was mailed: the 100 % alone, once.
	w.preset(t, qP, w.plain, qSMS, 40)
	w.saveInstanceQuota(t, qn(100), qn(50), qn(1000), nil)
	if ws := w.claimed(t); len(ws) != 0 {
		t.Fatalf("40 of 1000: %+v", ws)
	}
	w.saveInstanceQuota(t, qn(100), qn(50), qn(30), nil)
	wantOneWarning(t, "the project's 40 of 30", w.claimed(t), qP, qSMS, 100, 30)
	if ws := w.claimed(t); len(ws) != 0 {
		t.Fatalf("mailed twice: %+v", ws)
	}
}

// A removed limit (null) clears both marks; nothing is due without a limit.
func TestPhoneQuotaRemovedLimitClearsTheMarks(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(10), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 10)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	wantOneWarning(t, "under 10", w.claimed(t), qI, qSMS, 100, 10)
	w.saveInstanceQuota(t, nil, nil, nil, nil)
	w.wantMarks(t, "the limit removed", qI, "", qSMS, 0, false)
	if c := w.counter(t, qI, "", qSMS); c.used != 10 {
		t.Fatalf("the usage changed: %d", c.used)
	}

	// The same for a block's own limit.
	w.blockLimits(t, qn(5), nil)
	w.preset(t, qP, w.withBlk, qSMS, 5)
	w.mustReserve(t, w.sms(t, w.withBlk, w.chBlk, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	wantOneWarning(t, "the block's 5", w.claimed(t), qP, qSMS, 100, 5)
	w.blockLimits(t, nil, nil)
	w.wantMarks(t, "the block's limit removed", qP, w.withBlk, qSMS, 0, false)
}

// A save that changes no limit resets nothing — the instance's, the projects', a block's — whatever
// else it changes.
func TestPhoneQuotaUnchangedLimitResetsNothing(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(10), nil, qn(10), nil)
	w.blockLimits(t, qn(10), nil)
	for _, p := range []string{w.plain, w.withBlk} {
		w.preset(t, qP, p, qSMS, 10)
	}
	w.preset(t, qI, "", qSMS, 10)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	w.mustReserve(t, w.sms(t, w.withBlk, w.chBlk, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	w.claimed(t)
	w.wantMarks(t, "plain", qP, w.plain, qSMS, 100, true)
	w.wantMarks(t, "with a block", qP, w.withBlk, qSMS, 100, true)
	w.preset(t, qI, "", qSMS, 10) // the instance was given back nothing: the project refused first
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET refused_at = now(), warned = 100
		 WHERE scope_kind = 'instance'`); err != nil {
		t.Fatal(err)
	}

	inst, err := w.st.GetTelephonySettings(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	inst.Storm.PerNumberPerHour = 7 // something else changes
	if err := w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	inst.QuotaSMSSegments, inst.ProjectQuotaSMSSegments = nil, nil // not named: kept as stored
	if err := w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true,
		KeepQuota: domain.TelephonyQuotaKeep{SMSSegments: true, ProjectSMSSegments: true}}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	pt := ppBlock(true, 3)
	pt.QuotaSMSSegments = qn(10)
	w.saveBlock(t, pt)
	w.wantMarks(t, "instance", qI, "", qSMS, 100, true)
	w.wantMarks(t, "plain", qP, w.plain, qSMS, 100, true)
	w.wantMarks(t, "with a block", qP, w.withBlk, qSMS, 100, true)
}

// Whose counters a change touches: the instance's own pair the instance's counter only; the
// instance's per-project pair every project on the instance's provider, not a project with its own
// block; a block's own pair its project only. A block's arrival or removal changes the limit in force
// for its project, and is judged as a change of it.
func TestPhoneQuotaChangedLimitTouchesItsScopesOnly(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(10), nil, qn(10), nil)
	w.blockLimits(t, qn(10), nil)
	mark := func() {
		t.Helper()
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET refused_at = now(), warned = 100
			 WHERE kind = 'sms_segments'`); err != nil {
			t.Fatal(err)
		}
	}
	w.preset(t, qI, "", qSMS, 10)
	w.preset(t, qP, w.plain, qSMS, 10)
	w.preset(t, qP, w.withBlk, qSMS, 10)
	third, err := w.st.CreateProject(w.ctx, w.org, "search", "Search") // a second project on the instance's provider
	if err != nil {
		t.Fatal(err)
	}
	w.preset(t, qP, third.ID, qSMS, 10)
	mark()

	// The per-project pair raised: plain and the third, not withBlk, not the instance.
	w.saveInstanceQuota(t, qn(10), nil, qn(1000), nil)
	w.wantMarks(t, "plain after the project pair", qP, w.plain, qSMS, 0, false)
	w.wantMarks(t, "the third after the project pair", qP, third.ID, qSMS, 0, false)
	w.wantMarks(t, "with a block after the project pair", qP, w.withBlk, qSMS, 100, true)
	w.wantMarks(t, "instance after the project pair", qI, "", qSMS, 100, true)
	mark()

	// The instance's own pair raised: the instance only.
	w.saveInstanceQuota(t, qn(1000), nil, qn(1000), nil)
	w.wantMarks(t, "instance after its pair", qI, "", qSMS, 0, false)
	w.wantMarks(t, "plain after the instance pair", qP, w.plain, qSMS, 100, true)
	w.wantMarks(t, "with a block after the instance pair", qP, w.withBlk, qSMS, 100, true)
	mark()

	// The block's own pair raised: its project only.
	w.blockLimits(t, qn(1000), nil)
	w.wantMarks(t, "with a block after its pair", qP, w.withBlk, qSMS, 0, false)
	w.wantMarks(t, "plain after the block", qP, w.plain, qSMS, 100, true)
	w.wantMarks(t, "the third after the block", qP, third.ID, qSMS, 100, true)
	w.wantMarks(t, "instance after the block", qI, "", qSMS, 100, true)
	mark()

	// The block removed: its project returns to the per-project pair (1000 as well) — no change, no
	// reset; then the per-project pair lowered, and a block arriving with a different limit.
	if err := w.st.DeleteProjectTelephony(w.ctx, w.withBlk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
		t.Fatal(err)
	}
	w.wantMarks(t, "the block removed, the same limit in force", qP, w.withBlk, qSMS, 100, true)
	w.blockLimits(t, qn(20), nil)
	w.wantMarks(t, "a block arriving with 20 over 1000", qP, w.withBlk, qSMS, 0, false)
	w.wantMarks(t, "plain after a block arrives", qP, w.plain, qSMS, 100, true)
	mark()
	if err := w.st.DeleteProjectTelephony(w.ctx, w.withBlk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
		t.Fatal(err)
	}
	w.wantMarks(t, "the block of 20 removed, 1000 in force", qP, w.withBlk, qSMS, 0, false)
	w.wantMarks(t, "plain after a block is removed", qP, w.plain, qSMS, 100, true)
}

// A warning pass that judged a counter under the old limit, and a save of a new limit that commits
// before the pass claims it: the claim is judged under the limit in force when it is made, so the pass
// neither mails "the limit is reached" about 10 nor spends the 100 % warning of 1000.
func TestPhoneQuotaWarningClaimedUnderTheLimitInForce(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(10), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 10)
	phoneQuotaWarningBeforeClaim = func(context.Context) {
		phoneQuotaWarningBeforeClaim = nil
		w.saveInstanceQuota(t, qn(1000), nil, nil, nil)
	}
	t.Cleanup(func() { phoneQuotaWarningBeforeClaim = nil })
	if ws := w.claimed(t); len(ws) != 0 {
		t.Fatalf("claimed under the old limit: %+v", ws)
	}
	w.wantMarks(t, "after the pass", qI, "", qSMS, 0, false)
	w.preset(t, qI, "", qSMS, 1000)
	wantOneWarning(t, "100 % of 1000", w.claimed(t), qI, qSMS, 100, 1000)
}

// P2-2: at the largest limit (§4.1: 1,000,000,000) the 80 % test is exact at its edge and nothing
// overflows.
func TestPhoneQuotaWarnLevelAtTheLargestLimit(t *testing.T) {
	limit := domain.TelephonyQuotaMax
	for _, c := range []struct {
		used int64
		want int
	}{
		{799_999_999, 0},
		{800_000_000, 80},
		{999_999_999, 80},
		{1_000_000_000, 100},
		{1_000_000_001, 100},
	} {
		if got := phoneQuotaWarnLevel(c.used, &limit, false, nil); got != c.want {
			t.Errorf("used %d of %d: level %d, want %d", c.used, limit, got, c.want)
		}
	}
}

// P2-2: a reservation at the largest limit with usage one below it: two units are refused cleanly, one
// fits; the counter reads the limit.
func TestPhoneQuotaReservationAtTheLargestLimit(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(domain.TelephonyQuotaMax), nil, nil, nil)
	w.preset(t, qI, "", qSMS, int64(domain.TelephonyQuotaMax)-1)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 2, 2, false), domain.PhoneReservationQuotaExceeded)
	if c := w.counter(t, qI, "", qSMS); c.used != int64(domain.TelephonyQuotaMax)-1 || !c.refused {
		t.Fatalf("after the refusal: %+v", c)
	}
	wantOneWarning(t, "refused at the top", w.claimed(t), qI, qSMS, 100, int64(domain.TelephonyQuotaMax))
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationProceed)
	if c := w.counter(t, qI, "", qSMS); c.used != int64(domain.TelephonyQuotaMax) {
		t.Fatalf("after one unit: %d", c.used)
	}
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
}

// doneOrBlocked waits for done to deliver, or for a backend of the world's store to wait for a lock —
// whichever comes first — failing after 15 s. finished says done delivered (its error is then
// checked); otherwise the change is blocked and the caller collects done later.
func (w quotaWorld) doneOrBlocked(t *testing.T, done <-chan error) (finished bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the change: %v", err)
			}
			return true
		case <-time.After(20 * time.Millisecond):
		}
		// The lock is held by the code under test, stopped in its transaction by a step hook: the
		// waiter and its holder are both backends of the world's own store (lockWaitersInStore).
		waiting, err := lockWaitersInStore(w.ctx, w.st, "true")
		if err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return false
		}
	}
	t.Fatal("the change neither finished nor waited for a lock")
	return false
}

// collect waits for a blocked change to finish, failing after 15 s.
func collect(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the change: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the change never finished")
	}
}

// Code review 2, P2-1: a warning's claim that holds the counter and read the old limit commits while the
// save of a new limit waits for that counter. The save judges what the claim wrote — not what its
// statement saw before it waited — so an 80 % warning of 100 does not stand as the 80 % warning of 1,000.
func TestPhoneQuotaClaimCommittedWhileTheSaveWaitsIsJudgedAnew(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(100), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 85)
	done := make(chan error, 1)
	blocked := false
	phoneQuotaClaimBeforeCommit = func(context.Context) {
		phoneQuotaClaimBeforeCommit = nil
		go func() {
			inst, err := w.st.GetTelephonySettings(w.ctx)
			if err == nil {
				inst.QuotaSMSSegments = qn(1000)
				err = w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor)
			}
			done <- err
		}()
		blocked = !w.doneOrBlocked(t, done)
	}
	t.Cleanup(func() { phoneQuotaClaimBeforeCommit = nil })
	wantOneWarning(t, "80 % of 100, claimed while the save waits", w.claimed(t), qI, qSMS, 80, 100)
	if !blocked {
		t.Fatal("the save did not wait for the claim that holds the counter")
	}
	collect(t, done)
	w.wantMarks(t, "the save after the claim", qI, "", qSMS, 0, false)
	w.preset(t, qI, "", qSMS, 800)
	wantOneWarning(t, "80 % of 1000", w.claimed(t), qI, qSMS, 80, 1000)
}

// inFlight holds the reservation of in after it read its configuration, runs change meanwhile, then
// lets the reservation go: the reservation's status, and whether change had to wait for it.
func (w quotaWorld) inFlight(t *testing.T, in domain.PhoneReserveInput, change func() error) (domain.PhoneReservationStatus, bool) {
	t.Helper()
	held, release := holdReservationAt(t, in.OutboxEventID, "config_read")
	type result struct {
		r   domain.PhoneReservation
		err error
	}
	reserved := make(chan result, 1)
	go func() {
		r, err := w.st.ReservePhoneDelivery(w.ctx, in)
		reserved <- result{r, err}
	}()
	waitHeld(t, held)
	done := make(chan error, 1)
	go func() { done <- change() }()
	finished := w.doneOrBlocked(t, done)
	release()
	var res result
	select {
	case res = <-reserved:
	case <-time.After(15 * time.Second):
		t.Fatal("the reservation never finished")
	}
	if res.err != nil {
		t.Fatalf("reserve: %v", res.err)
	}
	if !finished {
		collect(t, done)
	}
	return res.r.Status, !finished
}

// Code review 2, P2-2: a reservation that read the limits before a save raised them refuses under the
// old limit — it came first — but its refusal does not outlive the save: the save waits for it and
// judges the counter after it. Through the instance's own pair, the per-project pair, and a project's
// first block.
func TestPhoneQuotaReservationInFlightAcrossARaise(t *testing.T) {
	t.Run("the instance's pair", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, qn(10), nil, nil, nil)
		w.preset(t, qI, "", qSMS, 10)
		status, waited := w.inFlight(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), func() error {
			inst, err := w.st.GetTelephonySettings(w.ctx)
			if err != nil {
				return err
			}
			inst.QuotaSMSSegments = qn(1000)
			return w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor)
		})
		w.wantMarks(t, "after both", qI, "", qSMS, 0, false)
		if status != domain.PhoneReservationQuotaExceeded || !waited {
			t.Fatalf("status %q, the save waited %v; want quota_exceeded and a save that waited", status, waited)
		}
		if ws := w.claimed(t); len(ws) != 0 {
			t.Fatalf("mailed: %+v", ws)
		}
	})
	t.Run("the per-project pair", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, nil, nil, qn(10), nil)
		w.preset(t, qP, w.plain, qSMS, 10)
		status, waited := w.inFlight(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), func() error {
			inst, err := w.st.GetTelephonySettings(w.ctx)
			if err != nil {
				return err
			}
			inst.ProjectQuotaSMSSegments = qn(1000)
			return w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor)
		})
		w.wantMarks(t, "after both", qP, w.plain, qSMS, 0, false)
		if status != domain.PhoneReservationQuotaExceeded || !waited {
			t.Fatalf("status %q, the save waited %v", status, waited)
		}
	})
	t.Run("a project's first block", func(t *testing.T) {
		w := newQuotaWorld(t)
		w.saveInstanceQuota(t, nil, nil, qn(10), nil)
		w.preset(t, qP, w.plain, qSMS, 10)
		status, waited := w.inFlight(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), func() error {
			pt := ppBlock(true, 0)
			pt.QuotaSMSSegments = qn(1000)
			return w.st.SaveProjectTelephony(w.ctx, w.plain, pt, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
		})
		w.wantMarks(t, "after both", qP, w.plain, qSMS, 0, false)
		if status != domain.PhoneReservationQuotaExceeded || !waited {
			t.Fatalf("status %q, the block's save waited %v", status, waited)
		}
	})
}

// Code review 2, P2-2 for what is charged outside a delivery — a code, a test SMS, a reply
// (chargePhoneQuotaTx): a charge that read the limits before a save raised them does not leave its
// refusal behind — the instance's pair, and a block's own pair, which the charge reads too.
func TestPhoneQuotaChargeInFlightAcrossARaise(t *testing.T) {
	for _, c := range []struct {
		name   string
		charge func(w quotaWorld) domain.PhoneQuotaCharge
		setup  func(t *testing.T, w quotaWorld)
		raise  func(w quotaWorld) error
		scope  string
		projOf func(w quotaWorld) string
	}{
		{"the instance's pair",
			func(w quotaWorld) domain.PhoneQuotaCharge {
				return domain.PhoneQuotaCharge{Instance: true, Kind: qSMS, Amount: 1}
			},
			func(t *testing.T, w quotaWorld) {
				w.saveInstanceQuota(t, qn(10), nil, nil, nil)
				w.preset(t, qI, "", qSMS, 10)
			},
			func(w quotaWorld) error {
				inst, err := w.st.GetTelephonySettings(w.ctx)
				if err != nil {
					return err
				}
				inst.QuotaSMSSegments = qn(1000)
				return w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor)
			},
			qI, func(quotaWorld) string { return "" }},
		{"a block's own pair",
			func(w quotaWorld) domain.PhoneQuotaCharge {
				return domain.PhoneQuotaCharge{ProjectID: w.withBlk, Kind: qSMS, Amount: 1}
			},
			func(t *testing.T, w quotaWorld) {
				w.blockLimits(t, qn(10), nil)
				w.preset(t, qP, w.withBlk, qSMS, 10)
			},
			func(w quotaWorld) error {
				pt := ppBlock(true, 0)
				pt.QuotaSMSSegments = qn(1000)
				return w.st.SaveProjectTelephony(w.ctx, w.withBlk, pt, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
			},
			qP, func(w quotaWorld) string { return w.withBlk }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newQuotaWorld(t)
			c.setup(t, w)
			done := make(chan error, 1)
			blocked := false
			phoneQuotaChargeLimitsRead = func(context.Context) {
				phoneQuotaChargeLimitsRead = nil
				go func() { done <- c.raise(w) }()
				blocked = !w.doneOrBlocked(t, done)
			}
			t.Cleanup(func() { phoneQuotaChargeLimitsRead = nil })
			charge := c.charge(w)
			if err := w.st.ReservePhoneQuota(w.ctx, &charge); !errors.Is(err, domain.ErrPhoneQuotaExceeded) {
				t.Fatalf("the charge under the old limit: %v", err)
			}
			if !blocked {
				// the change already finished; the mark first: what the bug leaves behind
				w.wantMarks(t, "after both", c.scope, c.projOf(w), qSMS, 0, false)
				t.Fatal("the save did not wait for the charge in flight")
			}
			collect(t, done)
			w.wantMarks(t, "after both", c.scope, c.projOf(w), qSMS, 0, false)
		})
	}
}

// Code review 2, P2-2: a refusal recorded on its own after its transaction rolled back (a verification
// code, afterPhoneCodeError) is recorded only while the limit it was refused under is still in force.
func TestPhoneQuotaRefusalRecordedOnlyUnderItsLimit(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(1000), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 10)
	month := w.month(t, 0)
	w.st.recordPhoneQuotaRefusal(w.ctx, &domain.PhoneQuotaExceededError{Scope: qI, Kind: qSMS, Used: 10, Limit: 10, Month: month})
	w.wantMarks(t, "a refusal under 10 recorded after the raise to 1000", qI, "", qSMS, 0, false)
	w.st.recordPhoneQuotaRefusal(w.ctx, &domain.PhoneQuotaExceededError{Scope: qI, Kind: qSMS, Used: 10, Limit: 1000, Month: month})
	w.wantMarks(t, "a refusal under the limit in force", qI, "", qSMS, 0, true)

	w.blockLimits(t, qn(20), nil)
	w.st.recordPhoneQuotaRefusal(w.ctx, &domain.PhoneQuotaExceededError{Scope: qP, ProjectID: w.withBlk, Kind: qSMS, Limit: 5, Month: month})
	if c := w.counter(t, qP, w.withBlk, qSMS); c.refused {
		t.Fatal("a block's refusal under 5 recorded under 20")
	}
	w.st.recordPhoneQuotaRefusal(w.ctx, &domain.PhoneQuotaExceededError{Scope: qP, ProjectID: w.withBlk, Kind: qSMS, Limit: 20, Month: month})
	if c := w.counter(t, qP, w.withBlk, qSMS); !c.refused {
		t.Fatal("a block's refusal under 20 not recorded")
	}
}

// Code review 2, P2-2: reservations, charges and warning claims run while the instance's limits and a
// block's limits change under them — no transaction is chosen as a deadlock victim and none fails.
// Run with -count=20.
func TestPhoneQuotaSavesAndReservationsConcurrently(t *testing.T) {
	w := newQuotaWorld(t)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings SET telephony = jsonb_set(telephony, '{storm}',
		    '{"per_incident_per_hour": 1000, "per_number_per_hour": 1000}') WHERE id = true`); err != nil {
		t.Fatal(err)
	}
	const rounds = 12
	ins := make([]domain.PhoneReserveInput, 0, 2*rounds)
	for i := 0; i < 2*rounds; i++ {
		ins = append(ins, w.sms(t, w.plain, w.chPlain, 1, 1, false))
	}
	w.preset(t, qI, "", qSMS, 5)
	w.preset(t, qP, w.plain, qSMS, 5)
	errs := make(chan error, 8*rounds)
	var wg sync.WaitGroup
	run := func(f func(i int) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if err := f(i); err != nil {
					errs <- err
				}
			}
		}()
	}
	for g := 0; g < 2; g++ {
		g := g
		run(func(i int) error {
			_, err := w.st.ReservePhoneDelivery(w.ctx, ins[g*rounds+i])
			return err
		})
	}
	run(func(i int) error {
		inst, err := w.st.GetTelephonySettings(w.ctx)
		if err != nil {
			return err
		}
		inst.QuotaSMSSegments, inst.ProjectQuotaSMSSegments = qn(6+i%3), qn(7-i%3)
		return w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor)
	})
	run(func(i int) error {
		pt := ppBlock(true, 0)
		pt.QuotaSMSSegments = qn(1 + i%2)
		return w.st.SaveProjectTelephony(w.ctx, w.withBlk, pt, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
	})
	run(func(i int) error {
		charge := domain.PhoneQuotaCharge{ProjectID: w.plain, Instance: true, Kind: qSMS, Amount: 1}
		if i%2 == 1 {
			charge = domain.PhoneQuotaCharge{ProjectID: w.withBlk, Kind: qSMS, Amount: 1}
		}
		if err := w.st.ReservePhoneQuota(w.ctx, &charge); err != nil && !errors.Is(err, domain.ErrPhoneQuotaExceeded) {
			return err
		}
		return nil
	})
	run(func(int) error {
		_, err := claimAllPhoneQuotaWarnings(w.st, w.ctx)
		return err
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Code review 2, P3-2: the SQL of a changed limit and phoneQuotaAt80 agree at the edge of the largest
// limit: 799,999,999 of 1,000,000,000 is under 80 %, 800,000,000 is at it.
func TestPhoneQuotaRejudgeArithmeticAtTheLargestLimit(t *testing.T) {
	w := newQuotaWorld(t)
	w.saveInstanceQuota(t, qn(100), qn(100), nil, nil)
	w.preset(t, qI, "", qSMS, 799_999_999)
	w.preset(t, qI, "", qMin, 800_000_000)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET warned = 100 WHERE scope_kind = 'instance'`); err != nil {
		t.Fatal(err)
	}
	w.saveInstanceQuota(t, qn(domain.TelephonyQuotaMax), qn(domain.TelephonyQuotaMax), nil, nil)
	max := int64(domain.TelephonyQuotaMax)
	for _, c := range []struct {
		kind string
		used int64
	}{{qSMS, 799_999_999}, {qMin, 800_000_000}} {
		want := 0
		if phoneQuotaAt80(c.used, max) {
			want = 80
		}
		w.wantMarks(t, fmt.Sprintf("%d of %d", c.used, max), qI, "", c.kind, want, false)
	}
	if phoneQuotaAt80(799_999_999, max) || !phoneQuotaAt80(800_000_000, max) {
		t.Fatal("phoneQuotaAt80 at the edge")
	}
}
