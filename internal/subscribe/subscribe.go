// Package subscribe emails confirmed status-page subscribers on incident
// lifecycle events. It plugs into the transactional outbox so delivery is
// retried like webhooks.
package subscribe

import (
	"context"
	"fmt"
	"strings"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// Store lists the confirmed subscriber emails affected by an incident's project.
type Store interface {
	ConfirmedSubscriberEmailsForProject(ctx context.Context, projectID string) ([]string, error)
}

// Sender sends a plain-text email.
type Sender interface {
	Send(to, subject, body string) error
	BaseURL() string
}

// ListReadError is Deliver's error when the list of confirmed subscribers could not be read (FR-048
// D7), told apart from a failed mail — which Deliver returns as the mailer's own error. With a list
// that cannot be read the subscribers who would have been mailed, or held, are unknown; the caller
// decides whether that fails the event.
type ListReadError struct{ Err error }

func (e *ListReadError) Error() string {
	return "subscribe: read the subscriber list: " + e.Err.Error()
}
func (e *ListReadError) Unwrap() error { return e.Err }

// Notifier fans an incident event out to a project's confirmed subscribers.
type Notifier struct {
	store  Store
	mailer Sender
}

// New builds a Notifier.
func New(store Store, mailer Sender) *Notifier {
	return &Notifier{store: store, mailer: mailer}
}

// Deliver emails the incident event to every confirmed subscriber of a status
// page that surfaces the incident's project. Best-effort per recipient; returns
// the first send error (so the outbox retries), or a *ListReadError when the list
// itself could not be read (FR-048 D7).
//
// An impact rise (FR-042 §4.5, I8) is mailed only when it reaches critical: a rise to minor or major
// still goes to webhooks — `incidentFanout` calls the webhook dispatcher before this — but is not
// worth a subscriber's inbox. Every event that is not a rise is mailed exactly as before. The test is
// domain.IncidentEvent.AddressesSubscribers, the one the outbox's per-target order asks of the earlier
// events too (FR-048 D2).
func (n *Notifier) Deliver(ctx context.Context, ev domain.IncidentEvent) error {
	if !ev.AddressesSubscribers() {
		return nil
	}
	emails, err := n.store.ConfirmedSubscriberEmailsForProject(ctx, ev.Incident.ProjectID)
	if err != nil {
		return &ListReadError{Err: err}
	}
	if len(emails) == 0 {
		return nil
	}
	subject, body := render(ev)
	var firstErr error
	// FR-045 §4.3: with the attempt's recorder in ctx, an address mailed at an earlier attempt is
	// skipped, and each one mailed is told as accepted or failed — keyed by the hash of the address
	// exactly as listed, so the record holds no address. The mail itself is sent as before, on
	// Sender.Send's own context: the delivery budget does not bound it (D3). FR-048 D1: an address
	// without a record of an earlier unfinished event of the incident that addresses subscribers is
	// held — not mailed, nothing recorded — and asked again at the event's next attempt.
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, to := range emails {
		if rec != nil && rec.Skip(domain.TargetSubscriber, domain.SubscriberTargetKey(to)) {
			continue
		}
		if rec != nil && rec.Held(domain.TargetSubscriber, domain.SubscriberTargetKey(to)) {
			continue
		}
		err := n.mailer.Send(to, subject, body)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		switch {
		case rec == nil:
		case err != nil:
			rec.Failed(domain.TargetSubscriber)
		default:
			rec.Accepted(domain.TargetSubscriber, domain.SubscriberTargetKey(to))
		}
	}
	return firstErr
}

// render is an event's subject and body. The incident's title is cleaned to one line and cut to
// alerttext.TitleMax characters (FR-044 D4); an update's body is the mail's body and is neither cleaned
// nor cut.
func render(ev domain.IncidentEvent) (string, string) {
	inc := ev.Incident
	inc.Title = alerttext.Name(inc.Title, alerttext.TitleMax)
	if r := ev.ImpactRaised; r != nil {
		// The rise template (§4.5): the subject leads with the new impact, not the status — the
		// status did not change, and the rise is the news.
		subject := fmt.Sprintf("[%s] %s", r.To, inc.Title)
		var b strings.Builder
		fmt.Fprintf(&b, "Incident impact raised to %s: %s\n\nStatus: %s\nImpact: %s (was %s)\n",
			r.To, inc.Title, inc.Status, r.To, r.From)
		if ev.Update != nil && ev.Update.Body != "" {
			fmt.Fprintf(&b, "\n%s\n", ev.Update.Body)
		}
		return subject, b.String()
	}
	verb := map[string]string{
		domain.EventIncidentOpened:   "opened",
		domain.EventIncidentUpdated:  "updated",
		domain.EventIncidentResolved: "resolved",
	}[ev.Type]
	if verb == "" {
		verb = "updated"
	}
	subject := fmt.Sprintf("[%s] %s", inc.Status, inc.Title)
	var b strings.Builder
	fmt.Fprintf(&b, "Incident %s: %s\n\nStatus: %s\nImpact: %s\n", verb, inc.Title, inc.Status, inc.Impact)
	if ev.Update != nil && ev.Update.Body != "" {
		fmt.Fprintf(&b, "\n%s\n", ev.Update.Body)
	}
	return subject, b.String()
}
