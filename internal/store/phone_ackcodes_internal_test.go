package store

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// FR-041b §5.2, R4–R8, R34, D33 — the reservation issues the ACK code of a user-bound SMS of an
// actionable kind under the number's lock, only while inbound is active, and reports the inbound
// route and whether the subject has a ladder. A call never carries a code. DB-gated.

const acBaseURL = "https://cerbix.example.com"

// acRouteKey is a 22-character route key built from parts (R2's shape, never a real one).
var acRouteKey = strings.Repeat("Rk9", 7) + "z"

// acStates are the inbound states the reservation can read (§5.1): active, and each obstacle.
const (
	acActive      = "active"
	acDisabled    = "telephony_disabled"
	acNoURL       = "no_public_url"
	acGeneric     = "unsupported_by_provider"
	acNeverSaved  = "never_saved"
	acActiveNoKey = "active_without_key"
)

type acWorld struct {
	phoneDeliveryWorld
}

func newAcWorld(t *testing.T) acWorld {
	t.Helper()
	w := acWorld{newPhoneDeliveryWorld(t)}
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000})
	w.inbound(t, acActive)
	return w
}

// inbound stores the telephony group (the fields the inbound state reads) and the instance route
// key, as a settings save leaves them, in the given state.
func (w acWorld) inbound(t *testing.T, state string) {
	t.Helper()
	configured, enabled, provider, base, key := true, true, domain.TelephonyProviderTwilio, acBaseURL, acRouteKey
	switch state {
	case acActive:
	case acDisabled:
		enabled = false
	case acNoURL:
		base = ""
	case acGeneric:
		provider = domain.TelephonyProviderGenericHTTP
	case acNeverSaved:
		configured, enabled, provider, base, key = false, false, "", "", ""
	case acActiveNoKey:
		key = ""
	default:
		t.Fatalf("unknown inbound state %q", state)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings
		   SET telephony = telephony || jsonb_build_object('configured', $1::bool, 'enabled', $2::bool,
		       'provider', $3::text, 'public_base_url', $4::text)
		 WHERE id = true`, configured, enabled, provider, base); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(w.ctx, `DELETE FROM telephony_routes WHERE scope = 'instance'`); err != nil {
		t.Fatal(err)
	}
	if key != "" {
		if _, err := w.st.pool.Exec(w.ctx, `INSERT INTO telephony_routes (route_key, scope) VALUES ($1, 'instance')`, key); err != nil {
			t.Fatal(err)
		}
	}
}

// userSMS is a user-bound SMS monitor DOWN of a fresh event to number, the caller saying it may carry
// a code.
func (w acWorld) userSMS(t *testing.T, monitorID, userID, number string) domain.PhoneReserveInput {
	t.Helper()
	return domain.PhoneReserveInput{
		ProjectID: w.project, ChannelID: w.channel, OutboxEventID: w.uuid(t), Kind: domain.ChannelSMS,
		AlertKind: domain.PhoneAlertMonitorDown, MonitorID: monitorID, MonitorSeq: 1, UserID: userID,
		Number: number, AckEligible: true,
	}
}

// ackOf is the row's code ("" when NULL) and whether it is open.
func (w acWorld) ackOf(t *testing.T, id string) (string, bool) {
	t.Helper()
	var code string
	var open bool
	if err := w.st.pool.QueryRow(w.ctx, `SELECT COALESCE(ack_code, ''), ack_open FROM phone_deliveries WHERE id = $1`,
		id).Scan(&code, &open); err != nil {
		t.Fatalf("ack of %s: %v", id, err)
	}
	return code, open
}

// scriptAckCodes makes the next draws return codes in order; a draw past them is an error.
func scriptAckCodes(t *testing.T, codes ...string) {
	t.Helper()
	prev := newPhoneAckCode
	var mu sync.Mutex
	next := 0
	newPhoneAckCode = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(codes) {
			return "", fmt.Errorf("test: more ACK code draws than scripted (%d)", len(codes))
		}
		next++
		return codes[next-1], nil
	}
	t.Cleanup(func() { newPhoneAckCode = prev })
}

// constantAckCodes makes every draw return code.
func constantAckCodes(t *testing.T, code string) {
	t.Helper()
	prev := newPhoneAckCode
	newPhoneAckCode = func() (string, error) { return code, nil }
	t.Cleanup(func() { newPhoneAckCode = prev })
}

// §5.2, R5: a code iff inbound is active, the delivery is user-bound, it is an SMS and its kind is
// actionable — whatever the caller says in AckEligible; and never without AckEligible. The route and
// its key are reported with the reservation.
func TestPhoneAckCodeIssuedOnlyWhenEligible(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "ack-eligible")
	user := w.uuid(t)
	kinds := []string{
		domain.PhoneAlertMonitorDown, domain.PhoneAlertMonitorRecovered, domain.PhoneAlertServiceHealth,
		domain.PhoneAlertServiceRecovered, domain.PhoneAlertEscalationStep, domain.PhoneAlertMonitorBurn,
		domain.PhoneAlertServiceBurn,
	}
	for _, state := range []string{acActive, acDisabled} {
		w.inbound(t, state)
		for _, userBound := range []bool{true, false} {
			for _, kind := range kinds {
				for _, ch := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
					label := fmt.Sprintf("%s/user=%v/%s/%s", state, userBound, kind, ch)
					in := domain.PhoneReserveInput{
						ProjectID: w.project, ChannelID: w.channel, OutboxEventID: w.uuid(t), Kind: ch,
						AlertKind: kind, MonitorID: mon, MonitorSeq: 1, ServiceID: w.uuid(t), Number: pdNumber,
						AckEligible: true,
					}
					if userBound {
						in.UserID = user
					}
					r := w.reserve(t, in)
					if r.Status != domain.PhoneReservationProceed {
						t.Fatalf("%s: status %s", label, r.Status)
					}
					want := state == acActive && userBound && ch == domain.ChannelSMS && domain.PhoneAckKind(kind)
					code, open := w.ackOf(t, r.ID)
					if want {
						if !domain.ValidPhoneAckCode(r.AckCode) || code != r.AckCode || !open {
							t.Errorf("%s: reported %q, row %q open=%v; want one open six-digit code", label, r.AckCode, code, open)
						}
					} else if r.AckCode != "" || code != "" || open {
						t.Errorf("%s: reported %q, row %q open=%v; want no code", label, r.AckCode, code, open)
					}
					if state == acActive {
						if !r.Inbound.Active || r.Inbound.RouteKey != acRouteKey || r.Inbound.BaseURL != acBaseURL {
							t.Errorf("%s: inbound %+v; want active under the instance key", label, r.Inbound)
						}
						if r.Inbound.StatusURL(r.ID) == "" {
							t.Errorf("%s: no status URL with inbound active", label)
						}
					} else if r.Inbound.Active || r.Inbound.StatusURL(r.ID) != "" {
						t.Errorf("%s: inbound %+v; want inactive, no URL", label, r.Inbound)
					}
				}
			}
		}
	}

	// Without the caller's say-so, no code — even for a user-bound SMS monitor DOWN with inbound on.
	w.inbound(t, acActive)
	in := w.userSMS(t, mon, user, pdNumber)
	in.AckEligible = false
	r := w.reserve(t, in)
	if code, open := w.ackOf(t, r.ID); r.AckCode != "" || code != "" || open {
		t.Fatalf("AckEligible false: reported %q, row %q open=%v; want no code", r.AckCode, code, open)
	}
}

// §5.2 rev 11: a call carries no code — its `ack` is none — whatever AckEligible says.
func TestCallRowsCarryNoCode(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "call-no-code")
	in := w.userSMS(t, mon, w.uuid(t), pdNumber)
	in.Kind = domain.ChannelVoice
	r := w.reserve(t, in)
	if r.Status != domain.PhoneReservationProceed || !r.Inbound.Active {
		t.Fatalf("voice reservation: %+v", r)
	}
	var code *string
	var open bool
	if err := w.st.pool.QueryRow(w.ctx, `SELECT ack_code, ack_open FROM phone_deliveries WHERE id = $1`, r.ID).
		Scan(&code, &open); err != nil {
		t.Fatal(err)
	}
	if code != nil || open || r.AckCode != "" {
		t.Fatalf("a call row: ack_code %v open=%v reported %q; want NULL, closed, none", code, open, r.AckCode)
	}
	// A provider_unreachable call re-armed stays code-free too.
	w.finish(t, r.ID, domain.PhoneReasonProviderUnreachable)
	again := w.reserve(t, in)
	if again.ID != r.ID || again.Status != domain.PhoneReservationProceed || again.AckCode != "" {
		t.Fatalf("re-armed call: %+v", again)
	}
	if c, o := w.ackOf(t, r.ID); c != "" || o {
		t.Fatalf("re-armed call row: code %q open=%v", c, o)
	}
}

// D33, R7, R8: a redelivered event never gets a second code. After `sent` it meets its row (Existing)
// and reports no code; after `provider_unreachable` the SAME row is re-armed with the SAME code, open
// again; when the number changed and its old code collides with an open code of the new number, the
// row is re-minted in place; when R5 no longer holds, the code is cleared.
func TestPhoneAckCodeSurvivesRetryAndRearm(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "ack-rearm")
	user := w.uuid(t)

	// Sent → Existing: nothing new, the code stays open on the row.
	in := w.userSMS(t, mon, user, pdNumber)
	first := w.reserve(t, in)
	if !domain.ValidPhoneAckCode(first.AckCode) {
		t.Fatalf("first reservation: code %q", first.AckCode)
	}
	w.finish(t, first.ID, domain.PhoneReasonSent)
	again := w.reserve(t, in)
	if again.Status != domain.PhoneReservationExisting || again.ID != first.ID || again.AckCode != "" {
		t.Fatalf("after sent: %+v; want Existing, same row, no code reported", again)
	}
	if code, open := w.ackOf(t, first.ID); code != first.AckCode || !open {
		t.Fatalf("after sent the row holds %q open=%v; want %q open", code, open, first.AckCode)
	}
	var rows int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM phone_deliveries WHERE outbox_event_id = $1`,
		in.OutboxEventID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows of the event: %d (%v)", rows, err)
	}

	// provider_unreachable → Proceed on the same row, same code, open again.
	in2 := w.userSMS(t, mon, user, pdNumber)
	r2 := w.reserve(t, in2)
	w.finish(t, r2.ID, domain.PhoneReasonProviderUnreachable)
	if code, open := w.ackOf(t, r2.ID); code != r2.AckCode || open {
		t.Fatalf("after provider_unreachable: %q open=%v; want %q closed", code, open, r2.AckCode)
	}
	re := w.reserve(t, in2)
	if re.Status != domain.PhoneReservationProceed || re.ID != r2.ID || re.AckCode != r2.AckCode {
		t.Fatalf("re-armed: %+v; want Proceed, row %s, code %q", re, r2.ID, r2.AckCode)
	}
	if code, open := w.ackOf(t, r2.ID); code != r2.AckCode || !open {
		t.Fatalf("re-armed row: %q open=%v; want %q open", code, open, r2.AckCode)
	}

	// The number changed: the row's code 111111 collides with an open code of the new number, so the
	// re-arm mints another on the same row.
	scriptAckCodes(t, "111111", "111111", "222222")
	in3 := w.userSMS(t, mon, user, pdNumber)
	r3 := w.reserve(t, in3)
	if r3.AckCode != "111111" {
		t.Fatalf("scripted code: %q", r3.AckCode)
	}
	w.finish(t, r3.ID, domain.PhoneReasonProviderUnreachable)
	onOther := w.reserve(t, w.userSMS(t, mon, user, pdOther))
	if onOther.AckCode != "111111" {
		t.Fatalf("the other number's code: %q; want 111111 (unique per number only)", onOther.AckCode)
	}
	in3.Number = pdOther
	re3 := w.reserve(t, in3)
	if re3.ID != r3.ID || re3.Status != domain.PhoneReservationProceed || re3.AckCode != "222222" {
		t.Fatalf("re-armed to the new number: %+v; want row %s re-minted 222222", re3, r3.ID)
	}
	if code, open := w.ackOf(t, r3.ID); code != "222222" || !open {
		t.Fatalf("re-minted row: %q open=%v", code, open)
	}
	if w.row(t, r3.ID).numberHash != w.row(t, onOther.ID).numberHash {
		t.Fatal("the re-armed row is not hashed as the new number")
	}
	newPhoneAckCode = drawPhoneAckCode

	// Inbound switched off before the re-arm: R5 no longer holds, the code goes.
	in4 := w.userSMS(t, mon, user, pdNumber)
	r4 := w.reserve(t, in4)
	w.finish(t, r4.ID, domain.PhoneReasonProviderUnreachable)
	w.inbound(t, acDisabled)
	re4 := w.reserve(t, in4)
	if re4.ID != r4.ID || re4.Status != domain.PhoneReservationProceed || re4.AckCode != "" {
		t.Fatalf("re-armed without inbound: %+v", re4)
	}
	if code, open := w.ackOf(t, r4.ID); code != "" || open {
		t.Fatalf("re-armed without inbound: row %q open=%v; want no code", code, open)
	}

	// R7: a row's own code never blocks itself — even were it still open at the re-arm, the row keeps
	// it without a draw.
	w.inbound(t, acActive)
	in5 := w.userSMS(t, mon, user, pdNumber)
	r5 := w.reserve(t, in5)
	w.finish(t, r5.ID, domain.PhoneReasonProviderUnreachable)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET ack_open = true WHERE id = $1`, r5.ID); err != nil {
		t.Fatal(err)
	}
	scriptAckCodes(t) // any draw is an error
	if re5 := w.reserve(t, in5); re5.ID != r5.ID || re5.AckCode != r5.AckCode {
		t.Fatalf("re-armed over its own open code: %s code kept=%v", re5.Status, re5.AckCode == r5.AckCode)
	}
	newPhoneAckCode = drawPhoneAckCode
}

// R6: a code is unique among the open codes of the number under EVERY configured key — an open code
// hashed under the old key blocks the same digits under the new primary — and 200 reservations to one
// number at once hold 200 distinct open codes. Draws are bounded: a number whose every draw collides
// is an error, and nothing is written.
func TestPhoneAckCodeUniqueUnderEveryKey(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "ack-unique")
	user := w.uuid(t)
	oldKey := randKey(t)
	before, err := secret.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(before)
	scriptAckCodes(t, "123456", "123456", "654321")
	old := w.reserve(t, w.userSMS(t, mon, user, pdNumber))
	if old.AckCode != "123456" {
		t.Fatalf("old-key code: %q", old.AckCode)
	}

	rotated, err := secret.New(randKey(t), oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(rotated)
	r := w.reserve(t, w.userSMS(t, mon, user, pdNumber))
	if r.AckCode != "654321" {
		t.Fatalf("under the new primary: %q; want 654321 (123456 is open under the old key)", r.AckCode)
	}
	if w.row(t, r.ID).numberHash == w.row(t, old.ID).numberHash {
		t.Fatal("the new row is hashed under the old key")
	}

	// Every draw collides: the reservation fails and writes nothing (the event is retried).
	constantAckCodes(t, "654321")
	in := w.userSMS(t, mon, user, pdNumber)
	if _, err := w.st.ReservePhoneDelivery(w.ctx, in); !errors.Is(err, errPhoneAckCodeExhausted) {
		t.Fatalf("a reservation whose every draw collides: %v; want errPhoneAckCodeExhausted", err)
	}
	var n int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM phone_deliveries WHERE outbox_event_id = $1`,
		in.OutboxEventID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after the failed reservation: %d (%v)", n, err)
	}
	newPhoneAckCode = drawPhoneAckCode

	// 200 at once, one number, real draws: every one Proceeds with its own open code.
	const N = 200
	var wg sync.WaitGroup
	got := make([]domain.PhoneReservation, N)
	errs := make([]error, N)
	ins := make([]domain.PhoneReserveInput, N)
	for i := range ins {
		ins[i] = w.userSMS(t, mon, user, pdOther)
	}
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = w.st.ReservePhoneDelivery(w.ctx, ins[i])
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("reservation %d: %v", i, errs[i])
		}
		if got[i].Status != domain.PhoneReservationProceed || !domain.ValidPhoneAckCode(got[i].AckCode) {
			t.Fatalf("reservation %d: %+v", i, got[i])
		}
		if seen[got[i].AckCode] {
			t.Fatalf("code %s issued twice to one number", got[i].AckCode)
		}
		seen[got[i].AckCode] = true
	}
	var open, distinct int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*), count(DISTINCT ack_code) FROM phone_deliveries
		 WHERE number_hash = $1 AND ack_open`, w.row(t, got[0].ID).numberHash).Scan(&open, &distinct); err != nil {
		t.Fatal(err)
	}
	// pdOther had no open code before this burst.
	if open != N || distinct != N {
		t.Fatalf("open codes on the number: %d, distinct %d; want %d and %d", open, distinct, N, N)
	}
}

// R8: `sent` leaves the code open; `provider_unreachable` closes it and keeps it for the re-arm;
// `provider_rejected` clears it (ack: none). An unsent row settled over an unreachable one carries
// no code either.
func TestFinishPhoneDeliveryClosesUndeliveredCodes(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "ack-finish")
	user := w.uuid(t)
	cases := []struct {
		reason   string
		wantCode bool
		wantOpen bool
	}{
		{domain.PhoneReasonSent, true, true},
		{domain.PhoneReasonProviderUnreachable, true, false},
		{domain.PhoneReasonProviderRejected, false, false},
	}
	for _, c := range cases {
		r := w.reserve(t, w.userSMS(t, mon, user, pdNumber))
		if !domain.ValidPhoneAckCode(r.AckCode) {
			t.Fatalf("%s: no code to finish", c.reason)
		}
		w.finish(t, r.ID, c.reason)
		code, open := w.ackOf(t, r.ID)
		if (code == r.AckCode) != c.wantCode || (!c.wantCode && code != "") || open != c.wantOpen {
			t.Errorf("finished %s: code %q open=%v; want code=%v open=%v", c.reason, code, open, c.wantCode, c.wantOpen)
		}
	}

	in := w.userSMS(t, mon, user, pdNumber)
	r := w.reserve(t, in)
	w.finish(t, r.ID, domain.PhoneReasonProviderUnreachable)
	wrote, reason, err := w.st.RecordUnsentPhoneDelivery(w.ctx, in, domain.PhoneReasonTelephonyDisabled)
	if err != nil || !wrote || reason != domain.PhoneReasonTelephonyDisabled {
		t.Fatalf("settle unreachable as unsent: %v %q %v", wrote, reason, err)
	}
	if code, open := w.ackOf(t, r.ID); code != "" || open {
		t.Fatalf("an unsent row: code %q open=%v; want none", code, open)
	}
	fresh := w.userSMS(t, mon, user, pdNumber)
	if _, _, err := w.st.RecordUnsentPhoneDelivery(w.ctx, fresh, domain.PhoneReasonNotDeliverable); err != nil {
		t.Fatal(err)
	}
	var code *string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT ack_code FROM phone_deliveries WHERE outbox_event_id = $1`,
		fresh.OutboxEventID).Scan(&code); err != nil || code != nil {
		t.Fatalf("a fresh unsent row: code %v (%v)", code, err)
	}
}

// policy is a one-step escalation policy of the world's project, paging a webhook channel.
func (w acWorld) policy(t *testing.T) domain.EscalationPolicy {
	t.Helper()
	hook, err := w.st.CreateNotificationChannel(w.ctx, domain.NotificationChannel{
		ProjectID: w.project, Type: domain.ChannelWebhook, Name: "ops " + w.uuid(t)[:8],
		Config: map[string]string{"url": "https://hook.example/x"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := w.st.CreateEscalationPolicy(w.ctx, domain.EscalationPolicy{
		ProjectID: w.project, Name: "ladder " + w.uuid(t)[:8], Steps: []domain.EscalationStep{
			{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: hook.ID}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// §5.3, P9: before its incident exists, a monitor has a ladder only when it has a policy AND opens an
// incident automatically — without auto_incident no incident opens and AdvanceEscalations never runs
// a ladder for it, so a SNOOZE mention or "Press 2" would offer an action that is always refused.
func TestReservationLadderNeedsAutoIncident(t *testing.T) {
	w := newAcWorld(t)
	policy := w.policy(t)
	mon := w.monitor(t, "ladder-auto")
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE monitors SET escalation_policy_id = $2, auto_incident = false WHERE id = $1`,
		mon, policy.ID); err != nil {
		t.Fatal(err)
	}
	if r := w.reserve(t, w.userSMS(t, mon, w.uuid(t), pdNumber)); r.Status != domain.PhoneReservationProceed || r.HasLadder {
		t.Fatalf("policy, auto_incident off, no incident: %s HasLadder=%v; want Proceed without a ladder", r.Status, r.HasLadder)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE monitors SET auto_incident = true WHERE id = $1`, mon); err != nil {
		t.Fatal(err)
	}
	if r := w.reserve(t, w.userSMS(t, mon, w.uuid(t), pdNumber)); r.Status != domain.PhoneReservationProceed || !r.HasLadder {
		t.Fatalf("policy, auto_incident on, no incident: %s HasLadder=%v; want Proceed with a ladder", r.Status, r.HasLadder)
	}
}

// R34: the reservation reports whether the subject has a ladder — its incident's when there is one,
// else the monitor's policy while it opens incidents automatically, or the service's policy while it
// owns paging.
func TestReservationReportsTheLadder(t *testing.T) {
	w := newAcWorld(t)
	policy := w.policy(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.st.pool.Exec(w.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	ladder := func(label string, in domain.PhoneReserveInput, want bool) domain.PhoneReservation {
		t.Helper()
		r := w.reserve(t, in)
		if r.Status != domain.PhoneReservationProceed {
			t.Fatalf("%s: status %s", label, r.Status)
		}
		if r.HasLadder != want {
			t.Errorf("%s: HasLadder %v; want %v", label, r.HasLadder, want)
		}
		return r
	}
	user := w.uuid(t)

	// A monitor DOWN before its incident opens: the monitor's policy.
	withPolicy, without := w.monitor(t, "ladder-on"), w.monitor(t, "ladder-off")
	exec(`UPDATE monitors SET auto_incident = true WHERE id IN ($1, $2)`, withPolicy, without)
	exec(`UPDATE monitors SET escalation_policy_id = $2 WHERE id = $1`, withPolicy, policy.ID)
	if r := ladder("DOWN, policy, no incident", w.userSMS(t, withPolicy, user, pdNumber), true); r.IncidentID != "" {
		t.Fatalf("an incident before it opened: %s", r.IncidentID)
	}
	ladder("DOWN, no policy, no incident", w.userSMS(t, without, user, pdNumber), false)
	// Once it opens: the incident's.
	incOn, incOff := w.openAuto(t, withPolicy), w.openAuto(t, without)
	if r := ladder("DOWN, policy, incident open", w.userSMS(t, withPolicy, user, pdNumber), true); r.IncidentID != incOn.ID {
		t.Fatalf("incident %q; want %s", r.IncidentID, incOn.ID)
	}
	ladder("DOWN, no policy, incident open", w.userSMS(t, without, user, pdNumber), false)

	// A service: before its incident, the service's policy while it owns paging; with its incident,
	// the snapshot AND the service's policy AND owns_paging.
	svc, err := w.st.CreateService(w.ctx, domain.Service{ProjectID: w.project, Slug: "checkout", Name: "checkout"})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE services SET owns_paging = true, escalation_policy_id = $2 WHERE id = $1`, svc.ID, policy.ID)
	health := func(incidentID string) domain.PhoneReserveInput {
		in := w.userSMS(t, "", user, pdNumber)
		in.AlertKind, in.MonitorID, in.MonitorSeq, in.ServiceID, in.IncidentID =
			domain.PhoneAlertServiceHealth, "", 0, svc.ID, incidentID
		return in
	}
	ladder("service, policy + owns paging, no incident", health(""), true)
	var svcInc string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO incidents (project_id, title, status, impact, source, service_id)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'auto', $2) RETURNING id::text`, w.project, svc.ID).
		Scan(&svcInc); err != nil {
		t.Fatal(err)
	}
	ladder("service incident without a snapshot", health(svcInc), false)
	exec(`INSERT INTO incident_escalation_snapshots (incident_id, project_id, policy_id, policy_name, repeat_last, steps)
		VALUES ($1, $2, $3, 'ladder', false, '[]'::jsonb)`, svcInc, w.project, policy.ID)
	ladder("service incident, snapshot + policy + owns paging", health(svcInc), true)
	exec(`UPDATE services SET owns_paging = false WHERE id = $1`, svc.ID)
	ladder("service incident, no longer owns paging", health(svcInc), false)
	ladder("service, no incident, no longer owns paging", health(""), false)
	exec(`UPDATE services SET owns_paging = true, escalation_policy_id = NULL WHERE id = $1`, svc.ID)
	ladder("service incident, policy detached", health(svcInc), false)
	ladder("service, no incident, policy detached", health(""), false)

	// An escalation step: per its incident.
	step := func(incidentID, monitorID string) domain.PhoneReserveInput {
		in := w.userSMS(t, monitorID, user, pdNumber)
		in.AlertKind, in.IncidentID, in.EscalationStep = domain.PhoneAlertEscalationStep, incidentID, 1
		return in
	}
	ladder("step of a monitor incident with a policy", step(incOn.ID, withPolicy), true)
	ladder("step of a monitor incident without one", step(incOff.ID, without), false)
	ladder("step of a detached service incident", step(svcInc, ""), false)
}

// P9, R5: with inbound not active — never saved, telephony off, no public URL, a provider without
// inbound, no route key — a user-bound SMS monitor DOWN gets no code and no callback URL.
func TestNoCodeForAProjectWithoutInbound(t *testing.T) {
	w := newAcWorld(t)
	mon := w.monitor(t, "no-inbound")
	user := w.uuid(t)
	for _, state := range []string{acNeverSaved, acDisabled, acNoURL, acGeneric, acActiveNoKey} {
		w.inbound(t, state)
		r := w.reserve(t, w.userSMS(t, mon, user, pdNumber))
		code, open := w.ackOf(t, r.ID)
		if r.Status != domain.PhoneReservationProceed || r.AckCode != "" || code != "" || open {
			t.Errorf("%s: %+v, row code %q open=%v; want Proceed with no code", state, r, code, open)
		}
		if r.Inbound.Active || r.Inbound.StatusURL(r.ID) != "" || r.Inbound.GatherURL(r.ID) != "" {
			t.Errorf("%s: inbound %+v; want inactive", state, r.Inbound)
		}
	}
	// And back on, the same delivery shape carries a code: the states above were the only obstacle.
	w.inbound(t, acActive)
	if r := w.reserve(t, w.userSMS(t, mon, user, pdNumber)); !domain.ValidPhoneAckCode(r.AckCode) {
		t.Fatalf("inbound active again: code %q", r.AckCode)
	}
}
