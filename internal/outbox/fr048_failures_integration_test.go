package outbox

// FR-048 I11 (docs/specs/func-incident-order-per-target.md §6, "a wrapper over the store that fails the
// read, and one that fails the subscriber list"): D8 fails closed, and D7 fails the attempt only when an
// earlier unfinished event addresses subscribers.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// fr048Subscribers is subscribe.Store over the real store whose read fails while fail is set.
type fr048Subscribers struct {
	st   *store.Store
	fail atomic.Bool
}

func (s *fr048Subscribers) ConfirmedSubscriberEmailsForProject(ctx context.Context, projectID string) ([]string, error) {
	if s.fail.Load() {
		return nil, errors.New("conn reset by peer")
	}
	return s.st.ConfirmedSubscriberEmailsForProject(ctx, projectID)
}

// fr048FailingRead is outbox.Store over the real store whose read of D8 fails while fail is set.
type fr048FailingRead struct {
	*store.Store
	fail  atomic.Bool
	reads atomic.Int32
}

func (s *fr048FailingRead) OutboxIncidentOrder(ctx context.Context, eventID string) (domain.IncidentOrderRead, error) {
	s.reads.Add(1)
	if s.fail.Load() {
		return domain.IncidentOrderRead{}, errors.New("conn reset by peer")
	}
	return s.Store.OutboxIncidentOrder(ctx, eventID)
}

// I11, the read: D8's read fails — nothing is sent, the attempt fails and is counted as a failed record
// read, and the next attempt delivers correctly.
func TestAFailedReadOfTheEarlierEventsSendsNothingAndFailsTheAttempt(t *testing.T) {
	r := newFR048Rig(t)
	r.webhook("bad", false)
	r.webhook("good", false)
	r.subscriber(fr048Sub)
	r.rx.setRefuse("bad", true)
	open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
	r.attempt()

	st := &fr048FailingRead{Store: r.p.st}
	st.fail.Store(true)
	r.p.w = r.worker(st, r.p.st)
	closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
	r.attempt()
	if st.reads.Load() == 0 {
		t.Fatal("the worker never read the earlier events (D8) before the fan-out")
	}
	for _, name := range []string{"bad", "good", fr048Sub} {
		if got := r.rx.sent(name); !sameSeqs(got, seqs(1)) {
			t.Fatalf("%s was sent %v; want nothing of the resolution — the read failed, so nothing is sent (D8)", name, got)
		}
	}
	w := r.row(closed)
	if !w.pending() || w.attempts != 1 || !strings.Contains(w.lastErr, "read delivery records") {
		t.Fatalf("the resolution: %+v; want a failed attempt — attempts 1, the read's error", w)
	}
	if got := r.scrape(`cerbix_outbox_delivery_record_errors_total{op="read"}`); got != 1 {
		t.Fatalf("record read errors = %d; want 1", got)
	}
	if n := len(r.logLines("outbox_delivery_records_unread")); n != 1 {
		t.Fatalf("%d outbox_delivery_records_unread lines; want 1", n)
	}

	st.fail.Store(false)
	r.due(closed)
	r.attempt()
	for _, name := range []string{"good", fr048Sub} {
		if got := r.rx.accepted(name); !sameSeqs(got, seqs(1, 2)) {
			t.Fatalf("%s accepted %v; want the opening, then the resolution", name, got)
		}
	}
	if got := r.rx.sent("bad"); !sameSeqs(got, seqs(1)) {
		t.Fatalf("the failing webhook was sent %v; want it held", got)
	}
	if w := r.row(closed); !w.pending() || w.attempts != 1 || w.lastErr != heldSentence(1, open, 1) {
		t.Fatalf("the resolution: %+v; want held, attempts 1 as before the claim, %q", w, heldSentence(1, open, 1))
	}
}

// I11, the subscriber list: it cannot be read for an event with an earlier unfinished event addressed to
// subscribers — the attempt fails and the event is not marked delivered; without such an earlier event
// it is delivered as before.
func TestAnUnreadableSubscriberListFailsTheAttemptOnlyBehindAnUnfinishedEarlierEvent(t *testing.T) {
	for _, c := range []struct {
		name        string
		openPending bool
	}{{"earlier event unfinished", true}, {"earlier event delivered", false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newFR048Rig(t)
			r.webhook("hook", false)
			r.subscriber(fr048Sub)
			r.rx.setRefuse("hook", c.openPending)
			open := r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
			r.attempt()
			if w := r.row(open); w.pending() != c.openPending {
				t.Fatalf("the opening: %+v; want pending %v", w, c.openPending)
			}
			subs := &fr048Subscribers{st: r.p.st}
			subs.fail.Store(true)
			r.p.w = r.worker(r.p.st, subs)
			r.rx.setRefuse("hook", false)
			closed := r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
			r.attempt()
			w := r.row(closed)
			if c.openPending {
				if !w.pending() || w.attempts != 1 || !strings.Contains(w.lastErr, "subscriber list") {
					t.Fatalf("the resolution: %+v; want a failed attempt naming the subscriber list (D7)", w)
				}
				return
			}
			if w.status != "delivered" {
				t.Fatalf("the resolution: %+v; want delivered as before — no earlier unfinished event addresses subscribers", w)
			}
			if n := len(r.logLines("subscriber_email_failed")); n != 1 {
				t.Fatalf("%d subscriber_email_failed lines; want the list's error logged once, as before", n)
			}
		})
	}
}
