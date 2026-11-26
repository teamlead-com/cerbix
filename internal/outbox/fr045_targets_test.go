package outbox

// FR-045 / NFR-038 through the worker (docs/specs/func-outbox-per-target.md §5, §6): a retried event
// goes only to the text targets that have not accepted it. Every test drives the REAL worker over
// the rig of fr045_rig_test.go — real dispatchers, real fan-out, sends counted at the edge.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/store"
)

// fr045Topic is one notify fan-out: the event it is driven by, given its three targets' ids in order.
type fr045Topic struct {
	name  string
	event func(t *testing.T, id string, channelIDs []string) domain.OutboxEvent
}

// fr045NotifyTopics: the four fan-outs of internal/notify — Deliver, DeliverText, DeliverProjectText
// (twice: an SLA report and a region alert) and DeliverChannelsReporting (a service alert, and an
// escalation step through DeliverChannels).
func fr045NotifyTopics() []fr045Topic {
	return []fr045Topic{
		{"monitor_transition", func(t *testing.T, id string, _ []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicMonitorTransition,
				Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
		}},
		{"slo_burn_alert", func(t *testing.T, id string, _ []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicSLOBurnAlert, Payload: payload(t, domain.SLOBurnAlert{
				MonitorID: "m1", Window: "30d", WindowSeconds: 3600, BurnRate: 14.4, Threshold: 14.4, Firing: true,
				Severity: domain.BurnSeverityPage})}
		}},
		{"service_alert", func(t *testing.T, id string, ids []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicServiceAlert, Payload: payload(t, domain.ServiceAlert{
				ServiceID: "s1", ProjectID: "p1", ServiceName: "Checkout", Signal: domain.ServiceSignalHealth, Firing: true,
				State: domain.ServiceAlertDown, Seq: 1, Recipients: ids})}
		}},
		{"escalation_step", func(t *testing.T, id string, ids []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicEscalationStep, Payload: payload(t, domain.EscalationStepAlert{
				IncidentID: "inc1", MonitorID: "m1", MonitorName: "payments-api", SubjectName: "payments-api", ChannelIDs: ids})}
		}},
		{"sla_report", func(t *testing.T, id string, _ []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicSLAReport, Payload: payload(t, domain.SLAReport{
				ProjectID: "p1", ProjectName: "prod", Windows: []domain.SLAReportWindow{{Window: "24h", UptimePercent: 99.9, Up: 999, Total: 1000}}})}
		}},
		{"region_worker_alert", func(t *testing.T, id string, _ []string) domain.OutboxEvent {
			return domain.OutboxEvent{ID: id, Topic: domain.TopicRegionWorkerAlert, Payload: payload(t, domain.RegionWorkerAlert{
				Region: "eu-west", ProjectID: "p1", MonitorCount: 2, Missing: true})}
		}},
	}
}

// fr045Layout is three channels, the second the one that fails: an HTTP channel failing between a
// mail channel and an HTTP channel, or a mail channel failing between two that accept.
type fr045Layout struct {
	name  string
	build func(e *fr045Env) []domain.NotificationChannel
}

func fr045Layouts() []fr045Layout {
	return []fr045Layout{
		{"http fails between mail and http", func(e *fr045Env) []domain.NotificationChannel {
			return []domain.NotificationChannel{e.mail("a"), e.http("b", domain.ChannelWebhook), e.http("c", domain.ChannelSlack)}
		}},
		{"mail fails between http and mail", func(e *fr045Env) []domain.NotificationChannel {
			return []domain.NotificationChannel{e.http("a", domain.ChannelSlack), e.mail("b"), e.mail("c")}
		}},
	}
}

// TestFR045I1OthersReceiveTheEventOnceThroughDeathAndReplay — I1 for the notify fan-outs: three
// channels, the second fails at every attempt until the event is dead, then accepts and the event is
// replayed. The first and the third received it exactly once over all ten attempts and the replay;
// the second was tried at every attempt and once more on the replay, which delivered the event (I2).
func TestFR045I1OthersReceiveTheEventOnceThroughDeathAndReplay(t *testing.T) {
	for _, topic := range fr045NotifyTopics() {
		for _, layout := range fr045Layouts() {
			t.Run(topic.name+"/"+layout.name, func(t *testing.T) {
				r := newFR045Rig(t)
				r.chans.add(layout.build(r.env)...)
				r.env.setRefuse("b", true)
				r.q.enqueue(topic.event(t, "e1", []string{"a", "b", "c"}))

				status, attempts := r.untilSettled("e1", nil)
				if status != "dead" || attempts != maxAttempts {
					t.Fatalf("event %s after %d attempts; want dead after %d", status, attempts, maxAttempts)
				}
				if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != maxAttempts || c != 1 {
					t.Fatalf("over %d attempts a=%d b=%d c=%d; want a and c once, b at every attempt", maxAttempts, a, b, c)
				}

				r.env.setRefuse("b", false)
				r.q.replay("e1")
				if status, attempts = r.untilSettled("e1", nil); status != "delivered" || attempts != 1 {
					t.Fatalf("after the replay: %s at attempt %d; want delivered at once", status, attempts)
				}
				if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != maxAttempts+1 || c != 1 {
					t.Fatalf("after the replay a=%d b=%d c=%d; want a and c still once, b once more", a, b, c)
				}
				recs := r.fs.recordsOf("e1")
				for _, id := range []string{"a", "b", "c"} {
					if !recs.Has(domain.TargetChannel, id) {
						t.Fatalf("records %v; want every channel recorded", recs)
					}
				}
			})
		}
	}
}

// TestFR045I1WebhooksOnceThroughDeathAndReplay — I1 for the incident webhooks (a project's and an
// organisation-wide one around the failing one).
func TestFR045I1WebhooksOnceThroughDeathAndReplay(t *testing.T) {
	r := newFR045Rig(t)
	org := r.env.hook("wh-org")
	org.ProjectID = ""
	r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a"), r.env.hook("wh-b"), org}
	r.env.setRefuse("wh-b", true)
	r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})

	if status, attempts := r.untilSettled("e1", nil); status != "dead" || attempts != maxAttempts {
		t.Fatalf("event %s after %d attempts; want dead after %d", status, attempts, maxAttempts)
	}
	if a, b, o := r.env.received("wh-a"), r.env.received("wh-b"), r.env.received("wh-org"); a != 1 || b != maxAttempts || o != 1 {
		t.Fatalf("over %d attempts a=%d b=%d org=%d; want the others once, b at every attempt", maxAttempts, a, b, o)
	}
	r.env.setRefuse("wh-b", false)
	r.q.replay("e1")
	if status, _ := r.untilSettled("e1", nil); status != "delivered" {
		t.Fatalf("after the replay: %s; want delivered", status)
	}
	if a, b, o := r.env.received("wh-a"), r.env.received("wh-b"), r.env.received("wh-org"); a != 1 || b != maxAttempts+1 || o != 1 {
		t.Fatalf("after the replay a=%d b=%d org=%d; want the others still once, b once more", a, b, o)
	}
}

// TestFR045I2FailingTargetReceivesOnceWhenItRecovers — I2: the second target accepts from attempt k;
// the event is delivered at k, the second received it at each of the k attempts — accepted once —
// and the others once.
func TestFR045I2FailingTargetReceivesOnceWhenItRecovers(t *testing.T) {
	const k = 4
	for _, topic := range fr045NotifyTopics() {
		for _, layout := range fr045Layouts() {
			t.Run(topic.name+"/"+layout.name, func(t *testing.T) {
				r := newFR045Rig(t)
				r.chans.add(layout.build(r.env)...)
				r.q.enqueue(topic.event(t, "e1", []string{"a", "b", "c"}))
				status, attempts := r.untilSettled("e1", func(n int) { r.env.setRefuse("b", n < k) })
				if status != "delivered" || attempts != k {
					t.Fatalf("event %s at attempt %d; want delivered at %d", status, attempts, k)
				}
				if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != k || c != 1 {
					t.Fatalf("a=%d b=%d c=%d; want a and c once, b tried %d times", a, b, c, k)
				}
			})
		}
	}
	t.Run("webhooks", func(t *testing.T) {
		r := newFR045Rig(t)
		r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a"), r.env.hook("wh-b"), r.env.hook("wh-c")}
		r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
		status, attempts := r.untilSettled("e1", func(n int) { r.env.setRefuse("wh-b", n < k) })
		if status != "delivered" || attempts != k {
			t.Fatalf("event %s at attempt %d; want delivered at %d", status, attempts, k)
		}
		if a, b, c := r.env.received("wh-a"), r.env.received("wh-b"), r.env.received("wh-c"); a != 1 || b != k || c != 1 {
			t.Fatalf("a=%d b=%d c=%d; want a and c once, b tried %d times", a, b, c, k)
		}
	})
}

// TestFR045I4AFailingWebhookMailsNoSubscriberTwice — I4 on the real incident fan-out: one webhook
// that fails at every attempt, three subscribers; over ten attempts each subscriber is mailed once.
func TestFR045I4AFailingWebhookMailsNoSubscriberTwice(t *testing.T) {
	r := newFR045Rig(t)
	r.hooks.hooks = []domain.Webhook{r.env.hook("wh-bad")}
	r.env.setRefuse("wh-bad", true)
	r.subs.emails = []string{"one@example.org", "two@example.org", "three@example.net"}
	r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
	if status, attempts := r.untilSettled("e1", nil); status != "dead" || attempts != maxAttempts {
		t.Fatalf("event %s after %d attempts; want dead after %d", status, attempts, maxAttempts)
	}
	if n := r.env.received("wh-bad"); n != maxAttempts {
		t.Fatalf("the webhook was tried %d times; want %d", n, maxAttempts)
	}
	for _, to := range r.subs.emails {
		if n := r.mailer.count(to); n != 1 {
			t.Fatalf("%s mailed %d times over %d attempts; want once", to, n, maxAttempts)
		}
	}
}

// TestFR045I5AFailedSubscriberMailIsTriedAgainAndNoOtherIs — I5: a subscriber's mail fails and a
// webhook fails once; the event is retried for the webhook and that address is tried again, no other
// is; two addresses that differ only by case are two targets, each mailed once; the failed mail never
// failed the event on its own; no address is in a record or in any log line.
func TestFR045I5AFailedSubscriberMailIsTriedAgainAndNoOtherIs(t *testing.T) {
	r := newFR045Rig(t)
	r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a")}
	emails := []string{"first@example.org", "Case.Sensitive@Example.org", "case.sensitive@example.org", "flaky@example.net"}
	r.subs.emails = emails
	r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})

	// Attempt 1: the webhook fails, the flaky address's mail fails.
	r.env.setRefuse("wh-a", true)
	r.mailer.setRefuse("flaky@example.net", true)
	r.attempt(context.Background())
	if status, _ := r.q.state("e1"); status != "pending" {
		t.Fatalf("after attempt 1: %s; want pending for the webhook", status)
	}
	// Attempt 2: both accept.
	r.env.setRefuse("wh-a", false)
	r.mailer.setRefuse("flaky@example.net", false)
	r.attempt(context.Background())
	if status, attempts := r.q.state("e1"); status != "delivered" || attempts != 2 {
		t.Fatalf("after attempt 2: %s/%d; want delivered at 2", status, attempts)
	}
	for _, to := range emails {
		want := 1
		if to == "flaky@example.net" {
			want = 2
		}
		if n := r.mailer.count(to); n != want {
			t.Fatalf("%s mailed %d times; want %d", to, n, want)
		}
	}

	// A failed mail alone does not fail the event (D3).
	r2 := newFR045Rig(t)
	r2.subs.emails = []string{"only@example.org"}
	r2.mailer.setRefuse("only@example.org", true)
	r2.q.enqueue(domain.OutboxEvent{ID: "e2", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
	r2.attempt(context.Background())
	if status, _ := r2.q.state("e2"); status != "delivered" {
		t.Fatalf("a failed subscriber mail alone left the event %s; want delivered", status)
	}

	// No address anywhere: the records hold hashes, the logs hold no address in any spelling.
	recs := r.fs.recordsOf("e1")
	if n := len(recs[domain.TargetSubscriber]); n != len(emails) {
		t.Fatalf("%d subscriber records; want %d (two spellings are two targets)", n, len(emails))
	}
	for _, to := range emails {
		if !recs.Has(domain.TargetSubscriber, domain.SubscriberTargetKey(to)) {
			t.Fatalf("no record keyed by the hash of %q", to)
		}
		for key := range recs[domain.TargetSubscriber] {
			if strings.Contains(strings.ToLower(key), strings.ToLower(to)) || strings.Contains(key, "@") {
				t.Fatalf("a record key holds an address: %q", key)
			}
		}
		for _, logs := range []string{r.logs.String(), r2.logs.String()} {
			if strings.Contains(strings.ToLower(logs), strings.ToLower(to)) {
				t.Fatalf("an address is in the log:\n%s", logs)
			}
		}
	}
	for _, w := range r.fs.recordWritesLog() {
		if strings.Contains(w, "@") {
			t.Fatalf("a record write carried an address: %q", w)
		}
	}
	if !strings.Contains(r.logs.String(), domain.SubscriberTargetKey("first@example.org")) {
		t.Fatalf("the skipped subscribers' debug lines name no hash; logs:\n%s", r.logs.String())
	}
}

// TestFR045I7ServiceAlertCountsAtTheEndingAttempt — I7: two of three recipients accept, the third
// fails then accepts. At the attempt that ends the event Requested, Resolved and Delivered, the
// coverage credit and the condemnation are those of one clean attempt — whether the two that
// accepted are unchanged, disabled or deleted before the retry, and when the credit could not be
// recorded at the first attempt.
func TestFR045I7ServiceAlertCountsAtTheEndingAttempt(t *testing.T) {
	alert := domain.ServiceAlert{ServiceID: "s1", ProjectID: "p1", ServiceName: "Checkout", Signal: domain.ServiceSignalHealth,
		Firing: true, State: domain.ServiceAlertDown, Seq: 1, Recipients: []string{"a", "b", "c"}}
	setup := func(t *testing.T) (*fr045Rig, *fr045Reporting) {
		r := newFR045Rig(t)
		r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.mail("b"), r.env.http("c", domain.ChannelWebhook))
		rep := &fr045Reporting{Dispatcher: r.notify}
		r.w = New(r.q, nil, rep, r.metrics, r.logger)
		r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicServiceAlert, Payload: payload(t, alert)})
		return r, rep
	}
	type outcome struct {
		res              domain.ChannelDelivery
		credited, denied int
		missing          int
		status           string
	}
	// One clean attempt.
	clean, cleanRep := setup(t)
	clean.attempt(context.Background())
	want := outcome{res: cleanRep.last(), credited: len(clean.fs.alertDelivered), denied: len(clean.fs.condemned),
		missing: clean.metrics.recipientMissing}
	want.status, _ = clean.q.state("e1")
	if want.res != (domain.ChannelDelivery{Requested: 3, Resolved: 3, Delivered: 3}) || want.credited != 1 || want.status != "delivered" {
		t.Fatalf("the clean attempt: %+v; the rig is wrong", want)
	}

	for _, c := range []struct {
		name   string
		before func(r *fr045Rig)
	}{
		{"unchanged", func(*fr045Rig) {}},
		{"disabled", func(r *fr045Rig) {
			for _, id := range []string{"a", "b"} {
				r.chans.edit(id, func(ch *domain.NotificationChannel) { ch.Enabled = false })
			}
		}},
		{"deleted", func(r *fr045Rig) { r.chans.remove("a"); r.chans.remove("b") }},
		{"credit unrecorded at the first attempt", func(*fr045Rig) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, rep := setup(t)
			r.env.setRefuse("c", true)
			if c.name == "credit unrecorded at the first attempt" {
				r.fs.markDeliveredErr = errors.New("injected: credit write failed")
			}
			r.attempt(context.Background())
			if status, _ := r.q.state("e1"); status != "pending" {
				t.Fatalf("after attempt 1: %s; want pending", status)
			}
			r.env.setRefuse("c", false)
			r.fs.markDeliveredErr = nil
			c.before(r)
			creditedBefore, deniedBefore, missingBefore := len(r.fs.alertDelivered), len(r.fs.condemned), r.metrics.recipientMissing
			r.attempt(context.Background())
			got := outcome{res: rep.last(), credited: len(r.fs.alertDelivered) - creditedBefore,
				denied: len(r.fs.condemned) - deniedBefore, missing: r.metrics.recipientMissing - missingBefore}
			got.status, _ = r.q.state("e1")
			if got != want {
				t.Fatalf("the ending attempt: %+v; one clean attempt: %+v", got, want)
			}
			if n := len(r.fs.alertDelivered); n == 0 || r.fs.alertDelivered[n-1].Seq != alert.Seq ||
				r.fs.alertDelivered[n-1].ServiceID != alert.ServiceID {
				t.Fatalf("credited %+v; want the alert credited at the ending attempt", r.fs.alertDelivered)
			}
			if a, b, cc := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != 1 || cc != 2 {
				t.Fatalf("a=%d b=%d c=%d; want a and b once, c twice", a, b, cc)
			}
		})
	}

	// Every channel of the snapshot gone before the retry: the read returns none, so nothing is sent.
	// a and b accepted at the first attempt and have records, so D6 counts them resolved and
	// delivered: the alert reached people, is credited, and is NOT condemned — condemning would say
	// nobody heard an announcement two recipients received. c never received it and is gone: it is
	// the one recipient missing.
	for _, c := range []struct {
		name   string
		before func(r *fr045Rig)
	}{
		{"every channel deleted", func(r *fr045Rig) {
			for _, id := range []string{"a", "b", "c"} {
				r.chans.remove(id)
			}
		}},
		{"every channel disabled", func(r *fr045Rig) {
			for _, id := range []string{"a", "b", "c"} {
				r.chans.edit(id, func(ch *domain.NotificationChannel) { ch.Enabled = false })
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, rep := setup(t)
			r.env.setRefuse("c", true)
			r.attempt(context.Background())
			if status, _ := r.q.state("e1"); status != "pending" {
				t.Fatalf("after attempt 1: %s; want pending", status)
			}
			r.env.setRefuse("c", false)
			c.before(r)
			if chs, _ := r.chans.EnabledChannelsByIDs(context.Background(), alert.Recipients); len(chs) != 0 {
				t.Fatalf("the snapshot still resolves %d channels; the rig is wrong", len(chs))
			}
			creditedBefore, missingBefore := len(r.fs.alertDelivered), r.metrics.recipientMissing
			r.attempt(context.Background())
			if len(r.fs.condemned) != 0 || len(r.metrics.undeliverable) != 0 {
				t.Fatalf("condemned %+v, undeliverable %v; want neither — a and b received this announcement",
					r.fs.condemned, r.metrics.undeliverable)
			}
			if res := rep.last(); res != (domain.ChannelDelivery{Requested: 3, Resolved: 2, Delivered: 2}) {
				t.Fatalf("the ending attempt reached %+v; want a and b counted from their records (3/2/2)", res)
			}
			if n := len(r.fs.alertDelivered) - creditedBefore; n != 1 {
				t.Fatalf("credited %d at the ending attempt; want 1", n)
			}
			if n := r.metrics.recipientMissing - missingBefore; n != 1 {
				t.Fatalf("recipient_missing %d at the ending attempt; want 1 — c, never told and now gone", n)
			}
			if status, _ := r.q.state("e1"); status != "delivered" {
				t.Fatalf("event %s; want delivered", status)
			}
			if a, b, cc := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != 1 || cc != 1 {
				t.Fatalf("a=%d b=%d c=%d; want each once — nothing is sent at the ending attempt", a, b, cc)
			}
		})
	}
}

// fr045Reporting is the real dispatcher, keeping what each DeliverChannelsReporting reached.
type fr045Reporting struct {
	*notify.Dispatcher
	results []domain.ChannelDelivery
}

func (r *fr045Reporting) DeliverChannelsReporting(ctx context.Context, ids []string, text string) (domain.ChannelDelivery, error) {
	res, err := r.Dispatcher.DeliverChannelsReporting(ctx, ids, text)
	r.results = append(r.results, res)
	return res, err
}

func (r *fr045Reporting) last() domain.ChannelDelivery {
	if len(r.results) == 0 {
		return domain.ChannelDelivery{}
	}
	return r.results[len(r.results)-1]
}

// TestFR045I8AFailedRecordReadSendsNothing — I8, the read: for every topic with a text fan-out the
// read of the records failing sends nothing to a text target, fails the attempt and is counted; an
// opened service incident is still correlated with its changes.
func TestFR045I8AFailedRecordReadSendsNothing(t *testing.T) {
	for _, topic := range fr045NotifyTopics() {
		t.Run(topic.name, func(t *testing.T) {
			r := newFR045Rig(t)
			r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.mail("b"))
			r.fs.readErr = errors.New("injected: records unreadable")
			r.q.enqueue(topic.event(t, "e1", []string{"a", "b"}))
			r.attempt(context.Background())
			if a, b := r.env.received("a"), r.env.received("b"); a != 0 || b != 0 {
				t.Fatalf("a=%d b=%d; want nothing sent without the records", a, b)
			}
			if status, _ := r.q.state("e1"); status != "pending" {
				t.Fatalf("event %s; want the attempt failed and the event retried", status)
			}
			if n := r.metrics.recErr("read"); n != 1 {
				t.Fatalf("read errors counted %d; want 1", n)
			}
			if len(r.logs.lines("outbox_delivery_records_unread")) != 1 {
				t.Fatalf("want one warning for the failed read; logs:\n%s", r.logs.String())
			}
			// A failed read resolved nobody because it did not answer, not because the recipients are
			// gone: for the service alert nobody is counted missing and the alert is not condemned
			// while its retry is owed. (Zero for every other topic too, which never counts them.)
			if r.metrics.recipientMissing != 0 || len(r.metrics.undeliverable) != 0 || len(r.fs.condemned) != 0 {
				t.Fatalf("recipient_missing %d, undeliverable %v, condemned %+v; want none behind a failed record read",
					r.metrics.recipientMissing, r.metrics.undeliverable, r.fs.condemned)
			}
		})
	}
	t.Run("incident_event", func(t *testing.T) {
		r := newFR045Rig(t)
		r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a")}
		r.subs.emails = []string{"one@example.org"}
		r.fs.readErr = errors.New("injected: records unreadable")
		inc := domain.Incident{ID: "inc9", ProjectID: "p1", ServiceID: "s1", Source: domain.SourceAuto}
		r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: payload(t,
			domain.IncidentEvent{Type: domain.EventIncidentOpened, Incident: inc})})
		r.attempt(context.Background())
		if n, m := r.env.received("wh-a"), r.mailer.count("one@example.org"); n != 0 || m != 0 {
			t.Fatalf("webhook %d mail %d; want nothing sent without the records", n, m)
		}
		if status, _ := r.q.state("e1"); status != "pending" {
			t.Fatalf("event %s; want it retried", status)
		}
		if len(r.fs.changeLinked) != 1 || !strings.HasPrefix(r.fs.changeLinked[0], "inc9|") {
			t.Fatalf("change correlation %v; want it run for the opened service incident (FR-025 D7)", r.fs.changeLinked)
		}
		if n := r.metrics.recErr("read"); n != 1 {
			t.Fatalf("read errors counted %d; want 1", n)
		}
	})
}

// TestFR045I8AFailedRecordReadStillPhones — I8: beside a text half whose record read failed, the
// phone half of each of the four topics still calls its provider, from its own read of the phone
// channels; the text channel is not sent to and the event is retried.
func TestFR045I8AFailedRecordReadStillPhones(t *testing.T) {
	for _, c := range textReadEvents(t) {
		t.Run(c.name, func(t *testing.T) {
			r := newPhoneRig(t)
			r.fs.readErr = errors.New("injected: records unreadable")
			r.fs.monitorPhoneIDs = map[string][]string{"m1": {rigSMS, rigVoice}}
			r.fs.phoneChannels = map[string]bool{rigSMS: true, rigVoice: true}
			c.ev.CreatedAt = time.Now()
			slack, sms, calls := r.run(c.ev)
			if slack != 0 {
				t.Fatalf("%d Slack posts; want none without the records", slack)
			}
			if sms+calls != c.calls {
				t.Fatalf("%d provider calls; want %d — the phone half rings beside a failed record read", sms+calls, c.calls)
			}
			if len(r.fs.failed) != 1 {
				t.Fatalf("failed %v; want the event retried", r.fs.failed)
			}
			// The text half's failed read leaves the counts unknown (§4.3): the service onset counts
			// no recipient missing and is not condemned, though its phone half rang.
			if r.metrics.recipientMissing != 0 || len(r.metrics.undeliverable) != 0 || len(r.fs.condemned) != 0 {
				t.Fatalf("recipient_missing %d, undeliverable %v, condemned %+v; want none behind a failed record read",
					r.metrics.recipientMissing, r.metrics.undeliverable, r.fs.condemned)
			}
		})
	}
}

// TestFR045I8AGateEndsTheEventWithoutARead — I8: an event a gate ends — silence, a deleted monitor,
// the notify policy, staleness and ordering, an escalation policy, delegation, dependency and
// maintenance suppression, an empty recipient snapshot — never reads the records.
func TestFR045I8AGateEndsTheEventWithoutARead(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *fr045Rig)
		ev    func(t *testing.T) domain.OutboxEvent
	}{
		{"silenced transition", func(r *fr045Rig) { r.w.WithSilence(func() bool { return true }) },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
			}},
		{"silenced burn", func(r *fr045Rig) { r.w.WithSilence(func() bool { return true }) },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicSLOBurnAlert, Payload: burnAlert(t, "m1", true)}
			}},
		{"silenced region alert", func(r *fr045Rig) { r.w.WithSilence(func() bool { return true }) },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicRegionWorkerAlert, Payload: payload(t, domain.RegionWorkerAlert{Region: "eu", ProjectID: "p1"})}
			}},
		{"deleted monitor", func(r *fr045Rig) {}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "gone", domain.StatusUp, domain.StatusDown)}
		}},
		{"not notified by policy", func(r *fr045Rig) {}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusDown, domain.StatusDown)}
		}},
		{"superseded transition", func(r *fr045Rig) {
			m := r.fs.monitors["m1"]
			m.StateSequence = 9
			r.fs.monitors["m1"] = m
		}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transitionSeq(t, "m1", domain.StatusUp, domain.StatusDown, 3, false)}
		}},
		{"escalation policy flat down", func(r *fr045Rig) {
			m := r.fs.monitors["m1"]
			m.EscalationPolicyID, m.AutoIncident = "pol1", true
			r.fs.monitors["m1"] = m
		}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
		}},
		{"delegated", func(r *fr045Rig) { r.fs.delegation = armedFor("m1", store.DelegationLive) },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
			}},
		{"dependency down", func(r *fr045Rig) {
			m := r.fs.monitors["m1"]
			m.DependsOn = []string{"parent"}
			r.fs.monitors["m1"] = m
			r.fs.downAncestors = []store.DownAncestor{{ID: "parent", Name: "core-db"}}
		}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
		}},
		{"in maintenance", func(r *fr045Rig) { r.fs.inMaintenance = map[string]bool{"m1": true} },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown)}
			}},
		{"superseded service alert", func(r *fr045Rig) { r.fs.alertSeq = map[string]int64{"s1|health||": 5} },
			func(t *testing.T) domain.OutboxEvent {
				return domain.OutboxEvent{Topic: domain.TopicServiceAlert, Payload: payload(t, domain.ServiceAlert{ServiceID: "s1",
					ProjectID: "p1", Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, Seq: 2, Recipients: []string{"a"}})}
			}},
		{"empty recipient snapshot", func(r *fr045Rig) {}, func(t *testing.T) domain.OutboxEvent {
			return domain.OutboxEvent{Topic: domain.TopicServiceAlert, Payload: payload(t, domain.ServiceAlert{ServiceID: "s1",
				ProjectID: "p1", Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, Seq: 1})}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newFR045Rig(t)
			r.chans.add(r.env.http("a", domain.ChannelSlack))
			c.setup(r)
			ev := c.ev(t)
			ev.ID = "e1"
			r.q.enqueue(ev)
			r.attempt(context.Background())
			if status, _ := r.q.state("e1"); status != "delivered" {
				t.Fatalf("event %s; want the gate to end it", status)
			}
			if reads := r.fs.recordReadsLog(); len(reads) != 0 {
				t.Fatalf("records read %v; want no read for an event a gate ends", reads)
			}
			if n := r.env.received("a"); n != 0 {
				t.Fatalf("%d sends; want none", n)
			}
		})
	}
}

// TestFR045I8AFailedRecordWriteDeliversAndIsCounted — I8, the write: the record write failing does
// not fail the delivery; every target is counted sent, the first write's failure and each target after
// it are counted as write errors and warned about by kind and key, and no second write is tried.
func TestFR045I8AFailedRecordWriteDeliversAndIsCounted(t *testing.T) {
	r := newFR045Rig(t)
	r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.mail("b"), r.env.http("c", domain.ChannelWebhook))
	r.fs.writeErr = errors.New("injected: write refused")
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
	r.attempt(context.Background())
	if status, _ := r.q.state("e1"); status != "delivered" {
		t.Fatalf("event %s; want delivered — a record write never fails a delivery", status)
	}
	if n := len(r.fs.recordWritesLog()); n != 1 {
		t.Fatalf("%d writes tried; want 1 — none after the first failure of the attempt", n)
	}
	if sent, werr := r.metrics.target("channel", "sent"), r.metrics.recErr("write"); sent != 3 || werr != 3 {
		t.Fatalf("sent %d, write errors %d; want every target sent and unrecorded (3, 3)", sent, werr)
	}
	lines := r.logs.lines("outbox_delivery_unrecorded")
	if len(lines) != 3 {
		t.Fatalf("%d unrecorded warnings; want 3:\n%s", len(lines), r.logs.String())
	}
	for i, id := range []string{"a", "b", "c"} {
		for _, f := range []string{`"id":"e1"`, `"topic":"monitor_transition"`, `"kind":"channel"`, `"key":"` + id + `"`, `"level":"WARN"`} {
			if !strings.Contains(lines[i], f) {
				t.Fatalf("warning %q lacks %s", lines[i], f)
			}
		}
	}
}

// TestFR045I8AStalledDatabaseCostsAtMostOneSecond — I8: the database stops answering after the
// channel read; with twenty targets the attempt spends at most one second on records, and every one
// of the twenty is sent to.
func TestFR045I8AStalledDatabaseCostsAtMostOneSecond(t *testing.T) {
	r := newFR045Rig(t)
	var ids []string
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("ch%02d", i)
		ids = append(ids, id)
		r.chans.add(r.env.http(id, domain.ChannelWebhook))
	}
	r.fs.writeBlocks = true
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
	start := time.Now()
	r.attempt(context.Background())
	elapsed := time.Since(start)
	for _, id := range ids {
		if n := r.env.received(id); n != 1 {
			t.Fatalf("%s received %d; want every target sent to once", id, n)
		}
	}
	if status, _ := r.q.state("e1"); status != "delivered" {
		t.Fatalf("event %s; want delivered", status)
	}
	onRecords := r.q.timeOnRecords()
	if onRecords < 900*time.Millisecond || onRecords > 1300*time.Millisecond {
		t.Fatalf("%v spent on records; want the one write's second and nothing more", onRecords)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the attempt took %v; want about one second for its records plus twenty quick sends", elapsed)
	}
	if n := len(r.fs.recordWritesLog()); n != 1 {
		t.Fatalf("%d writes tried; want 1", n)
	}
	if werr := r.metrics.recErr("write"); werr != 20 {
		t.Fatalf("write errors %d; want 20", werr)
	}
}

// TestFR045I10TargetsAreThoseOfTheAttempt — I10: a channel linked between two attempts receives the
// event at the second; a channel that has a record and is then edited is not sent to again.
func TestFR045I10TargetsAreThoseOfTheAttempt(t *testing.T) {
	r := newFR045Rig(t)
	r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.http("b", domain.ChannelWebhook))
	r.env.setRefuse("b", true)
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
	r.attempt(context.Background())
	r.env.setRefuse("b", false)
	r.chans.add(r.env.http("c", domain.ChannelSlack))
	r.chans.edit("a", func(ch *domain.NotificationChannel) {
		ch.Config = map[string]string{"url": r.env.srv.URL + "/a-edited"}
	})
	r.attempt(context.Background())
	if status, attempts := r.q.state("e1"); status != "delivered" || attempts != 2 {
		t.Fatalf("event %s/%d; want delivered at 2", status, attempts)
	}
	if a, ae, b, c := r.env.received("a"), r.env.received("a-edited"), r.env.received("b"), r.env.received("c"); a != 1 || ae != 0 || b != 2 || c != 1 {
		t.Fatalf("a=%d a-edited=%d b=%d c=%d; want a once and never at its new address, b twice, c once", a, ae, b, c)
	}
}

// TestFR045I12EverySubscriberOfALargePageIsMailed — I12: thirty subscribers, a mailer that takes half
// a second each, a first attempt with its ten-second lease — whose delivery budget is eight: all
// thirty are mailed, and the event is delivered.
func TestFR045I12EverySubscriberOfALargePageIsMailed(t *testing.T) {
	if testing.Short() {
		t.Skip("fifteen seconds of mail")
	}
	t.Parallel()
	r := newFR045Rig(t)
	r.q.lease = 10 * time.Second
	r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a")}
	for i := 0; i < 30; i++ {
		r.subs.emails = append(r.subs.emails, fmt.Sprintf("sub%02d@example.org", i))
	}
	r.mailer.delay = 500 * time.Millisecond
	r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
	r.attempt(context.Background())
	for _, to := range r.subs.emails {
		if n := r.mailer.count(to); n != 1 {
			t.Fatalf("%s mailed %d times; want once", to, n)
		}
	}
	if status, attempts := r.q.state("e1"); status != "delivered" || attempts != 1 {
		t.Fatalf("event %s/%d; want delivered at the first attempt", status, attempts)
	}
	// Every acceptance was recorded, the last ones well after the delivery's own budget ended: the
	// records are written on the settling context, never on the delivery's (§4.3). A recorder writing
	// on the delivery's context loses the late ones to its deadline, and they count as write errors.
	if n := len(r.fs.recordsOf("e1")[domain.TargetSubscriber]); n != 30 {
		t.Fatalf("%d subscriber records for e1; want all 30", n)
	}
	if n := r.metrics.recErr("write"); n != 0 {
		t.Fatalf("%d record write errors; want 0:\n%s", n, strings.Join(r.logs.lines("outbox_delivery_unrecorded"), "\n"))
	}
}

// TestFR045D8RefusedRecordIsSentAgainAndNoOtherRecordedTarget — D8 case 1: the record write is
// refused for target A and target B fails in the same attempt; at the retry A is sent to again,
// B too, and C — recorded before A — is not.
func TestFR045D8RefusedRecordIsSentAgainAndNoOtherRecordedTarget(t *testing.T) {
	r := newFR045Rig(t)
	r.chans.add(r.env.http("c", domain.ChannelSlack), r.env.http("a", domain.ChannelWebhook), r.env.mail("b"))
	r.fs.writeHook = func(_ context.Context, _ string, _ domain.DeliveryTargetKind, key string) error {
		if key == "a" {
			return errors.New("injected: record refused")
		}
		return nil
	}
	r.env.setRefuse("b", true)
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
	r.attempt(context.Background())
	r.fs.writeHook = nil
	r.env.setRefuse("b", false)
	r.attempt(context.Background())
	if status, attempts := r.q.state("e1"); status != "delivered" || attempts != 2 {
		t.Fatalf("event %s/%d; want delivered at 2", status, attempts)
	}
	if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 2 || b != 2 || c != 1 {
		t.Fatalf("a=%d b=%d c=%d; want a again (its record was refused), b again, c once", a, b, c)
	}
}

// TestFR045D8StoppedBetweenAcceptanceAndRecord — D8 case 1: targets A, B, C; the store writes A's
// record, then at B's record writes nothing, the worker's process stops and its settling is refused.
// After the lease, a second worker skips A, sends to B again and sends to C.
func TestFR045D8StoppedBetweenAcceptanceAndRecord(t *testing.T) {
	r := newFR045Rig(t)
	r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.mail("b"), r.env.http("c", domain.ChannelWebhook))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	stopped := errors.New("injected: the process stopped")
	r.fs.writeHook = func(_ context.Context, _ string, _ domain.DeliveryTargetKind, key string) error {
		if key == "b" {
			stop()
			return stopped
		}
		return nil
	}
	r.q.markHook = func(string) error { return stopped }
	r.q.failHook = func(string) error { return stopped }
	r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
	r.attempt(ctx)
	if status, _ := r.q.state("e1"); status != "claimed" {
		t.Fatalf("event %s; want it still claimed by the stopped worker", status)
	}
	if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != 1 || c != 0 {
		t.Fatalf("first worker: a=%d b=%d c=%d; want a and b sent, c not reached", a, b, c)
	}

	r.fs.writeHook, r.q.markHook, r.q.failHook = nil, nil, nil
	r.q.expire("e1")
	r.w = r.worker()
	r.attempt(context.Background())
	if status, _ := r.q.state("e1"); status != "delivered" {
		t.Fatalf("event %s; want the second worker to deliver it", status)
	}
	if a, b, c := r.env.received("a"), r.env.received("b"), r.env.received("c"); a != 1 || b != 2 || c != 1 {
		t.Fatalf("after the second worker: a=%d b=%d c=%d; want a skipped, b again, c once", a, b, c)
	}
}

// TestFR045D1LostSettlingSendsNothingAgain — D1: a settling lost after a clean attempt; the lease runs
// out and the event is reclaimed: every target has a record and none is sent to again.
func TestFR045D1LostSettlingSendsNothingAgain(t *testing.T) {
	for _, kind := range []string{"channels", "webhooks and subscribers"} {
		t.Run(kind, func(t *testing.T) {
			r := newFR045Rig(t)
			var ids []string
			if kind == "channels" {
				r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.mail("b"), r.env.http("c", domain.ChannelWebhook))
				ids = []string{"a", "b", "c"}
				r.q.enqueue(fr045NotifyTopics()[0].event(t, "e1", nil))
			} else {
				r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a"), r.env.hook("wh-b")}
				r.subs.emails = []string{"one@example.org", "two@example.org"}
				ids = []string{"wh-a", "wh-b"}
				r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
			}
			r.q.markHook = func(string) error { return errors.New("injected: the settling was lost") }
			r.attempt(context.Background())
			r.q.markHook = nil
			r.q.expire("e1")
			r.attempt(context.Background())
			if status, attempts := r.q.state("e1"); status != "delivered" || attempts != 2 {
				t.Fatalf("event %s/%d; want delivered by the reclaim", status, attempts)
			}
			for _, id := range ids {
				if n := r.env.received(id); n != 1 {
					t.Fatalf("%s received %d; want once", id, n)
				}
			}
			for _, to := range r.subs.emails {
				if n := r.mailer.count(to); n != 1 {
					t.Fatalf("%s mailed %d; want once", to, n)
				}
			}
		})
	}
}

// TestFR045MetricsAndLogsNameTargetsByKindAndKey — §4.4: sent, skipped and failed move per kind; a D6
// id moves neither skipped nor a log line; the debug line of a skip names the event, the topic, the
// kind and the key only.
func TestFR045MetricsAndLogsNameTargetsByKindAndKey(t *testing.T) {
	t.Run("channels and D6", func(t *testing.T) {
		r := newFR045Rig(t)
		r.chans.add(r.env.http("a", domain.ChannelSlack), r.env.http("b", domain.ChannelWebhook), r.env.http("c", domain.ChannelSlack))
		r.env.setRefuse("c", true)
		r.q.enqueue(fr045NotifyTopics()[2].event(t, "e1", []string{"a", "b", "c"})) // a service alert
		r.attempt(context.Background())
		if s, k, f := r.metrics.target("channel", "sent"), r.metrics.target("channel", "skipped"), r.metrics.target("channel", "failed"); s != 2 || k != 0 || f != 1 {
			t.Fatalf("attempt 1: sent %d skipped %d failed %d; want 2, 0, 1", s, k, f)
		}
		r.chans.remove("a") // counted by D6 at the retry: no skip, no line
		r.env.setRefuse("c", false)
		r.attempt(context.Background())
		if s, k, f := r.metrics.target("channel", "sent"), r.metrics.target("channel", "skipped"), r.metrics.target("channel", "failed"); s != 3 || k != 1 || f != 1 {
			t.Fatalf("attempt 2: sent %d skipped %d failed %d; want 3, 1 (b only), 1", s, k, f)
		}
		lines := r.logs.lines("outbox_delivery_skipped")
		if len(lines) != 1 {
			t.Fatalf("%d skip lines; want 1 (b's):\n%s", len(lines), r.logs.String())
		}
		for _, f := range []string{`"level":"DEBUG"`, `"id":"e1"`, `"topic":"service_alert"`, `"kind":"channel"`, `"key":"b"`} {
			if !strings.Contains(lines[0], f) {
				t.Fatalf("skip line %q lacks %s", lines[0], f)
			}
		}
		if r.metrics.recErr("read") != 0 || r.metrics.recErr("write") != 0 {
			t.Fatalf("record errors %v; want none", r.metrics.recErrs)
		}
	})
	t.Run("webhooks and subscribers", func(t *testing.T) {
		r := newFR045Rig(t)
		r.hooks.hooks = []domain.Webhook{r.env.hook("wh-a"), r.env.hook("wh-b")}
		r.subs.emails = []string{"x@example.org", "y@example.org"}
		r.env.setRefuse("wh-b", true)
		r.mailer.setRefuse("y@example.org", true)
		r.q.enqueue(domain.OutboxEvent{ID: "e1", Topic: domain.TopicIncidentEvent, Payload: incidentEvent(t, domain.EventIncidentUpdated, "p1")})
		r.attempt(context.Background())
		r.env.setRefuse("wh-b", false)
		r.mailer.setRefuse("y@example.org", false)
		r.attempt(context.Background())
		for _, kind := range []string{"webhook", "subscriber"} {
			if s, k, f := r.metrics.target(kind, "sent"), r.metrics.target(kind, "skipped"), r.metrics.target(kind, "failed"); s != 2 || k != 1 || f != 1 {
				t.Fatalf("%s: sent %d skipped %d failed %d; want 2, 1, 1", kind, s, k, f)
			}
		}
		lines := r.logs.lines("outbox_delivery_skipped")
		if len(lines) != 2 {
			t.Fatalf("%d skip lines; want 2:\n%s", len(lines), r.logs.String())
		}
		if !strings.Contains(r.logs.String(), `"key":"`+domain.SubscriberTargetKey("x@example.org")+`"`) {
			t.Fatalf("the subscriber's skip line does not carry the hash:\n%s", r.logs.String())
		}
	})
}
