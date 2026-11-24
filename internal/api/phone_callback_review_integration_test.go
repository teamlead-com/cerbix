package api_test

// FR-041b revision 13 (§14, the external code review of the backend; §11 "Code review of the
// backend") on PostgreSQL, end to end: the provider's status callback through the TelephonyRouter,
// the leader's retry pass through the REAL dispatcher (its provider transport scripted, so a placed
// call is counted) and the REAL metrics registry, and the operator's two reads through the session
// API. Each test runs in a database of its own (newInDB). No fixture holds a secret-shaped string.

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// reviewRig is newInDB with the leader's dispatcher: provider calls counted, metrics and logs kept.
type reviewRig struct {
	*inDB
	tr         *scriptedTransport
	reg        *metrics.Registry
	logs       *syncBuffer
	dispatcher *notify.Dispatcher
}

func newReviewRig(t *testing.T) *reviewRig {
	t.Helper()
	d := newInDB(t)
	r := &reviewRig{inDB: d, tr: &scriptedTransport{}, reg: metrics.New(buildinfo.Info{}, "all"), logs: &syncBuffer{}}
	logger := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := telephony.NewService(storeSettings{d.st}, &http.Client{Transport: r.tr}).WithProjects(d.st)
	r.dispatcher = notify.New(d.st, nil).WithPhone(d.st, svc, r.reg, logger)
	return r
}

// status posts one signed status callback for the delivery, as the provider sends it.
func (r *reviewRig) status(deliveryID, status, duration string) {
	r.t.Helper()
	form := url.Values{"CallStatus": {status}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}
	if duration != "" {
		form.Set("CallDuration", duration)
	}
	if rec := sendInbound(r.h, inReq{route: "/status?d=" + deliveryID, form: form}, r.key); rec.Code != http.StatusOK {
		r.t.Fatalf("status callback %s: %d %s", status, rec.Code, rec.Body.String())
	}
}

// calls is how many calls the provider was asked to place.
func (r *reviewRig) calls() int {
	r.tr.mu.Lock()
	defer r.tr.mu.Unlock()
	return r.tr.calls
}

// late makes a scheduled retry due 11 minutes ago — past §5.4's bound — without a sleep.
func (r *reviewRig) late(deliveryID string) {
	r.t.Helper()
	r.exec(`UPDATE phone_deliveries SET retry_at = now() - interval '11 minutes' WHERE id = $1 AND retry_at IS NOT NULL`, deliveryID)
	if n := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND retry_at IS NOT NULL`, deliveryID); n != 1 {
		r.t.Fatalf("delivery %s has no scheduled retry to make late", deliveryID)
	}
}

func (r *reviewRig) exposition() string {
	var b bytes.Buffer
	r.reg.WritePrometheus(&b)
	return b.String()
}

// P1-1, §5.4 "A later answer cancels it": `no-answer` schedules the retry, the `completed` after it
// clears it, and the leader's retry pass places no second call and writes no retry row.
func TestAnsweredCallIsNotCalledAgain(t *testing.T) {
	r := newReviewRig(t)
	ada := r.person("ada.review@example.com", "Ada Review")
	mon := r.monitor("payments-api", false)
	incID, _ := r.incident(mon, "")
	call, _ := r.alert(ada, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", incID)

	r.status(call, "no-answer", "0")
	if n := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND retry_at IS NOT NULL`, call); n != 1 {
		t.Fatal("no-answer scheduled no retry — the test would prove nothing")
	}
	r.status(call, "completed", "30")
	// Whatever is pushed into the past, nothing is due.
	r.exec(`UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1 AND retry_at IS NOT NULL`, call)
	n, err := r.dispatcher.RetryDuePhoneCalls(r.ctx)
	if err != nil || n != 0 {
		t.Fatalf("retry pass: %d %v; want no retry row", n, err)
	}
	if c := r.calls(); c != 0 {
		t.Fatalf("the provider was asked to place %d calls; want none", c)
	}
	if k := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE retry_of = $1`, call); k != 0 {
		t.Fatalf("%d retry rows; want none", k)
	}
}

// §4.5 revision 13: the row keeps 0 for a call nobody answered (§5.1, §6.1), and both operator reads —
// the incident's phone activity and the channel's deliveries — return duration_s null unless the
// call's callback_status is `completed`.
func TestPhoneReadsReturnTheDurationOfACompletedCallOnly(t *testing.T) {
	r := newReviewRig(t)
	ada := r.person("ada.reads@example.com", "Ada Reads")
	mon := r.monitor("payments-api", false)
	incID, _ := r.incident(mon, "")
	unanswered, _ := r.alert(ada, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", incID)
	answered, _ := r.alert(ada, domain.ChannelVoice, domain.PhoneAlertEscalationStep, mon, "", incID)
	r.status(unanswered, "no-answer", "0")
	r.status(answered, "completed", "42")
	if n := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND duration_s = 0`, unanswered); n != 1 {
		t.Fatal("the unanswered call does not store 0")
	}

	for _, path := range []string{"/api/v1/incidents/" + incID + "/phone-activity",
		"/api/v1/notification-channels/" + ada.voice + "/phone-deliveries"} {
		rec := do(r.app, r.admin, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		var body struct {
			Deliveries []map[string]json.RawMessage `json:"deliveries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		got := map[string]string{}
		for _, d := range body.Deliveries {
			var id string
			_ = json.Unmarshal(d["id"], &id)
			dur, ok := d["duration_s"]
			if !ok {
				t.Fatalf("GET %s: a delivery without duration_s: %v", path, d)
			}
			got[id] = string(dur)
		}
		if got[unanswered] != "null" || got[answered] != "42" {
			t.Fatalf("GET %s: duration_s unanswered %s, answered %s; want null, 42", path, got[unanswered], got[answered])
		}
	}
}

// §5.4 revision 13, "A settled incident is judged first": late retries — past the 10-minute bound —
// of a resolved incident and of an acknowledged one close `incident_settled`, one with no incident is
// cleared; none is counted or logged as abandoned, and no call is placed. Only a late retry of an
// open incident is abandoned: the metric once, one log line naming the delivery id and nothing else.
func TestLateRetryCountsOnlyCallsThatShouldHaveBeenPlaced(t *testing.T) {
	r := newReviewRig(t)
	ada := r.person("ada.late@example.com", "Ada Late")
	unanswered := func(mon, incID string) string {
		t.Helper()
		call, _ := r.alert(ada, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", incID)
		r.status(call, "no-answer", "0")
		r.late(call)
		return call
	}

	resolvedMon := r.monitor("resolved-api", false)
	resolvedInc, _ := r.incident(resolvedMon, "")
	resolved := unanswered(resolvedMon, resolvedInc)
	r.resolve(resolvedInc)

	ackedMon := r.monitor("acked-api", false)
	ackedInc, _ := r.incident(ackedMon, "")
	acked := unanswered(ackedMon, ackedInc)
	r.acknowledgeAs(ackedInc, r.chen)

	noIncident := unanswered(r.monitor("never-opened-api", false), "")

	n, err := r.dispatcher.RetryDuePhoneCalls(r.ctx)
	if err != nil || n != 2 {
		t.Fatalf("retry pass: %d %v; want two incident_settled rows", n, err)
	}
	for _, parent := range []string{resolved, acked} {
		if reasons := r.list(`SELECT reason FROM phone_deliveries WHERE retry_of = $1`, parent); len(reasons) != 1 ||
			reasons[0] != domain.PhoneReasonIncidentSettled {
			t.Fatalf("the late retry of %s: %v; want one incident_settled row", parent, reasons)
		}
	}
	if k := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE retry_of = $1`, noIncident); k != 0 {
		t.Fatalf("no incident: %d retry rows; want none", k)
	}
	if k := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND retry_at IS NULL AND retry_claimed_at IS NOT NULL`, noIncident); k != 1 {
		t.Fatal("no incident: the retry was not cleared")
	}
	if c := r.calls(); c != 0 {
		t.Fatalf("the provider was asked to place %d calls; want none", c)
	}
	if exp := r.exposition(); strings.Contains(exp, "cerbix_phone_voice_retries_total{") {
		t.Fatalf("settled and incident-less late retries were counted:\n%s", grepLines(exp, "cerbix_phone_voice_retries_total"))
	}
	if strings.Contains(r.logs.String(), "abandoned") {
		t.Fatalf("settled and incident-less late retries were logged abandoned:\n%s", r.logs.String())
	}

	openMon := r.monitor("open-api", false)
	openInc, _ := r.incident(openMon, "")
	open := unanswered(openMon, openInc)
	if n, err := r.dispatcher.RetryDuePhoneCalls(r.ctx); err != nil || n != 0 {
		t.Fatalf("retry pass, open incident: %d %v; want no retry row", n, err)
	}
	if k := r.count(`SELECT count(*)::int FROM phone_deliveries WHERE retry_of = $1`, open); k != 0 {
		t.Fatalf("open: %d retry rows; want none", k)
	}
	if c := r.calls(); c != 0 {
		t.Fatalf("the provider was asked to place %d calls; want none", c)
	}
	if exp := r.exposition(); !strings.Contains(exp, `cerbix_phone_voice_retries_total{result="abandoned"} 1`+"\n") {
		t.Fatalf("the abandoned retry was not counted once:\n%s", grepLines(exp, "cerbix_phone_voice_retries_total"))
	}
	lines := grepLines(r.logs.String(), "abandoned")
	if len(lines) != 1 {
		t.Fatalf("abandon log lines %q; want exactly one", lines)
	}
	// time=… level=WARN msg="…" delivery_id=<the parent> — and no other attribute.
	line := lines[0]
	msgEnd := strings.LastIndex(line, `" `)
	if !strings.Contains(line, "level=WARN") || msgEnd < 0 || line[msgEnd+2:] != "delivery_id="+open {
		t.Fatalf("the abandon line %q; want only delivery_id=%s after the message", line, open)
	}
}

// grepLines are the lines of s that contain sub.
func grepLines(s, sub string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return out
}
