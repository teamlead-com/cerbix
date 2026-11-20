package store

import (
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// §5.2 revision 12 — a reply names the subject exactly as the alert SMS named it: the name the coded
// SMS carried is recorded with the provider's answer, cleared by a re-arm (a new attempt renders
// again), and read back by both inbound lookups. A row that recorded none answers the current name,
// for the caller to render as the instance renders it now. DB-gated.

// subjectAsSent is the row's recorded name, "" when NULL.
func (w inWorld) subjectAsSent(t *testing.T, id string) (string, bool) {
	t.Helper()
	var name *string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT sms_subject_name FROM phone_deliveries WHERE id = $1`, id).Scan(&name); err != nil {
		t.Fatalf("subject of %s: %v", id, err)
	}
	if name == nil {
		return "", false
	}
	return *name, true
}

// subjectRead is what both lookups answer for the row id: the name and whether it is the one sent.
func (w inWorld) subjectRead(t *testing.T, sender domain.PhoneSender, id string) (open domain.PhoneOpenCode, target domain.PhoneActionTarget) {
	t.Helper()
	for _, c := range w.open(t, sender) {
		if c.DeliveryID == id {
			open = c
		}
	}
	if open.DeliveryID == "" {
		t.Fatalf("row %s is not among the open codes", id)
	}
	target, err := w.st.PhoneActionTarget(w.ctx, id)
	if err != nil {
		t.Fatalf("action target: %v", err)
	}
	return open, target
}

func (w inWorld) expectSubject(t *testing.T, what string, sender domain.PhoneSender, id, name string, asSent, isService bool) {
	t.Helper()
	c, tg := w.subjectRead(t, sender, id)
	if c.SubjectName != name || c.SubjectAsSent != asSent || c.IsService != isService {
		t.Errorf("%s: open code names %q (as sent %v, service %v); want %q (%v, %v)", what,
			c.SubjectName, c.SubjectAsSent, c.IsService, name, asSent, isService)
	}
	if tg.SubjectName != name || tg.SubjectAsSent != asSent || tg.IsService != isService {
		t.Errorf("%s: action target names %q (as sent %v, service %v); want %q (%v, %v)", what,
			tg.SubjectName, tg.SubjectAsSent, tg.IsService, name, asSent, isService)
	}
}

func TestPhoneDeliveryRecordsTheSubjectAsSent(t *testing.T) {
	w := newInWorld(t)
	mon := w.monitor(t, "payments-api-eu-central-1-primary-card-authorisation-gateway")
	ada := w.person(t, "ada@example.com", pdNumber)
	sender := w.sender(t, pdNumber)

	// Reserved, not yet finished: nothing recorded — the current name, for the caller to render.
	in := w.userSMS(t, mon, ada, pdNumber)
	r := w.reserve(t, in)
	if _, ok := w.subjectAsSent(t, r.ID); ok {
		t.Fatal("a reserved row records a name before its SMS is rendered")
	}
	w.expectSubject(t, "before the finish", sender, r.ID, "payments-api-eu-central-1-primary-card-authorisation-gateway", false, false)

	// The provider could not be reached: the attempt's text is recorded with its answer...
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable,
		Subject: "payments-api-eu-c..."}); err != nil {
		t.Fatal(err)
	}
	if got, ok := w.subjectAsSent(t, r.ID); !ok || got != "payments-api-eu-c..." {
		t.Fatalf("after an unreachable attempt: %q (%v)", got, ok)
	}
	// ...and the re-arm starts a new attempt, which renders again: the earlier name goes.
	again := w.reserve(t, in)
	if again.ID != r.ID || again.Status != domain.PhoneReservationProceed {
		t.Fatalf("re-arm: %+v", again)
	}
	if got, ok := w.subjectAsSent(t, r.ID); ok {
		t.Fatalf("the re-arm kept the earlier attempt's name %q", got)
	}
	// The re-armed attempt's finish writes its own.
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201,
		Ref: "msgref-1", Segments: 1, Subject: "payments-..."}); err != nil {
		t.Fatal(err)
	}
	w.expectSubject(t, "sent shortened", sender, r.ID, "payments-...", true, false)

	// The name as sent outlives a rename and the subject itself: the person still holds that SMS.
	w.exec(t, `UPDATE monitors SET name = 'renamed' WHERE id = $1`, mon)
	w.expectSubject(t, "after a rename", sender, r.ID, "payments-...", true, false)

	// A finish that names nothing (a row without a code in its text) records nothing: the fallback.
	other := w.sms(t, mon, ada, pdNumber)
	if err := w.st.FinishPhoneDelivery(w.ctx, other.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		t.Fatal(err)
	}
	w.expectSubject(t, "nothing recorded", sender, other.ID, "renamed", false, false)

	// A name longer than any SMS can carry cannot be the name an SMS carried: not recorded, and the
	// finish — the provider's answer — is never lost to it.
	long := w.sms(t, mon, ada, pdNumber)
	if err := w.st.FinishPhoneDelivery(w.ctx, long.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201,
		Subject: strings.Repeat("x", domain.PhoneSMSSubjectMaxRunes+1)}); err != nil {
		t.Fatalf("a finish with an over-long name: %v", err)
	}
	if got, ok := w.subjectAsSent(t, long.ID); ok {
		t.Fatalf("an over-long name was recorded (%d characters)", len(got))
	}
	if row := w.row(t, long.ID); row.reason != domain.PhoneReasonSent {
		t.Fatalf("the over-long name's row: reason %q", row.reason)
	}

	// A unicode instance's name is recorded as written; a service's without its "service " prefix.
	svc := w.service(t, "checkout")
	svcIn := w.userSMS(t, "", ada, pdNumber)
	svcIn.AlertKind, svcIn.ServiceID, svcIn.ServiceState = domain.PhoneAlertServiceHealth, svc, "down"
	service := w.reserve(t, svcIn)
	w.expectSubject(t, "a service, nothing recorded", sender, service.ID, "checkout", false, true)
	if err := w.st.FinishPhoneDelivery(w.ctx, service.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201,
		Subject: "Платёжный шлюз"}); err != nil {
		t.Fatal(err)
	}
	w.expectSubject(t, "a service, as sent", sender, service.ID, "Платёжный шлюз", true, true)
}
