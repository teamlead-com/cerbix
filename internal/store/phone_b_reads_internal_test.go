package store

import (
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §4.5, §5.5 — the delivery reads' part (b) fields, an incident's phone actions and its snooze.
// Rows are seeded with SQL: the write paths belong to other code, the reads must work on what it leaves.

func newManualIncident(t *testing.T, w phoneChannelWorld, title string) domain.Incident {
	t.Helper()
	inc, err := w.st.CreateIncidentByPrincipal(w.ctx, domain.Incident{ProjectID: w.project, Title: title,
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor, Source: domain.SourceManual},
		domain.ImpactBasisManual, "opened", "alice", w.actor)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

func TestPhoneDeliveryReadsCarryPartBFields(t *testing.T) {
	w := newPhoneChannelWorld(t)
	ch := w.numberChannel(t, domain.ChannelSMS, "+905551236869")
	vch := w.numberChannel(t, domain.ChannelVoice, "+905551230147")
	inc := newManualIncident(t, w, "one")

	insert := func(channel, kind string, cols, vals, age string) string {
		t.Helper()
		var id string
		q := `INSERT INTO phone_deliveries (project_id, channel_id, incident_id, number_hash, number_masked, kind,
			alert_kind, reason, segments, attempts, created_at, updated_at` + cols + `)
			VALUES ($1, $2, $3, 'h', '+90•••••6869', $4, 'down', 'sent', 1, 1, now() - $5::interval, now()` + vals + `)
			RETURNING id::text`
		if err := w.st.pool.QueryRow(w.ctx, q, w.project, channel, inc.ID, kind, age).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		return id
	}

	none := insert(ch.ID, "sms", "", "", "1 hour")
	open := insert(ch.ID, "sms", ", ack_code, ack_open", ", '482193', true", "2 hours")
	closed := insert(ch.ID, "sms", ", ack_code, ack_open", ", '482194', false", "3 hours")
	stale := insert(ch.ID, "sms", ", ack_code, ack_open", ", '482195', true", "25 hours") // pass has not run yet
	first := insert(vch.ID, "voice", ", callback_status, duration_s, retry_at", ", 'no-answer', 0, now() + interval '90 seconds'", "4 minutes")
	answered := insert(vch.ID, "voice", ", callback_status, duration_s", ", 'completed', 37", "5 minutes")
	// The first call's retry was placed: retry_claimed_at is set, so retry_at reads null.
	claimed := insert(vch.ID, "voice", ", callback_status, retry_at, retry_claimed_at", ", 'busy', now(), now()", "3 minutes")
	var child string
	if err := w.st.pool.QueryRow(w.ctx, `
		INSERT INTO phone_deliveries (project_id, channel_id, incident_id, number_hash, number_masked, kind,
		       alert_kind, reason, segments, attempts, retry_of)
		VALUES ($1, $2, $3, 'h', '+90•••••6869', 'voice', 'down', 'sent', 1, 1, $4) RETURNING id::text`,
		w.project, vch.ID, inc.ID, claimed).Scan(&child); err != nil {
		t.Fatal(err)
	}

	got, err := w.st.ListIncidentPhoneDeliveries(w.ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]domain.PhoneDeliveryView{}
	for _, d := range got {
		by[d.ID] = d
	}
	if len(by) != 8 {
		t.Fatalf("rows = %d, want 8", len(by))
	}
	for id, want := range map[string]string{none: "none", open: "open", closed: "closed", stale: "closed", first: "none",
		answered: "none", claimed: "none", child: "none"} {
		if by[id].Ack != want {
			t.Errorf("ack of %s = %q, want %q", id, by[id].Ack, want)
		}
	}
	if d := by[none]; d.CallbackStatus != nil || d.DurationS != nil || d.RetryAt != nil || d.RetryOf != nil {
		t.Errorf("a row with no part (b) facts = %+v", d)
	}
	// §4.5 revision 13: the row keeps 0 for a call nobody answered, and the read returns null for it;
	// only a `completed` call reads its seconds.
	f := by[first]
	if f.CallbackStatus == nil || *f.CallbackStatus != "no-answer" || f.DurationS != nil {
		t.Errorf("callback facts of an unanswered call = %v %v; want no-answer, null", f.CallbackStatus, f.DurationS)
	}
	if a := by[answered]; a.CallbackStatus == nil || *a.CallbackStatus != "completed" || a.DurationS == nil || *a.DurationS != 37 {
		t.Errorf("callback facts of an answered call = %v %v; want completed, 37", a.CallbackStatus, a.DurationS)
	}
	if f.RetryAt == nil || !f.RetryAt.After(time.Now()) {
		t.Errorf("retry_at until claimed = %v", f.RetryAt)
	}
	if by[claimed].RetryAt != nil {
		t.Errorf("retry_at after the claim = %v, want null", by[claimed].RetryAt)
	}
	if by[child].RetryOf == nil || *by[child].RetryOf != claimed {
		t.Errorf("retry_of of the child = %v, want %s", by[child].RetryOf, claimed)
	}
	if by[claimed].RetryOf != nil {
		t.Errorf("retry_of of a first call = %v", by[claimed].RetryOf)
	}

	// The channel's read answers the same fields, and neither read selects the code.
	list, err := w.st.ListChannelPhoneDeliveries(w.ctx, ch.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	acks := map[string]string{}
	for _, d := range list {
		acks[d.ID] = d.Ack
	}
	if acks[open] != "open" || acks[stale] != "closed" || acks[closed] != "closed" || acks[none] != "none" {
		t.Errorf("channel read acks = %v", acks)
	}
}

func TestIncidentPhoneActionsAndSnoozeView(t *testing.T) {
	w := newPhoneChannelWorld(t)
	ch := w.numberChannel(t, domain.ChannelSMS, "+905551236869")
	inc := newManualIncident(t, w, "one")
	other := newManualIncident(t, w, "two")

	// Never snoozed: nil, and no actions as an empty non-nil list.
	if sn, err := w.st.IncidentSnooze(w.ctx, inc.ID); err != nil || sn != nil {
		t.Fatalf("never snoozed = %+v, %v; want nil", sn, err)
	}
	if acts, err := w.st.ListIncidentPhoneActions(w.ctx, inc.ID); err != nil || acts == nil || len(acts) != 0 {
		t.Fatalf("no actions = %v, %v; want an empty non-nil list", acts, err)
	}

	var del string
	if err := w.st.pool.QueryRow(w.ctx, `
		INSERT INTO phone_deliveries (project_id, channel_id, incident_id, number_hash, number_masked, kind,
		       alert_kind, reason, segments, attempts)
		VALUES ($1, $2, $3, 'h', '+90•••••6869', 'sms', 'down', 'sent', 1, 1) RETURNING id::text`,
		w.project, ch.ID, inc.ID).Scan(&del); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.st.pool.Exec(w.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET display_name = 'Alice Doe' WHERE id = $1`, w.admin)
	exec(`INSERT INTO phone_actions (project_id, incident_id, user_id, delivery_id, action, via, created_at)
	      VALUES ($1, $2, $3, $4, 'ack', 'sms', now() - interval '10 minutes')`, w.project, inc.ID, w.admin, del)
	exec(`INSERT INTO phone_actions (project_id, incident_id, user_id, delivery_id, action, via, minutes, created_at)
	      VALUES ($1, $2, $3, NULL, 'snooze', 'voice', 45, now() - interval '5 minutes')`, w.project, inc.ID, w.admin)
	exec(`INSERT INTO phone_actions (project_id, incident_id, action, via, minutes) VALUES ($1, $2, 'snooze', 'sms', 30)`,
		w.project, other.ID)

	acts, err := w.st.ListIncidentPhoneActions(w.ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 2 || acts[0].Action != domain.PhoneActionAck || acts[1].Action != domain.PhoneActionSnooze {
		t.Fatalf("actions = %+v, want ack then snooze, oldest first, this incident only", acts)
	}
	a, s := acts[0], acts[1]
	if a.Via != "sms" || a.Minutes != nil || a.UserDisplayName == nil || *a.UserDisplayName == "" ||
		a.DeliveryID == nil || *a.DeliveryID != del || a.ID == "" {
		t.Errorf("ack = %+v", a)
	}
	if s.Via != "voice" || s.Minutes == nil || *s.Minutes != 45 || s.DeliveryID != nil {
		t.Errorf("snooze = %+v", s)
	}

	// During a snooze: 10 minutes ago for 30; 2 minutes already settled from an earlier one.
	exec(`UPDATE incidents SET escalation_snoozed_at = now() - interval '10 minutes',
	      escalation_snoozed_until = now() + interval '20 minutes', escalation_paused_total = interval '2 minutes'
	      WHERE id = $1`, inc.ID)
	sn, err := w.st.IncidentSnooze(w.ctx, inc.ID)
	if err != nil || sn == nil {
		t.Fatalf("during = %+v, %v", sn, err)
	}
	if !sn.Active || sn.CapSeconds != 14400 || sn.PausedSeconds < 12*60-2 || sn.PausedSeconds > 12*60+5 {
		t.Errorf("during = %+v, want active, cap 14400, paused ~720 s", sn)
	}
	// Granted is the settled 2 minutes and the WHOLE 30-minute window, run or not — exactly, whatever
	// the clocks: it is no function of now() (§5.5).
	if sn.GrantedSeconds != 32*60 {
		t.Errorf("during: granted_seconds = %d, want 1920 (2 settled + the whole 30-minute window)", sn.GrantedSeconds)
	}
	if !sn.SnoozedUntil.After(sn.SnoozedAt) {
		t.Errorf("window = %v..%v", sn.SnoozedAt, sn.SnoozedUntil)
	}

	// After it ended: the whole window plus the settled minutes, not active.
	exec(`UPDATE incidents SET escalation_snoozed_at = now() - interval '40 minutes',
	      escalation_snoozed_until = now() - interval '10 minutes' WHERE id = $1`, inc.ID)
	sn, err = w.st.IncidentSnooze(w.ctx, inc.ID)
	if err != nil || sn == nil || sn.Active || sn.PausedSeconds < 32*60-2 || sn.PausedSeconds > 32*60+5 {
		t.Errorf("after = %+v, %v; want inactive, paused ~1920 s", sn, err)
	}
	// Once the window has run, granted is what was paused: the same 1920, not the window again.
	if sn != nil && (sn.GrantedSeconds != 32*60 || sn.PausedSeconds != sn.GrantedSeconds) {
		t.Errorf("after: granted_seconds = %d, paused_seconds = %d; want both 1920", sn.GrantedSeconds, sn.PausedSeconds)
	}

	// Across a replaced snooze: the first was settled into the total, the second runs.
	exec(`UPDATE incidents SET escalation_paused_total = interval '30 minutes',
	      escalation_snoozed_at = now() - interval '1 minute', escalation_snoozed_until = now() + interval '9 minutes'
	      WHERE id = $1`, inc.ID)
	sn, err = w.st.IncidentSnooze(w.ctx, inc.ID)
	if err != nil || sn == nil || !sn.Active || sn.PausedSeconds < 31*60-2 || sn.PausedSeconds > 31*60+5 {
		t.Errorf("replaced = %+v, %v; want active, paused ~1860 s", sn, err)
	}
	// The settled 30 and the whole of the new 10-minute window, of which one minute has run.
	if sn != nil && sn.GrantedSeconds != 40*60 {
		t.Errorf("replaced: granted_seconds = %d, want 2400 (30 settled + the whole 10-minute window)", sn.GrantedSeconds)
	}

	// Another incident is untouched; a missing one reads as never snoozed.
	if sn, err := w.st.IncidentSnooze(w.ctx, other.ID); err != nil || sn != nil {
		t.Errorf("other = %+v, %v", sn, err)
	}
}
