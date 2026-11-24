package notify

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// The voice retry (FR-041b §5.4, P8, R23–R25): a call answered `no-answer`, `busy` or `failed` is
// placed once more 120 s later. The store decides everything that can be decided in a transaction —
// whether the retry is due, whether it is still wanted (§5.4's checks, in its order), its own row — and
// COMMITS that row before this file calls the provider, so a leader that takes over during the call
// never claims the parent again. This file reads each parent's target, claims it, places the call of
// a Proceed claim to the CHILD row and stores the answer there.
//
// One window is left by design (the store's claim comment, Task 7 review): an acknowledgement or a
// resolve that commits after the claim's COMMIT and before the provider call does not stop the call.
// The claim returns no incident id, and a re-check here would need a store read outside this file's
// interface; it would narrow the window, not close it.

// phoneRetryBatch is how many due parents one pass claims at most (R25); the pass runs every 5 s, so a
// retry is due within 5 s of its 120 s.
const phoneRetryBatch = 25

// phoneRetryClaimNeeds is the time a pass must have left to claim a parent (FR-041c code review P3-4):
// the claim and the reads before it, allowed a record's time, then the call. A Proceed claim committed
// with less would have its call cut short — provider_unreachable, final for a retry (P8): no second call
// and no fallback. Without it the parent is not claimed and stays due for the next pass.
const phoneRetryClaimNeeds = phoneRecordTimeout + phoneCallTimeout

// RetryDuePhoneCalls runs one pass of the voice retry (§5.4, R25): at most 25 due parents, at most four
// at once, each call bounded by 5 s. For each parent: its channel's target as PhoneTargets reads it now
// (the zero target when the channel is no longer listed — the claim reads its verdict itself), then the
// claim, committed by the store — only while the pass has phoneRetryClaimNeeds left; a parent met later
// is not claimed and stays due. A Proceed claim is called — the parent's alert spoken again as part
// (a) speaks it, with keys posting to the child's `d` when the child is user-bound, its kind actionable
// and inbound active (P9), and the child's status callback — and the answer is stored on the child.
// A Closed claim places no call. A child closed with a reason handed over (FR-041c §6.3) — by its
// claim, or provider_rejected when called — is handed to its channel's fallback as its own message,
// rendered from the first call's outbox event, and final (§5.4; handOver). Every child row that ends
// final in this pass is counted in
// cerbix_phone_deliveries_total, `incident_settled` included; NotClaimed and NoIncident write no child
// and count nothing; Abandoned (§5.4 "Not later than 10 minutes") writes no child, places no call,
// counts cerbix_phone_voice_retries_total{result="abandoned"} and logs one Warn line naming the
// parent delivery. The store judges the incident before the bound (revision 13), so a late retry of a
// settled incident is a Closed `incident_settled` and one with no incident a NoIncident: "abandoned"
// counts only calls that should have been placed.
//
// It returns how many child rows this pass wrote (Proceed and Closed claims). The error joins what
// failed per parent — a target read, a claim, a status it does not know, a write of the answer, a
// fallback's read, claim or record — and never carries a number (P3); a parent whose claim failed is
// claimed by a later pass, a child whose answer could not be stored is closed as outcome_unknown by the
// leader's stale pass, and a child whose fallback could not be handed is taken by the leader's fallback
// sweep. A fallback message that failed is recorded, final, and is not an error. Without
// WithPhone there is nothing to read: 0, nil.
func (d *Dispatcher) RetryDuePhoneCalls(ctx context.Context) (int, error) {
	ph := d.store.phone
	if ph == nil {
		return 0, nil
	}
	due, err := ph.store.DuePhoneRetries(ctx, phoneRetryBatch)
	if err != nil {
		return 0, fmt.Errorf("notify: due phone retries: %w", err)
	}
	if len(due) == 0 {
		return 0, nil
	}
	pass := &phoneRetryPass{ph: ph, d: d}

	results := make([]phoneRetryResult, len(due))
	sem := make(chan struct{}, phoneConcurrency)
	var wg sync.WaitGroup
	for i, r := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			results[i] = pass.retry(ctx, r)
		}()
	}
	wg.Wait()

	written := 0
	var errs []error
	for i, r := range results {
		if r.written {
			written++
		}
		if r.err != nil {
			errs = append(errs, fmt.Errorf("notify: phone retry %s: %w", due[i].ParentID, r.err))
		}
	}
	return written, errors.Join(errs...)
}

// phoneRetryPass is what one RetryDuePhoneCalls shares among its parents.
type phoneRetryPass struct {
	ph *phoneDeps
	d  *Dispatcher // the fallback's sender (FR-041c §5.4)
}

type phoneRetryResult struct {
	written bool // this pass's claim wrote a child row
	err     error
}

// phoneRetryProvider is the provider a parent's retry calls through (FR-041c §6.5): its project's
// effective configuration — the project's own block's when it has one, else the instance's — read
// before the claim, which checks it against the block it reads under its locks.
type phoneRetryProvider struct {
	eff      domain.EffectiveTelephony
	provider telephony.Provider // nil when it could not be built (buildErr)
	buildErr error
	// label is the provider label of a child closed without a call: the provider the configuration
	// names ("none" when none); name the label of a child that was called: the built provider's name,
	// else label.
	label, name string
}

// retryProvider builds the provider of projectID's effective configuration ("" builds none: such a
// claim closes without a call). An error that read no configuration at all is returned, and nothing is
// claimed.
func (p *phoneRetryPass) retryProvider(ctx context.Context, projectID string) (phoneRetryProvider, error) {
	rp := phoneRetryProvider{label: phoneProviderNone, name: phoneProviderNone}
	if projectID == "" {
		return rp, nil
	}
	prov, eff, err := p.ph.src.ProjectProvider(ctx, projectID)
	if err != nil && eff.ProviderScope == "" {
		return rp, fmt.Errorf("telephony configuration: %w", err)
	}
	rp.eff, rp.label = eff, providerLabel(eff.Settings)
	rp.name = rp.label
	if err != nil {
		rp.buildErr = err
		return rp, nil
	}
	rp.provider, rp.name = prov, prov.Name()
	return rp, nil
}

// callable is the provider the Proceed claim calls through: as a delivery does, one that cannot be
// built answers the call as unreachable (and is logged here, the one place it matters).
func (rp phoneRetryProvider) callable(ph *phoneDeps) telephony.Provider {
	if rp.provider != nil {
		return rp.provider
	}
	err := rp.buildErr
	if err == nil {
		err = errors.New("no provider: the channel was not listed")
	}
	ph.logger.Warn("phone provider unavailable; the due voice retry is recorded unreachable",
		"provider", rp.label, "err", err)
	return unavailableProvider{}
}

// retry is one parent's retry.
func (p *phoneRetryPass) retry(ctx context.Context, due domain.PhoneRetryDue) phoneRetryResult {
	targets, err := p.ph.store.PhoneTargets(ctx, []string{due.ChannelID})
	if err != nil {
		return phoneRetryResult{err: fmt.Errorf("phone channel: %w", err)}
	}
	var target domain.PhoneTarget
	for _, t := range targets {
		if t.ChannelID == due.ChannelID {
			target = t
		}
	}
	projectID := due.ProjectID
	if projectID == "" {
		projectID = target.ProjectID
	}
	rp, err := p.retryProvider(ctx, projectID)
	if err != nil {
		return phoneRetryResult{err: err} // nothing claimed: a later pass claims it
	}
	if !hasTimeFor(ctx, phoneRetryClaimNeeds) {
		// Not the time of a call left — the workers spent the pass on earlier parents' calls and
		// fallbacks: nothing claimed, the parent stays due for the next pass.
		return phoneRetryResult{}
	}
	claim, err := p.ph.store.ClaimPhoneRetry(ctx, due.ParentID, target, rp.eff.Used())
	if errors.Is(err, domain.ErrPhoneProviderChanged) {
		p.ph.logger.Warn("phone configuration of the project changed during the retry's claim; claimed by a later pass",
			"delivery_id", due.ParentID, "channel_id", due.ChannelID)
	}
	if err != nil {
		return phoneRetryResult{err: err} // nothing claimed: a later pass claims it
	}
	switch claim.Status {
	case domain.PhoneRetryNotClaimed, domain.PhoneRetryNoIncident:
		return phoneRetryResult{}
	case domain.PhoneRetryAbandoned:
		// §5.4 "Not later than 10 minutes": no row, no call; the metric and this line are its trace.
		// The line names the delivery and nothing else — not the channel, the person or the target's
		// error (P3).
		if m := p.ph.metrics; m != nil {
			m.RecordPhoneVoiceRetry("abandoned")
		}
		p.ph.logger.Warn("phone retry abandoned: not placed within 10 minutes of its retry time",
			"delivery_id", due.ParentID)
		return phoneRetryResult{}
	case domain.PhoneRetryClosed:
		p.count(rp.label, claim.Reason)
		if claim.Reason == domain.PhoneReasonStormLimited {
			// Counted as a delivery's storm refusal is (§6.2, §9).
			if m := p.ph.metrics; m != nil {
				m.RecordPhoneQuotaEvent("storm", string(domain.ChannelVoice), "exceeded")
			}
		}
		if claim.Reason == domain.PhoneReasonQuotaExceeded {
			// Counted as a delivery's quota refusal is (§6.1, §9): the scope its notes name.
			if m, scope := p.ph.metrics, domain.PhoneQuotaScopeOfNotes(claim.Notes); m != nil && scope != "" {
				m.RecordPhoneQuotaEvent(scope, string(domain.ChannelVoice), "exceeded")
			}
		}
		p.ph.logger.Info("phone retry closed without a call", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "reason", claim.Reason)
		return phoneRetryResult{written: true, err: p.handOver(ctx, projectID, claim.ChildID, claim.Reason, target)}
	case domain.PhoneRetryProceed:
	default:
		return phoneRetryResult{err: fmt.Errorf("unknown phone retry claim status %q", claim.Status)}
	}

	alert := telephony.PhoneAlert{Kind: telephony.AlertKind(claim.AlertKind), State: claim.ServiceState,
		Step: claim.Step, SubjectName: claim.SubjectName, IsService: claim.IsService,
		ProjectName: claim.ProjectName, IncidentRef: claim.IncidentRef}
	if claim.UserBound && domain.PhoneAckKind(claim.AlertKind) {
		if g := claim.Inbound.GatherURL(claim.ChildID); g != "" {
			alert.Keys = &telephony.VoiceKeys{GatherURL: g, Snooze: claim.HasLadder}
		}
	}
	twiml := telephony.RenderVoice(alert, voiceLanguage(target, rp.eff.Settings))

	// A replica whose settings snapshot lags the database (a provider without voice, or none that can be
	// built) makes no request and finishes the child provider_unreachable — final for a retry, which
	// is never claimed again (P8). Accepted: the window is one snapshot refresh, and the first call
	// was placed.
	prov, name := rp.callable(p.ph), rp.name
	answer := placePhone(ctx, prov, domain.ChannelVoice, target.Number, twiml,
		telephony.SendOptions{StatusCallback: claim.Inbound.StatusURL(claim.ChildID)})
	outcome := domain.PhoneOutcome{Reason: string(answer.Outcome), HTTPStatus: answer.HTTPStatus,
		Code: answer.Code, Ref: answer.Ref}
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
	err = p.ph.store.FinishPhoneDelivery(rec, claim.ChildID, outcome)
	cancel()
	if errors.Is(err, domain.ErrPhoneDeliveryClosed) {
		// The leader's stale pass closed the child outcome_unknown meanwhile: its fallback sweep hands it
		// (FR-041c owner answer O2), not this pass.
		p.ph.logger.Warn("phone retry answered after its row was closed", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "outcome", outcome.Reason)
		return phoneRetryResult{written: true}
	}
	if err != nil {
		// The child stays `sending`; the leader's stale pass closes it as outcome_unknown (D33). The
		// parent is claimed, so it is never called again (P8).
		return phoneRetryResult{written: true, err: err}
	}
	p.count(name, outcome.Reason)
	switch answer.Outcome {
	case telephony.Sent:
	case telephony.Rejected:
		p.ph.logger.Warn("phone retry rejected by the provider", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "status", answer.HTTPStatus, "code", answer.Code)
		return phoneRetryResult{written: true, err: p.handOver(ctx, projectID, claim.ChildID, outcome.Reason, target)}
	default:
		// Final for a retry: there is no second one (P8).
		p.ph.logger.Warn("phone retry could not reach the provider", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "err", unreachableError(answer))
	}
	return phoneRetryResult{written: true}
}

// handOver hands the retry's row childID, closed with reason, to its channel's fallback when the reason
// is one handed over (FR-041c §5.4, §6.3): its own message — a retry is not an outbox event and shares
// none — rendered from the first call's outbox event (owner answer O1), and final. incident_settled,
// not_deliverable and provider_unreachable are not handed over. The error is a read, claim or record
// that failed: the row is then taken by the leader's sweep.
func (p *phoneRetryPass) handOver(ctx context.Context, projectID, childID, reason string, t domain.PhoneTarget) error {
	if !domain.IsPhoneFallbackReason(reason) || childID == "" {
		return nil
	}
	if err := p.d.handRetryToPhoneFallback(ctx, p.ph, projectID, childID, t); err != nil {
		return fmt.Errorf("fallback: %w", err)
	}
	return nil
}

func (p *phoneRetryPass) count(provider, reason string) {
	if m := p.ph.metrics; m != nil {
		m.RecordPhoneDelivery(string(domain.ChannelVoice), provider, reason)
	}
}
