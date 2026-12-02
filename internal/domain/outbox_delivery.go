package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// DeliveryTargetKind is the kind of an outbox event's text target (FR-045 D2): the `target_kind` of
// an `outbox_deliveries` record. The migration's CHECK (outbox_deliveries_kind_check) accepts exactly
// these three.
type DeliveryTargetKind string

const (
	// TargetChannel is a notification channel; its key is the channel's id.
	TargetChannel DeliveryTargetKind = "channel"
	// TargetWebhook is an incident webhook, a project's or an organisation-wide one; its key is the
	// webhook's id.
	TargetWebhook DeliveryTargetKind = "webhook"
	// TargetSubscriber is a status-page subscriber; its key is SubscriberTargetKey of the address.
	TargetSubscriber DeliveryTargetKind = "subscriber"
)

// DeliveredTargets is an event's records by kind: kind → set of keys.
type DeliveredTargets map[DeliveryTargetKind]map[string]struct{}

// Has reports whether the event has a record for the target. A nil set has none.
func (d DeliveredTargets) Has(kind DeliveryTargetKind, key string) bool {
	_, ok := d[kind][key]
	return ok
}

// Add records the target in the set, allocating the kind's set as needed. The set itself must be
// non-nil.
func (d DeliveredTargets) Add(kind DeliveryTargetKind, key string) {
	keys := d[kind]
	if keys == nil {
		keys = map[string]struct{}{}
		d[kind] = keys
	}
	keys[key] = struct{}{}
}

// SubscriberTargetKey is a subscriber's target key (FR-045 D2): the SHA-256, lower-case hex, of the
// address exactly as the fan-out iterates it — not trimmed again and not lower-cased, so two
// spellings that the subscriber list keeps apart are two targets. The table never holds the address.
func SubscriberTargetKey(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:])
}

// DeliveryRecorder is one attempt's view of an outbox event's records (FR-045 §4.3) and, for an
// incident_event, of the records of every earlier unfinished event of its incident (FR-048 D1, D8). The
// outbox worker puts it in the context a text fan-out runs on; the fan-out loops use these six
// operations and no other.
type DeliveryRecorder interface {
	// Skip, for a loop about to send: true when the target has a record. A true answer is counted
	// as skipped and logged at debug level, naming the target by kind and key only.
	Skip(kind DeliveryTargetKind, key string) bool
	// HasRecord is the bare question, with no count and no log line (D6's counting of requested
	// ids the loop did not read).
	HasRecord(kind DeliveryTargetKind, key string) bool
	// Accepted tells the recorder the target accepted the event: it is counted as sent and its record
	// is written. A write that fails is logged and counted; the delivery is not failed for it.
	Accepted(kind DeliveryTargetKind, key string)
	// Failed tells the recorder a send to a target of the kind failed: it is counted as failed.
	Failed(kind DeliveryTargetKind)
	// Held, for a loop about to send, asked after Skip (FR-048 D1, D2): true when an earlier unfinished
	// event of the incident that addresses targets of the kind has no record for this target — the
	// target is not sent to at this attempt and nothing is recorded for it. A true answer is counted as
	// held and logged at debug level, naming the target by kind and key only. Always false for an event
	// that is not an incident_event, and for one without earlier unfinished events.
	Held(kind DeliveryTargetKind, key string) bool
	// EarlierUnfinishedAddresses is the bare question, with no count and no log line, as HasRecord is
	// to Skip: whether an earlier unfinished event of the incident addresses targets of the kind (D2) —
	// asked when the list of those targets cannot be read (D7).
	EarlierUnfinishedAddresses(kind DeliveryTargetKind) bool
}

type deliveryRecorderKey struct{}

// WithDeliveryRecorder returns ctx carrying r.
func WithDeliveryRecorder(ctx context.Context, r DeliveryRecorder) context.Context {
	return context.WithValue(ctx, deliveryRecorderKey{}, r)
}

// DeliveryRecorderFrom returns the recorder in ctx, or nil when there is none (a context without a
// recorder behaves exactly as before FR-045).
func DeliveryRecorderFrom(ctx context.Context) DeliveryRecorder {
	r, _ := ctx.Value(deliveryRecorderKey{}).(DeliveryRecorder)
	return r
}
