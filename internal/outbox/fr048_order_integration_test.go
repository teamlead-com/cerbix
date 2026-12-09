package outbox

// FR-048 / NFR-041 through the real worker, the real fan-out and HTTP receivers on a real database
// (docs/specs/func-incident-order-per-target.md §6, the third row): invariants I1–I5, I7–I10, I12,
// and the operator's view of §4.3 — the metric's `held`, the three log lines, a subscriber named by its
// hash only.

import (
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// fr048Opened is the scenario I1–I4 start from: webhooks bad (refusing) and good (a project's second
// webhook, or the organisation's), subscriber s; the opening's first attempt fails at bad alone; the
// resolution is enqueued while the opening waits for its backoff, and its first attempt is run.
type fr048Opened struct {
	r            *fr048Rig
	open, closed string
}

const fr048Sub = "ann@example.org"

func newFR048Opened(t *testing.T, goodOrgWide bool) fr048Opened {
	t.Helper()
	r := newFR048Rig(t)
	r.webhook("bad", false)
	r.webhook("good", goodOrgWide)
	r.subscriber(fr048Sub)
	r.rx.setRefuse("bad", true)
	o := fr048Opened{r: r}
	o.open = r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
	r.attempt()
	if w := r.row(o.open); !w.pending() || w.attempts != 1 || w.dueNow {
		t.Fatalf("the opening after its first attempt: %+v; want pending in its backoff", w)
	}
	o.closed = r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
	r.attempt()
	return o
}

// I1: one webhook fails the opening; a second webhook — the project's, and in a second case the
// organisation's — and a subscriber accept it. The resolution, enqueued while the opening waits for its
// backoff, is sent to them at its first attempt and not to the failing webhook; the event is held, its
// attempts as before the claim, its token null, D5's sentence in last_error.
func TestAResolutionGoesToEveryTargetThatAcceptedTheOpeningAndIsHeldForTheOneThatDidNot(t *testing.T) {
	for _, c := range []struct {
		name    string
		orgWide bool
	}{{"second project webhook", false}, {"organisation-wide webhook", true}} {
		t.Run(c.name, func(t *testing.T) {
			o := newFR048Opened(t, c.orgWide)
			r := o.r
			if got := r.rx.sent("bad"); !sameSeqs(got, seqs(1)) {
				t.Fatalf("the failing webhook was sent %v; want the opening alone — it never accepted it, so the resolution waits (D1)", got)
			}
			for _, name := range []string{"good", fr048Sub} {
				if got := r.rx.accepted(name); !sameSeqs(got, seqs(1, 2)) {
					t.Fatalf("%s accepted %v; want the opening and the resolution at its first attempt", name, got)
				}
			}
			w := r.row(o.closed)
			if !w.pending() || w.attempts != 0 || !w.noToken || w.lastErr != heldSentence(1, o.open, 1) {
				t.Fatalf("the resolution after its first attempt: %+v; want held — pending, attempts 0, no token, %q",
					w, heldSentence(1, o.open, 1))
			}
			r.rx.inOrder(t, 1, 2)
		})
	}
}

// I2: when the failing webhook then accepts the opening, the resolution's next attempt sends to it
// alone and the event is delivered. It never received the resolution before the opening.
func TestOnceTheWebhookAcceptsTheOpeningTheResolutionGoesToItAlone(t *testing.T) {
	o := newFR048Opened(t, false)
	r := o.r
	r.rx.setRefuse("bad", false)
	r.due(o.open)
	r.attempt()
	if w := r.row(o.open); w.status != "delivered" {
		t.Fatalf("the opening: %+v; want delivered", w)
	}
	r.due(o.closed)
	r.attempt()
	if w := r.row(o.closed); w.status != "delivered" {
		t.Fatalf("the resolution: %+v; want delivered", w)
	}
	if got := r.rx.accepted("bad"); !sameSeqs(got, seqs(1, 2)) {
		t.Fatalf("the webhook accepted %v; want the opening, then the resolution", got)
	}
	for _, name := range []string{"good", fr048Sub} {
		if got := r.rx.sent(name); !sameSeqs(got, seqs(1, 2)) {
			t.Fatalf("%s was sent %v; want each event once — nobody but the held webhook is sent the resolution again", name, got)
		}
	}
	r.rx.inOrder(t, 1, 2)
}

// I3: when the opening dies, the resolution is parked dead at its next attempt, sending to nobody,
// with D5's sentence naming the opening and its seq; delivered_targets counts those it reached;
// cerbix_outbox_dead_total rises by one.
func TestWhenTheOpeningDiesTheResolutionIsParkedDeadNamingIt(t *testing.T) {
	o := newFR048Opened(t, false)
	r := o.r
	r.kill(o.open)
	r.due(o.open)
	r.attempt()
	if w := r.row(o.open); w.status != "dead" {
		t.Fatalf("the opening: %+v; want dead", w)
	}
	before := r.scrape("cerbix_outbox_dead_total")
	sentBefore := len(r.rx.sent("bad")) + len(r.rx.sent("good")) + len(r.rx.sent(fr048Sub))
	r.due(o.closed)
	r.attempt()
	w := r.row(o.closed)
	if w.status != "dead" || w.attempts != 0 || w.lastErr != deadSentence(1, o.open, 1) {
		t.Fatalf("the resolution: %+v; want parked dead, attempts 0, %q", w, deadSentence(1, o.open, 1))
	}
	if after := len(r.rx.sent("bad")) + len(r.rx.sent("good")) + len(r.rx.sent(fr048Sub)); after != sentBefore {
		t.Fatalf("the attempt that parked it sent %d requests or mails; want none", after-sentBefore)
	}
	if v := r.deadView(o.closed); v.DeliveredTargets != 2 {
		t.Fatalf("delivered_targets = %d; want 2, the webhook and the subscriber it reached", v.DeliveredTargets)
	}
	if got := r.scrape("cerbix_outbox_dead_total"); got != before+1 {
		t.Fatalf("cerbix_outbox_dead_total %d → %d; want one more for the event parked while held", before, got)
	}
}

// I4 (the worker's side): replaying either dead event of the incident sets both pending; once the
// webhook answers it receives the opening and then the resolution, and nobody else is sent either again.
// A dead event of another incident is not touched.
func TestOneReplayDeliversTheIncidentsDeadChainInOrder(t *testing.T) {
	for _, which := range []string{"the opening", "the resolution"} {
		t.Run("replaying "+which, func(t *testing.T) {
			o := newFR048Opened(t, false)
			r := o.r
			r.kill(o.open)
			r.due(o.open)
			r.attempt()
			r.due(o.closed)
			r.attempt()
			if a, b := r.row(o.open), r.row(o.closed); a.status != "dead" || b.status != "dead" {
				t.Fatalf("before the replay: opening %+v, resolution %+v; want both dead", a, b)
			}
			other := r.p.enqueue(domain.TopicIncidentEvent, domain.IncidentEvent{Type: domain.EventIncidentOpened, Seq: 1,
				Incident: domain.Incident{ID: "00000000-0000-0000-0000-0000000f0499", ProjectID: r.p.project}}, 0)
			r.p.exec(`UPDATE outbox_events SET status = 'dead', attempts = 10 WHERE id = $1`, other)

			named := o.open
			if which == "the resolution" {
				named = o.closed
			}
			if _, err := r.p.st.ReplayDeadOutbox(r.ctx(), named, fixtureAuditActor); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{o.open, o.closed} {
				if w := r.row(id); !w.pending() || w.attempts != 0 {
					t.Fatalf("%s after one replay: %+v; want pending, attempts 0 (D6)", id, w)
				}
			}
			r.rx.setRefuse("bad", false)
			r.attempt()
			r.attempt()
			for _, id := range []string{o.open, o.closed} {
				if w := r.row(id); w.status != "delivered" {
					t.Fatalf("%s: %+v; want delivered", id, w)
				}
			}
			if got := r.rx.accepted("bad"); !sameSeqs(got, seqs(1, 2)) {
				t.Fatalf("the webhook accepted %v; want the opening, then the resolution", got)
			}
			for _, name := range []string{"good", fr048Sub} {
				if got := r.rx.sent(name); !sameSeqs(got, seqs(1, 2)) {
					t.Fatalf("%s was sent %v; want each event once", name, got)
				}
			}
			if w := r.row(other); w.status != "dead" {
				t.Fatalf("a dead event of another incident: %+v; want it left dead", w)
			}
			r.rx.inOrder(t, 1, 2)
		})
	}
}

// I5: three events — opening, update, resolution — with one webhook failing the opening: the healthy
// targets receive all three in order without waiting for a backoff; the failing one receives none until
// the opening, then all three in order.
func TestHealthyTargetsGetEveryEventAtOnceAndTheFailingOneGetsThemAllInOrderLater(t *testing.T) {
	r := newFR048Rig(t)
	r.webhook("bad", false)
	r.webhook("good", false)
	r.subscriber(fr048Sub)
	r.rx.setRefuse("bad", true)
	ids := []string{r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))}
	r.attempt()
	ids = append(ids, r.enqueue(r.event(domain.EventIncidentUpdated, 2, nil)))
	r.attempt()
	ids = append(ids, r.enqueue(r.event(domain.EventIncidentResolved, 3, nil)))
	r.attempt()
	for _, name := range []string{"good", fr048Sub} {
		if got := r.rx.accepted(name); !sameSeqs(got, seqs(1, 2, 3)) {
			t.Fatalf("%s accepted %v; want all three, each at its first attempt", name, got)
		}
	}
	if got := r.rx.sent("bad"); !sameSeqs(got, seqs(1)) {
		t.Fatalf("the failing webhook was sent %v; want only the opening's failed attempt", got)
	}
	// The resolution is held by both earlier events; the sentence names the earliest.
	if w := r.row(ids[2]); w.lastErr != heldSentence(1, ids[0], 1) {
		t.Fatalf("the resolution: %+v; want %q", w, heldSentence(1, ids[0], 1))
	}
	r.rx.setRefuse("bad", false)
	for _, id := range ids {
		r.due(id)
	}
	for i := 0; i < 3; i++ {
		r.attempt()
	}
	for _, id := range ids {
		if w := r.row(id); w.status != "delivered" {
			t.Fatalf("%s: %+v; want delivered", id, w)
		}
	}
	if got := r.rx.accepted("bad"); !sameSeqs(got, seqs(1, 2, 3)) {
		t.Fatalf("the failing webhook accepted %v; want 1, 2, 3", got)
	}
	r.rx.inOrder(t, 1, 2, 3)
}

// I7: a subscriber whose mail for a delivered event failed, and a webhook created after an event was
// delivered, are not held. A webhook created while the opening is pending is held until the opening's
// retry reaches it, then receives both in order.
func TestOnlyAnUnfinishedEarlierEventHoldsATarget(t *testing.T) {
	t.Run("after a delivered event", func(t *testing.T) {
		r := newFR048Rig(t)
		r.webhook("old", false)
		r.subscriber(fr048Sub)
		r.rx.setRefuse(fr048Sub, true)
		open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
		r.attempt()
		if w := r.row(open); w.status != "delivered" {
			t.Fatalf("the opening: %+v; want delivered — a failed mail does not fail it", w)
		}
		r.rx.setRefuse(fr048Sub, false)
		r.webhook("new", false)
		closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
		r.attempt()
		if w := r.row(closed); w.status != "delivered" {
			t.Fatalf("the resolution: %+v; want delivered at its first attempt", w)
		}
		if got := r.rx.accepted(fr048Sub); !sameSeqs(got, seqs(2)) {
			t.Fatalf("the subscriber whose mail of the delivered opening failed accepted %v; want the resolution", got)
		}
		if got := r.rx.accepted("new"); !sameSeqs(got, seqs(2)) {
			t.Fatalf("the webhook created after the opening was delivered accepted %v; want the resolution", got)
		}
	})
	t.Run("created while the opening is pending", func(t *testing.T) {
		r := newFR048Rig(t)
		r.webhook("bad", false)
		r.rx.setRefuse("bad", true)
		open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
		r.attempt()
		r.webhook("new", false)
		closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
		r.attempt()
		if got := r.rx.sent("new"); len(got) != 0 {
			t.Fatalf("the new webhook was sent %v while the opening is pending; want nothing — it has not accepted the opening", got)
		}
		if w := r.row(closed); w.lastErr != heldSentence(2, open, 1) {
			t.Fatalf("the resolution: %+v; want %q", w, heldSentence(2, open, 1))
		}
		r.rx.setRefuse("bad", false)
		r.due(open)
		r.attempt()
		r.due(closed)
		r.attempt()
		if w := r.row(closed); w.status != "delivered" {
			t.Fatalf("the resolution: %+v; want delivered", w)
		}
		if got := r.rx.accepted("new"); !sameSeqs(got, seqs(1, 2)) {
			t.Fatalf("the new webhook accepted %v; want the opening, then the resolution", got)
		}
		r.rx.inOrder(t, 1, 2)
	})
}

// I8: an impact rise below critical, pending for a webhook, holds no subscriber: the next event is
// mailed at its first attempt. A rise to critical in the same place holds them. (The subscriber
// subscribes after the rise's first attempt, so it has no record of it either way.)
func TestARiseBelowCriticalHoldsNoSubscriber(t *testing.T) {
	for _, c := range []struct {
		to       domain.IncidentImpact
		wantMail bool
	}{{domain.ImpactMajor, true}, {domain.ImpactCritical, false}} {
		t.Run("rise to "+string(c.to), func(t *testing.T) {
			r := newFR048Rig(t)
			r.webhook("bad", false)
			r.rx.setRefuse("bad", true)
			rise := r.enqueue(r.event(domain.EventIncidentUpdated, 1, &domain.ImpactRaise{From: domain.ImpactMinor, To: c.to}))
			r.attempt()
			r.subscriber(fr048Sub)
			next := r.enqueue(r.event(domain.EventIncidentUpdated, 2, nil))
			r.attempt()
			got := r.rx.accepted(fr048Sub)
			if c.wantMail && !sameSeqs(got, seqs(2)) {
				t.Fatalf("the subscriber accepted %v; want the next event at its first attempt — a rise below critical is not addressed to subscribers (D2)", got)
			}
			if !c.wantMail && len(got) != 0 {
				t.Fatalf("the subscriber accepted %v; want nothing — a rise to critical is addressed to subscribers and holds them (D2)", got)
			}
			want := heldSentence(1, rise, 1)
			if !c.wantMail {
				want = heldSentence(2, rise, 1)
			}
			if w := r.row(next); w.lastErr != want {
				t.Fatalf("the next event: %+v; want %q", w, want)
			}
		})
	}
}

// I9: a held webhook deleted or disabled is no longer a target: an event held by it alone is delivered
// at its next attempt.
func TestAHeldWebhookThatIsGoneHoldsNothing(t *testing.T) {
	for _, how := range []string{"deleted", "disabled"} {
		t.Run(how, func(t *testing.T) {
			o := newFR048Opened(t, false)
			r := o.r
			var err error
			if how == "deleted" {
				err = r.p.st.DeleteWebhook(r.ctx(), r.hookIDs["bad"], fixtureAuditActor)
			} else {
				err = r.p.st.SetWebhookEnabled(r.ctx(), r.hookIDs["bad"], false, fixtureAuditActor)
			}
			if err != nil {
				t.Fatal(err)
			}
			r.due(o.closed)
			r.attempt()
			if w := r.row(o.closed); w.status != "delivered" {
				t.Fatalf("the resolution: %+v; want delivered — the webhook that held it is no longer a target", w)
			}
			if got := r.rx.sent("bad"); !sameSeqs(got, seqs(1)) {
				t.Fatalf("the %s webhook was sent %v; want only the opening's failed attempt", how, got)
			}
		})
	}
}

// I10: a subscriber whose mail for the pending opening failed is held for the resolution until the
// opening is delivered, and then mailed it. With the opening dead and its failing webhook deleted, that
// subscriber alone parks the resolution dead; one replay delivers both events and leaves nothing dead.
func TestASubscriberWithoutARecordOfAnUnfinishedOpeningIsHeld(t *testing.T) {
	setup := func(t *testing.T) (*fr048Rig, string, string) {
		r := newFR048Rig(t)
		r.webhook("bad", false)
		r.webhook("good", false)
		r.subscriber(fr048Sub)
		r.rx.setRefuse("bad", true)
		r.rx.setRefuse(fr048Sub, true)
		open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
		r.attempt()
		closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
		r.attempt()
		if got := r.rx.sent(fr048Sub); !sameSeqs(got, seqs(1)) {
			t.Fatalf("the subscriber was sent %v; want only the opening's failed mail — it is held for the resolution", got)
		}
		return r, open, closed
	}
	t.Run("until the opening is delivered", func(t *testing.T) {
		r, open, closed := setup(t)
		r.rx.setRefuse("bad", false)
		r.due(open)
		r.attempt() // the subscriber's mail fails again; the opening is delivered all the same
		if w := r.row(open); w.status != "delivered" {
			t.Fatalf("the opening: %+v; want delivered", w)
		}
		r.rx.setRefuse(fr048Sub, false)
		r.due(closed)
		r.attempt()
		if w := r.row(closed); w.status != "delivered" {
			t.Fatalf("the resolution: %+v; want delivered", w)
		}
		if got := r.rx.sent(fr048Sub); !sameSeqs(got, seqs(1, 1, 2)) {
			t.Fatalf("the subscriber was sent %v; want the opening twice (failed), then the resolution", got)
		}
	})
	t.Run("alone behind a dead opening", func(t *testing.T) {
		r, open, closed := setup(t)
		r.kill(open)
		r.due(open)
		r.attempt()
		if err := r.p.st.DeleteWebhook(r.ctx(), r.hookIDs["bad"], fixtureAuditActor); err != nil {
			t.Fatal(err)
		}
		r.due(closed)
		r.attempt()
		if w := r.row(closed); w.status != "dead" || w.lastErr != deadSentence(1, open, 1) {
			t.Fatalf("the resolution: %+v; want parked dead by the subscriber alone, %q", w, deadSentence(1, open, 1))
		}
		r.rx.setRefuse(fr048Sub, false)
		if _, err := r.p.st.ReplayDeadOutbox(r.ctx(), closed, fixtureAuditActor); err != nil {
			t.Fatal(err)
		}
		r.attempt()
		r.attempt()
		for _, id := range []string{open, closed} {
			if w := r.row(id); w.status != "delivered" {
				t.Fatalf("%s: %+v; want delivered after one replay", id, w)
			}
		}
		if n := r.deadCount(); n != 0 {
			t.Fatalf("%d dead events left; want none", n)
		}
		if got := r.rx.accepted(fr048Sub); !sameSeqs(got, seqs(1, 2)) {
			t.Fatalf("the subscriber accepted %v; want the opening, then the resolution", got)
		}
		r.rx.inOrder(t, 1, 2)
	})
}

// I12: a mixed attempt — some targets held and one webhook failing the later event itself — is a
// failure: the attempt is spent, there is no outbox_event_held line. A webhook failure and an unreadable
// subscriber list in one attempt: the error names both.
func TestAMixedAttemptIsAFailure(t *testing.T) {
	t.Run("held and failed", func(t *testing.T) {
		r := newFR048Rig(t)
		r.webhook("bad", false)
		flaky := r.webhook("flaky", false)
		r.rx.setRefuse("bad", true)
		r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
		r.attempt()
		r.rx.setRefuse("flaky", true)
		closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
		r.attempt()
		w := r.row(closed)
		if !w.pending() || w.attempts != 1 || !strings.Contains(w.lastErr, "webhook "+flaky) || strings.HasPrefix(w.lastErr, "held:") {
			t.Fatalf("the resolution: %+v; want a failure — attempts 1, the flaky webhook's error", w)
		}
		if got := r.rx.sent("bad"); !sameSeqs(got, seqs(1)) {
			t.Fatalf("the held webhook was sent %v; want the opening only", got)
		}
		if n := len(r.logLines("outbox_event_held")); n != 0 {
			t.Fatalf("%d outbox_event_held lines; want none for a failed attempt", n)
		}
	})
	t.Run("webhook failure and an unreadable subscriber list", func(t *testing.T) {
		r := newFR048Rig(t)
		r.webhook("bad", false)
		flaky := r.webhook("flaky", false)
		r.subscriber(fr048Sub)
		r.rx.setRefuse("bad", true)
		r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
		r.attempt()
		subs := &fr048Subscribers{st: r.p.st}
		subs.fail.Store(true)
		r.p.w = r.worker(r.p.st, subs)
		r.rx.setRefuse("flaky", true)
		closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
		r.attempt()
		w := r.row(closed)
		if !w.pending() || w.attempts != 1 || !strings.Contains(w.lastErr, "webhook "+flaky) || !strings.Contains(w.lastErr, "subscriber list") {
			t.Fatalf("the resolution: %+v; want a failure whose error names the webhook and the subscriber list", w)
		}
	})
}

// §4.3: the metric's held value in the scrape; outbox_delivery_held at debug for each held target with
// id, topic, kind and key — a subscriber by its hash, never its address; outbox_event_held at info once
// per attempt settled held with id, topic, held_targets and holding_event; outbox_dead with D5's
// sentence and the attempts as stored for an event parked while held.
func TestHeldTargetsAreCountedAndLoggedByKindAndKeyOnly(t *testing.T) {
	r := newFR048Rig(t)
	bad := r.webhook("bad", false)
	r.webhook("good", false)
	r.subscriber(fr048Sub)
	r.rx.setRefuse("bad", true)
	r.rx.setRefuse(fr048Sub, true)
	open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
	r.attempt()
	closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
	r.attempt()

	for _, c := range []struct {
		kind string
		want int
	}{{"webhook", 1}, {"subscriber", 1}, {"channel", 0}} {
		if got := r.scrape(`cerbix_outbox_target_deliveries_total{kind="` + c.kind + `",result="held"}`); got != c.want {
			t.Fatalf("held %s = %d in the scrape; want %d", c.kind, got, c.want)
		}
	}
	lines := r.logLines("outbox_delivery_held")
	keys := map[string]bool{}
	for _, l := range lines {
		if l["level"] != "DEBUG" || l["id"] != closed || l["topic"] != domain.TopicIncidentEvent {
			t.Fatalf("outbox_delivery_held line %v; want debug, id %s, topic incident_event", l, closed)
		}
		keys[l["kind"].(string)+"|"+l["key"].(string)] = true
	}
	if len(lines) != 2 || !keys["webhook|"+bad] || !keys["subscriber|"+domain.SubscriberTargetKey(fr048Sub)] {
		t.Fatalf("outbox_delivery_held lines %v; want one for the webhook by id and one for the subscriber by hash", lines)
	}
	held := r.logLines("outbox_event_held")
	if len(held) != 1 || held[0]["level"] != "INFO" || held[0]["id"] != closed || held[0]["topic"] != domain.TopicIncidentEvent ||
		held[0]["held_targets"] != float64(2) || held[0]["holding_event"] != open {
		t.Fatalf("outbox_event_held lines %v; want one at info: id %s, held_targets 2, holding_event %s", held, closed, open)
	}

	r.kill(open)
	r.due(open)
	r.attempt()
	r.due(closed)
	r.attempt()
	var parked []map[string]any
	for _, l := range r.logLines("outbox_dead") {
		if l["id"] == closed {
			parked = append(parked, l)
		}
	}
	if len(parked) != 1 || parked[0]["error"] != deadSentence(2, open, 1) || parked[0]["attempts"] != float64(0) ||
		parked[0]["topic"] != domain.TopicIncidentEvent {
		t.Fatalf("outbox_dead lines of the resolution %v; want one with %q and attempts 0, as stored", parked, deadSentence(2, open, 1))
	}
	if strings.Contains(r.logs.String(), fr048Sub) {
		t.Fatal("a log line names the subscriber's address; a subscriber is named by its hash only")
	}
}
