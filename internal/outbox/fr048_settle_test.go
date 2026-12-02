package outbox

// FR-048 D5 at the worker, over fakeStore: what process does with each outcome of the settling of an
// attempt that failed nowhere and held targets — and that it never settles such an attempt as
// delivered or failed.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// heldAsker is a WebhookDeliverer that asks the recorder whether each of its webhooks is held and
// sends to none: every question it asks is answered from D8's read.
type heldAsker struct{ hooks []string }

func (h heldAsker) Deliver(ctx context.Context, _ domain.IncidentEvent) error {
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, id := range h.hooks {
		if rec != nil && !rec.Skip(domain.TargetWebhook, id) {
			rec.Held(domain.TargetWebhook, id)
		}
	}
	return nil
}

func TestAHeldAttemptIsSettledByD5AndNeverAsDeliveredOrFailed(t *testing.T) {
	payload, err := json.Marshal(domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 2,
		Incident: domain.Incident{ID: "inc-1", ProjectID: "p1"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		answer   domain.HeldSettlement
		settle   error
		wantLine string // the one line the settling logs; "" for none
		wantDead int
	}{
		{"held", domain.HeldSettlement{Outcome: domain.HeldWaiting, HoldingEvent: "e1"}, nil, "outbox_event_held", 0},
		{"dead", domain.HeldSettlement{Outcome: domain.HeldDead, HoldingEvent: "e1", LastError: "held: …"}, nil, "outbox_dead", 1},
		{"released", domain.HeldSettlement{Outcome: domain.HeldReleased}, nil, "", 0},
		{"claim lost", domain.HeldSettlement{Outcome: domain.HeldClaimLost}, nil, "outbox_cas_lost", 0},
		{"the settling fails", domain.HeldSettlement{}, errors.New("conn reset"), "outbox_settle_held_failed", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := &fakeStore{pending: []domain.OutboxEvent{{ID: "e2", Topic: domain.TopicIncidentEvent, Payload: payload, ClaimToken: "t"}}}
			// e1 is earlier and unfinished; w1 has its record, w2 does not; e0 is earlier too and w2
			// lacks it as well — both are holding events, in D1's order.
			fs.seedEarlier("e2",
				domain.EarlierIncidentEvent{ID: "e0", Status: "pending_fenced", Payload: payload, Delivered: domain.DeliveredTargets{}},
				domain.EarlierIncidentEvent{ID: "e1", Status: "dead", Payload: payload,
					Delivered: domain.DeliveredTargets{domain.TargetWebhook: {"w1": {}}}})
			fs.heldAnswer, fs.heldErr = c.answer, c.settle
			logs := &lockedBuffer{}
			m := &fakeMetrics{}
			w := New(fs, heldAsker{hooks: []string{"w1", "w2"}}, nil, m, slog.New(slog.NewJSONHandler(logs, nil)))
			w.drain(context.Background())
			if strings.Join(fs.heldSettles, " ") != "e2|2|e0,e1" {
				t.Fatalf("settlings %v; want e2 with 2 held targets and holding events e0, e1", fs.heldSettles)
			}
			if len(fs.delivered) != 0 || len(fs.failed) != 0 {
				t.Fatalf("delivered %v, failed %v; a held attempt is settled by D5 alone", fs.delivered, fs.failed)
			}
			for _, line := range []string{"outbox_event_held", "outbox_dead", "outbox_cas_lost", "outbox_settle_held_failed", "outbox_delivered"} {
				want := 0
				if line == c.wantLine {
					want = 1
				}
				if n := len(logs.lines(line)); n != want {
					t.Fatalf("%d %s lines; want %d\n%s", n, line, want, logs.String())
				}
			}
			if m.dead != c.wantDead || m.delivered != 0 {
				t.Fatalf("dead %d, delivered %d; want dead %d, delivered 0", m.dead, m.delivered, c.wantDead)
			}
		})
	}
}

// subscriberProbe is a WebhookDeliverer that asks the recorder the two subscriber questions of FR-048
// — is the subscriber with key "k" held (D1), and does an earlier unfinished event address subscribers
// (D7) — and keeps the answers.
type subscriberProbe struct{ held, addressed *bool }

func (p subscriberProbe) Deliver(ctx context.Context, _ domain.IncidentEvent) error {
	rec := domain.DeliveryRecorderFrom(ctx)
	*p.addressed = rec.EarlierUnfinishedAddresses(domain.TargetSubscriber)
	*p.held = rec.Held(domain.TargetSubscriber, "k")
	return nil
}

// FR-048 D2 read with D8's fail-closed rule: an earlier unfinished event whose payload cannot be
// decoded is taken to address subscribers — the subscriber fan-out's own test cannot clear it — so a
// subscriber without a record of it is held, and the bare question answers true, so D7 applies. A
// decodable rise below critical, by contrast, addresses no subscriber.
func TestAnEarlierEventWhosePayloadDoesNotDecodeHoldsSubscribers(t *testing.T) {
	later, err := json.Marshal(domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 2,
		Incident: domain.Incident{ID: "inc-1", ProjectID: "p1"}})
	if err != nil {
		t.Fatal(err)
	}
	rise, err := json.Marshal(domain.IncidentEvent{Type: domain.EventIncidentUpdated, Seq: 1,
		Incident: domain.Incident{ID: "inc-1", ProjectID: "p1"}, ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMinor, To: domain.ImpactMajor}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		payload []byte
		want    bool
	}{
		{"undecodable payload", []byte(`{"incident":{"id":"inc-1"},"seq":"not a number"}`), true},
		{"rise below critical", rise, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := &fakeStore{pending: []domain.OutboxEvent{{ID: "e2", Topic: domain.TopicIncidentEvent, Payload: later, ClaimToken: "t"}}}
			fs.seedEarlier("e2", domain.EarlierIncidentEvent{ID: "e1", Status: "pending_fenced", Seq: 1, Payload: c.payload,
				Delivered: domain.DeliveredTargets{}})
			var held, addressed bool
			w := New(fs, subscriberProbe{held: &held, addressed: &addressed}, nil, &fakeMetrics{},
				slog.New(slog.NewJSONHandler(&lockedBuffer{}, nil)))
			w.drain(context.Background())
			if held != c.want || addressed != c.want {
				t.Fatalf("Held(subscriber) = %v, EarlierUnfinishedAddresses(subscriber) = %v; want both %v", held, addressed, c.want)
			}
		})
	}
}
