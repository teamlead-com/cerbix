package outbox

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// TestFR045I6AFailingPhoneHalfSendsNoTextTwice — I6: a monitor DOWN with a Slack channel beside an SMS
// and a voice channel whose provider cannot be reached at any attempt. The event is retried for its
// phone half until it is dead; the Slack channel received the DOWN once.
func TestFR045I6AFailingPhoneHalfSendsNoTextTwice(t *testing.T) {
	r := newPhoneRig(t)
	for i := 0; i < maxAttempts; i++ {
		r.provider.ScriptSMS(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
		r.provider.ScriptCall(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
	}
	q := newFR045Queue(r.fs)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(q, nil, r.w.notifs, r.metrics, logger).
		WithPhoneLinks(func() string { return "https://cerbix.example" }, func() string { return "" })
	q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicMonitorTransition,
		Payload: payload(t, domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 7})})
	for i := 0; i < maxAttempts; i++ {
		w.drain(context.Background())
	}
	if status, attempts := q.state("e1"); status != "dead" || attempts != maxAttempts {
		t.Fatalf("event %s after %d attempts; want dead after %d, retried for its phone half", status, attempts, maxAttempts)
	}
	if n := r.slack.Load(); n != 1 {
		t.Fatalf("Slack received the DOWN %d times over %d attempts; want once", n, maxAttempts)
	}
	if n := len(r.provider.Calls()); n != 2*maxAttempts {
		t.Fatalf("%d provider requests; want the SMS and the call at every attempt (%d) — the phone half is unchanged", n, 2*maxAttempts)
	}
	if !q.fakeStore.recordsOf("e1").Has(domain.TargetChannel, rigSlack) {
		t.Fatal("the Slack channel has no record")
	}
	for _, ch := range []string{rigSMS, rigVoice} {
		if q.fakeStore.recordsOf("e1").Has(domain.TargetChannel, ch) {
			t.Fatalf("%s has an outbox_deliveries record; the phone half keeps its own", ch)
		}
	}
}

// fr045FallbackPosts counts what the shared channel accepted: the DOWN's ordinary message, and the
// SMS channel's fallback message (its reason lines first).
type fr045FallbackPosts struct {
	mu                       sync.Mutex
	ordinary, fallback       int // accepted
	ordinaryTried            int
	refuseOrdinary           bool
	ordinaryText, fbTextHead string
}

// TestFR045I6TextChannelThatIsAlsoTheFallbackReceivesBothOnce — I6: a Slack channel that is both a text
// recipient of a monitor DOWN and the fallback of its SMS channel receives the ordinary message once
// and the fallback message once, whichever reaches it first: the ordinary message at the first
// attempt and the fallback at the retry, or the fallback at the first attempt and the ordinary
// message at the retry. Neither record stops the other.
func TestFR045I6TextChannelThatIsAlsoTheFallbackReceivesBothOnce(t *testing.T) {
	const shared = "shared"
	for _, ordinaryFirst := range []bool{true, false} {
		name := map[bool]string{true: "ordinary first, fallback at the retry", false: "fallback first, ordinary at the retry"}[ordinaryFirst]
		t.Run(name, func(t *testing.T) {
			posts := &fr045FallbackPosts{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]string
				_ = json.NewDecoder(req.Body).Decode(&body)
				posts.mu.Lock()
				defer posts.mu.Unlock()
				if strings.HasPrefix(body["text"], "🔴 payments-api is DOWN.") {
					posts.ordinaryTried++
					if posts.refuseOrdinary {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					posts.ordinary++
				} else {
					posts.fallback++
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			ps := newMemPhoneStore()
			ps.targets[rigSMS] = domain.PhoneTarget{ChannelID: rigSMS, ProjectID: "p1", Kind: domain.ChannelSMS,
				Recipient: domain.PhoneRecipientNumber, Number: "+905551236869", FallbackChannelID: shared, FallbackLive: true}
			chans := &fr045Channels{}
			chans.add(
				domain.NotificationChannel{ID: shared, ProjectID: "p1", Name: "team", Type: domain.ChannelSlack, Enabled: true,
					Config: map[string]string{"url": srv.URL + "/shared"}},
				domain.NotificationChannel{ID: rigSMS, ProjectID: "p1", Name: "duty", Type: domain.ChannelSMS, Enabled: true},
			)
			provider := telephony.NewFakeProvider()
			tel := &rigTelephony{provider: provider}
			tel.ts = domain.TelephonySettings{Configured: true, Enabled: true, Provider: domain.TelephonyProviderTwilio}
			tel.ts.Normalize()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			fs := &fakeStore{
				monitors:  map[string]domain.Monitor{"m1": {ID: "m1", ProjectID: "p1", Name: "payments-api", Status: domain.StatusDown, StateSequence: 7}},
				phoneFake: phoneFake{projects: map[string]domain.Project{"p1": {ID: "p1", Name: "prod"}}},
			}
			q := newFR045Queue(fs)
			w := New(q, nil, notify.New(chans, nil).WithPhone(ps, tel, nil, logger), &fr045Metrics{}, logger).
				WithPhoneLinks(func() string { return "https://cerbix.example" }, func() string { return "" })
			q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicMonitorTransition,
				Payload: payload(t, domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 7})})

			rejected := telephony.Result{Outcome: telephony.Rejected, HTTPStatus: 400, Code: "21211"} // provider_rejected: handed over
			if ordinaryFirst {
				// Attempt 1: the SMS cannot be sent (a retry, no fallback); the ordinary message goes.
				provider.ScriptSMS(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503}, rejected)
			} else {
				// Attempt 1: the SMS is refused and its fallback goes; the ordinary message is refused.
				provider.ScriptSMS(rejected)
				posts.refuseOrdinary = true
			}
			w.drain(context.Background())
			if status, _ := q.state("e1"); status != "pending" {
				t.Fatalf("after attempt 1: %s; want the event retried", status)
			}
			posts.mu.Lock()
			posts.refuseOrdinary = false
			posts.mu.Unlock()
			w.drain(context.Background())
			if status, attempts := q.state("e1"); status != "delivered" || attempts != 2 {
				t.Fatalf("event %s/%d; want delivered at 2", status, attempts)
			}
			posts.mu.Lock()
			defer posts.mu.Unlock()
			if posts.ordinary != 1 || posts.fallback != 1 {
				t.Fatalf("the shared channel accepted %d ordinary and %d fallback messages; want one of each", posts.ordinary, posts.fallback)
			}
			if rows := ps.rowsFor(rigSMS); len(rows) != 1 || rows[0].reason != domain.PhoneReasonProviderRejected ||
				rows[0].fallback != domain.PhoneFallbackDelivered {
				t.Fatalf("sms rows %+v; want provider_rejected, its fallback delivered", rows)
			}
		})
	}
}

// TestFR045MetricFamiliesThroughTheRegistry — §4.4 on the real registry the worker is wired with: the
// two families move with their label values — sent, skipped and failed for each kind; read and write
// for the record errors.
func TestFR045MetricFamiliesThroughTheRegistry(t *testing.T) {
	r := newFR045Rig(t)
	reg := metrics.New(buildinfo.Info{}, "all")
	fan := r.w.webhooks
	r.w = New(r.q, fan, r.notify, reg, r.logger)

	// Channels: a sent, b failed; at the retry a skipped, b sent.
	r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.http("b", domain.ChannelWebhook))
	r.env.setRefuse("b", true)
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e-ch", nil))
	r.attempt(context.Background())
	r.env.setRefuse("b", false)
	// Webhooks and subscribers, the same shape.
	r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a"), r.env.hook("wh-b")}
	r.subs.emails = []string{"x@example.org", "y@example.org"}
	r.env.setRefuse("wh-b", true)
	r.mailer.setRefuse("y@example.org", true)
	r.q.enqueue(domain.OutboxEvent{ID: "e-inc", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
	r.attempt(context.Background()) // e-ch's retry and e-inc's first attempt
	r.env.setRefuse("wh-b", false)
	r.mailer.setRefuse("y@example.org", false)
	r.attempt(context.Background())
	// A write that fails, then a read that fails.
	r.fs.writeErr = errDBDown
	r.q.enqueue(domain.OutboxEvent{ID: "e-w", Topic: domain.TopicSLAReport, Payload: payload(t, domain.SLAReport{ProjectID: "p1"})})
	r.attempt(context.Background())
	r.fs.writeErr, r.fs.readErr = nil, errDBDown
	r.q.enqueue(domain.OutboxEvent{ID: "e-r", Topic: domain.TopicSLAReport, Payload: payload(t, domain.SLAReport{ProjectID: "p1"})})
	r.attempt(context.Background())

	var out strings.Builder
	reg.WritePrometheus(&out)
	for _, want := range []string{
		// a, b; then e-w's two (unrecorded, still sent)
		`cerbix_outbox_target_deliveries_total{kind="channel",result="sent"} 4`,
		`cerbix_outbox_target_deliveries_total{kind="channel",result="skipped"} 1`,
		`cerbix_outbox_target_deliveries_total{kind="channel",result="failed"} 1`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="sent"} 2`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="skipped"} 1`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="failed"} 1`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="sent"} 2`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="skipped"} 1`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="failed"} 1`,
		`cerbix_outbox_delivery_record_errors_total{op="write"} 2`,
		`cerbix_outbox_delivery_record_errors_total{op="read"} 1`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("the scrape lacks %s", want)
		}
	}
	if t.Failed() {
		t.Logf("scrape:\n%s", out.String())
	}
}

var errDBDown = errString("injected: database down")

type errString string

func (e errString) Error() string { return string(e) }
