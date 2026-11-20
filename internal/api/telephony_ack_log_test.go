package api_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// M6 (final review): an acknowledgement by phone writes the same `incident_acknowledged` log event as
// the API's, with ids and `via` only — never a code or a number. An outcome that acknowledged nothing
// (already acknowledged, already resolved) writes none.
func TestPhoneAcknowledgementLogsTheEvent(t *testing.T) {
	r := newInRig(t)
	r.person()
	r.openCode("d1", "482193", "payments-api", false, time.Minute)
	if got := r.reply("ACK"); !strings.HasPrefix(got, "Acknowledged") {
		t.Fatalf("SMS ACK = %q", got)
	}
	in := r.fs.inbound()
	in.targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
		ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
		IncidentID: "inc-c1", IncidentRef: "X7K2P9QM", UserBound: true, NumberCurrent: true, KeysOffered: true}
	rec := r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}})
	if !strings.Contains(rec.Body.String(), "Acknowledged.") {
		t.Fatalf("keypress = %s", rec.Body.String())
	}
	// Already acknowledged: no event.
	in.ack["inc-c1"] = store.IncidentAckResult{Outcome: store.IncidentAckAlreadyAcknowledged}
	r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}, "CallSid": {"CA" + strings.Repeat("0e", 16)}}})

	var events []string
	for _, line := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(line, "msg=incident_acknowledged") {
			events = append(events, line)
		}
	}
	if len(events) != 2 {
		t.Fatalf("incident_acknowledged events = %d, want 2 (sms, voice):\n%s", len(events), r.logs.String())
	}
	for i, want := range [][]string{
		{"user_id=u1", "incident_id=inc-d1", "delivery_id=d1", "via=sms"},
		{"user_id=u1", "incident_id=inc-c1", "delivery_id=c1", "via=voice"},
	} {
		for _, kv := range want {
			if !strings.Contains(events[i], kv) {
				t.Errorf("event %d lacks %s: %s", i, kv, events[i])
			}
		}
		for _, bad := range []string{"482193", inNumber, strings.TrimPrefix(inNumber, "+")} {
			if strings.Contains(events[i], bad) {
				t.Errorf("event %d carries %q: %s", i, bad, events[i])
			}
		}
	}
}
