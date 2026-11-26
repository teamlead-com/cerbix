package outbox

import (
	"context"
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
// It names a target by kind and key only — a subscriber's key is the hash of the address — in every
// log line it writes (§4.4).
type attemptRecorder struct {
	st        Store
	settleCtx context.Context
	logger    *slog.Logger
	metrics   DeliveryRecordMetrics
	eventID   string
	topic     string

	mu  sync.Mutex
	set domain.DeliveredTargets
	// writeBroken: a write of this attempt failed or timed out, and no further write is tried (D9).
	writeBroken bool
}

// withRecorder reads the event's records and returns ctx carrying the attempt's recorder. It is called
// immediately before a text fan-out, after every gate (§4.3). A failed read is logged and counted and
// returned: the caller sends to no text target (D9). ctx is the read's — the delivery's — context;
// settleCtx, the caller's unbounded one, is what the records are written on.
func (w *Worker) withRecorder(ctx, settleCtx context.Context, e domain.OutboxEvent) (context.Context, error) {
	set, err := w.store.OutboxDeliveredTargets(ctx, e.ID)
	if err != nil {
		w.recMetrics.RecordOutboxDeliveryRecordError("read")
		w.logger.Warn("outbox_delivery_records_unread", "id", e.ID, "topic", e.Topic, "error", err.Error())
		return ctx, fmt.Errorf("outbox: read delivery records: %w", err)
	}
	if set == nil {
		set = domain.DeliveredTargets{}
	}
	r := &attemptRecorder{st: w.store, settleCtx: settleCtx, logger: w.logger, metrics: w.recMetrics,
		eventID: e.ID, topic: e.Topic, set: set}
	return domain.WithDeliveryRecorder(ctx, r), nil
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
