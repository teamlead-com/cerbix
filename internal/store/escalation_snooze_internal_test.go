package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.3, P12, P17: a snooze pauses the ladder's CLOCK. Every step offset and every repeat is
// measured through `pause(now())`, so a snoozed ladder resumes with its spacing preserved, none of
// its steps skipped and none fired twice — and a ladder nobody snoozed is the ladder it always was.
//
// Time is virtual: the rig starts at +0 when the incident opens, and `advance` moves the clock by
// shifting every absolute instant of the incident BACK by the same amount, as the existing ladder
// tests back-date relative to now(). Real time only ever runs ahead of the virtual clock (by
// milliseconds), so "due at +35" is asserted at +35 and "not yet" a full minute before.

type snoozeLadder struct {
	afterMin   []int // each step's offset in minutes
	schedStep  int   // index of the step targeting the on-call schedule instead of the channel; -1 none
	repeatLast bool
	renotify   int // seconds
}

type snoozeRig struct {
	t         *testing.T
	st        *Store
	ctx       context.Context
	service   bool
	incID     string
	projectID string
	monitorID string
	serviceID string
	channelID string
	schedID   string
	firing    bool // service: live_firing as the next pass sees it
	seen      int  // step events of this incident already returned by pass
}

func (l snoozeLadder) steps(channelID, schedID string) []domain.EscalationStep {
	out := make([]domain.EscalationStep, len(l.afterMin))
	for i, m := range l.afterMin {
		tgt := domain.EscalationTarget{Type: domain.EscalationTargetChannel, ID: channelID}
		if i == l.schedStep {
			tgt = domain.EscalationTarget{Type: domain.EscalationTargetSchedule, ID: schedID}
		}
		out[i] = domain.EscalationStep{AfterSeconds: m * 60, Targets: []domain.EscalationTarget{tgt}}
	}
	return out
}

// forBothSubjects runs fn once for a monitor's incident and once for a service's, each on a fresh
// store: the monitor ladder reads its policy live, the service ladder its snapshot, and §5.3 holds
// for both candidate queries.
func forBothSubjects(t *testing.T, l snoozeLadder, fn func(t *testing.T, r *snoozeRig)) {
	t.Run("monitor", func(t *testing.T) { fn(t, newMonitorSnoozeRig(t, l)) })
	t.Run("service", func(t *testing.T) { fn(t, newServiceSnoozeRig(t, l)) })
}

func newMonitorSnoozeRig(t *testing.T, l snoozeLadder) *snoozeRig {
	t.Helper()
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{
		ProjectID: proj.ID, Type: domain.ChannelWebhook, Name: "ladder",
		Config: map[string]string{"url": "https://example.com/ladder"}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	sched, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{
		ProjectID: proj.ID, Name: "rotation", ShiftSeconds: 604800,
		AnchorAt: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), Participants: []string{ch.ID},
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	policy, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{
		ProjectID: proj.ID, Name: "p", RepeatLast: l.repeatLast, Steps: l.steps(ch.ID, sched.ID),
	})
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 3,
		ProjectID:         proj.ID, Name: "payments-api", Type: domain.MonitorHTTP, Target: "https://x",
		IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, AutoIncident: true,
		RenotifySeconds: l.renotify, EscalationPolicyID: policy.ID,
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	exec(t, st, ctx, `UPDATE monitors SET status = 'down' WHERE id = $1`, mon.ID)
	inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{
		ProjectID: proj.ID, MonitorID: mon.ID, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto,
	}, "auto opened", "system")
	if err != nil {
		t.Fatalf("incident: %v", err)
	}
	return &snoozeRig{t: t, st: st, ctx: ctx, incID: inc.ID, projectID: proj.ID, monitorID: mon.ID,
		channelID: ch.ID, schedID: sched.ID}
}

func newServiceSnoozeRig(t *testing.T, l snoozeLadder) *snoozeRig {
	t.Helper()
	st, ctx := serviceSchemaStore(t)
	f, inc := escalatingService(t, st, ctx)
	sched, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{
		ProjectID: f.projectID, Name: "rotation", ShiftSeconds: 604800,
		AnchorAt: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), Participants: []string{f.channelID},
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	raw, err := json.Marshal(l.steps(f.channelID, sched.ID))
	if err != nil {
		t.Fatalf("encode steps: %v", err)
	}
	// The ladder this incident froze at open is the one under test: the policy and the snapshot say
	// the same thing, and the cadence is the service's own (D-0185).
	exec(t, st, ctx, `UPDATE escalation_policies SET steps = $2, repeat_last = $3 WHERE id = $1`,
		f.policyID, raw, l.repeatLast)
	exec(t, st, ctx, `UPDATE incident_escalation_snapshots SET steps = $2, repeat_last = $3 WHERE incident_id = $1`,
		inc.ID, raw, l.repeatLast)
	exec(t, st, ctx, `UPDATE services SET renotify_seconds = $2 WHERE id = $1`, f.serviceID, l.renotify)
	armLive(t, st, ctx, f.armFixture)
	return &snoozeRig{t: t, st: st, ctx: ctx, service: true, incID: inc.ID, projectID: f.projectID,
		serviceID: f.serviceID, channelID: f.channelID, schedID: sched.ID, firing: true}
}

// advance moves the virtual clock forward by `min` minutes.
func (r *snoozeRig) advance(min int) {
	r.t.Helper()
	d := fmt.Sprintf("%d minutes", min)
	exec(r.t, r.st, r.ctx, `UPDATE incidents
	    SET started_at = started_at - $2::interval,
	        last_escalated_at = last_escalated_at - $2::interval,
	        escalation_snoozed_at = escalation_snoozed_at - $2::interval,
	        escalation_snoozed_until = escalation_snoozed_until - $2::interval
	  WHERE id = $1`, r.incID, d)
	exec(r.t, r.st, r.ctx, `UPDATE incident_escalation_snapshots SET due_base = due_base - $2::interval
	  WHERE incident_id = $1`, r.incID, d)
}

// snooze does what the snooze door does to the four columns (§5.3): it settles the current snooze
// into the total — its elapsed part only — and sets the new pair, starting now.
func (r *snoozeRig) snooze(min int) {
	r.t.Helper()
	exec(r.t, r.st, r.ctx, `UPDATE incidents
	    SET escalation_paused_total = escalation_paused_total + CASE
	            WHEN escalation_snoozed_at IS NULL THEN interval '0'
	            ELSE LEAST(now(), escalation_snoozed_until) - escalation_snoozed_at END,
	        escalation_snoozed_at = now(),
	        escalation_snoozed_until = now() + make_interval(mins => $2)
	  WHERE id = $1`, r.incID, min)
}

// selectable flips the condition that removes the incident from its candidate query without
// touching the incident: a monitor in an FR-043 recovery run, a service no longer live-firing.
func (r *snoozeRig) selectable(ok bool) {
	r.t.Helper()
	if r.service {
		r.firing = ok
		return
	}
	if ok {
		exec(r.t, r.st, r.ctx,
			`UPDATE monitors SET consecutive_successes = 0, recovery_started_at = NULL WHERE id = $1`, r.monitorID)
		return
	}
	seedRun(r.t, r.st, r.ctx, r.monitorID, 1)
}

// pageable flips FR-023's pageability predicate: a monitor that is down or up, a service that owns
// paging or not.
func (r *snoozeRig) pageable(ok bool) {
	r.t.Helper()
	if r.service {
		exec(r.t, r.st, r.ctx, `UPDATE services SET owns_paging = $2 WHERE id = $1`, r.serviceID, ok)
		return
	}
	status := map[bool]string{true: "down", false: "up"}[ok]
	exec(r.t, r.st, r.ctx, `UPDATE monitors SET status = $2 WHERE id = $1`, r.monitorID, status)
}

type firedStep struct {
	step   int
	repeat bool
}

func (f firedStep) String() string {
	if f.repeat {
		return fmt.Sprintf("repeat(%d)", f.step)
	}
	return fmt.Sprintf("step(%d)", f.step)
}

// pass runs one ladder pass and returns the step events it enqueued for this incident, in step order.
func (r *snoozeRig) pass() []firedStep {
	r.t.Helper()
	if r.service {
		setFiring(r.t, r.st, r.ctx, r.serviceID, r.firing, true) // a fresh lease every pass
	}
	if _, err := r.st.AdvanceEscalations(r.ctx); err != nil {
		r.t.Fatalf("advance escalations: %v", err)
	}
	rows, err := r.st.pool.Query(r.ctx,
		`SELECT payload FROM outbox_events WHERE topic = $1 AND payload->>'incident_id' = $2
		  ORDER BY created_at, (payload->>'step')::int, id`, domain.TopicEscalationStep, r.incID)
	if err != nil {
		r.t.Fatalf("read steps: %v", err)
	}
	defer rows.Close()
	var all []firedStep
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			r.t.Fatalf("scan step: %v", err)
		}
		var a domain.EscalationStepAlert
		if err := json.Unmarshal(raw, &a); err != nil {
			r.t.Fatalf("decode step: %v", err)
		}
		all = append(all, firedStep{step: a.Step, repeat: a.Repeat})
	}
	if err := rows.Err(); err != nil {
		r.t.Fatalf("iterate steps: %v", err)
	}
	fresh := all[r.seen:]
	r.seen = len(all)
	return fresh
}

// expect runs a pass at the current virtual instant and asserts exactly what it fired.
func (r *snoozeRig) expect(at string, want ...firedStep) {
	r.t.Helper()
	got := r.pass()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		r.t.Fatalf("at %s: fired %v, want %v", at, got, want)
	}
}

func (r *snoozeRig) pausedAtStep() time.Duration {
	r.t.Helper()
	var us int64
	if err := r.st.pool.QueryRow(r.ctx,
		`SELECT (EXTRACT(EPOCH FROM escalation_paused_at_step) * 1000000)::bigint FROM incidents WHERE id = $1`,
		r.incID).Scan(&us); err != nil {
		r.t.Fatalf("read paused_at_step: %v", err)
	}
	return time.Duration(us) * time.Microsecond
}

func (r *snoozeRig) escalationStep() int {
	r.t.Helper()
	var n int
	if err := r.st.pool.QueryRow(r.ctx, `SELECT escalation_step FROM incidents WHERE id = $1`, r.incID).Scan(&n); err != nil {
		r.t.Fatalf("read escalation_step: %v", err)
	}
	return n
}

func firedLadderStep(i int) firedStep   { return firedStep{step: i} }
func firedLadderRepeat(i int) firedStep { return firedStep{step: i, repeat: true} }

// §5.3's worked example: a ladder of 0 / +5 / +10 snoozed for 30 minutes at +3 fires its +5 step at
// +35 and its +10 step at +40 — the same spacing, shifted. Nothing is dumped at the snooze's end.
func TestSnoozeShiftsTheLadder(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}, func(t *testing.T, r *snoozeRig) {
		r.expect("+0", firedLadderStep(0))
		r.advance(3)
		r.snooze(30) // until +33
		r.advance(2)
		r.expect("+5 (snoozed)")
		r.advance(5)
		r.expect("+10 (snoozed)")
		r.advance(22)
		r.expect("+32 (snoozed)")
		r.advance(1)
		r.expect("+33 (snooze over, nothing due)")
		r.advance(1)
		r.expect("+34")
		r.advance(1)
		r.expect("+35", firedLadderStep(1))
		r.advance(1)
		r.expect("+36")
		r.advance(3)
		r.expect("+39")
		r.advance(1)
		r.expect("+40", firedLadderStep(2))
		r.advance(60)
		r.expect("+100")
		if p := r.pausedAtStep(); p != 30*time.Minute {
			t.Fatalf("paused_at_step = %v after the last step, want 30m (the pause when it fired)", p)
		}
	})
}

// A new snooze settles the old one: 30 at +3 replaced at +23 by another 30 pauses 50 in all, not 30
// and not 60 — the +5 step at +55, the +10 step at +60.
func TestSnoozeReplacedAt23(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}, func(t *testing.T, r *snoozeRig) {
		r.expect("+0", firedLadderStep(0))
		r.advance(3)
		r.snooze(30)
		r.advance(20)
		r.snooze(30) // at +23, until +53; settled 20
		r.advance(12)
		r.expect("+35 (second snooze)")
		r.advance(18)
		r.expect("+53 (snooze over, nothing due)")
		r.advance(1)
		r.expect("+54")
		r.advance(1)
		r.expect("+55", firedLadderStep(1))
		r.advance(4)
		r.expect("+59")
		r.advance(1)
		r.expect("+60", firedLadderStep(2))
		r.advance(30)
		r.expect("+90")
	})
}

// Nothing is accrued on the first pass after the snooze ends: an incident that is not selectable at
// that moment (a monitor in a recovery run, a service not live-firing) keeps its pause and its
// shifted due times when it becomes selectable again.
func TestSnoozeEndsWhileUnselectable(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}, func(t *testing.T, r *snoozeRig) {
		r.expect("+0", firedLadderStep(0))
		r.advance(3)
		r.snooze(30) // until +33
		r.advance(29)
		r.selectable(false)
		r.expect("+32 (snoozed, unselectable)")
		r.advance(2)
		r.expect("+34 (unselectable)")
		r.advance(2)
		r.selectable(true)
		r.expect("+36", firedLadderStep(1))
		r.advance(3)
		r.expect("+39")
		r.advance(1)
		r.expect("+40", firedLadderStep(2))
	})
}

// repeat_last is held by the pause too, and the pause is counted once: last step at 0, a 30-minute
// snooze at +2, a 10-minute cadence — the first repeat at +40, the second at +50, not +80.
func TestSnoozeRepeatLastSecondRepeat(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0}, schedStep: -1, repeatLast: true, renotify: 600},
		func(t *testing.T, r *snoozeRig) {
			r.expect("+0", firedLadderStep(0))
			r.advance(2)
			r.snooze(30) // until +32
			r.advance(10)
			r.expect("+12 (snoozed)")
			r.advance(21)
			r.expect("+33 (snooze over, repeat not due)")
			r.advance(6)
			r.expect("+39")
			r.advance(1)
			r.expect("+40", firedLadderRepeat(0))
			if p := r.pausedAtStep(); p != 30*time.Minute {
				t.Fatalf("paused_at_step = %v after the repeat, want 30m", p)
			}
			r.advance(9)
			r.expect("+49")
			r.advance(1)
			r.expect("+50", firedLadderRepeat(0))
			r.advance(9)
			r.expect("+59")
			r.advance(1)
			r.expect("+60", firedLadderRepeat(0))
		})
}

// A cadence longer than the snooze: renotify of an hour, 30 minutes snoozed at +10 — the repeat is
// held the full 30 minutes, to +90.
func TestSnoozeRepeatLastLongerThanTheSnooze(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0}, schedStep: -1, repeatLast: true, renotify: 3600},
		func(t *testing.T, r *snoozeRig) {
			r.expect("+0", firedLadderStep(0))
			r.advance(10)
			r.snooze(30) // until +40
			r.advance(50)
			r.expect("+60 (unpaused cadence would fire here)")
			r.advance(29)
			r.expect("+89")
			r.advance(1)
			r.expect("+90", firedLadderRepeat(0))
		})
}

// `escalation_paused_at_step` is written whenever, and only when, `last_escalated_at` is. A step that
// resolved no target advances the ladder but moves neither — otherwise the pause since the last real
// page would be forgotten and the repeat would come early.
func TestSnoozeStepWithoutTargetKeepsPausedAtStep(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5}, schedStep: 1, repeatLast: true, renotify: 600},
		func(t *testing.T, r *snoozeRig) {
			r.expect("+0", firedLadderStep(0))
			// Nobody is on call: the +5 step will resolve no target.
			exec(t, r.st, r.ctx, `UPDATE oncall_schedules SET participants = '[]' WHERE id = $1`, r.schedID)
			r.advance(2)
			r.snooze(30) // until +32
			r.advance(33)
			r.expect("+35 (the shifted +5 step fires with no target)")
			if n := r.escalationStep(); n != 2 {
				t.Fatalf("escalation_step = %d at +35, want 2 — an empty step still advances", n)
			}
			if p := r.pausedAtStep(); p != 0 {
				t.Fatalf("paused_at_step = %v after a step with no target, want 0 — it moves only with last_escalated_at", p)
			}
			// Someone is on call again: the repeat is due at 0 + 10 + (30 - 0) = +40.
			exec(t, r.st, r.ctx, `UPDATE oncall_schedules SET participants = jsonb_build_array($2::text) WHERE id = $1`,
				r.schedID, r.channelID)
			r.advance(1)
			r.expect("+36")
			r.advance(3)
			r.expect("+39")
			r.advance(1)
			r.expect("+40", firedLadderRepeat(1))
			if p := r.pausedAtStep(); p != 30*time.Minute {
				t.Fatalf("paused_at_step = %v after the repeat, want 30m", p)
			}
		})
}

// P12: the deferred step re-checks FR-023's pageability predicates when it fires, not at snooze time.
func TestSnoozedLadderRechecksPageabilityAtFire(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}, func(t *testing.T, r *snoozeRig) {
		r.expect("+0", firedLadderStep(0))
		r.advance(3)
		r.snooze(30) // until +33
		r.advance(10)
		r.pageable(false) // the monitor is up / the service stops owning paging during the snooze
		r.advance(20)
		r.expect("+33 (snooze over, not pageable)")
		r.advance(1)
		r.pageable(true) // pageable again before the shifted +5 step is due
		r.expect("+34 (pageable, nothing due)")
		r.advance(1)
		r.expect("+35", firedLadderStep(1))
		r.advance(3)
		r.pageable(false)
		r.advance(2)
		r.expect("+40 (the shifted +10 step is due, not pageable)")
		r.advance(5)
		r.expect("+45 (not pageable)")
		r.pageable(true)
		r.expect("+45 (pageable again)", firedLadderStep(2))
	})
}

// P14 / NFR-018: a ladder nobody snoozed fires the same steps at the same passes as it always did,
// repeats included, and never writes `escalation_paused_at_step`.
func TestUnsnoozedLadderIsUnchanged(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1, repeatLast: true, renotify: 600},
		func(t *testing.T, r *snoozeRig) {
			r.expect("+0", firedLadderStep(0))
			r.advance(4)
			r.expect("+4")
			r.advance(1)
			r.expect("+5", firedLadderStep(1))
			r.advance(4)
			r.expect("+9")
			r.advance(1)
			r.expect("+10", firedLadderStep(2))
			r.advance(9)
			r.expect("+19")
			r.advance(1)
			r.expect("+20", firedLadderRepeat(2))
			r.advance(10)
			r.expect("+30", firedLadderRepeat(2))
			// A pass long overdue fires everything due at once, exactly as before: one repeat.
			r.advance(35)
			r.expect("+65", firedLadderRepeat(2))
			if p := r.pausedAtStep(); p != 0 {
				t.Fatalf("paused_at_step = %v on a ladder never snoozed, want 0", p)
			}
		})
}

// "Skip while snoozed" is a predicate of its own, not a by-product of the pause: a step that was
// ALREADY overdue when the snooze began — it fell due while the incident was unselectable — is held
// until the snooze ends, even though the incident becomes selectable during it.
func TestSnoozeHoldsAStepOverdueBeforeIt(t *testing.T) {
	forBothSubjects(t, snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}, func(t *testing.T, r *snoozeRig) {
		r.expect("+0", firedLadderStep(0))
		r.advance(4)
		r.selectable(false)
		r.advance(2)
		r.expect("+6 (the +5 step is overdue, unselectable)")
		r.snooze(30) // at +6, until +36
		r.advance(2)
		r.selectable(true)
		r.expect("+8 (selectable, snoozed)")
		r.advance(27)
		r.expect("+35 (snoozed)")
		r.advance(1)
		r.expect("+36 (snooze over: the +5 step, shifted to +35)", firedLadderStep(1))
		r.advance(3)
		r.expect("+39")
		r.advance(1)
		r.expect("+40", firedLadderStep(2))
	})
}
