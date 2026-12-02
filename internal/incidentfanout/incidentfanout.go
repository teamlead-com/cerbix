// Package incidentfanout is the outbox's deliverer of an incident_event: the incident webhooks of the
// project and its organisation, then the confirmed status-page subscribers. It was the composite
// `incidentFanout` of internal/cli and moved here unchanged (FR-045 §4.3), so the outbox worker's
// tests can run an incident event through the real wiring.
package incidentfanout

import (
	"context"
	"errors"
	"log/slog"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

// Fanout delivers an incident outbox event to webhooks (whose result governs retry) and, best-effort,
// to confirmed status-page subscribers. It satisfies outbox.WebhookDeliverer.
type Fanout struct {
	hooks  *webhook.Dispatcher
	subs   *subscribe.Notifier // nil when mail is not configured
	logger *slog.Logger
}

// New builds the fan-out. subs may be nil: the event then goes to the webhooks only.
func New(hooks *webhook.Dispatcher, subs *subscribe.Notifier, logger *slog.Logger) Fanout {
	return Fanout{hooks: hooks, subs: subs, logger: logger}
}

// Deliver posts the event to the webhooks, then mails the subscribers. The webhooks' error is returned:
// a subscriber mail that failed is logged and does not fail the event.
//
// FR-048 D7: a subscriber list that cannot be read fails the event too — joined with the webhooks'
// error, if any — when an earlier unfinished event of the incident addresses subscribers: the
// subscribers that would have been held are then unknown, and marking the event delivered would lose
// it for them. Otherwise it is logged, as before.
func (f Fanout) Deliver(ctx context.Context, ev domain.IncidentEvent) error {
	err := f.hooks.Deliver(ctx, ev)
	if f.subs != nil {
		if e := f.subs.Deliver(ctx, ev); e != nil {
			var unread *subscribe.ListReadError
			if rec := domain.DeliveryRecorderFrom(ctx); errors.As(e, &unread) && rec != nil &&
				rec.EarlierUnfinishedAddresses(domain.TargetSubscriber) {
				return errors.Join(err, e)
			}
			f.logger.Warn("subscriber_email_failed", "error", e.Error())
		}
	}
	return err
}
