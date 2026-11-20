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

// RetryDuePhoneCalls runs one pass of the voice retry (§5.4, R25): at most 25 due parents, at most four
// at once, each call bounded by 5 s. For each parent: its channel's target as PhoneTargets reads it now
// (the zero target when the channel is no longer listed — the claim reads its verdict itself), then the
// claim, committed by the store. A Proceed claim is called — the parent's alert spoken again as part
// (a) speaks it, with keys posting to the child's `d` when the child is user-bound, its kind actionable
// and inbound active (P9), and the child's status callback — and the answer is stored on the child.
// A Closed claim places no call. Every child row that ends final in this pass is counted in
// cerbix_phone_deliveries_total, `incident_settled` included; NotClaimed and NoIncident write no child
// and count nothing; Abandoned (§5.4 "Not later than 10 minutes") writes no child, places no call,
// counts cerbix_phone_voice_retries_total{result="abandoned"} and logs one Warn line naming the
// parent delivery. The store judges the incident before the bound (revision 13), so a late retry of a
// settled incident is a Closed `incident_settled` and one with no incident a NoIncident: "abandoned"
// counts only calls that should have been placed.
//
// It returns how many child rows this pass wrote (Proceed and Closed claims). The error joins what
// failed per parent — a target read, a claim, a status it does not know, a write of the answer — and
// never carries a number (P3); a parent whose claim failed is claimed by a later pass, and a child
// whose answer could not be stored is closed as outcome_unknown by the leader's stale pass. Without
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
	pass := &phoneRetryPass{ph: ph, settings: ph.src.Settings()}
	pass.settingsLabel = pass.settings.Provider
	if pass.settingsLabel == "" {
		pass.settingsLabel = phoneProviderNone
	}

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
	ph       *phoneDeps
	settings domain.TelephonySettings
	// settingsLabel is the provider label of a child closed without a call: the provider in the
	// settings ("none" when there is none).
	settingsLabel string

	once     sync.Once
	provider telephony.Provider
	name     string // the built provider's label
}

type phoneRetryResult struct {
	written bool // this pass's claim wrote a child row
	err     error
}

// providerOnce builds the provider at the first Proceed claim of the pass — a pass whose claims all
// close builds none — and, as a delivery does, one that cannot be built answers every call as
// unreachable.
func (p *phoneRetryPass) providerOnce() (telephony.Provider, string) {
	p.once.Do(func() {
		prov, err := p.ph.src.Provider()
		if err != nil {
			p.ph.logger.Warn("phone provider unavailable; the due voice retries are recorded unreachable",
				"provider", p.settingsLabel, "err", err)
			p.provider, p.name = unavailableProvider{}, p.settingsLabel
			return
		}
		p.provider, p.name = prov, prov.Name()
	})
	return p.provider, p.name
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
	claim, err := p.ph.store.ClaimPhoneRetry(ctx, due.ParentID, target)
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
		p.count(p.settingsLabel, claim.Reason)
		if claim.Reason == domain.PhoneReasonStormLimited {
			// Counted as a delivery's storm refusal is (§6.2, §9).
			if m := p.ph.metrics; m != nil {
				m.RecordPhoneQuotaEvent("storm", string(domain.ChannelVoice), "exceeded")
			}
		}
		p.ph.logger.Info("phone retry closed without a call", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "reason", claim.Reason)
		return phoneRetryResult{written: true}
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
	twiml := telephony.RenderVoice(alert, voiceLanguage(target, p.settings))

	// A replica whose settings snapshot lags the database (a provider without voice, or none that can be
	// built) makes no request and finishes the child provider_unreachable — final for a retry, which
	// is never claimed again (P8). Accepted: the window is one snapshot refresh, and the first call
	// was placed.
	prov, name := p.providerOnce()
	answer := placePhone(ctx, prov, domain.ChannelVoice, target.Number, twiml,
		telephony.SendOptions{StatusCallback: claim.Inbound.StatusURL(claim.ChildID)})
	outcome := domain.PhoneOutcome{Reason: string(answer.Outcome), HTTPStatus: answer.HTTPStatus,
		Code: answer.Code, Ref: answer.Ref}
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneRecordTimeout)
	err = p.ph.store.FinishPhoneDelivery(rec, claim.ChildID, outcome)
	cancel()
	if errors.Is(err, domain.ErrPhoneDeliveryClosed) {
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
	default:
		// Final for a retry: there is no second one (P8).
		p.ph.logger.Warn("phone retry could not reach the provider", "delivery_id", claim.ChildID,
			"retry_of", due.ParentID, "channel_id", due.ChannelID, "err", unreachableError(answer))
	}
	return phoneRetryResult{written: true}
}

func (p *phoneRetryPass) count(provider, reason string) {
	if m := p.ph.metrics; m != nil {
		m.RecordPhoneDelivery(string(domain.ChannelVoice), provider, reason)
	}
}
