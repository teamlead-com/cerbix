package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 4 (open defect 9): an escalation pass reads its clock — its transaction's start,
// now() — in one statement and its candidate incidents in a later one, so it can see an incident
// whose start is LATER than its own clock: one opened by a transaction that began after the pass did
// and committed before the pass read its candidates, or one opened under a database clock that
// stepped back before the pass began. Such an incident has begun all the same; a step due at once
// (after 0 s) fires in that pass, and a later one does not.

// clockLadder is a project with one webhook channel, a monitor that is down, and its ladder: step 0
// due at once, step 1 after ten minutes.
type clockLadder struct {
	st      *Store
	ctx     context.Context
	project string
	monitor string
}

func newClockLadder(t *testing.T) clockLadder {
	t.Helper()
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatal(err)
	}
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelWebhook,
		Name: "primary", Config: map[string]string{"url": "https://example.com/primary"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	target := []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}
	policy, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: proj.ID, Name: "p",
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: target}, {AfterSeconds: 600, Targets: target}}})
	if err != nil {
		t.Fatal(err)
	}
	mon, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: "payments",
		Type: domain.MonitorHTTP, Target: "https://x", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true,
		AutoIncident: true, EscalationPolicyID: policy.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE monitors SET status = 'down' WHERE id = $1`, mon.ID); err != nil {
		t.Fatal(err)
	}
	return clockLadder{st: st, ctx: ctx, project: proj.ID, monitor: mon.ID}
}

func (l clockLadder) open(t *testing.T) string {
	t.Helper()
	inc, err := l.st.OpenAutoIncidentForTest(l.ctx, domain.Incident{ProjectID: l.project, MonitorID: l.monitor,
		Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "auto opened", "system")
	if err != nil {
		t.Fatal(err)
	}
	return inc.ID
}

// passOnce runs one pass and checks it fired step 0 alone, stamped no earlier than the incident's start.
// incidentID is read after the pass: the incident may be opened during it.
func (l clockLadder) passOnce(t *testing.T, incidentID func() string, what string) {
	t.Helper()
	pass, err := l.st.AdvanceEscalations(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var step int
	var started time.Time
	var last *time.Time
	if err := l.st.pool.QueryRow(l.ctx, `SELECT escalation_step, started_at, last_escalated_at FROM incidents WHERE id = $1`,
		incidentID()).Scan(&step, &started, &last); err != nil {
		t.Fatal(err)
	}
	if step != 1 || pass.MonitorSteps != 1 {
		t.Fatalf("%s: the ladder stopped at step %d (%d steps fired); want step 0 fired and step 1, due in ten "+
			"minutes, not", what, step, pass.MonitorSteps)
	}
	if last == nil || last.Before(started) {
		t.Fatalf("%s: last_escalated_at %v, before the incident's start %v", what, last, started)
	}
}

func TestAStepDueAtOnceFiresForAnIncidentOpenedAfterThePassBegan(t *testing.T) {
	l := newClockLadder(t)
	var incidentID string
	advanceEscalationsClockHook = func() {
		advanceEscalationsClockHook = nil
		incidentID = l.open(t) // its own transaction: begun after the pass's, committed before its candidates
	}
	t.Cleanup(func() { advanceEscalationsClockHook = nil })
	l.passOnce(t, func() string { return incidentID }, "an incident opened after the pass read its clock")
}

func TestAStepDueAtOnceFiresThoughTheDatabaseClockSteppedBack(t *testing.T) {
	l := newClockLadder(t)
	id := l.open(t)
	// The opening's clock two seconds ahead of the pass's: what a database clock that stepped back two
	// seconds between the opening's commit and the pass's start leaves.
	if _, err := l.st.pool.Exec(l.ctx, `UPDATE incidents SET started_at = now() + interval '2 seconds' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	l.passOnce(t, func() string { return id }, "an incident whose start is ahead of the pass's clock")
}

// iter-0232 round 5 (open defect 5): what the pass decides about an incident besides its steps — the
// end of a snooze and whoever is on call — is judged at the same instant as the steps: the later of
// the pass's clock and the incident's start. Judged at the pass's clock, an incident whose start is
// ahead of it had its step fired at one instant and its snooze and on-call read at an earlier one.

// dbNow is the database's clock, the one the fixtures below date their rows by.
func (l clockLadder) dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := l.st.pool.QueryRow(l.ctx, `SELECT now()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// stepEvents are the escalation steps the pass enqueued for the incident.
func (l clockLadder) stepEvents(t *testing.T, incidentID string) []domain.EscalationStepAlert {
	t.Helper()
	rows, err := l.st.pool.Query(l.ctx, `SELECT payload FROM outbox_events
		WHERE topic = $1 AND payload ->> 'incident_id' = $2 ORDER BY id`, domain.TopicEscalationStep, incidentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []domain.EscalationStepAlert
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var a domain.EscalationStepAlert
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// onCallLadder is the clock ladder's monitor on a ladder whose step 0 (at once) pages an on-call
// schedule — the rotation's one participant, onDuty — and whose step 1 is ten minutes later. It
// returns the schedule's id.
func (l clockLadder) onCallLadder(t *testing.T, onDuty string) string {
	t.Helper()
	sc, err := l.st.CreateOnCallSchedule(l.ctx, domain.OnCallSchedule{ProjectID: l.project, Name: "primary rotation",
		ShiftSeconds: 7 * 24 * 3600, AnchorAt: l.dbNow(t).Add(-time.Hour), Participants: []string{onDuty}})
	if err != nil {
		t.Fatal(err)
	}
	target := []domain.EscalationTarget{{Type: domain.EscalationTargetSchedule, ID: sc.ID}}
	policy, err := l.st.CreateEscalationPolicy(l.ctx, domain.EscalationPolicy{ProjectID: l.project, Name: "on call",
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: target}, {AfterSeconds: 600, Targets: target}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.st.pool.Exec(l.ctx, `UPDATE monitors SET escalation_policy_id = $2 WHERE id = $1`, l.monitor, policy.ID); err != nil {
		t.Fatal(err)
	}
	return sc.ID
}

func (l clockLadder) webhook(t *testing.T, name string) string {
	t.Helper()
	ch, err := l.st.CreateNotificationChannel(l.ctx, domain.NotificationChannel{ProjectID: l.project, Type: domain.ChannelWebhook,
		Name: name, Config: map[string]string{"url": "https://example.com/" + name}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return ch.ID
}

// pagedOnce checks the pass fired step 0 alone and paged exactly want with it.
func (l clockLadder) pagedOnce(t *testing.T, incidentID, want, what string) {
	t.Helper()
	ev := l.stepEvents(t, incidentID)
	if len(ev) != 1 || ev[0].Step != 0 || ev[0].Repeat {
		t.Fatalf("%s: the pass enqueued %+v; want step 0 alone", what, ev)
	}
	if len(ev[0].ChannelIDs) != 1 || ev[0].ChannelIDs[0] != want {
		t.Fatalf("%s: step 0 paged %v; want the override's channel %s, on call at the incident's start, "+
			"the instant the step fired at", what, ev[0].ChannelIDs, want)
	}
}

// An override that begins after the pass read its clock and before the incident opened: step 0 fires
// at the incident's start, and pages whoever is on call then — the override.
func TestAStepDueAtOncePagesTheOverrideThatBeganBeforeAnIncidentOpenedDuringThePass(t *testing.T) {
	l := newClockLadder(t)
	rotation, override := l.webhook(t, "rotation"), l.webhook(t, "override")
	schedule := l.onCallLadder(t, rotation)
	var incidentID string
	advanceEscalationsClockHook = func() {
		advanceEscalationsClockHook = nil
		// The override begins now, by the database's own clock — after the pass's clock — and the
		// incident opens after it, each in a transaction of its own committed before the pass's
		// candidates.
		var begins time.Time
		if err := l.st.pool.QueryRow(l.ctx, `SELECT clock_timestamp()`).Scan(&begins); err != nil {
			t.Error(err)
			return
		}
		if _, err := l.st.AddOnCallOverride(l.ctx, domain.OnCallOverride{ScheduleID: schedule, ChannelID: override,
			StartsAt: begins, EndsAt: begins.Add(time.Hour)}); err != nil {
			t.Error(err)
			return
		}
		incidentID = l.open(t)
	}
	t.Cleanup(func() { advanceEscalationsClockHook = nil })
	what := "an override that began after the pass read its clock, before the incident opened"
	l.passOnce(t, func() string { return incidentID }, what)
	l.pagedOnce(t, incidentID, override, what)
}

// The same with the database clock stepped back: the incident's start is five minutes ahead of the
// pass's clock and the override began between the two.
func TestAStepDueAtOncePagesTheOverrideThatBeganBeforeTheIncidentThoughTheClockSteppedBack(t *testing.T) {
	l := newClockLadder(t)
	rotation, override := l.webhook(t, "rotation"), l.webhook(t, "override")
	schedule := l.onCallLadder(t, rotation)
	now := l.dbNow(t)
	if _, err := l.st.AddOnCallOverride(l.ctx, domain.OnCallOverride{ScheduleID: schedule, ChannelID: override,
		StartsAt: now.Add(2 * time.Minute), EndsAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	id := l.open(t)
	if _, err := l.st.pool.Exec(l.ctx, `UPDATE incidents SET started_at = $2 WHERE id = $1`, id, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	what := "an override that began before an incident whose start is ahead of the pass's clock"
	l.passOnce(t, func() string { return id }, what)
	l.pagedOnce(t, id, override, what)
}

// A snooze that ended inside the pass — after the pass's clock, by the incident's start, which a
// database clock stepped back left five minutes ahead of it: at the instant the pass judges the
// incident at the snooze is over, so the ladder's repeat, due at once (its one step fired before and
// paged nobody, so nothing was ever sent to repeat from), is sent in this pass.
func TestARepeatDueAtOnceIsSentWhenTheSnoozeEndedInsideThePass(t *testing.T) {
	l := newClockLadder(t)
	ch := l.webhook(t, "repeat")
	target := []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch}}
	policy, err := l.st.CreateEscalationPolicy(l.ctx, domain.EscalationPolicy{ProjectID: l.project, Name: "repeating",
		RepeatLast: true, Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: target}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.st.pool.Exec(l.ctx, `UPDATE monitors SET escalation_policy_id = $2, renotify_seconds = 600 WHERE id = $1`,
		l.monitor, policy.ID); err != nil {
		t.Fatal(err)
	}
	id := l.open(t)
	now := l.dbNow(t)
	started, snoozedAt, snoozedUntil := now.Add(5*time.Minute), now.Add(-time.Minute), now.Add(time.Minute)
	// Step 0 fired in an earlier pass and paged nobody: the ladder is done, nothing was ever sent, so
	// the repeat is due at once whenever the ladder is not snoozed.
	if _, err := l.st.pool.Exec(l.ctx, `UPDATE incidents SET started_at = $2, escalation_step = 1, last_escalated_at = NULL,
		escalation_snoozed_at = $3, escalation_snoozed_until = $4 WHERE id = $1`, id, started, snoozedAt, snoozedUntil); err != nil {
		t.Fatal(err)
	}
	pass, err := l.st.AdvanceEscalations(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev := l.stepEvents(t, id)
	if pass.MonitorSteps != 1 || len(ev) != 1 || !ev[0].Repeat || len(ev[0].ChannelIDs) != 1 || ev[0].ChannelIDs[0] != ch {
		t.Fatalf("a snooze that ended inside the pass (until %s; the incident started %s): the pass sent %d steps %+v; "+
			"want the repeat to %s — at the incident's start, the instant its ladder is judged at, the snooze is over",
			snoozedUntil.Format(time.RFC3339Nano), started.Format(time.RFC3339Nano), pass.MonitorSteps, ev, ch)
	}
	var last *time.Time
	var pausedAtStep time.Duration
	var pausedUS int64
	if err := l.st.pool.QueryRow(l.ctx, `SELECT last_escalated_at, (EXTRACT(EPOCH FROM escalation_paused_at_step) * 1000000)::bigint
		FROM incidents WHERE id = $1`, id).Scan(&last, &pausedUS); err != nil {
		t.Fatal(err)
	}
	pausedAtStep = time.Duration(pausedUS) * time.Microsecond
	if last == nil || !last.Equal(started) || pausedAtStep != snoozedUntil.Sub(snoozedAt) {
		t.Fatalf("after the repeat: last_escalated_at %v, paused at step %s; want the incident's start %v and the whole "+
			"snooze, %s", last, pausedAtStep, started, snoozedUntil.Sub(snoozedAt))
	}
}
