package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// Phone delivery (FR-041a D16, D19, D20, D31, D33): an sms or voice channel gets a structured alert,
// rendered per channel, through a row reserved before the provider is called. The text paths never
// see these channels (dispatchStore).

const (
	// phoneCallTimeout bounds one provider request; the delivery's remaining budget bounds it further
	// (D33).
	phoneCallTimeout = 5 * time.Second
	// phoneConcurrency is how many phone channels of one event are delivered at once (D33).
	phoneConcurrency = 4
	// phoneRecordTimeout bounds each write of the delivery record. The record is written with a
	// context of its own — not the budget's — so that an answer the provider gave at the end of the
	// budget is stored rather than left `sending` to be closed as outcome_unknown.
	phoneRecordTimeout = 5 * time.Second
	// phoneProviderNone labels the rows of a delivery that has no provider at all.
	phoneProviderNone = "none"
	// phoneAckCodePlaceholder stands in for the ACK code in the SMS rendered before the reservation
	// (R9): the code has a fixed width, so a text that renders with it renders with any code.
	phoneAckCodePlaceholder = "000000"
)

// PhoneStore is the phone delivery record (§4.5, D31, D33).
type PhoneStore interface {
	// PhoneTargets returns the enabled sms and voice channels among channelIDs with their D31 rule-1
	// verdict and their verified number.
	PhoneTargets(ctx context.Context, channelIDs []string) ([]domain.PhoneTarget, error)
	ReservePhoneDelivery(ctx context.Context, in domain.PhoneReserveInput) (domain.PhoneReservation, error)
	// RecordUnsentPhoneDelivery writes the final row of a channel that is no route at send. wrote is
	// false when the event already has a row for the channel; rowReason is that row's reason then.
	RecordUnsentPhoneDelivery(ctx context.Context, in domain.PhoneReserveInput, reason string) (wrote bool, rowReason string, err error)
	// FinishPhoneDelivery stores the provider's answer; an error matching domain.ErrPhoneDeliveryClosed
	// when the row was closed meanwhile.
	FinishPhoneDelivery(ctx context.Context, id string, out domain.PhoneOutcome) error
	// DuePhoneRetries lists at most limit first calls whose voice retry is due and unclaimed (§5.4).
	DuePhoneRetries(ctx context.Context, limit int) ([]domain.PhoneRetryDue, error)
	// ClaimPhoneRetry claims the retry of parentID and COMMITS its row before any call (§5.4, R23,
	// R24); target is the parent's channel as PhoneTargets read it a moment before, used the
	// configuration the caller's provider was built from (domain.ErrPhoneProviderChanged, nothing
	// claimed, when the claim reads another).
	ClaimPhoneRetry(ctx context.Context, parentID string, target domain.PhoneTarget, used domain.PhoneProviderUsed) (domain.PhoneRetryClaim, error)
	// ClaimPhoneFallback claims, for one message to one fallback channel, the handed rows still owed
	// one — or writes `none` / `unavailable` on them — and FinishPhoneFallback records the message's
	// outcome on the rows the claim holds (FR-041c §6.3).
	ClaimPhoneFallback(ctx context.Context, in domain.PhoneFallbackClaimInput) (domain.PhoneFallbackClaim, error)
	FinishPhoneFallback(ctx context.Context, claim domain.PhoneFallbackClaim, delivered bool) error
	// ReleasePhoneFallback gives a final claim's rows back unjudged — no outcome, no claim — when its
	// message was cut short by the sender's own deadline or step-down, not refused by the channel.
	ReleasePhoneFallback(ctx context.Context, claim domain.PhoneFallbackClaim) error
	// DuePhoneFallbacks lists at most limit rows handed to a fallback that no outbox attempt will come
	// back to (the leader's sweep, PLAN L15), and PhoneFallbackSource what a fallback sent from outside
	// the outbox renders its message from: the row's original outbox event and incident (owner answer
	// O1).
	DuePhoneFallbacks(ctx context.Context, limit int) ([]domain.PhoneFallbackDue, error)
	PhoneFallbackSource(ctx context.Context, deliveryID string) (domain.PhoneFallbackSource, error)
}

// TelephonySource is the telephony in force, per project (FR-041c §6.5): the project's effective
// configuration — its own block's when it has one, else the instance's, under the instance's switch —
// and the provider built from it. telephony.Service in production.
type TelephonySource interface {
	// ProjectEffective is the project's effective configuration; no provider is built.
	ProjectEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error)
	// ProjectProvider builds the project's provider. The configuration is returned with every answer
	// that read it, refusals included (telephony.ErrTelephonyDisabled, telephony.ErrSecretsUnreadable);
	// an error with a zero configuration (no ProviderScope) is one that read nothing.
	ProjectProvider(ctx context.Context, projectID string) (telephony.Provider, domain.EffectiveTelephony, error)
}

// PhoneMetrics counts phone deliveries (§9): metrics.Registry. Optional and nil-safe.
type PhoneMetrics interface {
	RecordPhoneDelivery(kind, provider, reason string)
	RecordPhoneQuotaEvent(scope, kind, event string)
	// RecordPhoneVoiceRetry counts what came of a voice retry beyond its child row (§5.4): today
	// `abandoned` only.
	RecordPhoneVoiceRetry(result string)
}

type phoneDeps struct {
	store   PhoneStore
	src     TelephonySource
	metrics PhoneMetrics
	logger  *slog.Logger
	// linkBase is the base URL a fallback sent from outside the outbox links its incident under when the
	// event it would repeat is gone (owner answer O1); nil or "" for none (WithPhoneFallbackLinks).
	linkBase func() string
}

// WithPhone wires phone delivery: the delivery record, the telephony in force, the metrics (nil-safe)
// and the logger (nil: slog.Default). Without it DeliverPhone refuses a set that holds a phone channel
// rather than drop it.
func (d *Dispatcher) WithPhone(store PhoneStore, src TelephonySource, m PhoneMetrics, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	d.store.phone = &phoneDeps{store: store, src: src, metrics: m, logger: logger}
	return d
}

// dispatchStore is the Store as the Dispatcher uses it. The text paths read channels through it with
// every sms and voice channel left out — those are DeliverPhone's (D16) — so no text path sends to
// one or counts one as resolved, and a set without a phone channel reads exactly as before (P14).
// Each channel left out is recorded in the context's domain.PhoneChannelsSeen, when it carries one:
// that is how the outbox learns an event has a phone recipient without a read of its own.
// phone is DeliverPhone's wiring, nil until WithPhone.
type dispatchStore struct {
	Store
	phone *phoneDeps
}

func (s *dispatchStore) ListEnabledChannelsForMonitor(ctx context.Context, monitorID string) ([]domain.NotificationChannel, error) {
	chs, err := s.Store.ListEnabledChannelsForMonitor(ctx, monitorID)
	return withoutPhoneChannels(ctx, chs, err), err
}

func (s *dispatchStore) ListEnabledChannelsByProject(ctx context.Context, projectID string) ([]domain.NotificationChannel, error) {
	chs, err := s.Store.ListEnabledChannelsByProject(ctx, projectID)
	return withoutPhoneChannels(ctx, chs, err), err
}

func (s *dispatchStore) EnabledChannelsByIDs(ctx context.Context, ids []string) ([]domain.NotificationChannel, error) {
	chs, err := s.Store.EnabledChannelsByIDs(ctx, ids)
	return withoutPhoneChannels(ctx, chs, err), err
}

// withoutPhoneChannels drops the sms and voice channels, recording each in ctx's collector, and then
// — when err is nil — records there that the read answered, which starts the outbox's phone half
// beside this text half's sends (FR-041a review P2-1); a list without a phone channel is returned as
// it is.
func withoutPhoneChannels(ctx context.Context, channels []domain.NotificationChannel, err error) []domain.NotificationChannel {
	out := channels
	for i, ch := range channels {
		if domain.IsPhoneChannelType(ch.Type) {
			out = append([]domain.NotificationChannel(nil), channels[:i]...)
			domain.RecordPhoneChannelSeen(ctx, ch.ID)
			for _, c := range channels[i+1:] {
				if domain.IsPhoneChannelType(c.Type) {
					domain.RecordPhoneChannelSeen(ctx, c.ID)
				} else {
					out = append(out, c)
				}
			}
			break
		}
	}
	if err == nil {
		domain.RecordChannelReadCompleted(ctx)
	}
	return out
}

// DeliverPhone delivers alert to the sms and voice channels among channelIDs; every other id is the
// text paths' and is ignored (D16). For each phone channel:
//
//   - not a route at send (D31 rule 1: PhoneTargets' verdict, or no verified number) → its final row
//     with the reason of §4.5 ("when a row is written"), NOT counted in Resolved;
//   - a route only through its live fallback (FR-041c: telephony not in effect, or voice under a
//     provider that cannot call) → the same final row with that reason, but counted in Resolved, which
//     follows rule 1 and nothing else (D31's snapshot paragraph), and handed to its fallback (below);
//   - a route → counted in Resolved; rendered (the recipient's language, else the instance's);
//     reserved (D33, the storm guard inside); then — on Proceed — the provider is called with
//     min(5 s, the remaining budget) and the answer is stored. At most four channels at once;
//   - a route whose verified number cannot be opened (PhoneTarget.Unreadable) → counted in Resolved,
//     neither reserved nor recorded, and an error for that channel alone: the event is retried and
//     its other channels are phoned once (D19);
//   - a voice channel and an alert D18 sends as SMS only (a recovery) → not handed the alert: no row
//     and no call, but counted in Resolved when it is a route (rule 1 and nothing else, D31);
//   - a channel deleted after the targets were read (domain.ErrPhoneChannelGone from the record) → no
//     row, not counted, no error, logged (FR-041a review P3-4).
//
// FR-041c §6.3: once every channel was delivered, the rows not phoned with a reason handed over
// (telephony_disabled, voice_unsupported_by_provider, storm_limited, quota_exceeded,
// quiet_hours_deferred, provider_rejected, and outcome_unknown when this attempt closed the row) go to
// their channels' fallbacks — one message per fallback channel, the event's ordinary message
// (ev.Message) behind the reason lines (deliverPhoneFallbacks). A row another sender closed is that
// sender's to hand over.
//
// Delivered counts the channels whose provider accepted the alert, and those whose fallback did, on
// this attempt or an earlier one of the same event (D20). Requested is len(channelIDs), the snapshot: a
// caller that also called a text path for the same snapshot must not add it twice (D16).
//
// The error asks the outbox to retry the event (D19): provider_unreachable (a channel the budget did
// not reach included), a `sending` row too young to judge (domain.ErrPhoneDeliveryInFlight), a store
// or render failure, a fallback that failed or was not reached (`failed`: the retry redoes only it), a
// fallback another attempt is sending (domain.ErrPhoneFallbackInFlight). Every final outcome — sent,
// rejected, storm_limited, outcome_unknown, an unsent reason, a row that was already final, a fallback
// delivered, `none` or `unavailable` — is nil. An error returned before the channels were counted
// matches domain.ErrPhoneRoutesUncounted: Resolved is then no count (FR-041a review P2-7).
func (d *Dispatcher) DeliverPhone(
	ctx context.Context, channelIDs []string, alert telephony.PhoneAlert, ev domain.PhoneEventRef,
) (domain.ChannelDelivery, error) {
	out := domain.ChannelDelivery{Requested: len(channelIDs)}
	ph := d.store.phone
	if ph == nil {
		return out, domain.PhoneRoutesUncounted(d.refuseUnwiredPhone(ctx, channelIDs))
	}
	targets, err := ph.store.PhoneTargets(ctx, channelIDs)
	if err != nil {
		return out, domain.PhoneRoutesUncounted(fmt.Errorf("notify: phone channels: %w", err))
	}
	if len(targets) == 0 {
		return out, nil
	}
	if !domain.ValidPhoneAlertKind(string(alert.Kind)) {
		return out, domain.PhoneRoutesUncounted(fmt.Errorf("notify: unknown phone alert kind %q", alert.Kind))
	}
	run := newPhoneRun(ctx, ph, alert, ev, targets)

	results := make([]phoneResult, len(targets))
	sem := make(chan struct{}, phoneConcurrency)
	var wg sync.WaitGroup
	for i, t := range targets {
		if t.Kind == domain.ChannelVoice && !alert.Kind.Voiced() {
			continue // D18: not this channel's alert
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			results[i] = run.deliver(ctx, t)
		}()
	}
	wg.Wait()

	var errs []error
	for i, r := range results {
		if routeAtSend(targets[i]) && !r.gone {
			out.Resolved++
		}
		if r.delivered {
			out.Delivered++
		}
		if r.err != nil {
			errs = append(errs, fmt.Errorf("channel %s: %w", targets[i].ChannelID, r.err))
		}
	}
	// FR-041c §6.3: the rows not phoned go to their channels' fallbacks, one message per fallback.
	taken, err := d.deliverPhoneFallbacks(ctx, ph, targets, results, ev)
	out.Delivered += taken
	if err != nil {
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// PhoneRoutes counts the sms and voice channels among channelIDs that are routes now (D31 rule 1),
// handing nobody anything: no row, no provider. It is what a service alert that D18 does not phone (a
// burn CLEAR, a close other than `recovered`) adds to its text path's Resolved, so that a phone
// recipient which is there is not reported missing (D16). Without WithPhone: 0 for a set without a
// phone channel, an error for one with.
func (d *Dispatcher) PhoneRoutes(ctx context.Context, channelIDs []string) (int, error) {
	ph := d.store.phone
	if ph == nil {
		return 0, d.refuseUnwiredPhone(ctx, channelIDs)
	}
	targets, err := ph.store.PhoneTargets(ctx, channelIDs)
	if err != nil {
		return 0, fmt.Errorf("notify: phone channels: %w", err)
	}
	n := 0
	for _, t := range targets {
		if routeAtSend(t) {
			n++
		}
	}
	return n, nil
}

// routeAtSend is D31 rule 1 at send: the channel is a route by configuration, whether or not its
// number could be opened this time (an unreadable one fails and is retried, it does not stop being a
// route), and whether it is phoned or a route only through its live fallback (FR-041c §6.3) — rule 1
// and nothing else, never the row's reason (D31's snapshot paragraph).
func routeAtSend(t domain.PhoneTarget) bool { return t.Route() || t.Unreadable() || t.ViaFallback }

// refuseUnwiredPhone is DeliverPhone without WithPhone: nothing to do for a set without a phone
// channel, an error — never a silent drop — for one with.
func (d *Dispatcher) refuseUnwiredPhone(ctx context.Context, channelIDs []string) error {
	if len(channelIDs) == 0 {
		return nil
	}
	chs, err := d.store.Store.EnabledChannelsByIDs(ctx, channelIDs)
	if err != nil {
		return fmt.Errorf("notify: channels by ids: %w", err)
	}
	for _, ch := range chs {
		if domain.IsPhoneChannelType(ch.Type) {
			return errors.New("notify: phone delivery is not configured")
		}
	}
	return nil
}

// phoneRun is one DeliverPhone call: what every channel of it shares — per project, the configuration
// its channels are delivered through (one project in practice: an event's channels are its project's).
type phoneRun struct {
	ph      *phoneDeps
	alert   telephony.PhoneAlert
	ev      domain.PhoneEventRef
	configs map[string]*phoneConfig // by project id; read-only once the channels are delivered
}

// phoneConfig is one project's effective configuration in a DeliverPhone call (FR-041c §6.5).
type phoneConfig struct {
	// eff is the configuration the provider was built from — what the reservation checks under its
	// locks (domain.PhoneProviderUsed).
	eff      domain.EffectiveTelephony
	settings domain.TelephonySettings
	provider telephony.Provider // nil when no channel of the project is a route: nothing to call
	// providerName labels the project's rows in cerbix_phone_deliveries_total.
	providerName string
	// err: the configuration could not be read at all — every route of the project fails with it, with
	// no row (nothing was decided), and the event is retried.
	err error
}

type phoneResult struct {
	delivered bool
	err       error
	// handed is the reason of the event's row for the channel when it is one handed to the channel's
	// fallback (FR-041c §6.3, domain.IsPhoneFallbackReason) — written by this attempt, or found final by
	// it; "" otherwise. Whether a message is still owed for it is the fallback's claim to judge.
	handed string
	// gone: the channel (or its project) was deleted after the targets were read — no row, not
	// counted, no error (FR-041a review P3-4).
	gone bool
}

// newPhoneRun reads, per project of the targets, the effective configuration in force (FR-041c §6.5)
// and builds its provider — only when some channel of the project is a route: with telephony off every
// channel is `telephony_disabled` and no provider is built. A provider that cannot be built (its secret
// unreadable, a snapshot not yet refreshed) answers every call as unreachable, so each route gets its
// row and the event is retried. A project with no block reads the instance's settings snapshot and
// builds the instance's provider, as part (a) did.
func newPhoneRun(ctx context.Context, ph *phoneDeps, alert telephony.PhoneAlert, ev domain.PhoneEventRef,
	targets []domain.PhoneTarget) *phoneRun {
	r := &phoneRun{ph: ph, alert: alert, ev: ev, configs: map[string]*phoneConfig{}}
	routes := map[string]bool{}
	var order []string
	for _, t := range targets {
		if _, seen := routes[t.ProjectID]; !seen {
			order = append(order, t.ProjectID)
		}
		routes[t.ProjectID] = routes[t.ProjectID] || t.Route()
	}
	for _, projectID := range order {
		r.configs[projectID] = newPhoneConfig(ctx, ph, projectID, routes[projectID])
	}
	return r
}

// newPhoneConfig is one project's configuration: with a route among its channels, its provider built.
func newPhoneConfig(ctx context.Context, ph *phoneDeps, projectID string, route bool) *phoneConfig {
	c := &phoneConfig{providerName: phoneProviderNone}
	if !route {
		eff, err := ph.src.ProjectEffective(ctx, projectID)
		if err == nil {
			c.eff, c.settings = eff, eff.Settings
			c.providerName = providerLabel(eff.Settings)
		}
		return c
	}
	p, eff, err := ph.src.ProjectProvider(ctx, projectID)
	if err != nil && eff.ProviderScope == "" {
		ph.logger.Warn("phone configuration of the project unreadable; the event's phone channels are retried",
			"project_id", projectID, "err", err)
		c.err = fmt.Errorf("telephony configuration: %w", err)
		return c
	}
	c.eff, c.settings = eff, eff.Settings
	c.providerName = providerLabel(eff.Settings)
	if err != nil {
		ph.logger.Warn("phone provider unavailable; the event's phone channels are retried",
			"provider", c.providerName, "err", err)
		p = unavailableProvider{}
	} else {
		c.providerName = p.Name()
	}
	c.provider = p
	return c
}

// providerLabel is the metric label of a configuration's provider: "none" when it names none.
func providerLabel(ts domain.TelephonySettings) string {
	if ts.Provider == "" {
		return phoneProviderNone
	}
	return ts.Provider
}

// config is the configuration of t's project (newPhoneRun read every target's).
func (r *phoneRun) config(t domain.PhoneTarget) *phoneConfig {
	if c, ok := r.configs[t.ProjectID]; ok {
		return c
	}
	return &phoneConfig{providerName: phoneProviderNone, err: errors.New("no configuration was read for the channel's project")}
}

// deliver is one channel's delivery.
//
// FR-041b (§4.4, §5.1, D33): the message is rendered AFTER the reservation, which issues the ACK code
// and the row id its callbacks carry. An SMS is rendered once before it as a validation (R9) — with a
// placeholder code when it may carry one — so that a render error reserves nothing; the real render
// differs only by the code's digits, and should it fail all the same the row is finished
// provider_unreachable without a call rather than left `sending`. The code, SNOOZE beside it and the
// keys are offered only to a user-bound delivery of an actionable kind while inbound is active (P9);
// everything else renders and requests exactly as part (a) did (P14).
func (r *phoneRun) deliver(ctx context.Context, t domain.PhoneTarget) phoneResult {
	in := domain.PhoneReserveInput{
		ProjectID: t.ProjectID, ChannelID: t.ChannelID, OutboxEventID: r.ev.OutboxEventID, Kind: t.Kind,
		AlertKind: string(r.alert.Kind), IncidentID: r.ev.IncidentID, MonitorID: r.ev.MonitorID,
		MonitorSeq: r.ev.MonitorSeq, ServiceID: r.ev.ServiceID, UserID: t.UserID, Number: t.Number,
		ServiceState: r.ev.ServiceState, EscalationStep: r.ev.EscalationStep,
		Notes: append([]string(nil), r.ev.Notes...),
		// §5.2 rev 11, R5: a user-bound SMS of an actionable kind; a call carries no code.
		AckEligible: t.Kind == domain.ChannelSMS && t.UserID != "" && domain.PhoneAckKind(string(r.alert.Kind)),
	}
	if t.Unreadable() {
		return phoneResult{err: t.NumberErr} // no row: nothing was decided, the retry decides
	}
	if !t.Route() {
		return r.unsent(ctx, t, in)
	}
	cfg := r.config(t)
	if cfg.err != nil {
		return phoneResult{err: cfg.err} // no row: nothing was decided, the retry decides
	}
	// FR-041c §6.5: the account the provider was built from; the reservation refuses the row's send
	// when its locked read of the project's block is another (domain.ErrPhoneProviderChanged).
	in.Provider = cfg.eff.Used()

	if t.Kind == domain.ChannelSMS {
		// Part (a)'s text, without a code: its notes are recorded at the reservation, as in part (a)
		// (§4.4 "the row records link_omitted"). A code only lengthens the text, so a link dropped
		// without one is dropped with one too; a link only the code pushes out is noted with the
		// answer (render).
		sms, err := telephony.RenderSMS(r.alert, cfg.encoding(), cfg.maxSegments())
		if err != nil {
			return phoneResult{err: fmt.Errorf("render: %w", err)}
		}
		in.Notes = append(in.Notes, sms.Notes...)
		// FR-041c §6.1: the quota reserves the segments the message will be sent in — with the code's
		// when the reservation issues one (the probe: the longest it can be); the finish corrects it.
		in.Segments = sms.Segments
		if in.AckEligible {
			// R9: the text as it may be sent, with a placeholder of the code's fixed width.
			probe := r.alert
			probe.AckCode, probe.AckSnooze = phoneAckCodePlaceholder, true
			coded, err := telephony.RenderSMS(probe, cfg.encoding(), cfg.maxSegments())
			if err != nil {
				return phoneResult{err: fmt.Errorf("render: %w", err)}
			}
			in.SegmentsWithCode = coded.Segments
		}
	}

	rec, cancel := r.recordContext(ctx)
	res, err := r.ph.store.ReservePhoneDelivery(rec, in)
	cancel()
	if errors.Is(err, domain.ErrPhoneChannelGone) {
		return r.gone(t)
	}
	if errors.Is(err, domain.ErrPhoneProviderChanged) {
		r.ph.logger.Warn("phone configuration of the project changed during the delivery; nothing sent, the event is retried",
			"channel_id", t.ChannelID, "project_id", t.ProjectID, "provider_scope", cfg.eff.ProviderScope)
	}
	if err != nil {
		return phoneResult{err: err} // domain.ErrPhoneDeliveryInFlight among them: retried (D33)
	}
	switch res.Status {
	case domain.PhoneReservationProceed:
	case domain.PhoneReservationStormLimited:
		r.count(t, domain.PhoneReasonStormLimited)
		if m := r.ph.metrics; m != nil {
			m.RecordPhoneQuotaEvent("storm", string(t.Kind), "exceeded")
		}
		r.ph.logger.Warn("phone delivery storm-limited", "delivery_id", res.ID, "channel_id", t.ChannelID,
			"user_id", t.UserID, "kind", string(t.Kind))
		return phoneResult{handed: domain.PhoneReasonStormLimited}
	case domain.PhoneReservationQuietHoursDeferred:
		// FR-041c §6.4: the recipient's quiet hours, an alert D17 does not let through. Final: no call,
		// no slot, no code; handed to the channel's fallback from FR-041c's fallback delivery (§6.3).
		r.count(t, domain.PhoneReasonQuietHoursDeferred)
		r.ph.logger.Info("phone delivery deferred by the recipient's quiet hours", "delivery_id", res.ID,
			"channel_id", t.ChannelID, "user_id", t.UserID, "kind", string(t.Kind))
		return phoneResult{handed: domain.PhoneReasonQuietHoursDeferred}
	case domain.PhoneReservationQuotaExceeded:
		// FR-041c §6.1: a monthly quota cannot take the message. Final: no call, no code; counted under
		// its reason and as the refusing scope's `exceeded` (§9, L11); handed to the channel's fallback
		// from FR-041c's fallback delivery (§6.3).
		r.count(t, domain.PhoneReasonQuotaExceeded)
		if m := r.ph.metrics; m != nil && res.QuotaScope != "" {
			m.RecordPhoneQuotaEvent(res.QuotaScope, string(t.Kind), "exceeded")
		}
		r.ph.logger.Warn("phone delivery refused by a monthly quota", "delivery_id", res.ID, "channel_id", t.ChannelID,
			"user_id", t.UserID, "kind", string(t.Kind), "scope", res.QuotaScope)
		return phoneResult{handed: domain.PhoneReasonQuotaExceeded}
	case domain.PhoneReservationClosedStale:
		r.count(t, domain.PhoneReasonOutcomeUnknown)
		r.ph.logger.Warn("phone delivery closed as outcome_unknown: its call may or may not have been placed",
			"delivery_id", res.ID, "channel_id", t.ChannelID, "user_id", t.UserID)
		// FR-041c §6.3: whoever closes a row with a reason handed over hands it — this attempt.
		return phoneResult{handed: domain.PhoneReasonOutcomeUnknown}
	case domain.PhoneReservationExisting: // an earlier attempt of this event finished it
		// A handed row's fallback may still be owed (an attempt that died before it, or a failed one):
		// the claim judges it, and a delivered one counts (D20).
		return phoneResult{delivered: res.Reason == domain.PhoneReasonSent, handed: handedReason(res.Reason)}
	default:
		return phoneResult{err: fmt.Errorf("unknown phone reservation status %q", res.Status)}
	}

	msg, err := r.render(t, in, res, cfg)
	if err != nil {
		// R9: the validation passed, so this cannot happen with a code the store issued; the row is
		// finished rather than left `sending`, and the event is retried.
		return r.finishUnsentRender(ctx, t, res.ID, err)
	}
	answer := placePhone(ctx, cfg.provider, t.Kind, t.Number, msg.body, telephony.SendOptions{StatusCallback: res.Inbound.StatusURL(res.ID)})
	outcome := domain.PhoneOutcome{Reason: string(answer.Outcome), HTTPStatus: answer.HTTPStatus,
		Code: answer.Code, Ref: answer.Ref, Notes: msg.notes, Subject: msg.subject}
	if answer.Outcome == telephony.Sent {
		outcome.Segments = msg.segments
	}
	rec, cancel = r.recordContext(ctx)
	err = r.ph.store.FinishPhoneDelivery(rec, res.ID, outcome)
	cancel()
	if errors.Is(err, domain.ErrPhoneDeliveryClosed) {
		// A retry or the leader's pass closed the row as outcome_unknown meanwhile; that is final and
		// is what the record says. Not an event failure, and not delivered (D20: when in doubt, page).
		// Not handed from here either: the closer hands the row to the fallback (FR-041c §6.3) — a
		// retry of the event, or, for a row no attempt comes back to, the leader's fallback sweep.
		r.ph.logger.Warn("phone delivery answered after its row was closed", "delivery_id", res.ID,
			"channel_id", t.ChannelID, "user_id", t.UserID, "outcome", outcome.Reason)
		return phoneResult{}
	}
	if err != nil {
		return phoneResult{err: err}
	}
	r.count(t, outcome.Reason)

	switch answer.Outcome {
	case telephony.Sent:
		return phoneResult{delivered: true}
	case telephony.Rejected:
		r.ph.logger.Warn("phone delivery rejected by the provider", "delivery_id", res.ID,
			"channel_id", t.ChannelID, "user_id", t.UserID, "status", answer.HTTPStatus, "code", answer.Code)
		return phoneResult{handed: domain.PhoneReasonProviderRejected}
	default:
		return phoneResult{err: unreachableError(answer)}
	}
}

// phoneMessage is a delivery's message as rendered after its reservation.
type phoneMessage struct {
	body     string
	segments int // an SMS's
	// notes are an ack-eligible SMS's renderer notes, merged with the answer (the store keeps each note
	// once): link_omitted when only the code pushed the link out.
	notes []string
	// subject is the name an SMS carrying a code rendered (§5.2 revision 12), which the replies to that
	// code name; "" for any other message.
	subject string
}

// render is the message of a reserved delivery (§4.4, §5.1): an SMS ends with the row's code — SNOOZE
// named beside ACK when the subject has a ladder — and a call asks for key 1 (and 2) in a Gather
// posting to the row; each only for a user-bound delivery of an actionable kind while inbound is
// active (P9). Without them it is part (a)'s message, byte for byte.
func (r *phoneRun) render(t domain.PhoneTarget, in domain.PhoneReserveInput, res domain.PhoneReservation,
	cfg *phoneConfig) (phoneMessage, error) {
	a := r.alert
	if t.Kind != domain.ChannelSMS {
		if t.UserID != "" && domain.PhoneAckKind(string(a.Kind)) {
			if g := res.Inbound.GatherURL(res.ID); g != "" {
				a.Keys = &telephony.VoiceKeys{GatherURL: g, Snooze: res.HasLadder}
			}
		}
		return phoneMessage{body: telephony.RenderVoice(a, voiceLanguage(t, cfg.settings))}, nil
	}
	if in.AckEligible && res.Inbound.Active && res.AckCode != "" {
		a.AckCode, a.AckSnooze = res.AckCode, res.HasLadder
	}
	sms, err := telephony.RenderSMS(a, cfg.encoding(), cfg.maxSegments())
	if err != nil {
		return phoneMessage{}, err
	}
	msg := phoneMessage{body: sms.Text, segments: sms.Segments}
	if in.AckEligible {
		msg.notes = sms.Notes
	}
	if a.AckCode != "" {
		msg.subject = sms.Subject
	}
	return msg, nil
}

// finishUnsentRender finishes a reserved row whose message could not be rendered (R9):
// provider_unreachable, no call, and the event retried. The error is the renderer's, which names no
// code and no number.
func (r *phoneRun) finishUnsentRender(ctx context.Context, t domain.PhoneTarget, id string, renderErr error) phoneResult {
	rec, cancel := r.recordContext(ctx)
	err := r.ph.store.FinishPhoneDelivery(rec, id, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable})
	cancel()
	switch {
	case errors.Is(err, domain.ErrPhoneDeliveryClosed):
	case err != nil:
		return phoneResult{err: errors.Join(fmt.Errorf("render: %w", renderErr), err)}
	default:
		r.count(t, domain.PhoneReasonProviderUnreachable)
	}
	r.ph.logger.Error("phone message could not be rendered after its reservation; no call made",
		"delivery_id", id, "channel_id", t.ChannelID, "kind", string(t.Kind), "err", renderErr)
	return phoneResult{err: fmt.Errorf("render: %w", renderErr)}
}

// placePhone makes one provider request of kind to number, bounded by min(phoneCallTimeout, ctx). A
// spent ctx makes no request: provider_unreachable (D33).
func placePhone(ctx context.Context, p telephony.Provider, kind domain.ChannelType, number, body string,
	opt telephony.SendOptions) telephony.Result {
	if err := ctx.Err(); err != nil {
		return telephony.Result{Outcome: telephony.Unreachable}
	}
	if kind == domain.ChannelVoice && !p.SupportsVoice() {
		// The database says this voice channel is a route — its provider has voice — but this
		// replica's settings snapshot still builds one without. The database is the authority;
		// the snapshot catches up within its refresh, so the event is retried rather than the call
		// refused for good. No request is made.
		return telephony.Result{Outcome: telephony.Unreachable}
	}
	callCtx, cancel := context.WithTimeout(ctx, phoneCallTimeout)
	defer cancel()
	if kind == domain.ChannelVoice {
		return p.PlaceCall(callCtx, number, body, opt)
	}
	return p.SendSMS(callCtx, number, body, opt)
}

// unsent writes the final row of a channel that is no route at send (§4.5).
func (r *phoneRun) unsent(ctx context.Context, t domain.PhoneTarget, in domain.PhoneReserveInput) phoneResult {
	reason, note := unsentReason(t)
	if note != "" {
		in.Notes = append(in.Notes, note)
	}
	rec, cancel := r.recordContext(ctx)
	defer cancel()
	wrote, rowReason, err := r.ph.store.RecordUnsentPhoneDelivery(rec, in, reason)
	if errors.Is(err, domain.ErrPhoneChannelGone) {
		return r.gone(t)
	}
	if err != nil {
		return phoneResult{err: err}
	}
	if wrote {
		r.count(t, reason)
	}
	// A retry whose earlier attempt reached the person (the row is `sent`) reports it, as the route
	// path does for an Existing row: the channel is no route now, but the alert was delivered (D20).
	// A row with a reason handed over — telephony off, voice unsupported, or a final reason an earlier
	// attempt wrote — goes to the fallback (FR-041c §6.3); not_deliverable never does.
	return phoneResult{delivered: !wrote && rowReason == domain.PhoneReasonSent, handed: handedReason(rowReason)}
}

// gone ends the delivery to a channel deleted after the targets were read (FR-041a review P3-4): there
// is nobody to tell and no row to write, so it is not counted and does not fail the event — a retry
// would find the channel gone too. Logged, by channel id only.
func (r *phoneRun) gone(t domain.PhoneTarget) phoneResult {
	r.ph.logger.Info("phone channel deleted during its delivery; nothing recorded", "channel_id", t.ChannelID,
		"kind", string(t.Kind), "outbox_event_id", r.ev.OutboxEventID)
	return phoneResult{gone: true}
}

// unsentReason maps a non-route's verdict (R11) to the row's reason and, for not_deliverable, the
// cause in its notes (§4.5). A route without a verified number is no route either (P1).
func unsentReason(t domain.PhoneTarget) (reason, note string) {
	switch t.NotRouteReason {
	case domain.DeliverableTelephonyDisabled:
		return domain.PhoneReasonTelephonyDisabled, ""
	case domain.DeliverableVoiceUnsupportedByProvider:
		return domain.PhoneReasonVoiceUnsupportedByProvider, ""
	case domain.DeliverableRecipientNotEligible, domain.DeliverableRecipientDeleted:
		return domain.PhoneReasonNotDeliverable, domain.PhoneNoteRecipientNotEligible
	default: // no_verified_number, number_unverified, or a route with no number
		return domain.PhoneReasonNotDeliverable, domain.PhoneNoteNoVerifiedNumber
	}
}

// recordContext is the context of one write of the record: detached from the budget, bounded on its
// own (phoneRecordTimeout).
func (r *phoneRun) recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
}

func (r *phoneRun) count(t domain.PhoneTarget, reason string) {
	if m := r.ph.metrics; m != nil {
		m.RecordPhoneDelivery(string(t.Kind), r.config(t).providerName, reason)
	}
}

func (c *phoneConfig) encoding() telephony.Encoding { return telephony.EncodingOf(c.settings) }

func (c *phoneConfig) maxSegments() int {
	if c.settings.SMSMaxSegments < 1 {
		return 2 // §4.1's default
	}
	return c.settings.SMSMaxSegments
}

// voiceLanguage is the recipient's own voice language, else the effective configuration's (the
// project's own block's under one, FR-041c §6.5), else §4.1's default.
func voiceLanguage(t domain.PhoneTarget, ts domain.TelephonySettings) string {
	switch {
	case t.Language != "":
		return t.Language
	case ts.VoiceLanguage != "":
		return ts.VoiceLanguage
	default:
		return "en-US"
	}
}

// unreachableError is the retryable error of a provider_unreachable answer: the status or the
// transport class, never response text (D34) and never the number (P3).
func unreachableError(res telephony.Result) error {
	switch {
	case res.HTTPStatus != 0:
		return errors.New("provider unreachable: status " + strconv.Itoa(res.HTTPStatus))
	case res.TransportClass != "":
		return errors.New("provider unreachable: post failed: " + res.TransportClass)
	default:
		return errors.New("provider unreachable: no request made or no answer within the delivery budget")
	}
}

// unavailableProvider stands in for a provider that cannot be built: nothing is sent, every request is
// unreachable, and the outbox retries.
type unavailableProvider struct{}

func (unavailableProvider) SendSMS(context.Context, string, string, telephony.SendOptions) telephony.Result {
	return telephony.Result{Outcome: telephony.Unreachable}
}
func (unavailableProvider) PlaceCall(context.Context, string, string, telephony.SendOptions) telephony.Result {
	return telephony.Result{Outcome: telephony.Unreachable}
}
func (unavailableProvider) SupportsVoice() bool   { return true }
func (unavailableProvider) SupportsInbound() bool { return false }
func (unavailableProvider) VerifyInbound(string, url.Values, http.Header) bool {
	return false
}
func (unavailableProvider) Name() string { return phoneProviderNone }
