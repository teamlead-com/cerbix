package store

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// instanceRoute is the instance's inbound route: a callback on it records the rows sent through the
// instance's account (FR-041c, domain.TelephonyRoute.Covers).
var instanceRoute = domain.TelephonyRoute{Scope: domain.TelephonyRouteScopeInstance}

// FR-041b §5.1, §5.4, P8, R22–R24, R38 — the provider's status callback on its row, and the voice
// retry: scheduled by the callback, claimed by the leader and committed before the call, checked
// again at claim time in the spec's order. DB-gated; the concurrency cases run real transactions on
// separate pool connections.

// rtWorld is a phone world where Ada is phoned on her own voice channel.
type rtWorld struct {
	inWorld
	ada   string
	voice string
}

func newRtWorld(t *testing.T) rtWorld {
	t.Helper()
	w := newInWorld(t)
	ada := w.person(t, "ada@example.com", pdNumber)
	ch := w.userChannel(t, domain.ChannelVoice, ada)
	return rtWorld{inWorld: w, ada: ada, voice: ch.ID}
}

// autoMonitor is a monitor that opens its incidents automatically.
func (w rtWorld) autoMonitor(t *testing.T, name string) string {
	t.Helper()
	m := w.monitor(t, name)
	w.exec(t, `UPDATE monitors SET auto_incident = true WHERE id = $1`, m)
	return m
}

// callIn is a user-bound call monitor DOWN of a fresh event to Ada on her voice channel.
func (w rtWorld) callIn(t *testing.T, monitorID string) domain.PhoneReserveInput {
	t.Helper()
	return domain.PhoneReserveInput{
		ProjectID: w.project, ChannelID: w.voice, OutboxEventID: w.uuid(t), Kind: domain.ChannelVoice,
		AlertKind: domain.PhoneAlertMonitorDown, MonitorID: monitorID, MonitorSeq: 1, UserID: w.ada,
		Number: pdNumber,
	}
}

// placed reserves in and finishes it `sent` with a provider reference, as a placed call ends.
func (w rtWorld) placed(t *testing.T, in domain.PhoneReserveInput) string {
	t.Helper()
	r := w.reserve(t, in)
	if r.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve the call: %+v", r)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent,
		HTTPStatus: 201, Ref: "callref-" + r.ID[:8]}); err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func (w rtWorld) callback(t *testing.T, id, status, errorCode string, dur *int) domain.PhoneCallbackResult {
	t.Helper()
	res, err := w.st.RecordPhoneCallback(w.ctx, id, instanceRoute, domain.PhoneCallback{Status: status, ErrorCode: errorCode, DurationS: dur})
	if err != nil {
		t.Fatalf("callback %s: %v", status, err)
	}
	return res
}

func intp(n int) *int { return &n }

// due makes a scheduled retry due now.
func (w rtWorld) due(t *testing.T, id string) {
	t.Helper()
	w.exec(t, `UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1 AND retry_at IS NOT NULL`, id)
}

// scheduledCall is a placed call to Ada about monitorID that went unanswered and whose retry is due.
func (w rtWorld) scheduledCall(t *testing.T, monitorID string) (string, domain.PhoneReserveInput) {
	t.Helper()
	in := w.callIn(t, monitorID)
	id := w.placed(t, in)
	if res := w.callback(t, id, "no-answer", "", intp(0)); !res.RetryScheduled {
		t.Fatalf("no-answer did not schedule the retry: %+v", res)
	}
	w.due(t, id)
	return id, in
}

// target is Ada's voice channel as the retry pass reads it before the claim (R23).
func (w rtWorld) target(t *testing.T) domain.PhoneTarget {
	t.Helper()
	ts, err := w.st.PhoneTargets(w.ctx, []string{w.voice})
	if err != nil || len(ts) != 1 {
		t.Fatalf("targets: %v %v", ts, err)
	}
	return ts[0]
}

func (w rtWorld) claim(t *testing.T, parentID string) domain.PhoneRetryClaim {
	t.Helper()
	c, err := w.st.ClaimPhoneRetry(w.ctx, parentID, w.target(t), domain.PhoneProviderUsed{})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return c
}

// rtCallbackRow is the callback and retry state of a row.
type rtCallbackRow struct {
	reason                       string
	callbackStatus, providerCode *string
	providerRef                  *string
	durationS                    *int
	retryScheduled, retryClaimed bool
	retryDueInSecs               *float64
}

func (w rtWorld) cb(t *testing.T, id string) rtCallbackRow {
	t.Helper()
	var r rtCallbackRow
	if err := w.st.pool.QueryRow(w.ctx, `SELECT reason, callback_status, provider_code, provider_ref, duration_s,
		       retry_at IS NOT NULL, retry_claimed_at IS NOT NULL,
		       EXTRACT(EPOCH FROM retry_at - now())::float8
		  FROM phone_deliveries WHERE id = $1`, id).Scan(&r.reason, &r.callbackStatus, &r.providerCode, &r.providerRef,
		&r.durationS, &r.retryScheduled, &r.retryClaimed, &r.retryDueInSecs); err != nil {
		t.Fatalf("callback row %s: %v", id, err)
	}
	return r
}

func strOr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// rtChild is a retry row as the tests assert it.
type rtChild struct {
	id, reason, projectID, channelID, incidentID, monitorID, alertKind, userID, hash, masked, kind string
	outboxEventID, ackCode                                                                         *string
	attempts                                                                                       int
	notes                                                                                          []string
}

func (w rtWorld) children(t *testing.T, parentID string) []rtChild {
	t.Helper()
	rows, err := w.st.pool.Query(w.ctx, `SELECT id::text, reason, project_id::text, channel_id::text,
		       COALESCE(incident_id::text, ''), COALESCE(monitor_id::text, ''), alert_kind, COALESCE(user_id::text, ''),
		       COALESCE(number_hash, ''), COALESCE(number_masked, ''), kind, outbox_event_id::text, ack_code,
		       attempts, notes
		  FROM phone_deliveries WHERE retry_of = $1 ORDER BY created_at`, parentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []rtChild
	for rows.Next() {
		var c rtChild
		if err := rows.Scan(&c.id, &c.reason, &c.projectID, &c.channelID, &c.incidentID, &c.monitorID, &c.alertKind,
			&c.userID, &c.hash, &c.masked, &c.kind, &c.outboxEventID, &c.ackCode, &c.attempts, &c.notes); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// §5.1, §4.5: a callback writes callback_status and the error code on the row `d` names, never its
// reason (and never updated_at, which times a `sending` row's call, D33). Malformed values are
// ignored; an unknown or malformed `d` finds nothing.
func TestRecordPhoneCallbackNeverChangesReason(t *testing.T) {
	w := newRtWorld(t)
	mon := w.monitor(t, "payments-api")
	sms := w.sms(t, mon, w.ada, pdNumber)
	w.finish(t, sms.ID, domain.PhoneReasonSent)

	if res := w.callback(t, sms.ID, "failed", "30003", nil); !res.Found || res.RetryScheduled || res.DurationWritten {
		t.Fatalf("callback on a sent SMS: %+v", res)
	}
	r := w.cb(t, sms.ID)
	if r.reason != domain.PhoneReasonSent || strOr(r.callbackStatus) != "failed" || strOr(r.providerCode) != "30003" {
		t.Fatalf("after `failed`: reason %s status %s code %s; want sent, failed, 30003", r.reason,
			strOr(r.callbackStatus), strOr(r.providerCode))
	}

	// Malformed status and code: ignored, nothing else changes. A duration on a message is not stored:
	// duration_s is the seconds of an answered call, null otherwise (§4.5).
	if res := w.callback(t, sms.ID, "no answer!", "bad code", intp(5)); res.DurationWritten {
		t.Fatalf("a duration written on an SMS row: %+v", res)
	}
	r = w.cb(t, sms.ID)
	if strOr(r.callbackStatus) != "failed" || strOr(r.providerCode) != "30003" || r.reason != domain.PhoneReasonSent ||
		r.durationS != nil {
		t.Fatalf("after a malformed callback: %+v", r)
	}
	if res := w.callback(t, sms.ID, "delivered", "", intp(5)); res.DurationWritten || w.cb(t, sms.ID).durationS != nil {
		t.Fatalf("a delivered SMS with a duration: %+v", res)
	}

	// A callback that overtakes Finish: the row stays `sending`, its updated_at untouched.
	pending := w.reserve(t, w.callIn(t, mon))
	before := w.row(t, pending.ID).updatedAt
	if res := w.callback(t, pending.ID, "completed", "", intp(12)); !res.Found || !res.DurationWritten {
		t.Fatalf("callback on a sending row: %+v", res)
	}
	if row := w.row(t, pending.ID); row.reason != domain.PhoneReasonSending || !row.updatedAt.Equal(before) {
		t.Fatalf("a sending row after its callback: reason %s, updated_at moved %v", row.reason, !row.updatedAt.Equal(before))
	}

	for _, id := range []string{w.uuid(t), "not-a-uuid", ""} {
		res, err := w.st.RecordPhoneCallback(w.ctx, id, instanceRoute, domain.PhoneCallback{Status: "delivered"})
		if err != nil || res.Found {
			t.Fatalf("d %q: %+v %v; want not found, no error", id, res, err)
		}
	}
}

// §5.1, R22: providers repeat callbacks and deliver them out of order. duration_s is written once —
// the first copy reports it (the FR-041c quota seam), later and concurrent copies do not; a status
// that is not terminal never replaces a terminal one.
func TestRecordPhoneCallbackRepeatedIsNoOp(t *testing.T) {
	w := newRtWorld(t)
	mon := w.monitor(t, "payments-api")
	call := w.placed(t, w.callIn(t, mon))
	if res := w.callback(t, call, "completed", "", intp(42)); !res.DurationWritten {
		t.Fatalf("first copy: %+v; want DurationWritten", res)
	}
	if res := w.callback(t, call, "completed", "", intp(43)); res.DurationWritten || !res.Found {
		t.Fatalf("second copy: %+v; want found, nothing written", res)
	}
	if r := w.cb(t, call); r.durationS == nil || *r.durationS != 42 {
		t.Fatalf("duration after two copies: %v; want 42", r.durationS)
	}

	// Eight copies at once: exactly one writes.
	fresh := w.placed(t, w.callIn(t, mon))
	const N = 8
	var wg sync.WaitGroup
	results := make([]domain.PhoneCallbackResult, N)
	errs := make([]error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = w.st.RecordPhoneCallback(w.ctx, fresh, instanceRoute, domain.PhoneCallback{Status: "completed", DurationS: intp(7)})
		}(i)
	}
	wg.Wait()
	wrote := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("copy %d: %v", i, errs[i])
		}
		if results[i].DurationWritten {
			wrote++
		}
	}
	if wrote != 1 {
		t.Fatalf("%d concurrent copies wrote the duration; want 1", wrote)
	}

	sms := w.sms(t, mon, w.ada, pdNumber)
	w.finish(t, sms.ID, domain.PhoneReasonSent)
	w.callback(t, sms.ID, "queued", "", nil)
	w.callback(t, sms.ID, "sent", "", nil)
	if r := w.cb(t, sms.ID); strOr(r.callbackStatus) != "sent" {
		t.Fatalf("a non-terminal status after a non-terminal one: %s; want sent", strOr(r.callbackStatus))
	}
	w.callback(t, sms.ID, "delivered", "", nil)
	w.callback(t, sms.ID, "sent", "", nil)
	if r := w.cb(t, sms.ID); strOr(r.callbackStatus) != "delivered" {
		t.Fatalf("a late `sent` after `delivered`: %s; want delivered kept", strOr(r.callbackStatus))
	}
}

// §5.4 rev 11, P8: a call that went unanswered, busy or failed is due again 120 s later, once — only
// when the row has an incident or its monitor opens one by itself; never an SMS, a burn alert or a
// retry's own row; a second callback does not move it.
func TestRecordPhoneCallbackSchedulesOneRetry(t *testing.T) {
	w := newRtWorld(t)
	wantScheduled := func(label, id string, want bool) {
		t.Helper()
		r := w.cb(t, id)
		if r.retryScheduled != want {
			t.Fatalf("%s: retry_at set = %v; want %v", label, r.retryScheduled, want)
		}
		if want && (r.retryDueInSecs == nil || *r.retryDueInSecs < 110 || *r.retryDueInSecs > 121) {
			t.Fatalf("%s: retry due in %v s; want about 120", label, r.retryDueInSecs)
		}
	}

	withIncident := w.monitor(t, "with-incident")
	w.openAuto(t, withIncident)
	call := w.placed(t, w.callIn(t, withIncident))
	if w.row(t, call).incidentID == "" {
		t.Fatal("the call did not find its incident")
	}
	if res := w.callback(t, call, "no-answer", "", intp(0)); !res.RetryScheduled {
		t.Fatalf("no-answer with an incident: %+v", res)
	}
	wantScheduled("no-answer with an incident", call, true)
	var at1 string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT retry_at::text FROM phone_deliveries WHERE id = $1`, call).Scan(&at1); err != nil {
		t.Fatal(err)
	}
	if res := w.callback(t, call, "busy", "", nil); res.RetryScheduled {
		t.Fatalf("a second busy: %+v; want no new schedule", res)
	}
	var at2 string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT retry_at::text FROM phone_deliveries WHERE id = $1`, call).Scan(&at2); err != nil {
		t.Fatal(err)
	}
	if at1 != at2 {
		t.Fatalf("a second callback moved retry_at: %s -> %s", at1, at2)
	}

	auto := w.autoMonitor(t, "auto-no-incident-yet")
	early := w.placed(t, w.callIn(t, auto))
	if res := w.callback(t, early, "busy", "", nil); !res.RetryScheduled {
		t.Fatalf("a DOWN without incident whose monitor has auto_incident: %+v", res)
	}
	wantScheduled("auto_incident, no incident yet", early, true)

	manualOnly := w.monitor(t, "no-auto-incident")
	noAuto := w.placed(t, w.callIn(t, manualOnly))
	if res := w.callback(t, noAuto, "failed", "", nil); res.RetryScheduled {
		t.Fatalf("a monitor without auto_incident: %+v", res)
	}
	wantScheduled("without auto_incident", noAuto, false)

	burnIn := w.callIn(t, auto)
	burnIn.AlertKind = domain.PhoneAlertMonitorBurn
	burn := w.placed(t, burnIn)
	w.callback(t, burn, "no-answer", "", nil)
	wantScheduled("a burn alert", burn, false)

	sms := w.sms(t, withIncident, w.ada, pdNumber)
	w.finish(t, sms.ID, domain.PhoneReasonSent)
	w.callback(t, sms.ID, "failed", "30003", nil)
	wantScheduled("an SMS", sms.ID, false)

	answered := w.placed(t, w.callIn(t, withIncident))
	w.callback(t, answered, "completed", "", intp(30))
	wantScheduled("an answered call", answered, false)

	// A retry's own row never schedules another (P8: at most once).
	child := w.placed(t, w.callIn(t, withIncident))
	w.exec(t, `UPDATE phone_deliveries SET retry_of = $2 WHERE id = $1`, child, answered)
	w.callback(t, child, "no-answer", "", nil)
	wantScheduled("a retry's row", child, false)
}

// §5.4, R23, R24, P8: two leaders claiming one due retry — one proceeds with a committed `sending`
// child, the other is told it was not claimed. The first call's reference, duration and status stay on
// its own row; the child is this attempt's (incident, step, person, mask) and carries no code.
func TestPhoneRetryClaimOnce(t *testing.T) {
	w := newRtWorld(t)
	for round := 0; round < 5; round++ {
		mon := w.autoMonitor(t, "payments-api-"+w.uuid(t)[:6])
		inc := w.openAuto(t, mon)
		parent, _ := w.scheduledCall(t, mon)
		before := w.cb(t, parent)

		due, err := w.st.DuePhoneRetries(w.ctx, 25)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, d := range due {
			if d.ParentID == parent {
				found = d.ChannelID == w.voice
			}
		}
		if !found {
			t.Fatalf("round %d: the due parent is not listed with its channel: %+v", round, due)
		}

		target := w.target(t)
		var wg sync.WaitGroup
		claims := make([]domain.PhoneRetryClaim, 2)
		errs := make([]error, 2)
		for i := range claims {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				claims[i], errs[i] = w.st.ClaimPhoneRetry(w.ctx, parent, target, domain.PhoneProviderUsed{})
			}(i)
		}
		wg.Wait()
		statuses := map[domain.PhoneRetryClaimStatus]int{}
		var won domain.PhoneRetryClaim
		for i := range claims {
			if errs[i] != nil {
				t.Fatalf("round %d claim %d: %v", round, i, errs[i])
			}
			statuses[claims[i].Status]++
			if claims[i].Status == domain.PhoneRetryProceed {
				won = claims[i]
			}
		}
		if statuses[domain.PhoneRetryProceed] != 1 || statuses[domain.PhoneRetryNotClaimed] != 1 {
			t.Fatalf("round %d: claims %v; want one proceed and one not claimed", round, statuses)
		}
		kids := w.children(t, parent)
		if len(kids) != 1 || kids[0].id != won.ChildID {
			t.Fatalf("round %d: children %+v; want exactly the claimed one", round, kids)
		}
		c := kids[0]
		parentRow := w.row(t, parent)
		if c.reason != domain.PhoneReasonSending || c.incidentID != inc.ID || c.monitorID != mon || c.projectID != w.project ||
			c.channelID != w.voice || c.alertKind != domain.PhoneAlertMonitorDown || c.userID != w.ada ||
			c.kind != string(domain.ChannelVoice) || c.hash != parentRow.numberHash || c.masked != parentRow.numberMasked ||
			c.outboxEventID != nil || c.ackCode != nil || c.attempts != 1 || len(c.notes) != 0 {
			t.Fatalf("round %d: the child: %+v", round, c)
		}
		after := w.cb(t, parent)
		if strOr(after.providerRef) != strOr(before.providerRef) || strOr(after.callbackStatus) != "no-answer" ||
			after.durationS == nil || *after.durationS != 0 || after.reason != domain.PhoneReasonSent || !after.retryClaimed {
			t.Fatalf("round %d: the parent after the claim: %+v", round, after)
		}
		ref, err := w.st.IncidentRef(w.ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if won.AlertKind != domain.PhoneAlertMonitorDown || won.IncidentRef != ref || won.ProjectName != "API" ||
			!won.UserBound || won.IsService || won.HasLadder || !won.Inbound.Active || won.Inbound.RouteKey != acRouteKey ||
			won.Reason != "" || len(won.Notes) != 0 || won.SubjectName == "" {
			t.Fatalf("round %d: the claim's render facts: %+v", round, won)
		}

		// Claimed once: no longer due, and a third claim is not claimed.
		due, err = w.st.DuePhoneRetries(w.ctx, 25)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range due {
			if d.ParentID == parent {
				t.Fatalf("round %d: a claimed parent is still due", round)
			}
		}
		if again := w.claim(t, parent); again.Status != domain.PhoneRetryNotClaimed {
			t.Fatalf("round %d: a third claim: %+v", round, again)
		}
		// The child's own no-answer schedules nothing (P8).
		if res := w.callback(t, c.id, "no-answer", "", nil); res.RetryScheduled {
			t.Fatalf("round %d: the child's no-answer scheduled another retry", round)
		}
	}
	// A retry that is not due yet is not claimed.
	mon := w.autoMonitor(t, "not-due")
	w.openAuto(t, mon)
	early := w.placed(t, w.callIn(t, mon))
	w.callback(t, early, "no-answer", "", nil)
	if c := w.claim(t, early); c.Status != domain.PhoneRetryNotClaimed {
		t.Fatalf("a retry not due yet: %+v", c)
	}
}

// §5.4: an incident acknowledged — or resolved without an acknowledgement, as an auto-incident that
// recovered is — closes the retry as `incident_settled`, with no call.
func TestPhoneRetryClosedWhenIncidentSettled(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "acked")
	inc := w.openAuto(t, mon)
	parent, _ := w.scheduledCall(t, mon)
	if _, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.ada,
		AuditActor{ActorUserID: w.ada, Label: "ada@example.com"}, PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: parent}); err != nil {
		t.Fatal(err)
	}
	c := w.claim(t, parent)
	if c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonIncidentSettled || c.ChildID == "" {
		t.Fatalf("acknowledged: %+v", c)
	}
	if kids := w.children(t, parent); len(kids) != 1 || kids[0].reason != domain.PhoneReasonIncidentSettled || kids[0].incidentID != inc.ID {
		t.Fatalf("acknowledged: children %+v", kids)
	}

	mon2 := w.autoMonitor(t, "recovered")
	inc2 := w.openAuto(t, mon2)
	parent2, _ := w.scheduledCall(t, mon2)
	if _, err := w.st.AddIncidentUpdateForTest(w.ctx, domain.IncidentUpdate{IncidentID: inc2.ID,
		Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
		t.Fatal(err)
	}
	c = w.claim(t, parent2)
	if c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonIncidentSettled {
		t.Fatalf("resolved without an acknowledgement: %+v", c)
	}
	if kids := w.children(t, parent2); len(kids) != 1 || kids[0].reason != domain.PhoneReasonIncidentSettled {
		t.Fatalf("resolved: children %+v", kids)
	}
	if r := w.cb(t, parent2); !r.retryClaimed {
		t.Fatal("a closed retry left its parent unclaimed")
	}
}

// §5.4: the channel is still a route (D31), telephony is enabled, the storm guard allows it — in that
// order; a check that fails closes the retry row with the ordinary reason of §4.5 and its note.
func TestPhoneRetryClosedByRouteAndStorm(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "route")
	w.openAuto(t, mon)
	// closedAs places a call whose retry falls due, then changes the world with set (after the call:
	// the first call itself went out), claims, and puts the world back with undo.
	closedAs := func(label string, set, undo func(), reason string, notes ...string) {
		t.Helper()
		parent, _ := w.scheduledCall(t, mon)
		set()
		c := w.claim(t, parent)
		undo()
		if c.Status != domain.PhoneRetryClosed || c.Reason != reason || len(c.Notes) != len(notes) || c.ChildID == "" {
			t.Fatalf("%s: %+v; want closed %s %v", label, c, reason, notes)
		}
		kids := w.children(t, parent)
		if len(kids) != 1 || kids[0].id != c.ChildID || kids[0].reason != reason || len(kids[0].notes) != len(notes) {
			t.Fatalf("%s: children %+v", label, kids)
		}
		for i, n := range notes {
			if c.Notes[i] != n || kids[0].notes[i] != n {
				t.Fatalf("%s: notes %v / %v; want %v", label, c.Notes, kids[0].notes, notes)
			}
		}
	}

	closedAs("telephony off",
		func() { w.telephony(t, false, domain.TelephonyProviderTwilio) },
		func() { w.telephony(t, true, domain.TelephonyProviderTwilio) },
		domain.PhoneReasonTelephonyDisabled)
	closedAs("a provider without voice",
		func() { w.telephony(t, true, domain.TelephonyProviderGenericHTTP) },
		func() { w.telephony(t, true, domain.TelephonyProviderTwilio) },
		domain.PhoneReasonVoiceUnsupportedByProvider)
	closedAs("no verified number",
		func() {
			if err := w.st.DeleteUserPhone(w.ctx, w.ada, fixtureActor); err != nil {
				t.Fatal(err)
			}
		},
		func() { w.verifiedPhone(t, w.ada, pdNumber) },
		domain.PhoneReasonNotDeliverable, domain.PhoneNoteNoVerifiedNumber)
	closedAs("the recipient left the project",
		func() { w.exec(t, `DELETE FROM memberships WHERE user_id = $1`, w.ada) },
		func() {
			if _, err := w.st.CreateProjectMembership(w.ctx, w.project, w.ada, domain.RoleEditor, fixtureActor); err != nil {
				t.Fatal(err)
			}
		},
		domain.PhoneReasonNotDeliverable, domain.PhoneNoteRecipientNotEligible)
	roomy := func() { w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}) }
	closedAs("the number's storm bound",
		func() { w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1}) }, roomy,
		domain.PhoneReasonStormLimited, domain.PhoneNoteStormPerNumber)
	closedAs("the incident's storm bound",
		func() { w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1, PerNumberPerHour: 1000}) }, roomy,
		domain.PhoneReasonStormLimited, domain.PhoneNoteStormPerIncident)

	// Everything allows it again: proceed.
	parent, _ := w.scheduledCall(t, mon)
	if c := w.claim(t, parent); c.Status != domain.PhoneRetryProceed {
		t.Fatalf("after the checks pass again: %+v", c)
	}
}

// §5.4 rev 11, R38: a retry that falls due with no incident writes no retry row and clears retry_at;
// a repeated no-answer does not schedule it again.
func TestPhoneRetryWithoutIncident(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "never-opened")
	parent, _ := w.scheduledCall(t, mon)
	c := w.claim(t, parent)
	if c.Status != domain.PhoneRetryNoIncident || c.ChildID != "" {
		t.Fatalf("due without an incident: %+v", c)
	}
	if kids := w.children(t, parent); len(kids) != 0 {
		t.Fatalf("children: %+v; want none", kids)
	}
	r := w.cb(t, parent)
	if r.retryScheduled || !r.retryClaimed {
		t.Fatalf("parent after: retry_at set %v, claimed %v; want cleared and claimed", r.retryScheduled, r.retryClaimed)
	}
	if res := w.callback(t, parent, "no-answer", "", nil); res.RetryScheduled {
		t.Fatal("a repeated no-answer scheduled the retry again")
	}
	if r := w.cb(t, parent); r.retryScheduled {
		t.Fatal("retry_at set again")
	}
	due, err := w.st.DuePhoneRetries(w.ctx, 25)
	if err != nil || len(due) != 0 {
		t.Fatalf("due: %+v %v; want none", due, err)
	}
	// An incident opening afterwards changes nothing: the retry was judged.
	w.openAuto(t, mon)
	if c := w.claim(t, parent); c.Status != domain.PhoneRetryNotClaimed {
		t.Fatalf("after the incident opened: %+v", c)
	}
}

// Review Focus 2, R23: the claim takes the number's lock, then the parent row — the file's order —
// against what else holds the parent: a redelivery of its event (the number's lock, then the row),
// an acknowledgement by keypress on it (the incident FOR NO KEY UPDATE, then the delivery rows in id
// order), a resolving incident update (the same locks), a status callback, and the deletion of its
// incident (ON DELETE SET NULL on the row). No
// round ends in 40P01; at most one child is ever written.
func TestPhoneRetryClaimTakesLocksInFileOrder(t *testing.T) {
	w := newRtWorld(t)
	// This test proves that no round deadlocks, not how fast 25 rounds run: on the store's 30 s test
	// context, which bounds the whole test, a loaded host ran out of time in some round (`open auto
	// incident: store: enqueue outbox: timeout`, iter-0232 round 5, open defect 10) — the rounds take
	// about 1 s alone and 18 s under ten busy loops. The loop gets a context of its own that only stops
	// a hang (sliceLoopContext).
	w.ctx = sliceLoopContext(t)
	actor := AuditActor{ActorUserID: w.ada, Label: "ada@example.com"}
	const rounds = 25
	for round := 0; round < rounds; round++ {
		mon := w.autoMonitor(t, "locks-"+w.uuid(t)[:6])
		inc := w.openAuto(t, mon)
		parent, in := w.scheduledCall(t, mon)
		target := w.target(t)
		deleteIncident := round%5 == 4
		resolveIncident := round%5 == 3

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		var claim domain.PhoneRetryClaim
		run := func(fn func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := fn(); err != nil {
					errs <- err
				}
			}()
		}
		run(func() (err error) {
			claim, err = w.st.ClaimPhoneRetry(w.ctx, parent, target, domain.PhoneProviderUsed{})
			return err
		})
		run(func() error {
			r, err := w.st.ReservePhoneDelivery(w.ctx, in)
			if err == nil && (r.ID != parent || r.Status != domain.PhoneReservationExisting) {
				return errors.New("the redelivery did not meet its row as Existing")
			}
			return err
		})
		run(func() error {
			_, err := w.st.RecordPhoneCallback(w.ctx, parent, instanceRoute, domain.PhoneCallback{Status: "no-answer", DurationS: intp(0)})
			return err
		})
		switch {
		case deleteIncident:
			run(func() error {
				_, err := w.st.pool.Exec(w.ctx, `DELETE FROM incidents WHERE id = $1`, inc.ID)
				return err
			})
		case resolveIncident:
			// The resolve path: the incident FOR NO KEY UPDATE, then its rows' codes in id order.
			run(func() error {
				_, err := w.st.AddIncidentUpdateForTest(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
					Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"})
				return err
			})
		default:
			run(func() error {
				_, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.ada, actor,
					PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: parent})
				return err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if isDeadlockError(err) {
				t.Fatalf("round %d: deadlock: %v", round, err)
			}
			t.Fatalf("round %d: %v", round, err)
		}
		// A claim that met the row held is not claimed; the next pass settles it.
		for i := 0; claim.Status == domain.PhoneRetryNotClaimed && i < 3; i++ {
			claim = w.claim(t, parent)
		}
		switch claim.Status {
		case domain.PhoneRetryProceed, domain.PhoneRetryClosed, domain.PhoneRetryNoIncident:
		default:
			t.Fatalf("round %d: the claim never settled: %+v", round, claim)
		}
		if kids := w.children(t, parent); len(kids) > 1 || (claim.Status == domain.PhoneRetryNoIncident) != (len(kids) == 0) {
			t.Fatalf("round %d: %d children for claim %s", round, len(kids), claim.Status)
		}
	}
}

// Review Focus 2: a delete of the retry row's incident or channel that arrives while the claim holds
// the parent and has not yet written the retry row. The delete locks the incident (or the channel) and
// then needs the parent (SET NULL, or the cascade); were the claim to take the incident's (the
// channel's) key-share lock only now, through the insert's foreign-key check, each would wait for the
// other — 40P01. The claim takes those locks before the parent, so the delete waits for its commit.
func TestPhoneRetryClaimAgainstADeleteOfItsReferences(t *testing.T) {
	for _, what := range []string{"incident", "channel"} {
		t.Run(what, func(t *testing.T) {
			w := newRtWorld(t)
			mon := w.autoMonitor(t, "delete-"+what)
			inc := w.openAuto(t, mon)
			parent, _ := w.scheduledCall(t, mon)
			target := w.target(t)
			stmt, arg := `DELETE FROM incidents WHERE id = $1`, inc.ID
			if what == "channel" {
				stmt, arg = `DELETE FROM notification_channels WHERE id = $1`, w.voice
			}
			deleted := make(chan error, 1)
			phoneRetryClaimStep = func(id, step string) {
				if id != parent || step != "parent_locked" {
					return
				}
				go func() {
					_, err := w.st.pool.Exec(w.ctx, stmt, arg)
					deleted <- err
				}()
				w.waitStatementBlocked(t, stmt)
			}
			t.Cleanup(func() { phoneRetryClaimStep = nil })
			c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target, domain.PhoneProviderUsed{})
			phoneRetryClaimStep = nil
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			if err := <-deleted; err != nil {
				t.Fatalf("delete of the %s: %v", what, err)
			}
			if c.Status != domain.PhoneRetryProceed || c.ChildID == "" {
				t.Fatalf("claim: %+v; want proceed (it held the parent first)", c)
			}
		})
	}
}

// waitStatementBlocked waits until a backend of the world's own store running stmt waits for a lock
// another backend of the store holds (lockWaitersInStore): the claim under test, stopped by its step
// hook inside its transaction.
func (w rtWorld) waitStatementBlocked(t *testing.T, stmt string) {
	t.Helper()
	deadline := time.Now().Add(lockWaitWithin)
	for {
		n, err := lockWaitersInStore(w.ctx, w.st, `a.query = $2`, stmt)
		if err != nil {
			t.Error(err)
			return
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Error("the delete never waited for a lock")
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// P8, §5.4 (fix round 1): "never for a resolved or acknowledged incident". An acknowledgement that
// holds the incident (FOR NO KEY UPDATE) and has not committed yet is not visible to a plain read; the
// claim must wait for it — its lock on the incident, taken before the parent's, conflicts with the
// acknowledgement's — and then see the incident acknowledged and close the retry `incident_settled`.
func TestPhoneRetryClaimWaitsForAnAcknowledgementInFlight(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "ack-in-flight")
	inc := w.openAuto(t, mon)
	parent, _ := w.scheduledCall(t, mon)
	target := w.target(t)

	ack, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ack.Rollback(w.ctx) //nolint:errcheck // no-op after commit
	if _, err := ack.Exec(w.ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, inc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ack.Exec(w.ctx, `UPDATE incidents SET acknowledged_at = now(), acknowledged_by = $2 WHERE id = $1`,
		inc.ID, w.ada); err != nil {
		t.Fatal(err)
	}
	ackPID := backendPID(t, w.ctx, ack)

	type result struct {
		c   domain.PhoneRetryClaim
		err error
	}
	done := make(chan result, 1)
	go func() {
		c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target, domain.PhoneProviderUsed{})
		done <- result{c, err}
	}()

	// The claim must wait for the acknowledgement's transaction, not decide without it.
	deadline := time.Now().Add(lockWaitWithin)
	for waiting := false; !waiting; {
		select {
		case r := <-done:
			t.Fatalf("the claim did not wait for the acknowledgement in flight: %+v (err %v)", r.c, r.err)
		default:
		}
		n, err := lockWaitersBehind(w.ctx, w.st, ackPID, `l.locktype = 'transactionid'`)
		if err != nil {
			t.Fatal(err)
		}
		waiting = n > 0
		if time.Now().After(deadline) {
			t.Fatal("the claim neither waited nor returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := ack.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("claim: %v", r.err)
	}
	if r.c.Status != domain.PhoneRetryClosed || r.c.Reason != domain.PhoneReasonIncidentSettled {
		t.Fatalf("claim after the acknowledgement committed: %+v; want closed incident_settled", r.c)
	}
	if kids := w.children(t, parent); len(kids) != 1 || kids[0].reason != domain.PhoneReasonIncidentSettled {
		t.Fatalf("children: %+v", kids)
	}
}
