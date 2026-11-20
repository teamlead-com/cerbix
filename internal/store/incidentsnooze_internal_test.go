package store

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.3, P12, P19 — the snooze door. Under the incident's row lock it settles the running
// snooze into escalation_paused_total and sets the new pair; the total pause of one incident is
// capped at 4 h (R12: whole minutes); a refusal writes nothing; a grant writes the four columns, the
// audit row `incident.snooze` and the phone_actions row — and never updated_at, an outbox event or an
// incident_updates row (R13). DB-gated; the rigs are escalation_snooze_internal_test.go's.

// snzLadder is a ladder whose steps lie in the future of every test here, so no pass is needed.
var snzLadder = snoozeLadder{afterMin: []int{0, 5, 10}, schedStep: -1}

// snzCols is the incident's snooze state as the four columns hold it, plus updated_at.
type snzCols struct {
	pausedTotal  time.Duration
	pausedAtStep time.Duration
	snoozedAt    *time.Time
	snoozedUntil *time.Time
	updatedAt    time.Time
}

func snzRead(t *testing.T, r *snoozeRig) snzCols {
	t.Helper()
	var c snzCols
	var totalUS, atStepUS int64
	if err := r.st.pool.QueryRow(r.ctx, `SELECT
		    (EXTRACT(EPOCH FROM escalation_paused_total) * 1000000)::bigint,
		    (EXTRACT(EPOCH FROM escalation_paused_at_step) * 1000000)::bigint,
		    escalation_snoozed_at, escalation_snoozed_until, updated_at
		  FROM incidents WHERE id = $1`, r.incID).
		Scan(&totalUS, &atStepUS, &c.snoozedAt, &c.snoozedUntil, &c.updatedAt); err != nil {
		t.Fatalf("read snooze columns: %v", err)
	}
	c.pausedTotal = time.Duration(totalUS) * time.Microsecond
	c.pausedAtStep = time.Duration(atStepUS) * time.Microsecond
	return c
}

func (c snzCols) equal(o snzCols) bool {
	eqT := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	return c.pausedTotal == o.pausedTotal && c.pausedAtStep == o.pausedAtStep &&
		eqT(c.snoozedAt, o.snoozedAt) && eqT(c.snoozedUntil, o.snoozedUntil) && c.updatedAt.Equal(o.updatedAt)
}

// snzDBNow is the database's clock.
func snzDBNow(t *testing.T, r *snoozeRig) time.Time {
	t.Helper()
	var now time.Time
	if err := r.st.pool.QueryRow(r.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// snzAge moves the running snooze `d` into the past, as the passing of time would.
func snzAge(t *testing.T, r *snoozeRig, d time.Duration) {
	t.Helper()
	exec(t, r.st, r.ctx, `UPDATE incidents
	    SET escalation_snoozed_at = escalation_snoozed_at - make_interval(secs => $2),
	        escalation_snoozed_until = escalation_snoozed_until - make_interval(secs => $2)
	  WHERE id = $1`, r.incID, d.Seconds())
}

// snzPerson is a person who replies to a phone alert, with the delivery row the reply answers.
type snzPerson struct {
	userID   string
	name     string
	actor    AuditActor
	delivery string
}

func snzNewPerson(t *testing.T, r *snoozeRig, email string) snzPerson {
	t.Helper()
	u := phoneUser(t, r.st, r.ctx, email)
	name := "Person " + strings.TrimSuffix(email, "@example.com")
	exec(t, r.st, r.ctx, `UPDATE users SET display_name = $2 WHERE id = $1`, u, name)
	var d string
	if err := r.st.pool.QueryRow(r.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, incident_id, user_id, number_hash, number_masked,
		     kind, alert_kind, reason)
		VALUES ($1, $2, gen_random_uuid(), $3, $4, 'snooze-test-hash', '+90•••••6869', 'sms', $5, 'sent')
		RETURNING id::text`, r.projectID, r.channelID, r.incID, u, domain.PhoneAlertEscalationStep).Scan(&d); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
	return snzPerson{userID: u, name: name, actor: AuditActor{ActorUserID: u, Label: email}, delivery: d}
}

func (p snzPerson) sms() PhoneActionRef {
	return PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: p.delivery}
}

func snzDo(t *testing.T, r *snoozeRig, p snzPerson, minutes int) IncidentSnoozeResult {
	t.Helper()
	res, err := r.st.SnoozeIncidentByPrincipal(r.ctx, r.incID, minutes, p.actor, p.sms())
	if err != nil {
		t.Fatalf("snooze %d: %v", minutes, err)
	}
	return res
}

// snzWrites counts everything a snooze could write anywhere: audit rows, action rows, outbox events
// and the incident's timeline.
type snzWrites struct{ audits, snoozeAudits, actions, outbox, updates int }

func snzCount(t *testing.T, r *snoozeRig) snzWrites {
	t.Helper()
	return snzWrites{
		audits:       countSQL(t, r.st, r.ctx, `SELECT count(*) FROM audit_logs`),
		snoozeAudits: countSQL(t, r.st, r.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'incident.snooze'`),
		actions:      countSQL(t, r.st, r.ctx, `SELECT count(*) FROM phone_actions`),
		outbox:       countSQL(t, r.st, r.ctx, `SELECT count(*) FROM outbox_events`),
		updates:      countSQL(t, r.st, r.ctx, `SELECT count(*) FROM incident_updates WHERE incident_id = $1`, r.incID),
	}
}

// snzRunning gives the incident a settled pause and a running snooze, so that "unchanged" means
// something: a refusal must leave four non-default columns exactly as they were.
func snzRunning(t *testing.T, r *snoozeRig) {
	t.Helper()
	exec(t, r.st, r.ctx, `UPDATE incidents
	    SET escalation_paused_total = interval '10 minutes',
	        escalation_paused_at_step = interval '4 minutes',
	        escalation_snoozed_at = now() - interval '5 minutes',
	        escalation_snoozed_until = now() + interval '25 minutes'
	  WHERE id = $1`, r.incID)
}

// §5.3 "A new snooze settles the old one": a 30-minute snooze replaced after 20 minutes by another 30
// adds 20 to the settled total and sets the new pair — 50 minutes in all, not 30 and not 60. An
// expired snooze settles its whole length, and never more.
func TestSnoozeReplacesAndSettles(t *testing.T) {
	forBothSubjects(t, snzLadder, func(t *testing.T, r *snoozeRig) {
		p := snzNewPerson(t, r, "ada@example.com")

		before := snzDBNow(t, r)
		res := snzDo(t, r, p, 30)
		if res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30 || res.Incident.ID != r.incID {
			t.Fatalf("first: %+v; want snoozed 30 on %s", res, r.incID)
		}
		c := snzRead(t, r)
		if c.pausedTotal != 0 || c.snoozedAt == nil || c.snoozedUntil == nil {
			t.Fatalf("first: columns %+v; want total 0 and the pair set", c)
		}
		if c.snoozedAt.Before(before) || c.snoozedAt.After(snzDBNow(t, r)) {
			t.Fatalf("first: snoozed_at %v outside the call (%v..)", c.snoozedAt, before)
		}
		if got := c.snoozedUntil.Sub(*c.snoozedAt); got != 30*time.Minute {
			t.Fatalf("first: snooze length %v; want 30m", got)
		}

		snzAge(t, r, 20*time.Minute) // T+20
		before = snzDBNow(t, r)
		res = snzDo(t, r, p, 30)
		if res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30 {
			t.Fatalf("replace: %+v; want snoozed 30", res)
		}
		c = snzRead(t, r)
		// 20 minutes, plus the milliseconds between the two calls' clocks.
		if c.pausedTotal < 20*time.Minute || c.pausedTotal > 20*time.Minute+10*time.Second {
			t.Fatalf("replace: paused_total %v; want the old snooze's elapsed 20m", c.pausedTotal)
		}
		if c.snoozedAt == nil || c.snoozedAt.Before(before) || c.snoozedUntil.Sub(*c.snoozedAt) != 30*time.Minute {
			t.Fatalf("replace: pair %v..%v; want reset to a fresh 30m from the call", c.snoozedAt, c.snoozedUntil)
		}
		if c.pausedAtStep != 0 {
			t.Fatalf("replace: paused_at_step %v; the door never writes it", c.pausedAtStep)
		}

		settled := c.pausedTotal
		snzAge(t, r, 40*time.Minute) // the second snooze ran out 10 minutes ago
		res = snzDo(t, r, p, 15)
		if res.Outcome != IncidentSnoozed || res.GrantedMinutes != 15 {
			t.Fatalf("after expiry: %+v; want snoozed 15", res)
		}
		c = snzRead(t, r)
		if c.pausedTotal != settled+30*time.Minute {
			t.Fatalf("after expiry: paused_total %v; want %v (+ the expired snooze's whole 30m, no more)",
				c.pausedTotal, settled+30*time.Minute)
		}
		if c.snoozedUntil.Sub(*c.snoozedAt) != 15*time.Minute {
			t.Fatalf("after expiry: pair length %v; want 15m", c.snoozedUntil.Sub(*c.snoozedAt))
		}
	})
}

// §5.3 "The cap", R12: the total pause is at most 4 h; a request past it is shortened to the whole
// minutes left, and with less than one whole minute left it is refused and writes nothing. The pause
// counted is pause(now) (Q8, revision 12): the settled total and the ELAPSED part of a running snooze,
// never its planned end — what the settle adds when a reply replaces it. A snooze whose end has
// passed counts in full. Whatever is granted, the pause at the new snooze's end stays within the cap.
func TestSnoozeCapShortensAndRefuses(t *testing.T) {
	forBothSubjects(t, snzLadder, func(t *testing.T, r *snoozeRig) {
		p := snzNewPerson(t, r, "ada@example.com")
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '3 hours 48 minutes' WHERE id = $1`, r.incID)

		res := snzDo(t, r, p, 60)
		if res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != 12 {
			t.Fatalf("ask 60 at 3h48: %+v; want shortened to 12", res)
		}
		c := snzRead(t, r)
		if c.pausedTotal != 3*time.Hour+48*time.Minute || c.snoozedUntil.Sub(*c.snoozedAt) != 12*time.Minute {
			t.Fatalf("ask 60 at 3h48: columns %+v; want total 3h48 and a 12m pair", c)
		}
		var target string
		if err := r.st.pool.QueryRow(r.ctx,
			`SELECT target FROM audit_logs WHERE action = 'incident.snooze' ORDER BY created_at DESC, id LIMIT 1`).
			Scan(&target); err != nil {
			t.Fatal(err)
		}
		if want := "incident " + r.incID + " · snoozed 12m · via=sms"; target != want {
			t.Fatalf("audit target %q; want %q", target, want)
		}
		var minutes int
		if err := r.st.pool.QueryRow(r.ctx, `SELECT minutes FROM phone_actions WHERE incident_id = $1`, r.incID).
			Scan(&minutes); err != nil || minutes != 12 {
			t.Fatalf("action minutes %d (%v); want 12, the minutes granted", minutes, err)
		}

		// What the running 12 minutes have not spent is still left: 30 s into them, 11 whole minutes.
		// (30 s, not 0: the milliseconds between two statements must not decide a whole minute.)
		snzAge(t, r, 30*time.Second)
		if res = snzDo(t, r, p, 30); res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != 11 {
			t.Fatalf("ask 30 30s into the shortened 12: %+v; want shortened to 11", res)
		}
		c = snzRead(t, r)
		if c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt) > domain.SnoozeCap {
			t.Fatalf("the pause at the snooze's end %v is past the cap", c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt))
		}

		// 3h48m30s settled; 10m45s into those 11 minutes, 45 s are left: under one whole minute, refused.
		snzAge(t, r, 10*time.Minute+45*time.Second)
		cols, writes := snzRead(t, r), snzCount(t, r)
		res = snzDo(t, r, p, 30)
		if res.Outcome != IncidentSnoozeLimitReached || res.GrantedMinutes != 0 || res.Incident.ID != r.incID {
			t.Fatalf("ask 30 with 45s left: %+v; want limit_reached", res)
		}
		if got := snzRead(t, r); !got.equal(cols) {
			t.Fatalf("limit_reached wrote the columns: %+v; was %+v", got, cols)
		}
		if got := snzCount(t, r); got != writes {
			t.Fatalf("limit_reached wrote rows: %+v; was %+v", got, writes)
		}

		// 30 s left: under one whole minute is the limit.
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '3 hours 59 minutes 30 seconds',
		    escalation_snoozed_at = NULL, escalation_snoozed_until = NULL WHERE id = $1`, r.incID)
		cols, writes = snzRead(t, r), snzCount(t, r)
		res = snzDo(t, r, p, 1)
		if res.Outcome != IncidentSnoozeLimitReached || res.GrantedMinutes != 0 {
			t.Fatalf("ask 1 with 30s left: %+v; want limit_reached", res)
		}
		if got := snzRead(t, r); !got.equal(cols) {
			t.Fatalf("limit_reached (30s) wrote the columns: %+v; was %+v", got, cols)
		}
		if got := snzCount(t, r); got != writes {
			t.Fatalf("limit_reached (30s) wrote rows: %+v; was %+v", got, writes)
		}

		// Exactly what is left is a plain grant, not a shortened one.
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '3 hours 48 minutes' WHERE id = $1`, r.incID)
		if res = snzDo(t, r, p, 12); res.Outcome != IncidentSnoozed || res.GrantedMinutes != 12 {
			t.Fatalf("ask 12 with 12 left: %+v; want snoozed 12", res)
		}

		// A running snooze counts only what it has spent: at 3h30 settled with a 20m snooze 5½ minutes
		// in, 24 whole minutes are left — not the 10 its planned end would leave.
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '3 hours 30 minutes',
		    escalation_snoozed_at = now() - interval '5 minutes 30 seconds',
		    escalation_snoozed_until = now() + interval '14 minutes 30 seconds'
		  WHERE id = $1`, r.incID)
		if res = snzDo(t, r, p, 30); res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != 24 {
			t.Fatalf("ask 30 at 3h30 + a running 20m 5m30s in: %+v; want shortened to 24", res)
		}
		c = snzRead(t, r)
		if c.pausedTotal < 3*time.Hour+35*time.Minute+30*time.Second ||
			c.pausedTotal > 3*time.Hour+35*time.Minute+40*time.Second {
			t.Fatalf("settled %v; want 3h35m30s (the running snooze's elapsed part)", c.pausedTotal)
		}
		if c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt) > domain.SnoozeCap {
			t.Fatalf("the pause at the snooze's end %v is past the cap", c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt))
		}

		// A snooze whose end has passed counts in full, and exactly: 3h settled and an expired 30m
		// leave 30 minutes.
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '3 hours',
		    escalation_snoozed_at = now() - interval '40 minutes', escalation_snoozed_until = now() - interval '10 minutes'
		  WHERE id = $1`, r.incID)
		if res = snzDo(t, r, p, 60); res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != 30 {
			t.Fatalf("ask 60 at 3h + an expired 30m: %+v; want shortened to 30", res)
		}
		if c = snzRead(t, r); c.pausedTotal != 3*time.Hour+30*time.Minute {
			t.Fatalf("settled %v; want exactly 3h30 (the expired snooze whole, no more)", c.pausedTotal)
		}
	})
}

// §11 "Backend of FR-041b", Q8: the cap after a 30-minute snooze replaced at 20 minutes leaves 220 —
// the replaced snooze spent 20 minutes of the 4 hours, not 30. "At 20 minutes" is 19m30s here: the
// milliseconds the test's own statements add must not take the 220th whole minute away (R12), so the
// assertions are exact.
func TestSnoozeCapCountsWhatAReplacedSnoozeSpent(t *testing.T) {
	forBothSubjects(t, snzLadder, func(t *testing.T, r *snoozeRig) {
		p := snzNewPerson(t, r, "ada@example.com")
		if res := snzDo(t, r, p, 30); res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30 {
			t.Fatalf("first: %+v; want snoozed 30", res)
		}
		snzAge(t, r, 20*time.Minute-30*time.Second)
		if res := snzDo(t, r, p, 30); res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30 {
			t.Fatalf("replace at 20: %+v; want snoozed 30", res)
		}

		// What the door counts against the cap now, read by the door's own expression: 220 whole
		// minutes are left, so a request for 240 is shortened to 220.
		var us int64
		if err := r.st.pool.QueryRow(r.ctx, `SELECT `+snoozeCapPauseSQL+` FROM incidents i WHERE i.id = $1`,
			r.incID).Scan(&us); err != nil {
			t.Fatal(err)
		}
		if got := snoozeGrant(240, time.Duration(us)*time.Microsecond); got != 220 {
			t.Fatalf("a request for 240 after a 30m snooze replaced at 20m is granted %d; want 220 (pause counted %v)",
				got, time.Duration(us)*time.Microsecond)
		}

		// Through the door, with two hours settled before: 100 left, so 120 is shortened to exactly 100
		// (counting the replacement's planned end would leave 70).
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = escalation_paused_total + interval '2 hours'
		  WHERE id = $1`, r.incID)
		res := snzDo(t, r, p, 120)
		if res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != 100 {
			t.Fatalf("ask 120 at 2h + the replaced snooze's 19m30s: %+v; want shortened to 100", res)
		}
		c := snzRead(t, r)
		if c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt) > domain.SnoozeCap {
			t.Fatalf("the pause at the snooze's end %v is past the cap", c.pausedTotal+c.snoozedUntil.Sub(*c.snoozedAt))
		}
	})
}

// §5.3 "Only an open, unacknowledged incident that has a ladder can be snoozed; otherwise the reply
// says why not and nothing is written — no column, no audit row, no phone_actions row." In R14's
// order from "resolved" on: resolved → acknowledged → no ladder → cap.
func TestSnoozeRefusalsWriteNothing(t *testing.T) {
	type refusal struct {
		name    string
		service bool
		setup   func(t *testing.T, r *snoozeRig, p snzPerson)
		want    IncidentSnoozeOutcome
		ackedBy func(p snzPerson) string // the name AcknowledgedByName must carry
	}
	resolve := func(t *testing.T, r *snoozeRig, p snzPerson) {
		t.Helper()
		if _, err := r.st.AddIncidentUpdateByPrincipal(r.ctx, domain.IncidentUpdate{IncidentID: r.incID,
			Status: domain.IncidentResolved, Body: "fixed", Author: "ops"}, p.actor); err != nil {
			t.Fatal(err)
		}
	}
	acknowledge := func(t *testing.T, r *snoozeRig, p snzPerson) {
		t.Helper()
		if _, err := r.st.AcknowledgeIncidentByPrincipal(r.ctx, r.incID, p.userID, p.actor); err != nil {
			t.Fatal(err)
		}
	}
	atCap := func(t *testing.T, r *snoozeRig) {
		exec(t, r.st, r.ctx, `UPDATE incidents SET escalation_paused_total = interval '4 hours',
		    escalation_snoozed_at = NULL, escalation_snoozed_until = NULL WHERE id = $1`, r.incID)
	}
	noPolicy := func(t *testing.T, r *snoozeRig, _ snzPerson) {
		exec(t, r.st, r.ctx, `UPDATE monitors SET escalation_policy_id = NULL WHERE id = $1`, r.monitorID)
	}
	cases := []refusal{
		{name: "monitor incident resolved", setup: resolve, want: IncidentSnoozeAlreadyResolved},
		{name: "service incident resolved", service: true, setup: resolve, want: IncidentSnoozeAlreadyResolved},
		{name: "acknowledged, by a named person", setup: acknowledge, want: IncidentSnoozeAlreadyAcknowledged,
			ackedBy: func(p snzPerson) string { return p.name }},
		{name: "acknowledged by a person since deleted", setup: func(t *testing.T, r *snoozeRig, p snzPerson) {
			gone := snzNewPerson(t, r, "gone@example.com")
			acknowledge(t, r, gone)
			exec(t, r.st, r.ctx, `DELETE FROM users WHERE id = $1`, gone.userID)
		}, want: IncidentSnoozeAlreadyAcknowledged, ackedBy: func(snzPerson) string { return "" }},
		{name: "service incident acknowledged", service: true, setup: acknowledge, want: IncidentSnoozeAlreadyAcknowledged,
			ackedBy: func(p snzPerson) string { return p.name }},
		{name: "monitor without a policy", setup: noPolicy, want: IncidentSnoozeNoLadder},
		{name: "service whose policy was detached", service: true, setup: func(t *testing.T, r *snoozeRig, _ snzPerson) {
			exec(t, r.st, r.ctx, `UPDATE services SET escalation_policy_id = NULL WHERE id = $1`, r.serviceID)
		}, want: IncidentSnoozeNoLadder},
		{name: "service no longer owning paging", service: true, setup: func(t *testing.T, r *snoozeRig, _ snzPerson) {
			exec(t, r.st, r.ctx, `UPDATE services SET owns_paging = false WHERE id = $1`, r.serviceID)
		}, want: IncidentSnoozeNoLadder},
		{name: "a manual incident climbs no ladder", setup: func(t *testing.T, r *snoozeRig, _ snzPerson) {
			exec(t, r.st, r.ctx, `UPDATE incidents SET source = 'manual' WHERE id = $1`, r.incID)
		}, want: IncidentSnoozeNoLadder},
		// R14's order: each refusal outranks the ones after it.
		{name: "resolved outranks acknowledged", setup: func(t *testing.T, r *snoozeRig, p snzPerson) {
			acknowledge(t, r, p)
			resolve(t, r, p)
		}, want: IncidentSnoozeAlreadyResolved},
		{name: "acknowledged outranks no ladder", setup: func(t *testing.T, r *snoozeRig, p snzPerson) {
			noPolicy(t, r, p)
			acknowledge(t, r, p)
		}, want: IncidentSnoozeAlreadyAcknowledged, ackedBy: func(p snzPerson) string { return p.name }},
		{name: "no ladder outranks the cap", setup: func(t *testing.T, r *snoozeRig, p snzPerson) {
			noPolicy(t, r, p)
			atCap(t, r)
		}, want: IncidentSnoozeNoLadder},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var r *snoozeRig
			if c.service {
				r = newServiceSnoozeRig(t, snzLadder)
			} else {
				r = newMonitorSnoozeRig(t, snzLadder)
			}
			p := snzNewPerson(t, r, "ada@example.com")
			snzRunning(t, r)
			c.setup(t, r, p)
			cols, writes := snzRead(t, r), snzCount(t, r)

			res := snzDo(t, r, p, 30)
			if res.Outcome != c.want || res.GrantedMinutes != 0 || res.Incident.ID != r.incID {
				t.Fatalf("outcome %+v; want %q", res, c.want)
			}
			wantName := ""
			if c.ackedBy != nil {
				wantName = c.ackedBy(p)
			}
			if res.AcknowledgedByName != wantName {
				t.Fatalf("acknowledged by %q; want %q", res.AcknowledgedByName, wantName)
			}
			if got := snzRead(t, r); !got.equal(cols) {
				t.Fatalf("a refusal wrote the columns: %+v; was %+v", got, cols)
			}
			if got := snzCount(t, r); got != writes {
				t.Fatalf("a refusal wrote rows: %+v; was %+v", got, writes)
			}
		})
	}

	t.Run("bad input is an error before anything", func(t *testing.T) {
		r := newMonitorSnoozeRig(t, snzLadder)
		p := snzNewPerson(t, r, "ada@example.com")
		cols, writes := snzRead(t, r), snzCount(t, r)
		for _, bad := range []struct {
			name    string
			id      string
			minutes int
			actor   AuditActor
			ref     PhoneActionRef
		}{
			{"0 minutes", r.incID, 0, p.actor, p.sms()},
			{"121 minutes", r.incID, 121, p.actor, p.sms()},
			{"via web", r.incID, 30, p.actor, PhoneActionRef{Via: "web"}},
			{"no actor", r.incID, 30, AuditActor{}, p.sms()},
			{"a token is no person", r.incID, 30, AuditActor{ViaToken: true, Label: "token:bot"}, p.sms()},
		} {
			if _, err := r.st.SnoozeIncidentByPrincipal(r.ctx, bad.id, bad.minutes, bad.actor, bad.ref); err == nil {
				t.Fatalf("%s: no error", bad.name)
			}
		}
		var missing string
		if err := r.st.pool.QueryRow(r.ctx, `SELECT gen_random_uuid()::text`).Scan(&missing); err != nil {
			t.Fatal(err)
		}
		if _, err := r.st.SnoozeIncidentByPrincipal(r.ctx, missing, 30, p.actor, p.sms()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing incident: %v; want ErrNotFound", err)
		}
		if _, err := r.st.SnoozeIncidentByPrincipal(r.ctx, "not-a-uuid", 30, p.actor, p.sms()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("malformed id: %v; want ErrNotFound", err)
		}
		if got := snzRead(t, r); !got.equal(cols) {
			t.Fatalf("bad input wrote the columns: %+v; was %+v", got, cols)
		}
		if got := snzCount(t, r); got != writes {
			t.Fatalf("bad input wrote rows: %+v; was %+v", got, writes)
		}
	})
}

// §5.3 "Who and when": the audit row `incident.snooze` with the target
// `incident <id> · snoozed <m>m · via=sms|voice` and the person as actor, and the phone_actions row
// naming the minutes granted, the delivery and the person — in the same transaction as the columns.
func TestSnoozeAuditAndAction(t *testing.T) {
	r := newMonitorSnoozeRig(t, snzLadder)
	p := snzNewPerson(t, r, "ada@example.com")

	if res := snzDo(t, r, p, 45); res.Outcome != IncidentSnoozed || res.GrantedMinutes != 45 {
		t.Fatalf("snooze 45: %+v", res)
	}
	type auditRow struct {
		actor    *string
		viaToken bool
		target   string
	}
	readAudits := func() []auditRow {
		rows, err := r.st.pool.Query(r.ctx, `SELECT actor_user_id::text, via_token, target FROM audit_logs
			 WHERE action = 'incident.snooze' ORDER BY created_at, id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []auditRow
		for rows.Next() {
			var a auditRow
			if err := rows.Scan(&a.actor, &a.viaToken, &a.target); err != nil {
				t.Fatal(err)
			}
			out = append(out, a)
		}
		return out
	}
	audits := readAudits()
	if len(audits) != 1 || audits[0].actor == nil || *audits[0].actor != p.userID || audits[0].viaToken ||
		audits[0].target != "incident "+r.incID+" · snoozed 45m · via=sms" {
		t.Fatalf("audits %+v; want one `incident %s · snoozed 45m · via=sms` by %s", audits, r.incID, p.userID)
	}

	type actionRow struct {
		project, incident, user, delivery, action, via string
		minutes                                        *int
	}
	readActions := func() []actionRow {
		rows, err := r.st.pool.Query(r.ctx, `SELECT project_id::text, incident_id::text, COALESCE(user_id::text, ''),
			       COALESCE(delivery_id::text, ''), action, via, minutes
			  FROM phone_actions ORDER BY created_at, id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []actionRow
		for rows.Next() {
			var a actionRow
			if err := rows.Scan(&a.project, &a.incident, &a.user, &a.delivery, &a.action, &a.via, &a.minutes); err != nil {
				t.Fatal(err)
			}
			out = append(out, a)
		}
		return out
	}
	acts := readActions()
	if len(acts) != 1 || acts[0].project != r.projectID || acts[0].incident != r.incID || acts[0].user != p.userID ||
		acts[0].delivery != p.delivery || acts[0].action != domain.PhoneActionSnooze || acts[0].via != domain.PhoneViaSMS ||
		acts[0].minutes == nil || *acts[0].minutes != 45 {
		t.Fatalf("actions %+v; want one snooze of 45 by %s on delivery %s", acts, p.userID, p.delivery)
	}

	// A keypress: via=voice, and a reply with no known delivery stores none.
	res, err := r.st.SnoozeIncidentByPrincipal(r.ctx, r.incID, domain.SnoozeDefaultMinutes, p.actor,
		PhoneActionRef{Via: domain.PhoneViaVoice})
	if err != nil || res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30 {
		t.Fatalf("key 2: %+v %v", res, err)
	}
	audits = readAudits()
	if len(audits) != 2 || audits[1].target != "incident "+r.incID+" · snoozed 30m · via=voice" {
		t.Fatalf("audits %+v; want a second `snoozed 30m · via=voice`", audits)
	}
	acts = readActions()
	if len(acts) != 2 || acts[1].via != domain.PhoneViaVoice || acts[1].delivery != "" || *acts[1].minutes != 30 {
		t.Fatalf("actions %+v; want a second voice snooze of 30 with no delivery", acts)
	}
}

// R13, P19: a snooze is the ladder's business — it writes no incident_updates row, no outbox event,
// and leaves updated_at as it was, so the incident list does not resort on a snooze.
func TestSnoozeDoesNotTouchUpdatedAtOrOutbox(t *testing.T) {
	forBothSubjects(t, snzLadder, func(t *testing.T, r *snoozeRig) {
		p := snzNewPerson(t, r, "ada@example.com")
		cols, writes := snzRead(t, r), snzCount(t, r)

		res := snzDo(t, r, p, 30)
		if res.Outcome != IncidentSnoozed {
			t.Fatalf("snooze: %+v", res)
		}
		if !res.Incident.UpdatedAt.Equal(cols.updatedAt) {
			t.Fatalf("result updated_at %v; was %v", res.Incident.UpdatedAt, cols.updatedAt)
		}
		// The result is the row, every field but impact, which the door never reads (NFR-035).
		row, err := r.st.GetIncident(r.ctx, r.incID)
		if err != nil {
			t.Fatal(err)
		}
		row.Impact = ""
		gotJSON, _ := json.Marshal(res.Incident)
		wantJSON, _ := json.Marshal(row)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("result incident %s; want the row without impact %s", gotJSON, wantJSON)
		}
		after := snzRead(t, r)
		if !after.updatedAt.Equal(cols.updatedAt) {
			t.Fatalf("updated_at %v; was %v", after.updatedAt, cols.updatedAt)
		}
		got := snzCount(t, r)
		if got.outbox != writes.outbox || got.updates != writes.updates {
			t.Fatalf("outbox %d→%d, incident_updates %d→%d; a snooze writes neither",
				writes.outbox, got.outbox, writes.updates, got.updates)
		}
		if got.snoozeAudits != writes.snoozeAudits+1 || got.actions != writes.actions+1 {
			t.Fatalf("writes %+v; was %+v; want one audit and one action row", got, writes)
		}
	})
}

// Concurrent replies serialize on the incident's row lock and each settles the one before it: no
// CHECK violation, no lost write, and the committed pause stays under the cap.
func TestSnoozeConcurrentRepliesSerialize(t *testing.T) {
	r := newMonitorSnoozeRig(t, snzLadder)
	p := snzNewPerson(t, r, "ada@example.com")
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.st.SnoozeIncidentByPrincipal(r.ctx, r.incID, 30, p.actor, p.sms())
			if err == nil && (res.Outcome != IncidentSnoozed || res.GrantedMinutes != 30) {
				err = errors.New("outcome " + string(res.Outcome))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent snooze: %v", err)
		}
	}
	c := snzRead(t, r)
	if c.pausedTotal < 0 || c.pausedTotal > 10*time.Second || c.snoozedUntil.Sub(*c.snoozedAt) != 30*time.Minute {
		t.Fatalf("columns %+v; want a near-zero settled total and one 30m pair", c)
	}
	if w := snzCount(t, r); w.actions != n || w.snoozeAudits != n {
		t.Fatalf("writes %+v; want %d actions and %d audits", w, n, n)
	}
}

// The door's columns are the ladder's: §5.3's replacement example driven through the door rather than
// by SQL — 30 at +3 replaced at +23 by another 30 pauses 50 in all, so the +5 step fires at +55 and the
// +10 step at +60, for both candidate queries.
func TestSnoozeDoorDrivesTheLadder(t *testing.T) {
	forBothSubjects(t, snzLadder, func(t *testing.T, r *snoozeRig) {
		p := snzNewPerson(t, r, "ada@example.com")
		r.expect("+0", firedLadderStep(0))
		r.advance(3)
		snzDo(t, r, p, 30)
		r.advance(20)
		snzDo(t, r, p, 30) // at +23, until +53; settled 20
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
	})
}

// §5.5 (revision 14, the external review of the SPA): the read's granted_seconds is the pause granted
// in all — the settled snoozes and the WHOLE current window, run or not — and the SPA says how much of
// the 4 h limit is left from it alone: floor((cap_seconds - granted_seconds) / 60) whole minutes. Proved
// here against the door's own bookkeeping, through a chain the door wrote: a first snooze, a running one
// replaced by a shorter one, a longer one after it ran out, a running one replaced by a longer one, and
// a window shortened by the cap. Two properties at every step:
//   - granted_seconds is ceil(escalation_paused_total + (snoozed_until - snoozed_at)) of the columns —
//     no function of the read's clock: it does not move while the window runs or after it ended;
//   - the minutes the SPA calls left are EXACTLY what the door grants once the window has run — a whole
//     minute promised is a minute granted, and "the 4 h limit is now reached" is a refusal. The settled
//     total carries fractions of a second (a replaced snooze settles its elapsed part to the
//     microsecond), and only ceil keeps the two equal there: floor((C - ceil(p)) / 60) = floor((C - p) / 60)
//     for an integer C, while floor(p) would promise a minute the door refuses whenever (C - p) mod 60
//     lies strictly between 59 and 60 s.
func TestIncidentSnoozeGrantedSecondsFollowsTheDoor(t *testing.T) {
	r := newMonitorSnoozeRig(t, snzLadder)
	p := snzNewPerson(t, r, "ada@example.com")

	view := func(label string) *domain.IncidentSnoozeView {
		t.Helper()
		v, err := r.st.IncidentSnooze(r.ctx, r.incID)
		if err != nil || v == nil {
			t.Fatalf("%s: snooze view = %+v, %v", label, v, err)
		}
		if v.CapSeconds != 14400 {
			t.Fatalf("%s: cap_seconds = %d, want 14400", label, v.CapSeconds)
		}
		return v
	}
	// fromColumns is granted computed from what the door wrote: the settled total and the whole window,
	// rounded up to a whole second.
	fromColumns := func() int64 {
		t.Helper()
		c := snzRead(t, r)
		d := c.pausedTotal + c.snoozedUntil.Sub(*c.snoozedAt)
		return int64((d + time.Second - time.Microsecond) / time.Second)
	}
	// leftMin is the SPA's rule (frontend/src/lib/phone.ts, snoozeFacts).
	leftMin := func(v *domain.IncidentSnoozeView) int {
		return max(0, int((v.CapSeconds-v.GrantedSeconds)/60))
	}
	check := func(label string, v *domain.IncidentSnoozeView, active bool) {
		t.Helper()
		if v.Active != active {
			t.Fatalf("%s: active = %v, want %v", label, v.Active, active)
		}
		if want := fromColumns(); v.GrantedSeconds != want {
			t.Fatalf("%s: granted_seconds = %d, want %d (ceil of the settled total + the whole window)",
				label, v.GrantedSeconds, want)
		}
		if v.PausedSeconds > v.GrantedSeconds {
			t.Fatalf("%s: paused_seconds %d is past granted_seconds %d", label, v.PausedSeconds, v.GrantedSeconds)
		}
		if v.GrantedSeconds > v.CapSeconds {
			t.Fatalf("%s: granted_seconds %d is past the cap", label, v.GrantedSeconds)
		}
	}

	// Before any snooze: no snooze at all.
	if v, err := r.st.IncidentSnooze(r.ctx, r.incID); err != nil || v != nil {
		t.Fatalf("never snoozed = %+v, %v; want nil", v, err)
	}

	// A first 30-minute snooze: 1800 granted, exactly, from its first second to its last.
	if res := snzDo(t, r, p, 30); res.GrantedMinutes != 30 {
		t.Fatalf("first: %+v; want 30", res)
	}
	v := view("first")
	check("first", v, true)
	if v.GrantedSeconds != 1800 || v.PausedSeconds > 5 {
		t.Fatalf("first: granted %d, paused %d; want 1800 and ~0", v.GrantedSeconds, v.PausedSeconds)
	}
	snzAge(t, r, 20*time.Minute+250*time.Millisecond)
	v = view("first, 20 min in")
	check("first, 20 min in", v, true)
	if v.GrantedSeconds != 1800 || v.PausedSeconds < 1200 || v.PausedSeconds > 1205 {
		t.Fatalf("first, 20 min in: granted %d, paused %d; want 1800 and ~1200", v.GrantedSeconds, v.PausedSeconds)
	}

	// Replaced, running, by a SHORTER one: the settle adds the 20m0.25s that ran (and the milliseconds
	// between the two calls), never the 10 minutes that did not; the new window counts whole.
	if res := snzDo(t, r, p, 10); res.Outcome != IncidentSnoozed || res.GrantedMinutes != 10 {
		t.Fatalf("shorter: %+v; want snoozed 10", res)
	}
	v = view("shorter")
	check("shorter", v, true)
	if v.GrantedSeconds < 1801 || v.GrantedSeconds > 1810 {
		t.Fatalf("shorter: granted %d; want 20m0.25s settled + 10m, rounded up — 1801 s and a few", v.GrantedSeconds)
	}

	// After it ran out: granted does not move, and paused_seconds is the same pause rounded down.
	g := v.GrantedSeconds
	snzAge(t, r, 15*time.Minute)
	v = view("shorter, ended")
	check("shorter, ended", v, false)
	if v.GrantedSeconds != g || v.GrantedSeconds-v.PausedSeconds > 1 {
		t.Fatalf("shorter, ended: granted %d (was %d), paused %d; want granted unchanged, paused its floor",
			v.GrantedSeconds, g, v.PausedSeconds)
	}

	// A LONGER one after it ran out: the door grants what the SPA calls left (capped by the ask).
	settled := snzRead(t, r).pausedTotal
	if res := snzDo(t, r, p, 120); res.GrantedMinutes != min(120, leftMin(v)) {
		t.Fatalf("longer: granted %d minutes; the SPA called %d left", res.GrantedMinutes, leftMin(v))
	}
	if c := snzRead(t, r); c.pausedTotal != settled+10*time.Minute {
		t.Fatalf("longer: settled %v; want %v (+ the ended window whole)", c.pausedTotal, settled+10*time.Minute)
	}
	check("longer", view("longer"), true)

	// Replaced, running, by a longer one: 30 minutes into the 120, another 120 — the settle adds 30.
	snzAge(t, r, 30*time.Minute)
	if res := snzDo(t, r, p, 120); res.GrantedMinutes != 120 {
		t.Fatalf("replaced by a longer: %+v; want 120", res)
	}
	v = view("replaced by a longer")
	check("replaced by a longer", v, true)

	// Once it has run, the door grants exactly what the SPA called left — here the cap SHORTENS the
	// window: 3 h 0.25 s and a little settled, so 59 whole minutes, not 60.
	snzAge(t, r, 121*time.Minute)
	want := leftMin(v)
	if want != 59 {
		t.Fatalf("replaced by a longer: the SPA calls %d minutes left (granted %d); want 59", want, v.GrantedSeconds)
	}
	if res := snzDo(t, r, p, 120); res.Outcome != IncidentSnoozeShortened || res.GrantedMinutes != want {
		t.Fatalf("shortened by the cap: %+v; want shortened to %d, what the SPA called left", res, want)
	}
	v = view("shortened by the cap")
	check("shortened by the cap", v, true)
	if leftMin(v) != 0 {
		t.Fatalf("shortened by the cap: granted %d; the SPA must call none left, the door has no whole minute",
			v.GrantedSeconds)
	}

	// "the 4 h limit is now reached" is a refusal once the window has run.
	snzAge(t, r, 60*time.Minute)
	if res := snzDo(t, r, p, 1); res.Outcome != IncidentSnoozeLimitReached {
		t.Fatalf("after the cap: %+v; want limit_reached, as the SPA said", res)
	}
	check("after the cap", view("after the cap"), false)
}
