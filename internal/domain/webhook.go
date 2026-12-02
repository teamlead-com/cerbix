package domain

import (
	"fmt"
	"strings"
	"time"
)

// Webhook is an outbound subscription: cerbix POSTs a signed JSON payload to URL
// on every incident lifecycle event within its scope (a project, or org-wide when
// ProjectID is empty). Secret is used to HMAC-sign deliveries.
type Webhook struct {
	ID        string `json:"id"`
	OrgID     string `json:"org_id"`
	ProjectID string `json:"project_id,omitempty"`
	URL       string `json:"url"`
	Secret    string `json:"secret,omitempty"` // returned only at creation
	Enabled   bool   `json:"enabled"`
	CreatedBy string `json:"created_by,omitempty"`
	// CreatedByEmail resolves the issuer for display (list endpoint only).
	CreatedByEmail string    `json:"created_by_email,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// Validate enforces webhook invariants.
func (h Webhook) Validate() error {
	if h.OrgID == "" {
		return fmt.Errorf("webhook: org_id is required")
	}
	u := strings.TrimSpace(h.URL)
	if u == "" {
		return fmt.Errorf("webhook: url is required")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return fmt.Errorf("webhook: url must be http(s)")
	}
	return nil
}

// Incident lifecycle event types carried on a webhook delivery.
const (
	EventIncidentOpened   = "incident.opened"
	EventIncidentUpdated  = "incident.updated"
	EventIncidentResolved = "incident.resolved"
)

// IncidentEvent is a lifecycle change delivered to webhook subscribers. Update is
// set for update/resolved events (the timeline entry that caused the change).
type IncidentEvent struct {
	Type     string          `json:"event"`
	Incident Incident        `json:"incident"`
	Update   *IncidentUpdate `json:"update,omitempty"`
	// Seq is this incident's lifecycle sequence, and with `Incident.ID` it is the pair a RECEIVER
	// dedupes and orders on: unique per event, monotonic per incident, and stable across the retries
	// at-least-once delivery guarantees will happen. It lives only in this payload; no column holds it.
	//
	// cerbix orders an incident's events by it for each target (FR-048, D-0293; ties, and payloads
	// without one, by creation). The outbox claims an incident's earliest unfinished event first: an
	// earlier event holds the claim of a later one only while it is pending and either claimed but
	// not settled, or due (D3). Each target receives the incident's events in seq order: a later event
	// is held for a target while an earlier unfinished event addresses that target and has no record
	// of its acceptance there (D1, D2), and is parked dead, naming the dead event that holds it, once
	// nothing holding it is pending (D5). One replay of any of the incident's dead events releases its
	// whole dead chain (D6). That is dispatch order within a live lease, and it stops there: a request
	// whose worker lost its lease mid-flight can still land late, and nothing on this side reaches
	// into a receiver's queue to reorder it.
	//
	// Two different things can be built on this pair, and they are not interchangeable. Keeping the
	// highest seq applied per incident gives CURRENT STATE that cannot regress — a retry is
	// idempotent and a late lower seq is discarded — but the discarded event is gone, so that
	// receiver is always right about now and may never show a step it skipped. Tracking the NEXT
	// expected seq and buffering what runs ahead of it reconstructs the exact history, at the cost of
	// needing a bounded wait: an event can be dead-lettered here and then never arrives at all.
	//
	// Absent (0) on payloads written before the fence existed. Those predate the contract.
	Seq int64 `json:"seq,omitempty"`
	// ImpactRaised is present only on an event that reports an impact raise (FR-042 §4.3 step 5, D16):
	// the from/to pair. Additive and optional, so a receiver that does not know it loses nothing.
	ImpactRaised *ImpactRaise `json:"impact_raised,omitempty"`
}

// AddressesSubscribers reports whether the event is one the status-page subscriber fan-out mails
// (FR-048 D2): every event but an impact rise that does not reach critical, which still goes to the
// webhooks and is not worth a subscriber's inbox (FR-042 §4.5). It is the one statement of that test:
// the subscriber fan-out asks it of the event it sends, and the outbox's per-target order asks it of
// each earlier unfinished event of the incident, decoded from its whole payload, to learn whether that
// event holds a subscriber back. Webhooks are addressed by every event; no SQL repeats this.
func (ev IncidentEvent) AddressesSubscribers() bool {
	return ev.ImpactRaised == nil || ev.ImpactRaised.To == ImpactCritical
}
