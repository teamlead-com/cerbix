package domain

import "time"

// FR-048 (func-incident-order-per-target): the two values the outbox store hands the worker for an
// incident's per-target order — the read of D8 and the outcome of D5's settling. They live here so the
// worker can use them without importing the store.

// IncidentOrderRead is D8's read, taken in one statement immediately before an incident_event's
// fan-out: the event's own records and every earlier unfinished event of its incident.
type IncidentOrderRead struct {
	// Own is the event's own records (FR-045): the targets that accepted it. Never nil; empty for an
	// event without records or without a row.
	Own DeliveredTargets
	// Earlier is every incident_event of the same incident that comes before the event in D1's order
	// `(COALESCE(seq, 0), created_at, id)` and whose status is not 'delivered' (pending, either class,
	// or dead), in that order. Empty when there is none, and for an event that is not an
	// incident_event.
	Earlier []EarlierIncidentEvent
}

// EarlierIncidentEvent is one earlier unfinished event of an incident, as D8 reads it.
type EarlierIncidentEvent struct {
	ID string
	// Status is the row's status at the read: 'pending', 'pending_fenced' or 'dead'.
	Status    string
	CreatedAt time.Time
	// Seq is the payload's `seq`, 0 when the payload carries none — the first key of D1's order.
	Seq int64
	// Payload is the row's whole payload, as stored.
	Payload []byte
	// Delivered is its records: the targets that accepted it. Never nil; empty when it has none.
	Delivered DeliveredTargets
}

// HeldOutcome is what D5's settling made of an attempt that held targets and failed nowhere.
type HeldOutcome string

const (
	// HeldClaimLost: the claim token no longer matched — another worker re-claimed the row, or it was
	// settled already. Nothing was changed.
	HeldClaimLost HeldOutcome = "claim_lost"
	// HeldWaiting: at least one holding event is still pending. The event stays pending in its class,
	// its attempt given back, due five seconds after the latest of now() and the earliest backoff end
	// among the pending holding events.
	HeldWaiting HeldOutcome = "held"
	// HeldDead: no holding event is pending and at least one is dead. The event is parked dead at once.
	HeldDead HeldOutcome = "dead"
	// HeldReleased: every holding event is delivered, or gone. The event stays pending in its class,
	// its attempt given back, due at once, with an empty last_error.
	HeldReleased HeldOutcome = "released"
)

// HeldSettlement is what D5's settling returns: the outcome and, unless the claim was lost, the
// event's row as the statement left it.
type HeldSettlement struct {
	Outcome HeldOutcome
	// Attempts is the event's `attempts` as stored after the settling: the claim's attempt given back.
	Attempts int
	// LastError is the `last_error` the settling wrote: D5's sentence for HeldWaiting and HeldDead,
	// empty for HeldReleased.
	LastError string
	// HoldingEvent is the id the sentence names — the earliest, by D1's order, of the holding events
	// whose status at the settling was not 'delivered' (for HeldDead, the earliest dead one). Empty for
	// HeldReleased and HeldClaimLost.
	HoldingEvent string
	// HoldingSeq is that event's payload `seq`, 0 when it carries none.
	HoldingSeq int64
}
