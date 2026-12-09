package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.1, P13, O3, O4 — the monthly quotas on PostgreSQL: a reservation counted in one
// conditional statement after quiet hours and the storm guard; through the instance's provider in both
// scopes (the project's given back when the instance's refuses), through a project's own account in the
// project's only; usage counted with no limit; a give-back on a rejected or unreachable delivery; a
// call's minute adjusted once by its duration, in the month the call was placed; codes and test
// messages counted and refused; the usage reads; the warnings claimed once per month, scope and kind;
// the purge of a deleted project's counters.

type quotaWorld struct{ projectDeliveryWorld }

func newQuotaWorld(t *testing.T) quotaWorld {
	t.Helper()
	return quotaWorld{newProjectDeliveryWorld(t)}
}

func qn(v int) *int { return &v }

// limits sets the instance's four limits in its stored document, as a settings save leaves them.
func (w quotaWorld) limits(t *testing.T, sms, minutes, projectSMS, projectMinutes *int) {
	t.Helper()
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings
		   SET telephony = telephony || jsonb_build_object('quota_sms_segments', $1::int, 'quota_call_minutes', $2::int,
		       'project_quota_sms_segments', $3::int, 'project_quota_call_minutes', $4::int)
		 WHERE id = true`, sms, minutes, projectSMS, projectMinutes); err != nil {
		t.Fatal(err)
	}
}

// blockLimits saves withBlk's block with its own pair.
func (w quotaWorld) blockLimits(t *testing.T, sms, minutes *int) {
	t.Helper()
	pt := ppBlock(true, 0)
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = sms, minutes
	w.saveBlock(t, pt)
}

func (w quotaWorld) scopeID(scope, project string) string {
	if scope == domain.PhoneQuotaScopeInstance {
		return domain.PhoneQuotaInstanceScopeID
	}
	return project
}

// month is the first day of the database's UTC month, shifted by delta months.
func (w quotaWorld) month(t *testing.T, delta int) time.Time {
	t.Helper()
	var m time.Time
	if err := w.st.pool.QueryRow(w.ctx, `SELECT (date_trunc('month', now() AT TIME ZONE 'UTC') + make_interval(months => $1))::date`,
		delta).Scan(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

type quotaRow struct {
	used    int64
	warned  *int
	refused bool
	exists  bool
}

func (w quotaWorld) counterAt(t *testing.T, scope, project, kind string, month time.Time) quotaRow {
	t.Helper()
	var r quotaRow
	var warned *int16
	err := w.st.pool.QueryRow(w.ctx, `SELECT used, warned, refused_at IS NOT NULL FROM phone_quota_usage
		 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4`,
		scope, w.scopeID(scope, project), month, kind).Scan(&r.used, &warned, &r.refused)
	if noRows(err) {
		return r
	}
	if err != nil {
		t.Fatal(err)
	}
	r.exists = true
	if warned != nil {
		v := int(*warned)
		r.warned = &v
	}
	return r
}

func (w quotaWorld) counter(t *testing.T, scope, project, kind string) quotaRow {
	t.Helper()
	return w.counterAt(t, scope, project, kind, w.month(t, 0))
}

func (w quotaWorld) usage(t *testing.T, scope, project, kind string) int64 {
	t.Helper()
	return w.counter(t, scope, project, kind).used
}

// preset writes this month's counter of scope and kind as used.
func (w quotaWorld) preset(t *testing.T, scope, project, kind string, used int64) {
	t.Helper()
	if _, err := w.st.pool.Exec(w.ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		VALUES ($1, $2, date_trunc('month', now() AT TIME ZONE 'UTC')::date, $3, $4)
		ON CONFLICT (scope_kind, scope_id, month, kind) DO UPDATE SET used = EXCLUDED.used`,
		scope, w.scopeID(scope, project), kind, used); err != nil {
		t.Fatal(err)
	}
}

func (w quotaWorld) reserved(t *testing.T, id string) *int {
	t.Helper()
	var n *int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT quota_reserved FROM phone_deliveries WHERE id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (w quotaWorld) rowOf(t *testing.T, id string) (reason string, notes []string, code *string) {
	t.Helper()
	if err := w.st.pool.QueryRow(w.ctx, `SELECT reason, notes, ack_code FROM phone_deliveries WHERE id = $1`, id).
		Scan(&reason, &notes, &code); err != nil {
		t.Fatal(err)
	}
	return reason, notes, code
}

// sms is an SMS of a fresh event to the user on projectID's channel: segments without a code, and with
// one; ack says whether it may carry a code (a user-bound escalation step does).
func (w quotaWorld) sms(t *testing.T, projectID, channel string, plain, withCode int, ack bool) domain.PhoneReserveInput {
	t.Helper()
	in := w.step(t, projectID, channel, w.used(t, projectID))
	in.AckEligible, in.Segments, in.SegmentsWithCode = ack, plain, withCode
	return in
}

// call is a call of a fresh event to the user on projectID's voice channel.
func (w quotaWorld) call(t *testing.T, projectID, channel string) domain.PhoneReserveInput {
	t.Helper()
	in := w.step(t, projectID, channel, w.used(t, projectID))
	in.Kind, in.AckEligible = domain.ChannelVoice, false
	return in
}

func (w quotaWorld) mustReserve(t *testing.T, in domain.PhoneReserveInput, want domain.PhoneReservationStatus) domain.PhoneReservation {
	t.Helper()
	r, err := w.st.ReservePhoneDelivery(w.ctx, in)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if r.Status != want {
		t.Fatalf("reserve: status %q (reason %q), want %q", r.Status, r.Reason, want)
	}
	return r
}

func (w quotaWorld) finish(t *testing.T, id, reason string, segments int) {
	t.Helper()
	if err := w.st.FinishPhoneDelivery(w.ctx, id, domain.PhoneOutcome{Reason: reason, HTTPStatus: 201, Segments: segments}); err != nil {
		t.Fatalf("finish %s: %v", reason, err)
	}
}

const (
	qSMS = domain.PhoneQuotaSMSSegments
	qMin = domain.PhoneQuotaCallMinutes
	qP   = domain.PhoneQuotaScopeProject
	qI   = domain.PhoneQuotaScopeInstance
)

// §6.1 "Counted with no limit", "Which scopes a delivery counts in": with no limit anywhere, an SMS
// through the instance's provider counts its segments — with its code — in its project's and the
// instance's counters; through a project's own account in the project's only; a call one minute.
func TestPhoneQuotaUsageCountedWithNoLimitInItsScopes(t *testing.T) {
	w := newQuotaWorld(t)

	r := w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, true), domain.PhoneReservationProceed)
	if r.AckCode == "" {
		t.Fatal("the step carries no code; the case needs one")
	}
	if p, i := w.usage(t, qP, w.plain, qSMS), w.usage(t, qI, "", qSMS); p != 2 || i != 2 {
		t.Fatalf("through the instance's provider, with a code: project %d, instance %d; want 2 and 2", p, i)
	}
	if n := w.reserved(t, r.ID); n == nil || *n != 2 {
		t.Fatalf("quota_reserved = %v, want 2", n)
	}
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, false), domain.PhoneReservationProceed)
	if p, i := w.usage(t, qP, w.plain, qSMS), w.usage(t, qI, "", qSMS); p != 3 || i != 3 {
		t.Fatalf("an SMS that carries no code counts its plain segments: project %d, instance %d; want 3 and 3", p, i)
	}

	w.mustReserve(t, w.sms(t, w.withBlk, w.chBlk, 1, 2, true), domain.PhoneReservationProceed)
	if p, i := w.usage(t, qP, w.withBlk, qSMS), w.usage(t, qI, "", qSMS); p != 2 || i != 3 {
		t.Fatalf("through the project's own account: project %d, instance %d; want 2 and the instance unchanged at 3", p, i)
	}

	voicePlain := w.channel(t, w.plain, domain.ChannelVoice)
	w.mustReserve(t, w.call(t, w.plain, voicePlain), domain.PhoneReservationProceed)
	if p, i := w.usage(t, qP, w.plain, qMin), w.usage(t, qI, "", qMin); p != 1 || i != 1 {
		t.Fatalf("a call reserves one minute: project %d, instance %d", p, i)
	}
}

// §6.1, mock 1q: delivery stops when the next message does not fit — a two-segment SMS with one
// segment left is refused below 100 %, as quota_exceeded naming the project's scope, with no code and
// nothing reserved; a one-segment SMS still goes.
func TestPhoneQuotaTwoSegmentSMSWithOneSegmentLeft(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, nil, nil, qn(3), nil)
	w.preset(t, qP, w.plain, qSMS, 2)

	r := w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, true), domain.PhoneReservationQuotaExceeded)
	if r.QuotaScope != qP || r.Reason != domain.PhoneReasonQuotaExceeded || r.AckCode != "" {
		t.Fatalf("refusal: %+v", r)
	}
	reason, notes, code := w.rowOf(t, r.ID)
	if reason != domain.PhoneReasonQuotaExceeded || len(notes) != 1 || notes[0] != domain.PhoneNoteQuotaProject || code != nil {
		t.Fatalf("row: %s %v code %v", reason, notes, code)
	}
	if n := w.reserved(t, r.ID); n != nil {
		t.Fatalf("a refused row holds %d", *n)
	}
	if c := w.counter(t, qP, w.plain, qSMS); c.used != 2 || !c.refused {
		t.Fatalf("project counter after the refusal: %+v; want 2 and refused_at set (O4)", c)
	}
	if c := w.counter(t, qI, "", qSMS); c.used != 0 || c.refused {
		t.Fatalf("the instance's counter: %+v; want nothing reserved and no refusal", c)
	}
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, false), domain.PhoneReservationProceed)
	if p := w.usage(t, qP, w.plain, qSMS); p != 3 {
		t.Fatalf("the one-segment SMS: project %d, want 3", p)
	}
}

// §6.1: through the instance's provider a delivery must fit both — the project's is reserved first and
// given back when the instance's refuses, and the row says quota_instance.
func TestPhoneQuotaInstanceRefusesAndTheProjectIsGivenBack(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, qn(5), nil, qn(100), nil)
	w.preset(t, qI, "", qSMS, 5)

	r := w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, false), domain.PhoneReservationQuotaExceeded)
	if r.QuotaScope != qI {
		t.Fatalf("refused by %q, want instance", r.QuotaScope)
	}
	if _, notes, _ := w.rowOf(t, r.ID); len(notes) != 1 || notes[0] != domain.PhoneNoteQuotaInstance {
		t.Fatalf("notes %v", notes)
	}
	if c := w.counter(t, qP, w.plain, qSMS); c.used != 0 || c.refused {
		t.Fatalf("the project's counter %+v: its reservation must be given back, and it did not refuse", c)
	}
	if c := w.counter(t, qI, "", qSMS); c.used != 5 || !c.refused {
		t.Fatalf("the instance's counter %+v", c)
	}
	// A project on its own account is not stopped by the instance's spent quota.
	w.mustReserve(t, w.sms(t, w.withBlk, w.chBlk, 1, 2, false), domain.PhoneReservationProceed)
}

// §4.1, §6.1, mock 1r: a limit set below the month's usage stops delivery at once, and the read shows
// the usage above it; a block's own limit is the project's limit.
func TestPhoneQuotaLimitBelowUsageStopsAndReadsAbove(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, nil, nil, qn(5), nil)
	w.preset(t, qP, w.plain, qSMS, 10)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	u, err := w.st.ProjectPhoneQuotaUsage(w.ctx, w.plain)
	if err != nil {
		t.Fatal(err)
	}
	if u.SMSSegments.Used != 10 || u.SMSSegments.Limit == nil || *u.SMSSegments.Limit != 5 || u.CallMinutes.Limit != nil {
		t.Fatalf("read: %+v %+v", u.SMSSegments, u.CallMinutes)
	}

	w.blockLimits(t, qn(1), nil)
	w.preset(t, qP, w.withBlk, qSMS, 1)
	w.mustReserve(t, w.sms(t, w.withBlk, w.chBlk, 1, 1, false), domain.PhoneReservationQuotaExceeded)
}

// §6.1 "A rejected or unreachable delivery returns its reservation"; a sent SMS keeps what it was sent
// in — corrected to the segments sent when the code was not needed after all.
func TestPhoneQuotaRejectedAndUnreachableGiveBack(t *testing.T) {
	w := newQuotaWorld(t)
	for _, reason := range []string{domain.PhoneReasonProviderRejected, domain.PhoneReasonProviderUnreachable} {
		r := w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, true), domain.PhoneReservationProceed)
		w.finish(t, r.ID, reason, 0)
		if p, i := w.usage(t, qP, w.plain, qSMS), w.usage(t, qI, "", qSMS); p != 0 || i != 0 {
			t.Fatalf("%s: project %d, instance %d; want everything given back", reason, p, i)
		}
		if n := w.reserved(t, r.ID); n != nil {
			t.Fatalf("%s: the row still holds %d", reason, *n)
		}
	}
	r := w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 2, true), domain.PhoneReservationProceed)
	w.finish(t, r.ID, domain.PhoneReasonSent, 1)
	if p, i := w.usage(t, qP, w.plain, qSMS), w.usage(t, qI, "", qSMS); p != 1 || i != 1 {
		t.Fatalf("sent in one segment: project %d, instance %d; want 1 and 1", p, i)
	}
	// A block's rejected call gives its minute back to the project only.
	c := w.mustReserve(t, w.call(t, w.withBlk, w.voiceBlk), domain.PhoneReservationProceed)
	w.finish(t, c.ID, domain.PhoneReasonProviderRejected, 0)
	if p := w.usage(t, qP, w.withBlk, qMin); p != 0 {
		t.Fatalf("the block's minute: %d", p)
	}
}

// T1 review: a re-armed row reserves, gives back and adjusts in ONE month — the month of its
// created_at — whatever month the retry runs in.
func TestPhoneQuotaRearmCountsInTheMonthOfCreatedAt(t *testing.T) {
	w := newQuotaWorld(t)
	in := w.sms(t, w.plain, w.chPlain, 1, 1, false)
	r := w.mustReserve(t, in, domain.PhoneReservationProceed)
	w.finish(t, r.ID, domain.PhoneReasonProviderUnreachable, 0)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET created_at = date_trunc('month', now()) - interval '2 days',
		    updated_at = now() - interval '2 minutes' WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	again := w.mustReserve(t, in, domain.PhoneReservationProceed)
	if again.ID != r.ID || again.Attempts != 2 {
		t.Fatalf("not the re-armed row: %+v", again)
	}
	last := w.month(t, -1)
	if p, i := w.counterAt(t, qP, w.plain, qSMS, last).used, w.counterAt(t, qI, "", qSMS, last).used; p != 1 || i != 1 {
		t.Fatalf("last month's counters after the re-arm: project %d, instance %d; want 1 and 1", p, i)
	}
	if p := w.usage(t, qP, w.plain, qSMS); p != 0 {
		t.Fatalf("this month's counter: %d, want 0", p)
	}
	w.finish(t, r.ID, domain.PhoneReasonProviderRejected, 0)
	if p := w.counterAt(t, qP, w.plain, qSMS, last).used; p != 0 {
		t.Fatalf("the give-back went to another month: last month %d", p)
	}
}

// §6.1, §5.1, §11 "Status": a call reserves one minute; its terminal callback adjusts by
// ceil(duration_s/60) - 1 once — two copies arriving together adjust once — unconditionally past the
// limit, never below zero, in the month the call was placed; without a callback the call counts one
// minute.
func TestPhoneQuotaCallMinutes(t *testing.T) {
	w := newQuotaWorld(t)
	instKey, _ := w.keys(t)
	route := domain.TelephonyRoute{Key: instKey, Scope: domain.TelephonyRouteScopeInstance}
	voice := w.channel(t, w.plain, domain.ChannelVoice)
	w.limits(t, nil, qn(2), nil, nil)
	callback := func(id, status string, d int) domain.PhoneCallbackResult {
		t.Helper()
		res, err := w.st.RecordPhoneCallback(w.ctx, id, route, domain.PhoneCallback{Status: status, DurationS: &d})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	placed := func() string {
		t.Helper()
		r := w.mustReserve(t, w.call(t, w.plain, voice), domain.PhoneReservationProceed)
		w.finish(t, r.ID, domain.PhoneReasonSent, 0)
		return r.ID
	}

	silent := placed() // no callback: one minute
	if i := w.usage(t, qI, "", qMin); i != 1 {
		t.Fatalf("a call without a callback: %d", i)
	}
	long := placed()
	callback(long, "completed", 125) // 3 minutes: +2, past the limit of 2
	if p, i := w.usage(t, qP, w.plain, qMin), w.usage(t, qI, "", qMin); p != 4 || i != 4 {
		t.Fatalf("after 125 s: project %d, instance %d; want 4 (over the limit of 2 — unconditional)", p, i)
	}
	callback(long, "completed", 600) // a repeated callback: nothing
	if i := w.usage(t, qI, "", qMin); i != 4 {
		t.Fatalf("a repeated callback adjusted again: %d", i)
	}
	_ = silent

	// Unanswered: the minute goes back. The limit is spent, so make room first.
	w.limits(t, nil, nil, nil, nil)
	unanswered := placed()
	callback(unanswered, "no-answer", 0)
	if i := w.usage(t, qI, "", qMin); i != 4 {
		t.Fatalf("an unanswered call: %d, want its minute back (4)", i)
	}

	// Two copies at once adjust once.
	twice := placed()
	var wg sync.WaitGroup
	for k := 0; k < 2; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := 61
			if _, err := w.st.RecordPhoneCallback(w.ctx, twice, route, domain.PhoneCallback{Status: "completed", DurationS: &d}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if i := w.usage(t, qI, "", qMin); i != 6 {
		t.Fatalf("two copies of one callback: %d, want 6 (5 + one adjustment of 1)", i)
	}

	// Across a month boundary: the adjustment goes to the month the call was placed.
	boundary := placed()
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET created_at = date_trunc('month', now()) - interval '1 hour'
		 WHERE id = $1`, boundary); err != nil {
		t.Fatal(err)
	}
	before := w.usage(t, qI, "", qMin)
	callback(boundary, "completed", 170) // +2
	if got := w.counterAt(t, qI, "", qMin, w.month(t, -1)).used; got != 2 {
		t.Fatalf("last month's minutes: %d, want the adjustment of 2", got)
	}
	if got := w.usage(t, qI, "", qMin); got != before {
		t.Fatalf("this month's minutes moved: %d → %d", before, got)
	}
}

// P13: N parallel deliveries — to N numbers, so no number's lock serializes them — against a limit
// with one unit left reserve exactly one.
func TestPhoneQuotaConcurrentDeliveriesOneUnitLeft(t *testing.T) {
	w := newQuotaWorld(t)
	const n = 6
	inputs := make([]domain.PhoneReserveInput, n)
	for i := 0; i < n; i++ {
		u := phoneUser(t, w.st, w.ctx, fmt.Sprintf("p13-%d@example.com", i))
		if _, err := w.st.CreateProjectMembership(w.ctx, w.plain, u, domain.RoleEditor, fixtureActor); err != nil {
			t.Fatal(err)
		}
		number := fmt.Sprintf("+1555010%04d", 100+i)
		code := mustSetPhone(t, w.st, w.ctx, u, number)
		if _, err := w.st.VerifyUserPhone(w.ctx, u, code, fixtureActor); err != nil {
			t.Fatal(err)
		}
		ch, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.plain, Type: domain.ChannelSMS,
			Name: "sms " + u, Recipient: domain.PhoneRecipientUser, RecipientUserID: u, Enabled: true}, "", w.actor)
		if err != nil {
			t.Fatal(err)
		}
		inputs[i] = domain.PhoneReserveInput{ProjectID: w.plain, ChannelID: ch.ID, OutboxEventID: w.uuid(t),
			Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: 1, UserID: u,
			Number: number, Segments: 1, Provider: w.used(t, w.plain)}
	}
	w.limits(t, qn(10), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 9)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses []string
	)
	start := make(chan struct{})
	for _, in := range inputs {
		wg.Add(1)
		go func(in domain.PhoneReserveInput) {
			defer wg.Done()
			<-start
			r, err := w.st.ReservePhoneDelivery(w.ctx, in)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				statuses = append(statuses, "error: "+err.Error())
				return
			}
			statuses = append(statuses, string(r.Status))
		}(in)
	}
	close(start)
	wg.Wait()
	sort.Strings(statuses)
	proceed := 0
	for _, s := range statuses {
		switch s {
		case string(domain.PhoneReservationProceed):
			proceed++
		case string(domain.PhoneReservationQuotaExceeded):
		default:
			t.Fatalf("unexpected outcome %q", s)
		}
	}
	if proceed != 1 {
		t.Fatalf("%d of %d parallel deliveries proceeded against one unit: %v", proceed, n, statuses)
	}
	if i := w.usage(t, qI, "", qSMS); i != 10 {
		t.Fatalf("instance counter %d, want 10", i)
	}
	if p := w.usage(t, qP, w.plain, qSMS); p != 1 {
		t.Fatalf("project counter %d, want 1 (every refused reservation given back)", p)
	}
}

// P13 for a charge that is not an alert: N parallel reservations of one unit against one unit left.
func TestPhoneQuotaConcurrentChargesOneUnitLeft(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, qn(3), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 2)
	const n = 10
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ok, bad int
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c := domain.PhoneQuotaCharge{Instance: true, Kind: qSMS, Amount: 1}
			err := w.st.ReservePhoneQuota(w.ctx, &c)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrPhoneQuotaExceeded):
				bad++
			default:
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok != 1 || bad != n-1 {
		t.Fatalf("%d reserved, %d refused; want 1 and %d", ok, bad, n-1)
	}
}

// §6.3 "Which obstacle is named": quiet hours, then the storm guard, then the quota — an alert that
// would not ring anyway reserves no quota.
func TestPhoneQuotaJudgedAfterQuietHoursAndTheStormGuard(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, qn(1), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 1) // spent

	// Storm first: one slot per number, taken; the next is storm_limited, not quota_exceeded.
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings SET telephony = jsonb_set(telephony, '{storm}',
		    '{"per_incident_per_hour": 5, "per_number_per_hour": 1}') WHERE id = true`); err != nil {
		t.Fatal(err)
	}
	w.limits(t, nil, nil, nil, nil)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationProceed)
	w.limits(t, qn(1), nil, nil, nil)
	before := w.usage(t, qI, "", qSMS)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationStormLimited)
	if c := w.counter(t, qI, "", qSMS); c.used != before || c.refused {
		t.Fatalf("a storm-limited alert touched the quota: %+v", c)
	}

	// Quiet hours before both: a burn alert at night is deferred, whatever the storm and the quota say.
	pinQuietHoursClock(t, qhNightAt)
	if _, err := w.st.SetUserPhonePreferences(w.ctx, w.user, domain.UserPhonePreferences{SetQuietHours: true, QuietHours: &qhNight}); err != nil {
		t.Fatal(err)
	}
	in := w.sms(t, w.plain, w.chPlain, 1, 1, false)
	in.AlertKind, in.EscalationStep = domain.PhoneAlertServiceBurn, 0
	w.mustReserve(t, in, domain.PhoneReservationQuietHoursDeferred)
	if c := w.counter(t, qI, "", qSMS); c.used != before || c.refused {
		t.Fatalf("a deferred alert touched the quota: %+v", c)
	}
}

// §5.4, §6.1: the voice retry's claim is judged by the quota last — refused, the child is closed
// quota_exceeded naming the scope and holds nothing; with room it reserves its own minute.
func TestPhoneQuotaVoiceRetryClaim(t *testing.T) {
	w := newQuotaWorld(t)
	voice := w.channel(t, w.plain, domain.ChannelVoice)
	var incID string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'manual') RETURNING id::text`, w.plain).Scan(&incID); err != nil {
		t.Fatal(err)
	}
	parent := func() string {
		t.Helper()
		in := w.call(t, w.plain, voice)
		in.IncidentID = incID
		r := w.mustReserve(t, in, domain.PhoneReservationProceed)
		w.finish(t, r.ID, domain.PhoneReasonSent, 0)
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, r.ID); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	targets, err := w.st.PhoneTargets(w.ctx, []string{voice})
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets: %v %v", targets, err)
	}

	first := parent()
	w.limits(t, nil, qn(1), nil, nil) // the parent's minute spent it
	claim, err := w.st.ClaimPhoneRetry(w.ctx, first, targets[0], w.used(t, w.plain))
	if err != nil || claim.Status != domain.PhoneRetryClosed || claim.Reason != domain.PhoneReasonQuotaExceeded ||
		len(claim.Notes) != 1 || claim.Notes[0] != domain.PhoneNoteQuotaInstance {
		t.Fatalf("claim against a spent quota: %+v %v", claim, err)
	}
	if n := w.reserved(t, claim.ChildID); n != nil {
		t.Fatalf("the closed child holds %d", *n)
	}
	if c := w.counter(t, qI, "", qMin); c.used != 1 || !c.refused {
		t.Fatalf("instance minutes: %+v", c)
	}

	w.limits(t, nil, nil, nil, nil)
	second := parent()
	claim, err = w.st.ClaimPhoneRetry(w.ctx, second, targets[0], w.used(t, w.plain))
	if err != nil || claim.Status != domain.PhoneRetryProceed {
		t.Fatalf("claim with room: %+v %v", claim, err)
	}
	if n := w.reserved(t, claim.ChildID); n == nil || *n != 1 {
		t.Fatalf("the child holds %v, want 1", n)
	}
	if p, i := w.usage(t, qP, w.plain, qMin), w.usage(t, qI, "", qMin); p != 3 || i != 3 {
		t.Fatalf("minutes after two calls and a retry: project %d, instance %d", p, i)
	}
}

// §6.1 "What else counts", "A spent quota refuses more than alerts", O3, O4, L10: a person's code
// counts in the instance's scope — a spoken one as a call minute —, a fixed-number channel's in its
// project's and, through the instance's provider, the instance's; a spent quota refuses the code before
// it is stored, spends no allowance and records the refusal; a charge given back returns its units.
func TestPhoneQuotaVerificationCodes(t *testing.T) {
	w := newQuotaWorld(t)
	codes := func(kind, subject string) int {
		return w.count(t, `SELECT count(*) FROM phone_verifications WHERE subject_kind = $1 AND subject_id = $2`, kind, subject)
	}
	u := phoneUser(t, w.st, w.ctx, "ada@example.com")
	c := domain.PhoneQuotaCharge{Instance: true, Kind: qSMS, Amount: 1}
	if _, code, err := w.st.SetUserPhone(w.ctx, u, "+15550100201", fixtureActor, &c); err != nil || code == "" {
		t.Fatalf("a person's code: %v", err)
	}
	if c.Month.IsZero() || w.usage(t, qI, "", qSMS) != 1 || w.usage(t, qP, w.plain, qSMS) != 0 {
		t.Fatalf("the code's charge: month %v, instance %d", c.Month, w.usage(t, qI, "", qSMS))
	}
	if err := w.st.ReleasePhoneQuota(w.ctx, c); err != nil || w.usage(t, qI, "", qSMS) != 0 {
		t.Fatalf("given back: %v, %d", err, w.usage(t, qI, "", qSMS))
	}

	w.limits(t, qn(1), qn(1), nil, nil)
	w.preset(t, qI, "", qSMS, 1)
	before := codes(domain.PhoneSubjectUser, u)
	c = domain.PhoneQuotaCharge{Instance: true, Kind: qSMS, Amount: 1}
	_, _, err := w.st.SendUserPhoneCode(w.ctx, u, &c)
	var qe *domain.PhoneQuotaExceededError
	if !errors.As(err, &qe) || qe.Scope != qI || qe.Kind != qSMS || qe.Used != 1 || qe.Limit != 1 {
		t.Fatalf("a code on a spent SMS quota: %v", err)
	}
	if codes(domain.PhoneSubjectUser, u) != before || !c.Month.IsZero() {
		t.Fatal("a refused code was stored or reserved")
	}
	if !w.counter(t, qI, "", qSMS).refused {
		t.Fatal("the refusal is not recorded (O4)")
	}
	// The same code by a call spends a minute instead.
	c = domain.PhoneQuotaCharge{Instance: true, Kind: qMin, Amount: 1}
	if _, _, err := w.st.SendUserPhoneCode(w.ctx, u, &c); err != nil || w.usage(t, qI, "", qMin) != 1 {
		t.Fatalf("a spoken code: %v, minutes %d", err, w.usage(t, qI, "", qMin))
	}
	// A new number refused by the quota leaves the stored number as it was.
	c = domain.PhoneQuotaCharge{Instance: true, Kind: qSMS, Amount: 1}
	if _, _, err := w.st.SetUserPhone(w.ctx, u, "+15550100202", fixtureActor, &c); !errors.Is(err, domain.ErrPhoneQuotaExceeded) {
		t.Fatalf("a new number on a spent quota: %v", err)
	}
	if w.count(t, `SELECT count(*) FROM user_phones WHERE user_id = $1 AND number_masked LIKE '%0201'`, u) != 1 {
		t.Fatal("the refused claim changed the stored number")
	}

	// O3: a fixed-number channel's code of a project on the instance's provider, in both scopes.
	w.limits(t, nil, nil, qn(1), nil)
	ch, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.plain, Type: domain.ChannelSMS,
		Name: "duty", Recipient: domain.PhoneRecipientNumber, Enabled: true}, "+15550100203", w.actor)
	if err != nil {
		t.Fatal(err)
	}
	instBefore := w.usage(t, qI, "", qSMS)
	c = domain.PhoneQuotaCharge{ProjectID: w.plain, Instance: true, Kind: qSMS, Amount: 1}
	if _, _, err := w.st.SendChannelVerificationCode(w.ctx, ch.ID, w.user, &c); err != nil {
		t.Fatal(err)
	}
	if w.usage(t, qP, w.plain, qSMS) != 1 || w.usage(t, qI, "", qSMS) != instBefore+1 {
		t.Fatalf("a channel code: project %d, instance %d", w.usage(t, qP, w.plain, qSMS), w.usage(t, qI, "", qSMS))
	}
	c = domain.PhoneQuotaCharge{ProjectID: w.plain, Instance: true, Kind: qSMS, Amount: 1}
	if _, _, err := w.st.SendChannelVerificationCode(w.ctx, ch.ID, w.user, &c); !errors.As(err, &qe) || qe.Scope != qP {
		t.Fatalf("a channel code on the project's spent quota: %v", err)
	}
	// The instance refuses while the project has room: the project's reservation is given back.
	w.limits(t, qn(1), nil, qn(10), nil)
	w.preset(t, qI, "", qSMS, 1)
	c = domain.PhoneQuotaCharge{ProjectID: w.plain, Instance: true, Kind: qSMS, Amount: 1}
	if _, _, err := w.st.SendChannelVerificationCode(w.ctx, ch.ID, w.user, &c); !errors.As(err, &qe) || qe.Scope != qI {
		t.Fatalf("a channel code on the instance's spent quota: %v", err)
	}
	if p := w.usage(t, qP, w.plain, qSMS); p != 1 {
		t.Fatalf("the project's reservation was not given back: %d", p)
	}
}

// §6.1, mock 1o/10j, PLAN L6: the usage reads — this month, when it resets, each kind's usage, limit and
// warning; the instance's lists the projects on their own account with their own limits.
func TestPhoneQuotaUsageReads(t *testing.T) {
	w := newQuotaWorld(t)
	w.limits(t, qn(1000), nil, qn(200), nil)
	w.blockLimits(t, qn(500), qn(60))
	w.preset(t, qI, "", qSMS, 412)
	w.preset(t, qP, w.plain, qSMS, 172)
	w.preset(t, qP, w.withBlk, qMin, 63)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET warned = 80 WHERE scope_kind = 'project' AND scope_id = $1`, w.plain); err != nil {
		t.Fatal(err)
	}

	inst, own, err := w.st.InstancePhoneQuotaUsage(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	m := w.month(t, 0)
	if !inst.Month.Equal(m) || !inst.ResetsAt.Equal(w.month(t, 1)) {
		t.Fatalf("month %v resets %v; want %v and the next month", inst.Month, inst.ResetsAt, m)
	}
	if inst.SMSSegments.Used != 412 || inst.SMSSegments.Limit == nil || *inst.SMSSegments.Limit != 1000 ||
		inst.CallMinutes.Used != 0 || inst.CallMinutes.Limit != nil {
		t.Fatalf("instance: %+v %+v", inst.SMSSegments, inst.CallMinutes)
	}
	if len(own) != 1 || own[0].ProjectID != w.withBlk || own[0].Slug != "payments" || own[0].Project != "Payments" ||
		own[0].CallMinutes.Used != 63 || own[0].CallMinutes.Limit == nil || *own[0].CallMinutes.Limit != 60 ||
		own[0].SMSSegments.Limit == nil || *own[0].SMSSegments.Limit != 500 {
		t.Fatalf("own_provider_projects: %+v", own)
	}

	p, err := w.st.ProjectPhoneQuotaUsage(w.ctx, w.plain)
	if err != nil {
		t.Fatal(err)
	}
	if p.SMSSegments.Used != 172 || p.SMSSegments.Limit == nil || *p.SMSSegments.Limit != 200 ||
		p.SMSSegments.Warned == nil || *p.SMSSegments.Warned != 80 || p.CallMinutes.Warned != nil {
		t.Fatalf("project on the instance's provider: %+v %+v", p.SMSSegments, p.CallMinutes)
	}
	b, err := w.st.ProjectPhoneQuotaUsage(w.ctx, w.withBlk)
	if err != nil {
		t.Fatal(err)
	}
	if b.SMSSegments.Limit == nil || *b.SMSSegments.Limit != 500 || b.CallMinutes.Used != 63 {
		t.Fatalf("project on its own account: %+v %+v", b.SMSSegments, b.CallMinutes)
	}
}

// §6.1 "Warning", O4: the 80 % and the 100 % warnings are claimed once per month per scope and kind —
// the 100 % one also on a first refusal below the limit — to the global admins for the instance's
// quota and to the project's project admins only for a project's; two leaders claiming at once claim
// each once.
func TestPhoneQuotaWarningsClaimedOnce(t *testing.T) {
	w := newQuotaWorld(t)
	gadmin := phoneUser(t, w.st, w.ctx, "root@example.com")
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE users SET is_global_admin = true WHERE id = $1`, gadmin); err != nil {
		t.Fatal(err)
	}
	padmin := phoneUser(t, w.st, w.ctx, "dara@example.com")
	if _, err := w.st.CreateProjectMembership(w.ctx, w.plain, padmin, domain.RoleProjectAdmin, fixtureActor); err != nil {
		t.Fatal(err)
	}
	other := phoneUser(t, w.st, w.ctx, "lee@example.com") // a project admin of ANOTHER project
	if _, err := w.st.CreateProjectMembership(w.ctx, w.withBlk, other, domain.RoleProjectAdmin, fixtureActor); err != nil {
		t.Fatal(err)
	}
	claim := func() []domain.PhoneQuotaWarning {
		t.Helper()
		ws, err := claimAllPhoneQuotaWarnings(w.st, w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}

	w.limits(t, qn(10), nil, nil, qn(10))
	w.preset(t, qI, "", qSMS, 7)
	if ws := claim(); len(ws) != 0 {
		t.Fatalf("under 80 %%: %+v", ws)
	}
	w.preset(t, qI, "", qSMS, 8)
	w.preset(t, qP, w.plain, qMin, 9)
	ws := claim()
	sort.Slice(ws, func(i, j int) bool { return ws[i].Scope < ws[j].Scope })
	if len(ws) != 2 {
		t.Fatalf("warnings: %+v", ws)
	}
	if i := ws[0]; i.Scope != qI || i.Kind != qSMS || i.Level != 80 || i.Used != 8 || i.Limit != 10 ||
		len(i.Recipients) != 1 || i.Recipients[0] != "root@example.com" || !i.Month.Equal(w.month(t, 0)) {
		t.Fatalf("instance warning: %+v", i)
	}
	if p := ws[1]; p.Scope != qP || p.ProjectID != w.plain || p.ProjectName != "Billing" || p.OwnBlock || p.Kind != qMin ||
		p.Level != 80 || len(p.Recipients) != 1 || p.Recipients[0] != "dara@example.com" {
		t.Fatalf("project warning: %+v", p)
	}
	if ws := claim(); len(ws) != 0 {
		t.Fatalf("claimed twice: %+v", ws)
	}
	w.preset(t, qI, "", qSMS, 10)
	if ws := claim(); len(ws) != 1 || ws[0].Level != 100 || ws[0].Scope != qI {
		t.Fatalf("100 %%: %+v", ws)
	}
	if ws := claim(); len(ws) != 0 {
		t.Fatalf("100 %% claimed twice: %+v", ws)
	}

	// O4: a first refusal at 99 % sends the 100 % warning, straight from none.
	w.limits(t, qn(10), nil, qn(100), qn(10))
	w.preset(t, qP, w.plain, qSMS, 99)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 2, 2, false), domain.PhoneReservationQuotaExceeded)
	ws = claim()
	if len(ws) != 1 || ws[0].Scope != qP || ws[0].Kind != qSMS || ws[0].Level != 100 || ws[0].Used != 99 {
		t.Fatalf("a first refusal at 99 %%: %+v", ws)
	}
	if c := w.counter(t, qP, w.plain, qSMS); c.warned == nil || *c.warned != 100 {
		t.Fatalf("warned = %v", c.warned)
	}

	// Two leaders at once: one claim each warning.
	w.limits(t, nil, qn(10), nil, qn(10))
	w.preset(t, qI, "", qMin, 9)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total int
	)
	for k := 0; k < 4; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := claimAllPhoneQuotaWarnings(w.st, w.ctx)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			total += len(got)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != 1 {
		t.Fatalf("four concurrent claims sent %d warnings, want 1", total)
	}
}

// T1 review: the leader's pass purges the counters of projects that no longer exist, and only those.
func TestPhoneQuotaPurgeOfDeletedProjects(t *testing.T) {
	w := newQuotaWorld(t)
	w.preset(t, qP, w.plain, qSMS, 3)
	w.preset(t, qI, "", qSMS, 3)
	gone := w.uuid(t)
	w.preset(t, qP, gone, qSMS, 3)
	if _, err := claimAllPhoneQuotaWarnings(w.st, w.ctx); err != nil { // a gone project is never warned
		t.Fatal(err)
	}
	n, err := w.st.PurgeOrphanPhoneQuotaUsage(w.ctx)
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v; want 1", n, err)
	}
	if w.counter(t, qP, gone, qSMS).exists || !w.counter(t, qP, w.plain, qSMS).exists || !w.counter(t, qI, "", qSMS).exists {
		t.Fatal("the purge took the wrong rows")
	}
}

// §9: the leader's gauge reads the instance's counters of this month.
func TestPhoneInstanceQuotaUsed(t *testing.T) {
	w := newQuotaWorld(t)
	w.preset(t, qI, "", qSMS, 12)
	w.preset(t, qI, "", qMin, 4)
	w.preset(t, qP, w.plain, qSMS, 99)
	sms, minutes, err := w.st.PhoneInstanceQuotaUsed(w.ctx)
	if err != nil || sms != 12 || minutes != 4 {
		t.Fatalf("gauge read: %d %d %v", sms, minutes, err)
	}
}

// §6.2, §6.3: a row a quota refused holds no storm slot — quota_exceeded is not among the slot reasons
// — so refusals do not use up a phone's hour.
func TestPhoneQuotaRefusalHoldsNoStormSlot(t *testing.T) {
	w := newQuotaWorld(t)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings SET telephony = jsonb_set(telephony, '{storm}',
		    '{"per_incident_per_hour": 5, "per_number_per_hour": 1}') WHERE id = true`); err != nil {
		t.Fatal(err)
	}
	w.limits(t, qn(1), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 1)
	for i := 0; i < 3; i++ {
		w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationQuotaExceeded)
	}
	w.limits(t, nil, nil, nil, nil)
	w.mustReserve(t, w.sms(t, w.plain, w.chPlain, 1, 1, false), domain.PhoneReservationProceed)
}

// T6 review, minor 4, §6.1: a call whose minute was given back — its finish said the provider was not
// reached — that the provider placed after all and reports with a duration: the minutes spoken are
// counted, unconditionally, and the row holds them.
func TestPhoneQuotaUnreachableCallThatWasSpokenIsCounted(t *testing.T) {
	w := newQuotaWorld(t)
	instKey, _ := w.keys(t)
	voice := w.channel(t, w.plain, domain.ChannelVoice)
	r := w.mustReserve(t, w.call(t, w.plain, voice), domain.PhoneReservationProceed)
	w.finish(t, r.ID, domain.PhoneReasonProviderUnreachable, 0)
	if i := w.usage(t, qI, "", qMin); i != 0 {
		t.Fatalf("given back: %d", i)
	}
	d := 125
	if _, err := w.st.RecordPhoneCallback(w.ctx, r.ID, domain.TelephonyRoute{Key: instKey, Scope: domain.TelephonyRouteScopeInstance},
		domain.PhoneCallback{Status: "completed", DurationS: &d}); err != nil {
		t.Fatal(err)
	}
	if p, i := w.usage(t, qP, w.plain, qMin), w.usage(t, qI, "", qMin); p != 3 || i != 3 {
		t.Fatalf("a spoken call after its give-back: project %d, instance %d; want 3 and 3", p, i)
	}
	if n := w.reserved(t, r.ID); n == nil || *n != 3 {
		t.Fatalf("quota_reserved = %v, want 3", n)
	}
}

// claimAllPhoneQuotaWarnings claims warnings one at a time until none is due, as the leader's pass does.
func claimAllPhoneQuotaWarnings(st *Store, ctx context.Context) ([]domain.PhoneQuotaWarning, error) {
	var out []domain.PhoneQuotaWarning
	for {
		w, ok, err := st.ClaimPhoneQuotaWarning(ctx)
		if err != nil || !ok {
			return out, err
		}
		out = append(out, w)
	}
}

// iter-0232 round 2 (defect 13): a claim nobody received is given back — `warned` returns to what it
// held before the claim, and the next claim hands out the same warning — but only while the counter
// still holds the claimed level: a verdict reached since (a later claim, a limit judged anew) stands.
// A claim comes with its recipients, read in its own transaction, and one whose context ended before
// its commit is not claimed.
func TestPhoneQuotaWarningReleaseGivesTheClaimBack(t *testing.T) {
	w := newQuotaWorld(t)
	gadmin := phoneUser(t, w.st, w.ctx, "root@example.com")
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE users SET is_global_admin = true WHERE id = $1`, gadmin); err != nil {
		t.Fatal(err)
	}
	w.limits(t, qn(10), nil, nil, nil)
	w.preset(t, qI, "", qSMS, 8)
	claimOne := func() domain.PhoneQuotaWarning {
		t.Helper()
		c, ok, err := w.st.ClaimPhoneQuotaWarning(w.ctx)
		if err != nil || !ok {
			t.Fatalf("claim: ok %v, err %v", ok, err)
		}
		return c
	}
	release := func(c domain.PhoneQuotaWarning) bool {
		t.Helper()
		ok, err := w.st.ReleasePhoneQuotaWarning(w.ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	c := claimOne()
	if c.Level != 80 || c.Prior != 0 || len(c.Recipients) != 1 || c.Recipients[0] != "root@example.com" {
		t.Fatalf("claimed %+v", c)
	}
	if !release(c) {
		t.Fatal("a claim nobody changed was not given back")
	}
	if r := w.counter(t, qI, "", qSMS); r.warned != nil {
		t.Fatalf("warned = %v after the claim was given back; want none", *r.warned)
	}
	if again := claimOne(); again.Level != 80 || again.Prior != 0 {
		t.Fatalf("after a give-back the claim handed out %+v; want the 80 %% warning again", again)
	}

	// The 100 % warning over a sent 80 %: given back to 80.
	w.preset(t, qI, "", qSMS, 10)
	c100 := claimOne()
	if c100.Level != 100 || c100.Prior != 80 {
		t.Fatalf("claimed %+v; want 100 over 80", c100)
	}
	if !release(c100) {
		t.Fatal("the 100 % claim was not given back")
	}
	if r := w.counter(t, qI, "", qSMS); r.warned == nil || *r.warned != 80 {
		t.Fatalf("warned = %v after the 100 %% claim was given back; want 80", r.warned)
	}

	// A verdict reached since the claim stands: the 80 % claim's give-back does not undo a 100.
	w.preset(t, qI, "", qSMS, 8)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET warned = NULL WHERE scope_kind = 'instance'`); err != nil {
		t.Fatal(err)
	}
	c80 := claimOne()
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET warned = 100 WHERE scope_kind = 'instance'`); err != nil {
		t.Fatal(err)
	}
	if release(c80) {
		t.Fatal("a give-back undid the 100 % verdict reached after its claim")
	}
	if r := w.counter(t, qI, "", qSMS); r.warned == nil || *r.warned != 100 {
		t.Fatalf("warned = %v; want the 100 that came after the claim", r.warned)
	}

	// A claim whose context ended before its commit is not claimed.
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_quota_usage SET warned = NULL WHERE scope_kind = 'instance'`); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(w.ctx)
	phoneQuotaClaimBeforeCommit = func(context.Context) { stop() }
	t.Cleanup(func() { phoneQuotaClaimBeforeCommit = nil })
	if _, ok, err := w.st.ClaimPhoneQuotaWarning(stopped); err == nil || ok {
		t.Fatalf("a claim stopped before its commit: ok %v, err %v; want an error and no claim", ok, err)
	}
	phoneQuotaClaimBeforeCommit = nil
	if r := w.counter(t, qI, "", qSMS); r.warned != nil {
		t.Fatalf("warned = %v after a claim stopped before its commit; want none", *r.warned)
	}
}
