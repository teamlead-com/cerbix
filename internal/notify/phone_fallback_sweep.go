package notify

import (
	"context"
	"errors"
	"fmt"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// A phone delivery handed to its fallback from outside the outbox (FR-041c §5.4, §6.3): a voice retry's
// row — closed by its claim with a reason handed over, or refused by the provider when called — and
// every row the leader's sweep finds that no outbox attempt will come back to (PLAN L15, owner answer
// O2): a dead-lettered or delivered event's, a purged one's, a row the stale pass closed
// `outcome_unknown`. Each message is FINAL — nothing retries the scheduler's row, so a failed one is
// recorded as spent — and is rendered from the ORIGINAL outbox event (owner answer O1): the event's
// ordinary text, byte for byte, as the outbox renders it (domain.OutboxEventMessage); the event gone,
// the reason lines and the incident's link only.

// phoneFallbackSweepBatch is how many rows one pass of the sweep takes at most. The pass runs every
// 30 s off the leader's tick, bounded by two minutes (the scheduler's phoneFallbackSweepTimeout); a
// backlog is worked through over passes.
const phoneFallbackSweepBatch = 50

// WithPhoneFallbackLinks sets the base URL a fallback sent from outside the outbox links its incident
// under when the event it would repeat is gone (owner answer O1): base is called at each such message
// and is the base the alert texts link under (the telephony group's public_base_url, else mail's —
// telephony.LinkBase). Call it after WithPhone.
func (d *Dispatcher) WithPhoneFallbackLinks(base func() string) *Dispatcher {
	if d.store.phone != nil {
		d.store.phone.linkBase = base
	}
	return d
}

// SweepPhoneFallbacks is one pass of the leader's sweep: at most phoneFallbackSweepBatch rows handed to a
// fallback that no outbox attempt will come back to (store.DuePhoneFallbacks), grouped as the outbox
// groups them — one message per event and fallback channel (§6.3); a voice retry's row, which has no
// event, alone ("as its own message", §5.4) — each claimed FINAL by its rows' ids, rendered from its
// original event, sent within ctx and recorded. A message that fails is final for its rows; a row
// another sender holds is left to it. A message is started only when what is left of ctx covers its
// channel's send (10 s a post, 40 s an email), and one cut short by ctx itself — the pass's deadline, a
// step-down — gives its rows back unjudged: either way they stay due for a later pass (T8 review). It returns how many rows it judged — took for a message, or wrote
// `none` / `unavailable` on — and the error of what could not be read, claimed or recorded (those rows
// are taken by a later pass). Without WithPhone there is nothing to sweep: 0, nil.
func (d *Dispatcher) SweepPhoneFallbacks(ctx context.Context) (int, error) {
	ph := d.store.phone
	if ph == nil {
		return 0, nil
	}
	due, err := ph.store.DuePhoneFallbacks(ctx, phoneFallbackSweepBatch)
	if err != nil {
		return 0, fmt.Errorf("notify: due phone fallbacks: %w", err)
	}
	type group struct {
		in    domain.PhoneFallbackClaimInput
		first string // the row the group's message is rendered from
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, r := range due {
		key := r.ProjectID + "|" + r.FallbackChannelID + "|" + r.OutboxEventID
		if r.OutboxEventID == "" {
			key += "|" + r.ID // a voice retry's row: its own message
		}
		g, ok := byKey[key]
		if !ok {
			g = &group{first: r.ID, in: domain.PhoneFallbackClaimInput{ProjectID: r.ProjectID,
				FallbackChannelID: r.FallbackChannelID, FallbackLive: r.FallbackLive, Final: true}}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.in.FallbackLive = g.in.FallbackLive && r.FallbackLive
		g.in.DeliveryIDs = append(g.in.DeliveryIDs, r.ID)
	}
	judged := 0
	var errs []error
	for _, g := range groups {
		if ctx.Err() != nil {
			break // the pass's budget is spent: the rest is due on the next pass
		}
		n, err := d.handFinalPhoneFallback(ctx, ph, g.in, g.first)
		judged += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return judged, errors.Join(errs...)
}

// handRetryToPhoneFallback hands a voice retry's row childID — closed with a reason handed over, or
// refused by the provider — to the fallback its channel names (t as PhoneTargets read it before the
// claim), as its own message, final (§5.4).
func (d *Dispatcher) handRetryToPhoneFallback(ctx context.Context, ph *phoneDeps, projectID, childID string,
	t domain.PhoneTarget) error {
	_, err := d.handFinalPhoneFallback(ctx, ph, domain.PhoneFallbackClaimInput{ProjectID: projectID,
		FallbackChannelID: t.FallbackChannelID, FallbackLive: t.FallbackLive, DeliveryIDs: []string{childID}, Final: true},
		childID)
	return err
}

// handFinalPhoneFallback is one final message for the rows of in (by id): rendered from the source of the
// row first — read only when there is a live fallback to send to — then claimed, sent and recorded
// (handPhoneFallback). A failed send is recorded and logged, final: not an error. A message without the
// time to send it is not started, and one cut short by ctx is given back (T8 review): not an error, the
// rows stay due — a voice retry's call that took the pass's time leaves its row to the sweep. Another sender's
// claim is that sender's: not an error. A read, claim or record that failed is the error, and the rows
// stay for a later pass of the sweep.
func (d *Dispatcher) handFinalPhoneFallback(ctx context.Context, ph *phoneDeps, in domain.PhoneFallbackClaimInput,
	sourceID string) (int, error) {
	var msg *domain.EventMessage
	if in.FallbackChannelID != "" && in.FallbackLive {
		var err error
		if msg, err = d.phoneFallbackMessage(ctx, ph, sourceID); err != nil {
			return 0, fmt.Errorf("notify: phone fallback of %s: source: %w", sourceID, err)
		}
	}
	out := d.handPhoneFallback(ctx, ph, in, msg)
	if out.skipped || out.released {
		ph.logger.Info("phone fallback left for a later pass: not the time to send it", "delivery_id", sourceID,
			"fallback_channel_id", in.FallbackChannelID, "rows", len(in.DeliveryIDs), "cut_short", out.released)
	}
	if out.storeErr != nil {
		return out.judged, fmt.Errorf("notify: phone fallback of %s: %w", sourceID, out.err())
	}
	return out.judged, nil
}

// phoneFallbackMessage is the ordinary message of the outbox event the row's alert came from, rendered
// as the outbox renders it (owner answer O1) — or, when that event is gone, cannot be read any more or
// names a monitor that was deleted, the incident's link alone: the base the alert texts link under,
// "/i/" and the incident's reference; no link without a base or an incident.
func (d *Dispatcher) phoneFallbackMessage(ctx context.Context, ph *phoneDeps, deliveryID string) (*domain.EventMessage, error) {
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
	defer cancel()
	src, err := ph.store.PhoneFallbackSource(rec, deliveryID)
	if err != nil {
		return nil, err
	}
	if src.EventFound {
		msg, err := domain.OutboxEventMessage(src.Topic, src.Payload, src.Monitor)
		if err == nil {
			return msg, nil
		}
		ph.logger.Info("phone fallback: the original event cannot be rendered; sent with the incident's link only",
			"delivery_id", deliveryID, "topic", src.Topic, "err", err)
	}
	base := ""
	if ph.linkBase != nil {
		base = ph.linkBase()
	}
	return domain.GoneEventMessage(telephony.IncidentLink(base, src.IncidentRef)), nil
}
