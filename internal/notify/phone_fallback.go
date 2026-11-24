package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// A phone delivery that was not phoned goes to its channel's fallback (FR-041c §6.3): the rows of an
// event whose reason is handed over — telephony_disabled, voice_unsupported_by_provider, storm_limited,
// quota_exceeded, quiet_hours_deferred, provider_rejected, outcome_unknown — are grouped by the fallback
// their channels name, and each fallback gets ONE message: the reason lines, a line break, and the
// event's ordinary text exactly as its own text channels receive it. Every row of the group takes the
// message's outcome (fallback_status). provider_unreachable is not handed over (the event is retried
// for the phone) and neither is not_deliverable (never a route).

// handedReason is reason when a row closed with it goes to the fallback, else "".
func handedReason(reason string) string {
	if domain.IsPhoneFallbackReason(reason) {
		return reason
	}
	return ""
}

// phoneFallbackGroup is the event's handed rows that name one fallback: one message.
type phoneFallbackGroup struct {
	projectID, fallbackID string
	live                  bool // as PhoneTargets read it, in the statement that judged the route
	channels              []string
}

// deliverPhoneFallbacks sends, after the event's phone channels were delivered, one message per fallback
// channel for the rows handed over (results[i].handed), and returns how many rows a fallback took —
// on this attempt or an earlier one (D20) — and the error of each group that did not go: a failed send
// (`failed`, the outbox's retry redoes only the fallback), a claim another sender holds, or a store
// error. The groups are sent one after the other, within ctx's budget.
func (d *Dispatcher) deliverPhoneFallbacks(ctx context.Context, ph *phoneDeps, targets []domain.PhoneTarget,
	results []phoneResult, ev domain.PhoneEventRef) (int, error) {
	var groups []*phoneFallbackGroup
	byKey := map[string]*phoneFallbackGroup{}
	for i, r := range results {
		if r.handed == "" || r.gone {
			continue
		}
		t := targets[i]
		key := t.ProjectID + "|" + t.FallbackChannelID
		g, ok := byKey[key]
		if !ok {
			g = &phoneFallbackGroup{projectID: t.ProjectID, fallbackID: t.FallbackChannelID, live: t.FallbackLive}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.live = g.live && t.FallbackLive
		g.channels = append(g.channels, t.ChannelID)
	}
	taken := 0
	var errs []error
	for _, g := range groups {
		n, err := d.sendPhoneFallback(ctx, ph, domain.PhoneFallbackClaimInput{ProjectID: g.projectID,
			FallbackChannelID: g.fallbackID, FallbackLive: g.live, OutboxEventID: ev.OutboxEventID, ChannelIDs: g.channels},
			ev.Message)
		taken += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return taken, errors.Join(errs...)
}

// sendPhoneFallback is one message to one fallback channel for the rows in names: the channel is read
// (raw — never through the text paths' collector, which would tell the outbox about a read it did not
// make) and judged live again; the rows owed a message are claimed in the store, before the send, so
// that two senders never both post it; the message goes within what is left of ctx's budget — a
// fallback not reached is `failed` and retried; and the outcome is recorded on every row the claim
// holds. It returns the rows the fallback took (an earlier attempt's included). msg is the event's
// ordinary message (nil: the lines alone). It serves the outbox's event; a row without an event (a voice
// retry's) and the leader's sweep go through handPhoneFallback with a final claim and the message
// rendered from the original event (phone_fallback_sweep.go).
func (d *Dispatcher) sendPhoneFallback(ctx context.Context, ph *phoneDeps, in domain.PhoneFallbackClaimInput,
	msg *domain.EventMessage) (int, error) {
	out := d.handPhoneFallback(ctx, ph, in, msg)
	return out.taken, out.err()
}

// phoneFallbackOutcome is what one handPhoneFallback did.
type phoneFallbackOutcome struct {
	// taken counts the rows the fallback took, this message's and an earlier one's (D20); judged the
	// rows this claim took for the message or wrote `none` / `unavailable` on.
	taken, judged int
	// busy: another sender holds a fresh claim on a row; nothing was sent or written. skipped: a final
	// message the time left could not cover was not started, nothing claimed; released: a final message
	// cut short by the sender's own deadline or step-down gave its rows back unjudged (T8 review).
	busy, skipped, released bool
	// sendErr is the message's failure (recorded on its rows when storeErr is nil); storeErr a read, a
	// claim or a record that failed.
	sendErr, storeErr error
	fallbackID        string
}

// err is the outcome as the outbox's event sees it (D19): every failure, and a claim in flight, retries
// the event.
func (o phoneFallbackOutcome) err() error {
	switch {
	case o.storeErr != nil:
		return errors.Join(fmt.Errorf("fallback channel %s: %w", o.fallbackID, o.storeErr), o.sendErr)
	case o.busy:
		return fmt.Errorf("fallback channel %s: %w", o.fallbackID, domain.ErrPhoneFallbackInFlight)
	case o.sendErr != nil:
		return fmt.Errorf("fallback channel %s: %w", o.fallbackID, o.sendErr)
	}
	return nil
}

// handPhoneFallback claims, sends and records one fallback message (sendPhoneFallback says how).
func (d *Dispatcher) handPhoneFallback(ctx context.Context, ph *phoneDeps, in domain.PhoneFallbackClaimInput,
	msg *domain.EventMessage) phoneFallbackOutcome {
	out := phoneFallbackOutcome{fallbackID: in.FallbackChannelID}
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
	defer cancel()
	var ch domain.NotificationChannel
	if in.FallbackChannelID != "" && in.FallbackLive {
		chs, err := d.store.Store.EnabledChannelsByIDs(rec, []string{in.FallbackChannelID})
		if err != nil {
			out.storeErr = err
			return out
		}
		in.FallbackLive = false
		for _, c := range chs {
			if c.ID == in.FallbackChannelID && c.ProjectID == in.ProjectID && !domain.IsPhoneChannelType(c.Type) {
				ch, in.FallbackLive = c, true
			}
		}
	}
	// A final message nothing will retry is not started without its channel's time: claimed and cut
	// short, it would be given back at best; the rows stay due for a pass that has the time.
	if in.Final && in.FallbackLive && !hasTimeFor(ctx, d.phoneFallbackSendBudget(ch.Type)) {
		out.skipped = true
		return out
	}
	claim, err := ph.store.ClaimPhoneFallback(rec, in)
	if err != nil {
		out.storeErr = fmt.Errorf("claim: %w", err)
		return out
	}
	out.taken = claim.Delivered()
	if claim.Busy {
		out.busy = true
		return out
	}
	asked := map[string]bool{}
	for _, id := range in.DeliveryIDs {
		asked[id] = true
	}
	for _, r := range claim.Rows {
		if (r.Status == domain.PhoneFallbackNone || r.Status == domain.PhoneFallbackUnavailable) &&
			(len(asked) == 0 || asked[r.ID]) {
			out.judged++
		}
	}
	out.judged += len(claim.Claimed)
	if len(claim.Claimed) == 0 {
		return out
	}
	entries := make([]telephony.FallbackEntry, 0, len(claim.Claimed))
	for _, r := range claim.Claimed {
		entries = append(entries, telephony.FallbackEntry{ChannelName: r.ChannelName, ChannelID: r.ChannelID, Reason: r.Reason})
	}
	out.sendErr = d.postPhoneFallback(ctx, ch, telephony.FallbackLines(entries), msg)
	rec2, cancel2 := context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
	defer cancel2()
	if out.sendErr != nil && in.Final && ctx.Err() != nil {
		// Cut short by the sender's own deadline or step-down, not refused by the channel: a final
		// failure would be spent and the alert lost, so the rows are given back unjudged and the next
		// sweep sends them (T8 review). The post may have reached the channel before the cut: a second
		// copy is the lesser harm.
		if err := ph.store.ReleasePhoneFallback(rec2, claim); err != nil {
			out.storeErr = fmt.Errorf("release: %w", err)
			return out
		}
		out.released, out.sendErr = true, nil
		out.judged -= len(claim.Claimed)
		ph.logger.Info("phone fallback cut short by the sender's deadline; given back for the next pass",
			"fallback_channel_id", ch.ID, "rows", len(claim.Claimed))
		return out
	}
	if err := ph.store.FinishPhoneFallback(rec2, claim, out.sendErr == nil); err != nil {
		// The message went (or did not) and the record of it did not: the claim stays until it is stale,
		// and the event is retried (the sweep's row is taken by a later pass).
		out.storeErr = fmt.Errorf("record: %w", err)
		return out
	}
	if out.sendErr != nil {
		ph.logger.Warn("phone fallback not delivered", "fallback_channel_id", ch.ID, "rows", len(claim.Claimed),
			"outbox_event_id", in.OutboxEventID, "final", in.Final, "err", out.sendErr)
		return out
	}
	ph.logger.Info("phone delivery handed to its fallback", "fallback_channel_id", ch.ID,
		"rows", len(claim.Claimed), "outbox_event_id", in.OutboxEventID, "final", in.Final)
	out.taken += len(claim.Claimed)
	return out
}

// postPhoneFallback sends one fallback message to ch: lines, a line break, then msg's ordinary text,
// rendered exactly as msg's own text channels of ch's type receive it — a webhook keeps the keys and the
// `event` of the ordinary body with the lines inside `text` only, an email keeps the event's own
// subject with the lines opening its body (§6.3).
func (d *Dispatcher) postPhoneFallback(ctx context.Context, ch domain.NotificationChannel, lines []string,
	msg *domain.EventMessage) error {
	if msg != nil && msg.Form == domain.EventMessageGone {
		// The event is gone (owner answer O1): the lines, and the incident's link as the last of them.
		if msg.Text != "" {
			lines = append(append([]string(nil), lines...), msg.Text)
		}
		msg = nil
	}
	if msg == nil {
		msg = &domain.EventMessage{Form: domain.EventMessageAlert}
	}
	head := strings.Join(lines, "\n")
	withLines := func(text string) string {
		if text == "" {
			return head
		}
		return head + "\n" + text
	}
	if ch.Type == domain.ChannelEmail {
		subject, body := msg.Text, msg.Text
		if msg.Form == domain.EventMessageTransition {
			subject, body = Message(msg.Monitor, msg.Up), transitionText(msg.Monitor, msg.Up, msg.Recovery)
		}
		if subject == "" {
			subject = head
		}
		return d.sendMailParts(ctx, ch, subject, withLines(body))
	}
	var (
		target, contentType string
		body                []byte
		err                 error
	)
	switch msg.Form {
	case domain.EventMessageTransition:
		text := transitionText(msg.Monitor, msg.Up, msg.Recovery)
		target, body, contentType, err = renderTransition(ch, msg.Monitor, msg.Up, withLines(text))
	case domain.EventMessageMonitorAlert:
		target, body, contentType, err = renderText(ch, msg.Monitor, withLines(msg.Text))
	default:
		target, body, contentType, err = renderAlertText(ch, withLines(msg.Text))
	}
	if err != nil {
		return fmt.Errorf("render: %w", err)
	}
	return d.post(ctx, ch, target, contentType, body)
}

// phoneFallbackMailBudget is what an email fallback may take: a 10 s dial and a 30 s SMTP session.
const phoneFallbackMailBudget = 40 * time.Second

// phoneFallbackSendBudget is the time a fallback message to a channel of type t may take: an email's
// phoneFallbackMailBudget, a post's request timeout (10 s: webhook, Slack, Telegram).
func (d *Dispatcher) phoneFallbackSendBudget(t domain.ChannelType) time.Duration {
	if t == domain.ChannelEmail {
		return phoneFallbackMailBudget
	}
	return d.timeout
}

// hasTimeFor reports whether ctx is live and leaves at least need before its deadline (any, without one).
func hasTimeFor(ctx context.Context, need time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= need
}
