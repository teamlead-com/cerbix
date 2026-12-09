package api_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// TestInboundStoreConflicts (iter-0232 round 7, the owner's rule for every route): a provider's
// callback answered in its terms — TwiML — meets a deadlock victim (40P01) or a reference deleted
// meanwhile (23503, not the acting person's) while it acts. It is answered as every route answers
// them, in the provider's form: 503 `<Response/>` with Retry-After: 1 and one WARN api_deadlock, or 409
// `<Response/>` with one WARN api_reference_gone naming the constraint — never 500 and the ERROR
// telephony_inbound_failed, which stays for a real failure. The database's text reaches neither the
// answer nor the line.
func TestInboundStoreConflicts(t *testing.T) {
	const secret = "inbound-secret-text-3b7a"
	for _, tc := range []struct {
		name   string
		err    error
		status int
		retry  string
		line   string
	}{
		{"deadlock", fmt.Errorf("store: acknowledge: %w", &pgconn.PgError{Code: "40P01", Message: secret}),
			http.StatusServiceUnavailable, "1", "level=WARN msg=api_deadlock op=phone_act\n"},
		{"reference gone", fmt.Errorf("store: acknowledge: %w", &pgconn.PgError{Code: "23503", ConstraintName: "incident_updates_incident_id_fkey", Message: secret}),
			http.StatusConflict, "", "level=WARN msg=api_reference_gone op=phone_act constraint=incident_updates_incident_id_fkey\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInRig(t)
			r.person()
			r.openCode("d1", "482193", "payments-api", false, time.Minute)
			r.fs.inbound().targets["c1"] = domain.PhoneActionTarget{DeliveryID: "c1", ProjectID: "p1", OrgID: "o1", UserID: "u1",
				ChannelKind: string(domain.ChannelVoice), AlertKind: domain.PhoneAlertMonitorDown, SubjectName: "payments-api",
				IncidentID: "inc-c1", UserBound: true, NumberCurrent: true, KeysOffered: true}
			r.fs.inbound().actErr = tc.err
			for _, q := range []inReq{
				{form: sms(inNumber, "ACK 482193")},
				{route: "/voice/gather?d=c1", form: url.Values{"Digits": {"1"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}},
			} {
				r.logs.Reset()
				rec := r.do(q)
				body := strings.TrimSpace(rec.Body.String())
				if rec.Code != tc.status || body != "<Response/>" || rec.Header().Get("Retry-After") != tc.retry {
					t.Errorf("%s = %d %s Retry-After %q, want %d <Response/> Retry-After %q", q.route, rec.Code, body,
						rec.Header().Get("Retry-After"), tc.status, tc.retry)
				}
				logs := r.logs.String()
				if strings.Count(logs, tc.line) != 1 || strings.Contains(logs, "level=ERROR") || strings.Contains(logs, secret) {
					t.Errorf("%s: the log does not hold %q once, without an ERROR or the database's text:\n%s", q.route, tc.line, logs)
				}
			}
		})
	}
}
