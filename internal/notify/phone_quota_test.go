package notify

import (
	"context"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §6.1, §9, L11 — the delivery side of the quotas: the reservation is handed the segments the
// SMS will be sent in, without and with its code; a delivery a quota refused places no call, is counted
// under its reason and as `exceeded` of the scope that refused, and does not fail the event; a voice
// retry closed by a quota is counted the same way.

func TestDeliverPhoneHandsTheReservationItsSegments(t *testing.T) {
	user := domain.PhoneTarget{ChannelID: "c1", ProjectID: "p1", Kind: domain.ChannelSMS,
		Recipient: domain.PhoneRecipientUser, UserID: "u1", Number: numA}
	number := smsTarget("c2", numB)
	st := newPhoneStore(user, number)
	p := telephony.NewFakeProvider()
	if _, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent); err != nil {
		t.Fatal(err)
	}
	plain, err := telephony.RenderSMS(stepAlert, telephony.EncodingTransliterate, 2)
	if err != nil {
		t.Fatal(err)
	}
	probe := stepAlert
	probe.AckCode, probe.AckSnooze = phoneAckCodePlaceholder, true
	coded, err := telephony.RenderSMS(probe, telephony.EncodingTransliterate, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.reserved) != 2 {
		t.Fatalf("reserved %d", len(st.reserved))
	}
	for _, in := range st.reserved {
		want := 0
		if in.AckEligible {
			want = coded.Segments
		}
		if in.Segments != plain.Segments || in.SegmentsWithCode != want {
			t.Fatalf("%s: segments %d / %d; want %d / %d", in.ChannelID, in.Segments, in.SegmentsWithCode, plain.Segments, want)
		}
	}
}

func TestDeliverPhoneQuotaRefusalPlacesNothingAndIsCounted(t *testing.T) {
	st := newPhoneStore(smsTarget("c1", numA), voiceTarget("v1", "u1", numB))
	st.reserveStatus["c1"] = domain.PhoneReservationQuotaExceeded
	st.quotaScope["c1"] = domain.PhoneQuotaScopeInstance
	st.reserveStatus["v1"] = domain.PhoneReservationQuotaExceeded
	st.quotaScope["v1"] = domain.PhoneQuotaScopeProject
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	res, err := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1", "v1"}, stepAlert, stepEvent)
	if err != nil || res.Delivered != 0 || res.Resolved != 2 {
		t.Fatalf("DeliverPhone = %+v, %v; want two resolved, none delivered, no error", res, err)
	}
	if len(p.Calls()) != 0 {
		t.Fatalf("a refused delivery reached the provider: %d requests", len(p.Calls()))
	}
	if m.quota["instance|sms|exceeded"] != 1 || m.quota["project|voice|exceeded"] != 1 ||
		m.deliveries["sms|fake|quota_exceeded"] != 1 || m.deliveries["voice|fake|quota_exceeded"] != 1 {
		t.Fatalf("quota %v deliveries %v", m.quota, m.deliveries)
	}
}

func TestRetryDuePhoneCallsCountsTheQuota(t *testing.T) {
	st := newPhoneStore(voiceTarget("v1", "u1", numA))
	st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}}
	st.claims["p1"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1",
		Reason: domain.PhoneReasonQuotaExceeded, Notes: []string{domain.PhoneNoteQuotaInstance}}
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	n, err := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger()).RetryDuePhoneCalls(context.Background())
	if err != nil || n != 1 || len(p.Calls()) != 0 {
		t.Fatalf("RetryDuePhoneCalls = %d, %v, calls %d", n, err, len(p.Calls()))
	}
	if m.quota["instance|voice|exceeded"] != 1 || m.deliveries["voice|twilio|quota_exceeded"] != 1 {
		t.Fatalf("quota %v deliveries %v; want the quota refusal counted", m.quota, m.deliveries)
	}
}
