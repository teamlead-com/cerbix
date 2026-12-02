package metrics

import "maps"

// The FR-045 families (docs/specs/func-outbox-per-target.md §4.4): what the outbox did with each text
// target of an event at an attempt, and the outbox_deliveries reads and writes that failed. Both
// label sets are CLOSED and none follows its input — no event, channel, webhook or subscriber, ever —
// so a value outside its set is dropped. Every series is exported from the start, at 0, like
// cerbix_outbox_delivered_total: a rate over "skipped" or "write" must not wait for the first one.

var (
	// outboxTargetKinds are domain.DeliveryTargetKind's three values.
	outboxTargetKinds = []string{"channel", "subscriber", "webhook"}
	// outboxTargetResults: sent (accepted, record written or not), skipped (it had a record), failed,
	// held (FR-048 D1: an earlier unfinished event of its incident has no record for it).
	outboxTargetResults = []string{"failed", "held", "sent", "skipped"}
	// outboxRecordOps: the read of an event's records before a fan-out, the write of one record.
	outboxRecordOps = []string{"read", "write"}
)

type outboxTargetKey struct{ kind, result string }

// outboxDeliveryMetrics is the FR-045 surface as held inside Registry, guarded by Registry.mu.
type outboxDeliveryMetrics struct {
	targets      map[outboxTargetKey]uint64
	recordErrors map[string]uint64 // op → count
}

// RecordOutboxTargetDelivery counts one text target of an outbox event at an attempt:
// cerbix_outbox_target_deliveries_total{kind,result}. Satisfies outbox.DeliveryRecordMetrics.
func (r *Registry) RecordOutboxTargetDelivery(kind, result string) {
	if !inSet(outboxTargetKinds, kind) || !inSet(outboxTargetResults, result) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outboxDelivery.targets == nil {
		r.outboxDelivery.targets = map[outboxTargetKey]uint64{}
	}
	r.outboxDelivery.targets[outboxTargetKey{kind, result}]++
}

// RecordOutboxDeliveryRecordError counts one failed read or write of outbox_deliveries:
// cerbix_outbox_delivery_record_errors_total{op}. Satisfies outbox.DeliveryRecordMetrics.
func (r *Registry) RecordOutboxDeliveryRecordError(op string) {
	if !inSet(outboxRecordOps, op) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outboxDelivery.recordErrors = bumpCount(r.outboxDelivery.recordErrors, op)
}

func inSet(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

func (o outboxDeliveryMetrics) snapshot() outboxDeliveryMetrics {
	return outboxDeliveryMetrics{targets: maps.Clone(o.targets), recordErrors: maps.Clone(o.recordErrors)}
}

// write emits both families with every series, zero included, in a fixed order.
func (o outboxDeliveryMetrics) write(w *prometheusWriter) {
	w.println("# HELP cerbix_outbox_target_deliveries_total Text targets of outbox events by kind and what the attempt did with each: sent (accepted), skipped (already recorded as having it), failed (FR-045), held (not sent: it has not accepted an earlier unfinished event of the same incident, FR-048).")
	w.println("# TYPE cerbix_outbox_target_deliveries_total counter")
	for _, kind := range outboxTargetKinds {
		for _, result := range outboxTargetResults {
			w.printf("cerbix_outbox_target_deliveries_total{kind=%q,result=%q} %d\n", kind, result, o.targets[outboxTargetKey{kind, result}])
		}
	}
	w.println("# HELP cerbix_outbox_delivery_record_errors_total Failed reads of an event's delivery records (nothing was sent to a text target at that attempt) and failed writes of one (the target was sent to and has no record) (FR-045).")
	w.println("# TYPE cerbix_outbox_delivery_record_errors_total counter")
	for _, op := range outboxRecordOps {
		w.printf("cerbix_outbox_delivery_record_errors_total{op=%q} %d\n", op, o.recordErrors[op])
	}
}
