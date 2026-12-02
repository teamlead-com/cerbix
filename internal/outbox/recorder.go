package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// recordWriteTimeout bounds one write of an outbox_deliveries record (FR-045 §4.3): with the settling
// update it fits the leaseHeadroom the lease keeps back.
const recordWriteTimeout = 1 * time.Second

// attemptRecorder is one attempt's domain.DeliveryRecorder (FR-045 §4.3): the event's records read
// before its text fan-out, the store to write new ones to, the settling context they are written on,
// and the log and counters of what the fan-out did with each target. Safe for concurrent use: the
// text half runs in a goroutine of its own beside the phone half.
//
// For an incident_event it also holds D8's read of the earlier unfinished events of the incident and
// answers Held by D1 and D2 (FR-048 §4.2): it counts the targets it held and collects the holding
// events, which the worker settles the attempt by (D5). For every other topic earlier is empty and
// nothing is ever held.
//
// It names a target by kind and key only — a subscriber's key is the hash of the address — in every
// log line it writes (§4.4).
type attemptRecorder struct {
	st        Store
	settleCtx context.Context
	logger    *slog.Logger
	metrics   DeliveryRecordMetrics
	eventID   string
	topic     string
	// earlier is D8's earlier unfinished events of the incident, in D1's order; nil for every topic
	// but incident_event. Read-only after construction.
	earlier []earlierEvent

	mu  sync.Mutex
	set domain.DeliveredTargets
	// writeBroken: a write of this attempt failed or timed out, and no further write is tried (D9).
	writeBroken bool
	// held is what Held answered true for at this attempt: the number of targets and the holding
	// events' ids, each once, in D1's order of first holding (FR-048 D5).
	heldTargets int
	holding     []string
	holdingSeen map[string]bool
}

// earlierEvent is one earlier unfinished event of the incident as Held needs it: its records and
// whether it addresses subscribers (D2). Every earlier event addresses webhooks.
type earlierEvent struct {
	id          string
	delivered   domain.DeliveredTargets
	subscribers bool
}

// addresses is D2: an earlier event holds a target back only if it is addressed to targets of that
// kind — a subscriber unless the event is one the subscriber fan-out does not send, any other kind
// always.
func (e earlierEvent) addresses(kind domain.DeliveryTargetKind) bool {
	return kind != domain.TargetSubscriber || e.subscribers
}

// withRecorder reads the event's records and returns ctx carrying the attempt's recorder, and the
// recorder. It is called immediately before a text fan-out, after every gate (§4.3). A failed read is
// logged and counted and returned: the caller sends to no text target (D9). ctx is the read's — the
// delivery's — context; settleCtx, the caller's unbounded one, is what the records are written on.
//
// For an incident_event the read is D8's (FR-048): the event's own records and every earlier unfinished
// event of its incident, with its payload and records, in one statement — failing closed, counted and
// logged exactly as the read of the records alone.
func (w *Worker) withRecorder(ctx, settleCtx context.Context, e domain.OutboxEvent) (context.Context, *attemptRecorder, error) {
	var set domain.DeliveredTargets
	var earlier []earlierEvent
	var err error
	if e.Topic == domain.TopicIncidentEvent {
		var read domain.IncidentOrderRead
		read, err = w.store.OutboxIncidentOrder(ctx, e.ID)
		set = read.Own
		for _, ev := range read.Earlier {
			earlier = append(earlier, decodeEarlier(ev))
		}
	} else {
		set, err = w.store.OutboxDeliveredTargets(ctx, e.ID)
	}
	if err != nil {
		w.recMetrics.RecordOutboxDeliveryRecordError("read")
		w.logger.Warn("outbox_delivery_records_unread", "id", e.ID, "topic", e.Topic, "error", err.Error())
		return ctx, nil, fmt.Errorf("outbox: read delivery records: %w", err)
	}
	if set == nil {
		set = domain.DeliveredTargets{}
	}
	r := &attemptRecorder{st: w.store, settleCtx: settleCtx, logger: w.logger, metrics: w.recMetrics,
		eventID: e.ID, topic: e.Topic, set: set, earlier: earlier}
	return domain.WithDeliveryRecorder(ctx, r), r, nil
}

// decodeEarlier is an earlier event as Held needs it. D2 is asked of its whole payload, decoded; a
// payload that cannot be decoded is taken to address subscribers too — the subscriber fan-out's own
// test cannot clear it, so it holds, failing closed like the read (D8).
func decodeEarlier(ev domain.EarlierIncidentEvent) earlierEvent {
	out := earlierEvent{id: ev.ID, delivered: ev.Delivered, subscribers: true}
	var payload domain.IncidentEvent
	if err := json.Unmarshal(ev.Payload, &payload); err == nil {
		out.subscribers = payload.AddressesSubscribers()
	}
	return out
}

// Skip reports whether the target has a record; a target that has one is counted skipped and named in
// a debug line.
func (r *attemptRecorder) Skip(kind domain.DeliveryTargetKind, key string) bool {
	r.mu.Lock()
	has := r.set.Has(kind, key)
	r.mu.Unlock()
	if !has {
		return false
	}
	r.metrics.RecordOutboxTargetDelivery(string(kind), "skipped")
	r.logger.Debug("outbox_delivery_skipped", "id", r.eventID, "topic", r.topic, "kind", string(kind), "key", key)
	return true
}

// HasRecord is the bare question: no count, no line (D6).
func (r *attemptRecorder) HasRecord(kind domain.DeliveryTargetKind, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.set.Has(kind, key)
}

// Accepted counts the target sent and writes its record, on the settling context within
// recordWriteTimeout. A write that fails or times out is warned about and counted, and the delivery
// goes on: the target stays sent. After the first such write of the attempt no write is tried — each
// later target is warned about and counted at once, so a database that stopped answering costs the
// attempt one timeout, not one per target.
func (r *attemptRecorder) Accepted(kind domain.DeliveryTargetKind, key string) {
	r.metrics.RecordOutboxTargetDelivery(string(kind), "sent")
	r.mu.Lock()
	r.set.Add(kind, key)
	broken := r.writeBroken
	r.mu.Unlock()
	if broken {
		r.unrecorded(kind, key, errWritesStopped)
		return
	}
	wctx, cancel := context.WithTimeout(r.settleCtx, recordWriteTimeout)
	err := r.st.RecordOutboxDelivery(wctx, r.eventID, kind, key)
	cancel()
	if err != nil {
		r.mu.Lock()
		r.writeBroken = true
		r.mu.Unlock()
		r.unrecorded(kind, key, err)
	}
}

// Failed counts a send to a target of the kind that failed.
func (r *attemptRecorder) Failed(kind domain.DeliveryTargetKind) {
	r.metrics.RecordOutboxTargetDelivery(string(kind), "failed")
}

// errWritesStopped is the error of a record not written because an earlier write of the attempt
// failed.
var errWritesStopped = errors.New("not written: an earlier record write of this attempt failed")

func (r *attemptRecorder) unrecorded(kind domain.DeliveryTargetKind, key string, err error) {
	r.metrics.RecordOutboxDeliveryRecordError("write")
	r.logger.Warn("outbox_delivery_unrecorded", "id", r.eventID, "topic", r.topic, "kind", string(kind), "key", key,
		"error", err.Error())
}

// Held is D1 and D2 (FR-048): true when an earlier unfinished event of the incident that addresses
// targets of the kind has no record for this one. Every such event is a holding event — not only the
// first — and is collected once; the target is counted held and named in a debug line by kind and
// key only.
func (r *attemptRecorder) Held(kind domain.DeliveryTargetKind, key string) bool {
	if len(r.earlier) == 0 {
		return false
	}
	held := false
	r.mu.Lock()
	for _, e := range r.earlier {
		if !e.addresses(kind) || e.delivered.Has(kind, key) {
			continue
		}
		held = true
		if !r.holdingSeen[e.id] {
			if r.holdingSeen == nil {
				r.holdingSeen = map[string]bool{}
			}
			r.holdingSeen[e.id] = true
			r.holding = append(r.holding, e.id)
		}
	}
	if held {
		r.heldTargets++
	}
	r.mu.Unlock()
	if !held {
		return false
	}
	r.metrics.RecordOutboxTargetDelivery(string(kind), "held")
	r.logger.Debug("outbox_delivery_held", "id", r.eventID, "topic", r.topic, "kind", string(kind), "key", key)
	return true
}

// EarlierUnfinishedAddresses is the bare question (D7): no count, no line.
func (r *attemptRecorder) EarlierUnfinishedAddresses(kind domain.DeliveryTargetKind) bool {
	for _, e := range r.earlier {
		if e.addresses(kind) {
			return true
		}
	}
	return false
}

// summary is what the attempt held, for D5's settling.
func (r *attemptRecorder) summary() heldSummary {
	r.mu.Lock()
	defer r.mu.Unlock()
	return heldSummary{targets: r.heldTargets, holding: append([]string(nil), r.holding...)}
}
