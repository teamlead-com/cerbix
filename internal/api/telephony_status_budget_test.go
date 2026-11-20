package api_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// M7 (final review): in a storm, status callbacks must not spend the budget that a person's reply or
// keypress needs. `/status` has its own 600-a-minute budget per route key, beside the one `/sms` and
// `/voice/gather` share — and the other way round.
func TestStatusCallbacksHaveTheirOwnBudget(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	r.fs.inbound().targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
		ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
		IncidentID: "inc-c1", IncidentRef: "X7K2P9QM", UserBound: true, NumberCurrent: true, KeysOffered: true}
	for i := 0; i < 600; i++ {
		if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"sent"}}}); rec.Code != http.StatusOK {
			t.Fatalf("status %d: %d", i+1, rec.Code)
		}
	}
	if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"sent"}}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the 601st status of the minute = %d, want 429", rec.Code)
	}
	if got := smsReply(t, r.do(inReq{form: sms(inNumber, "ACK")})); got != "Acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("an ACK after a storm of callbacks = %q, want it acted on", got)
	}
	rec := r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Acknowledged.") {
		t.Errorf("a keypress after a storm of callbacks = %d %s, want it acted on", rec.Code, rec.Body.String())
	}

	// The replies' budget, spent, leaves the callbacks theirs.
	r = newInRig(t)
	r.person()
	for i := 0; i < 600; i++ {
		if rec := r.do(inReq{form: sms("+14155550199", "hi")}); rec.Code != http.StatusOK {
			t.Fatalf("reply %d: %d", i+1, rec.Code)
		}
	}
	if rec := r.do(inReq{form: sms("+14155550199", "hi")}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the 601st reply of the minute = %d, want 429", rec.Code)
	}
	if rec := r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a keypress shares the replies' budget: %d, want 429", rec.Code)
	}
	if rec := r.do(inReq{route: "/status?d=d1", form: url.Values{"MessageStatus": {"delivered"}}}); rec.Code != http.StatusOK {
		t.Errorf("a status after the replies' budget is spent = %d, want 200", rec.Code)
	}
}
