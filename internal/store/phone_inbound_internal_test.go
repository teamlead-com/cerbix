package store

import (
	"errors"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// FR-041b §5.2, P11, P21, D32, R33 — the inbound lookups: who sent a reply (the user whose CURRENT
// verified number it is), the codes open for that person on that number, and what a reply acts on,
// resolved when the reply arrives. DB-gated.

const inThird = "+14155550123"

type inWorld struct {
	acWorld
}

func newInWorld(t *testing.T) inWorld {
	t.Helper()
	return inWorld{newAcWorld(t)}
}

// person is a project member whose verified number is number.
func (w inWorld) person(t *testing.T, email, number string) string {
	t.Helper()
	uid := w.member(t, email, domain.RoleEditor)
	w.verifiedPhone(t, uid, number)
	return uid
}

// sms reserves a user-bound SMS monitor DOWN of a fresh event for userID at number and returns it.
func (w inWorld) sms(t *testing.T, monitorID, userID, number string) domain.PhoneReservation {
	t.Helper()
	r := w.reserve(t, w.userSMS(t, monitorID, userID, number))
	if r.Status != domain.PhoneReservationProceed || r.AckCode == "" {
		t.Fatalf("sms reservation: %+v", r)
	}
	return r
}

func (w inWorld) sender(t *testing.T, number string) domain.PhoneSender {
	t.Helper()
	s, ok, err := w.st.VerifiedPhoneSender(w.ctx, number)
	if err != nil || !ok {
		t.Fatalf("sender of the number: ok=%v err=%v", ok, err)
	}
	return s
}

func (w inWorld) open(t *testing.T, s domain.PhoneSender) []domain.PhoneOpenCode {
	t.Helper()
	codes, err := w.st.OpenPhoneAckCodes(w.ctx, s)
	if err != nil {
		t.Fatalf("open codes: %v", err)
	}
	return codes
}

func (w inWorld) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.st.pool.Exec(w.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

// changeNumber gives userID a new verified number.
func (w inWorld) changeNumber(t *testing.T, userID, number string) {
	t.Helper()
	w.verifiedPhone(t, userID, number)
}

// manual is a manual incident of the world's project about monitorID.
func (w inWorld) manual(t *testing.T, monitorID string) domain.Incident {
	t.Helper()
	return openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, MonitorID: monitorID,
		Title: "manual", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
}

func (w inWorld) service(t *testing.T, slug string) string {
	t.Helper()
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO services (project_id, slug, name)
		VALUES ($1, $2, 'Service ' || $2) RETURNING id::text`, w.project, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// §5.2, P11: the sender is the user whose VERIFIED number hashes to the reported number under any
// configured key; an unknown, an unverified or an invalid number is nobody.
func TestVerifiedPhoneSender(t *testing.T) {
	w := newInWorld(t)
	ada := w.person(t, "ada@example.com", pdNumber)
	w.exec(t, `UPDATE user_phones SET language = 'de' WHERE user_id = $1`, ada)

	s := w.sender(t, pdNumber)
	hash := w.row(t, w.sms(t, w.monitor(t, "snd"), ada, pdNumber).ID).numberHash
	if s.UserID != ada || s.Language != "de" || len(s.Hashes) != 1 || s.Hashes[0] != hash {
		t.Fatalf("sender: %+v; want ada, de and the number's one hash", s)
	}

	for _, n := range []string{pdOther, "not a number", ""} {
		if got, ok, err := w.st.VerifiedPhoneSender(w.ctx, n); err != nil || ok || got.UserID != "" {
			t.Fatalf("number %q: %+v ok=%v err=%v; want nobody", n, got, ok, err)
		}
	}

	// A number set but not verified is nobody's yet.
	bob := w.member(t, "bob@example.com", domain.RoleEditor)
	mustSetPhone(t, w.st, w.ctx, bob, pdOther)
	if _, ok, err := w.st.VerifiedPhoneSender(w.ctx, pdOther); err != nil || ok {
		t.Fatalf("unverified number: ok=%v err=%v", ok, err)
	}

	// A rotation: the stored hash is under the old key, which is still configured — the sender is
	// still found, and every key's hash is reported, the new primary first.
	oldKey := randKey(t)
	before, err := secret.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(before)
	cyd := w.person(t, "cyd@example.com", inThird)
	rotated, err := secret.New(randKey(t), oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(rotated)
	s = w.sender(t, inThird)
	want, err := rotated.KeyedHashes(phoneNumberHashLabel, []byte(inThird))
	if err != nil {
		t.Fatal(err)
	}
	if s.UserID != cyd || len(s.Hashes) != 2 || s.Hashes[0] != want[0] || s.Hashes[1] != want[1] {
		t.Fatalf("sender across a rotation: %+v", s)
	}
}

// P11 (Review Focus 5): a code issued to a number while it belonged to someone else is not open for
// its present holder — and not for its previous holder either, from their new number.
func TestOpenCodesOfAPreviousHolderAreNotOffered(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "holder")
	ada := w.person(t, "ada@example.com", pdNumber)
	r := w.sms(t, mon, ada, pdNumber)
	if codes := w.open(t, w.sender(t, pdNumber)); len(codes) != 1 || codes[0].DeliveryID != r.ID {
		t.Fatalf("the holder's own code: %+v", codes)
	}

	// Ada moves to another number; Bob takes hers.
	w.changeNumber(t, ada, pdOther)
	bob := w.person(t, "bob@example.com", pdNumber)
	s := w.sender(t, pdNumber)
	if s.UserID != bob {
		t.Fatalf("the number's present holder: %s; want bob", s.UserID)
	}
	if codes := w.open(t, s); len(codes) != 0 {
		t.Fatalf("the present holder is offered %d code(s) issued to the previous one", len(codes))
	}
	if codes := w.open(t, w.sender(t, pdOther)); len(codes) != 0 {
		t.Fatalf("the previous holder is offered %d code(s) of a number no longer theirs", len(codes))
	}
	// A sender that names the right person but none of the row's hashes is offered nothing either.
	if codes := w.open(t, domain.PhoneSender{UserID: ada, Hashes: []string{"some-other-hash"}}); len(codes) != 0 {
		t.Fatalf("wrong hashes: %d code(s)", len(codes))
	}
}

// §5.2, R16: open codes are the sender's, on the sender's number, open, younger than 24 h, newest
// first, every one of them; a call never carries one. A subject is named as the alert SMS named it.
func TestOpenPhoneAckCodesFilters(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "payments-api")
	ada := w.person(t, "ada@example.com", pdNumber)
	bob := w.person(t, "bob@example.com", pdOther)
	svc := w.service(t, "checkout")
	inc := w.manual(t, mon)

	oldest := w.sms(t, mon, ada, pdNumber)
	svcIn := w.userSMS(t, "", ada, pdNumber)
	svcIn.AlertKind, svcIn.ServiceID, svcIn.ServiceState = domain.PhoneAlertServiceHealth, svc, "down"
	service := w.reserve(t, svcIn)
	stepIn := w.userSMS(t, mon, ada, pdNumber)
	stepIn.AlertKind, stepIn.IncidentID, stepIn.EscalationStep = domain.PhoneAlertEscalationStep, inc.ID, 2
	step := w.reserve(t, stepIn)
	newest := w.sms(t, mon, ada, pdNumber)

	closed := w.sms(t, mon, ada, pdNumber)
	w.exec(t, `UPDATE phone_deliveries SET ack_open = false WHERE id = $1`, closed.ID)
	stale := w.sms(t, mon, ada, pdNumber)
	w.exec(t, `UPDATE phone_deliveries SET created_at = now() - interval '25 hours' WHERE id = $1`, stale.ID)
	otherNumber := w.sms(t, mon, ada, pdOther) // Ada's row, Bob's number
	otherUser := w.sms(t, mon, bob, pdNumber)  // Bob's row, Ada's number
	callIn := w.userSMS(t, mon, ada, pdNumber)
	callIn.Kind = domain.ChannelVoice
	call := w.reserve(t, callIn)

	// Distinct creation times, oldest first in the order reserved.
	order := []domain.PhoneReservation{oldest, service, step, newest}
	for i, r := range order {
		w.exec(t, `UPDATE phone_deliveries SET created_at = now() - make_interval(mins => $2) WHERE id = $1`,
			r.ID, 40-10*i)
	}

	codes := w.open(t, w.sender(t, pdNumber))
	if len(codes) != 4 {
		t.Fatalf("open codes: %d; want 4 (closed, 25 h, other number, other user and the call excluded): %+v", len(codes), codes)
	}
	for i, want := range []domain.PhoneReservation{newest, step, service, oldest} {
		if codes[i].DeliveryID != want.ID || codes[i].Code != want.AckCode {
			t.Fatalf("code %d: delivery %s; want %s (newest first)", i, codes[i].DeliveryID, want.ID)
		}
	}
	for _, c := range codes {
		if c.ProjectID != w.project || c.CreatedAt.IsZero() {
			t.Fatalf("code facts: %+v", c)
		}
		for _, excluded := range []string{closed.ID, stale.ID, otherNumber.ID, otherUser.ID, call.ID} {
			if c.DeliveryID == excluded {
				t.Fatalf("an excluded row is offered: %s", excluded)
			}
		}
	}
	if m := codes[3]; m.AlertKind != domain.PhoneAlertMonitorDown || m.MonitorID != mon || m.SubjectName != "payments-api" ||
		m.IsService || m.ServiceID != "" || m.IncidentID != "" {
		t.Fatalf("a monitor's code: %+v", m)
	}
	if s := codes[2]; s.AlertKind != domain.PhoneAlertServiceHealth || s.ServiceID != svc || s.SubjectName != "checkout" || !s.IsService {
		t.Fatalf("a service's code: %+v", s)
	}
	if s := codes[1]; s.AlertKind != domain.PhoneAlertEscalationStep || s.IncidentID != inc.ID || s.SubjectName != "payments-api" || s.IsService {
		t.Fatalf("a step's code: %+v", s)
	}

	// Review (Task 3): during a rolling key change two open rows can hold one code for one number, one
	// under each key's hash. The lookup answers both, deterministically, newest first — never an error.
	twin := w.sms(t, mon, ada, pdNumber)
	w.exec(t, `UPDATE phone_deliveries SET ack_code = $2, number_hash = 'old-key-hash-of-the-number',
		       created_at = now() - interval '1 minute' WHERE id = $1`, twin.ID, newest.AckCode)
	s := w.sender(t, pdNumber)
	s.Hashes = append(s.Hashes, "old-key-hash-of-the-number")
	codes = w.open(t, s)
	if len(codes) != 5 || codes[0].DeliveryID != twin.ID || codes[1].DeliveryID != newest.ID || codes[0].Code != codes[1].Code {
		t.Fatalf("two open rows of one code: %+v", codes)
	}
}

// P21, D32, R33: what a reply acts on is resolved when it arrives. A monitor's row: its open
// auto-incident then — none before the opener, the incident after; a step's row: its incident; a
// service's row: the service's open auto-incident. NumberCurrent follows the person's verified number
// under any key; KeysOffered only for a user-bound call of an actionable kind.
func TestPhoneActionTargetResolvesTheIncidentAtReplyTime(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "payments-api")
	w.setSeq(t, mon, 3)
	ada := w.person(t, "ada@example.com", pdNumber)
	w.exec(t, `UPDATE user_phones SET language = 'tr' WHERE user_id = $1`, ada)
	target := func(id string) domain.PhoneActionTarget {
		t.Helper()
		got, err := w.st.PhoneActionTarget(w.ctx, id)
		if err != nil {
			t.Fatalf("target of %s: %v", id, err)
		}
		return got
	}

	in := w.userSMS(t, mon, ada, pdNumber)
	in.MonitorSeq = 3
	down := w.reserve(t, in)
	got := target(down.ID)
	if got.IncidentID != "" || got.IncidentRef != "" {
		t.Fatalf("before the opener: incident %q ref %q; want none", got.IncidentID, got.IncidentRef)
	}
	if got.DeliveryID != down.ID || got.ProjectID != w.project || got.OrgID != w.org || got.UserID != ada ||
		got.ChannelKind != string(domain.ChannelSMS) || got.AlertKind != domain.PhoneAlertMonitorDown ||
		got.SubjectName != "payments-api" || got.IsService || !got.UserBound || !got.NumberCurrent ||
		got.KeysOffered || got.Language != "tr" {
		t.Fatalf("a user-bound SMS's target: %+v", got)
	}
	inc := w.openAuto(t, mon)
	ref, err := w.st.IncidentRef(w.ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := target(down.ID); got.IncidentID != inc.ID || got.IncidentRef != ref {
		t.Fatalf("after the opener: %q %q; want %s %s", got.IncidentID, got.IncidentRef, inc.ID, ref)
	}
	// A row never attached (an earlier outage's seq) resolves to the open auto-incident all the same.
	early := w.userSMS(t, mon, ada, pdNumber)
	early.MonitorSeq = 2
	w.exec(t, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, inc.ID)
	earlyRow := w.reserve(t, early) // no open incident now: the row has none
	inc2 := w.openAuto(t, mon)
	if got := target(earlyRow.ID); got.IncidentID != inc2.ID {
		t.Fatalf("an unattached DOWN row: incident %q; want the open one %s", got.IncidentID, inc2.ID)
	}

	// A step's row points at its own incident — even one the subject has moved on from.
	man := w.manual(t, mon)
	stepIn := w.userSMS(t, mon, ada, pdNumber)
	stepIn.AlertKind, stepIn.IncidentID, stepIn.EscalationStep = domain.PhoneAlertEscalationStep, man.ID, 1
	step := w.reserve(t, stepIn)
	if got := target(step.ID); got.IncidentID != man.ID || got.SubjectName != "payments-api" {
		t.Fatalf("a step's row: %+v; want incident %s", got, man.ID)
	}
	// A step whose incident was deleted: the subject's open auto-incident (R33).
	w.exec(t, `DELETE FROM incidents WHERE id = $1`, man.ID)
	if got := target(step.ID); got.IncidentID != inc2.ID {
		t.Fatalf("a step whose incident is gone: %q; want the subject's open auto-incident %s", got.IncidentID, inc2.ID)
	}

	// A service's row: the service's open auto-incident, named by its slug.
	svc := w.service(t, "checkout")
	svcIn := w.userSMS(t, "", ada, pdNumber)
	svcIn.AlertKind, svcIn.ServiceID, svcIn.ServiceState = domain.PhoneAlertServiceHealth, svc, "down"
	svcRow := w.reserve(t, svcIn)
	if got := target(svcRow.ID); got.IncidentID != "" || !got.IsService || got.SubjectName != "checkout" {
		t.Fatalf("a service row before its incident: %+v", got)
	}
	sinc := openServiceFixture(t, w.st, w.ctx, w.project, svc, "checkout is down", domain.ImpactMajor)
	if got := target(svcRow.ID); got.IncidentID != sinc.ID {
		t.Fatalf("a service row: incident %q; want %s", got.IncidentID, sinc.ID)
	}

	// Calls: a user-bound call of an actionable kind offered keys; a number channel's call, a
	// recovery's and an SMS did not.
	callIn := w.userSMS(t, mon, ada, pdNumber)
	callIn.Kind = domain.ChannelVoice
	call := w.reserve(t, callIn)
	if got := target(call.ID); !got.KeysOffered || got.ChannelKind != string(domain.ChannelVoice) || !got.UserBound {
		t.Fatalf("a user-bound call: %+v", got)
	}
	numberCall := callIn
	numberCall.OutboxEventID, numberCall.UserID = w.uuid(t), ""
	nc := w.reserve(t, numberCall)
	if got := target(nc.ID); got.KeysOffered || got.UserBound || got.NumberCurrent || got.UserID != "" {
		t.Fatalf("a number channel's call: %+v", got)
	}
	recIn := callIn
	recIn.OutboxEventID, recIn.AlertKind = w.uuid(t), domain.PhoneAlertMonitorRecovered
	rec := w.reserve(t, recIn)
	if got := target(rec.ID); got.KeysOffered || got.IncidentID != "" {
		t.Fatalf("a recovery's call: %+v", got)
	}

	// A rotation: rows hashed under the new primary, the person's number stored under the old key —
	// still current under any key.
	oldKey := randKey(t)
	before, err := secret.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(before)
	cyd := w.person(t, "cyd@example.com", inThird)
	rotated, err := secret.New(randKey(t), oldKey)
	if err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(rotated)
	rot := w.sms(t, mon, cyd, inThird)
	if got := target(rot.ID); !got.NumberCurrent {
		t.Fatal("a row under the new key, the number stored under the old: NumberCurrent false; want true")
	}

	// The person changes number: the old row's number is no longer theirs (P11).
	w.changeNumber(t, cyd, pdOther)
	if got := target(rot.ID); got.NumberCurrent {
		t.Fatal("after the person changed number: NumberCurrent true")
	}

	for _, id := range []string{w.uuid(t), "not-a-uuid", ""} {
		if _, err := w.st.PhoneActionTarget(w.ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("id %q: %v; want ErrNotFound", id, err)
		}
	}
}

// R41, §5.2: an outage's code is closed with its incident, so the next outage of the same monitor to
// the same person holds exactly one open code.
func TestNextOutageHasOneOpenCode(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "payments-api")
	ada := w.person(t, "ada@example.com", pdNumber)
	w.setSeq(t, mon, 1)
	first := w.sms(t, mon, ada, pdNumber) // before the incident opens (P21)
	inc := w.openAuto(t, mon)
	if got := w.row(t, first.ID).incidentID; got != inc.ID {
		t.Fatalf("first outage's row attached to %q; want %s", got, inc.ID)
	}
	if _, err := w.st.AddIncidentUpdateBySystem(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
		t.Fatal(err)
	}
	w.setSeq(t, mon, 2)
	in := w.userSMS(t, mon, ada, pdNumber)
	in.MonitorSeq = 2
	second := w.reserve(t, in)
	codes := w.open(t, w.sender(t, pdNumber))
	if len(codes) != 1 || codes[0].DeliveryID != second.ID {
		t.Fatalf("open codes after the next outage: %+v; want exactly the second outage's", codes)
	}
	if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM phone_deliveries WHERE ack_open`); n != 1 {
		t.Fatalf("%d open codes in the table; want 1", n)
	}
}

// §5.2, §5.3 (revision 12), R33: each open code says which incident a reply about it would act on
// NOW and whether that incident is still open — by the very rule PhoneActionTarget resolves, so a
// bare ACK that acts because every code points at one incident cannot disagree with the act itself.
// A monitor's row: its open auto-incident (none before the opener, none once resolved); a step's
// row: its own incident while it exists, resolved or not; a service's row: the service's open
// auto-incident.
func TestOpenPhoneAckCodesNameTheIncidentTheyActOn(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "payments-api")
	quiet := w.monitor(t, "quiet-api")
	ada := w.person(t, "ada@example.com", pdNumber)
	svc := w.service(t, "checkout")
	inc := w.openAuto(t, mon)
	man := w.manual(t, mon)
	settled := w.manual(t, mon)
	gone := w.manual(t, quiet)

	down := w.sms(t, mon, ada, pdNumber)
	quietDown := w.sms(t, quiet, ada, pdNumber)
	step := func(monitorID, incidentID string) domain.PhoneReservation {
		in := w.userSMS(t, monitorID, ada, pdNumber)
		in.AlertKind, in.IncidentID, in.EscalationStep = domain.PhoneAlertEscalationStep, incidentID, 1
		return w.reserve(t, in)
	}
	manStep := step(mon, man.ID)
	settledStep := step(mon, settled.ID)
	goneStep := step(quiet, gone.ID)
	svcIn := w.userSMS(t, "", ada, pdNumber)
	svcIn.AlertKind, svcIn.ServiceID, svcIn.ServiceState = domain.PhoneAlertServiceHealth, svc, "down"
	svcBefore := w.reserve(t, svcIn)
	w.exec(t, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, settled.ID)
	w.exec(t, `DELETE FROM incidents WHERE id = $1`, gone.ID)

	type want struct {
		incident string
		open     bool
	}
	check := func(label string, wants map[string]want) {
		t.Helper()
		codes := w.open(t, w.sender(t, pdNumber))
		if len(codes) != len(wants) {
			t.Fatalf("%s: %d open codes; want %d", label, len(codes), len(wants))
		}
		for _, c := range codes {
			wt, ok := wants[c.DeliveryID]
			if !ok {
				t.Fatalf("%s: unexpected code row %s", label, c.DeliveryID)
			}
			if c.ActsOnIncidentID != wt.incident || c.ActsOnIncidentOpen != wt.open {
				t.Errorf("%s: row %s acts on %q (open %v); want %q (open %v)", label, c.DeliveryID,
					c.ActsOnIncidentID, c.ActsOnIncidentOpen, wt.incident, wt.open)
			}
			target, err := w.st.PhoneActionTarget(w.ctx, c.DeliveryID)
			if err != nil {
				t.Fatal(err)
			}
			if target.IncidentID != c.ActsOnIncidentID {
				t.Errorf("%s: row %s: the code says %q, the act would take %q", label, c.DeliveryID,
					c.ActsOnIncidentID, target.IncidentID)
			}
		}
	}
	check("before the service's incident", map[string]want{
		down.ID:        {inc.ID, true},
		quietDown.ID:   {"", false},
		manStep.ID:     {man.ID, true},
		settledStep.ID: {settled.ID, false},
		goneStep.ID:    {"", false}, // its incident is gone: the subject's, and quiet-api has none
		svcBefore.ID:   {"", false},
	})

	sinc := openServiceFixture(t, w.st, w.ctx, w.project, svc, "checkout is down", domain.ImpactMajor)
	quietInc := w.openAuto(t, quiet)
	w.exec(t, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, inc.ID)
	check("after", map[string]want{
		down.ID:        {"", false}, // its auto-incident resolved and no other is open
		quietDown.ID:   {quietInc.ID, true},
		manStep.ID:     {man.ID, true},
		settledStep.ID: {settled.ID, false},
		goneStep.ID:    {quietInc.ID, true},
		svcBefore.ID:   {sinc.ID, true},
	})
}
