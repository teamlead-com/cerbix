package api_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// iter-0232 round 6, item 10: a person acknowledging or snoozing by phone is deleted while the act
// runs. The act's phone_actions row and its audit row name the person, and their foreign keys meet
// the person gone (23503) — what the store answers below. Nothing was written, and the person is no
// longer anyone who may act: the reply a person whose permission is gone hears, never a 500.
func TestAPhoneActionOfAPersonDeletedMeanwhileIsPermissionGone(t *testing.T) {
	for _, constraint := range []string{"phone_actions_user_id_fkey", "audit_logs_actor_user_id_fkey"} {
		r := newInRig(t)
		r.person()
		r.openCode("d1", "482193", "payments-api", false, time.Minute)
		r.fs.inbound().actErr = &pgconn.PgError{Code: "23503", ConstraintName: constraint}
		for text, want := range map[string]string{
			"ACK 482193":       "Not acknowledged: you may no longer acknowledge incident X7K2P9QM payments-api.",
			"SNOOZE 482193 30": "Not snoozed: you may no longer snooze incident X7K2P9QM payments-api.",
		} {
			if got := r.reply(text); got != want {
				t.Errorf("%s: %q = %q, want %q", constraint, text, got, want)
			}
			if r.m.last() != "sms/permission_gone" {
				t.Errorf("%s: %q metric = %q", constraint, text, r.m.last())
			}
		}
		r.fs.inbound().targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
			ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
			IncidentID: "inc-c1", UserBound: true, NumberCurrent: true, KeysOffered: true}
		for digits, want := range map[string]string{"1": telephony.VoiceAckPermissionGone, "2": telephony.VoiceSnoozePermissionGone} {
			rec := r.do(inReq{route: "/voice/gather?d=c1", form: url.Values{"Digits": {digits}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}})
			if got := rec.Body.String(); rec.Code != 200 || !strings.Contains(got, want) {
				t.Errorf("%s: key %s = %d %s, want 200 saying %q", constraint, digits, rec.Code, got, want)
			}
		}
	}
}
