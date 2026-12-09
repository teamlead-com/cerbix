package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
)

// FR-041c §6.1, §9, O4 — the leader's quota pass. Every phoneQuotaEvery, in phoneQuotaLoop off the
// tick, it publishes the instance's counters as the gauge cerbix_phone_instance_quota_used{kind}, and
// claims the warnings due — 80 % and 100 % of a limit, or a first refusal (O4), each once per month per
// scope and kind — and mails each to its recipients; every phoneQuotaPurgeEvery the tick purges the
// counters of projects that no longer exist.
//
// The store claims ONE warning at a time, by a compare-and-set on the counter's `warned`, committed
// BEFORE its mail is sent, and the next is claimed only after that mail went — outside every transaction: two leaders never both send one, and a crash
// between the claim and the send loses that warning for the month rather than sending it twice — the
// "Quota spent" rows and the usage reads remain its trace. A failed send is logged and not retried, for
// the same reason. While mail cannot be sent (no SMTP configured) nothing is claimed, so the warning is
// still due once it can be.
//
// A STOP of the leader (shutdown, step-down) is not a crash: the leader knows what it did (iter-0232
// round 2, defect 13). A stop before the server may hold the warning for any recipient gives its claim
// back, and the next leader sends it; a stop after that does not cut the warning in half — the leader
// sends it to the remaining recipients at once, all within one window of phoneQuotaMailTimeout, so the
// stop waits that window and no longer (iter-0232 round 4). Either way
// nobody receives it twice and no month's warning is lost to a stop. What the server holds is what
// internal/mailer says (round 3, P2-3): a send is cut off by a stop only when it failed with
// mailer.ErrNotAccepted — the server certainly did not take the mail; a mail whose end the server
// answered 250 is sent, however the session ended, and one cut after its end was written and before
// the answer was read may be held by the server, so it is never sent again.
//
// The pass's budget (subCadenceTimeout) bounds its CLAIMS, not its mails (round 3, P2-3): a warning is
// claimed only while the budget lives, and each claimed warning's recipients are each sent with
// their own phoneQuotaMailTimeout on the leader's context — a warning of n recipients has n such
// bounds, whatever is left of the pass's budget. A live leader therefore loses no recipient and no
// claim to the budget; the price is a pass that may outlast the budget by the mails of the warning in
// hand, up to n × phoneQuotaMailTimeout against an SMTP server that hangs on every recipient — which
// is why the pass runs in a loop of its own, phoneQuotaLoop, off the leader's tick (iter-0232 round 3):
// a hung mail server delays the next quota pass, never dispatch, escalations or any other tick step.

const (
	phoneQuotaEvery      = time.Minute
	phoneQuotaPurgeEvery = time.Hour
	// phoneQuotaMailTimeout bounds one warning mail: the pass sends a handful a month.
	phoneQuotaMailTimeout = 15 * time.Second
	// phoneQuotaWarningsPerPass bounds the claims of one pass (two kinds per scope, two levels).
	phoneQuotaWarningsPerPass = 100
	// phoneQuotaReleaseTimeout bounds giving a claim back once the leader is stopping.
	phoneQuotaReleaseTimeout = 5 * time.Second
)

// PhoneQuotaMailer sends the quota warnings (§6.1). *mailer.Mailer implements it: whether it can send,
// the public base URL of the links, and a send bounded by the caller's context.
type PhoneQuotaMailer interface {
	Enabled() bool
	BaseURL() string
	SendContext(ctx context.Context, to, subject, body string) error
}

// PhoneQuotaSink is the leader's quota telemetry (§9, L11): the gauge of the instance's counters,
// forgotten on step-down, and cerbix_phone_quota_events_total's warn_80. *metrics.Registry implements it.
type PhoneQuotaSink interface {
	SetPhoneInstanceQuotaUsed(sms, minutes int64)
	ClearPhoneInstanceQuotaUsed()
	RecordPhoneQuotaEvent(scope, kind, event string)
}

// WithPhoneQuota wires the quota pass: mail sends the warnings (nil: none are claimed) and sink takes
// the gauge and the warn_80 count (nil: none). Both optional.
func (s *Scheduler) WithPhoneQuota(mail PhoneQuotaMailer, sink PhoneQuotaSink) *Scheduler {
	s.phoneQuotaMail, s.phoneQuotaSink = mail, sink
	return s
}

// phoneQuotaLoop runs the quota pass every phoneQuotaEvery for one leadership, first at once, in a
// goroutine of its own that lead cancels and joins on step-down (iter-0232 round 3): a mail server
// that hangs delays the next quota pass, never the leader's tick. One goroutine, so passes never
// overlap. Unlike phonePassLoop it puts no bound on the pass: the pass bounds its gauge and claims
// itself, and each mail by phoneQuotaMailTimeout.
func (s *Scheduler) phoneQuotaLoop(ctx context.Context) {
	ticks := s.phoneQuotaTicks
	if ticks == nil {
		ticker := time.NewTicker(phoneQuotaEvery)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for ctx.Err() == nil {
		s.runPhoneQuotaPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// runPhoneQuotaPass is one pass: the gauge, then the warnings. ctx is the leader's: the pass bounds
// its gauge and its claims by its budget itself, and its mails by phoneQuotaMailTimeout each.
func (s *Scheduler) runPhoneQuotaPass(ctx context.Context) {
	budget := subCadenceTimeout
	if s.phoneQuotaClaimBudget > 0 {
		budget = s.phoneQuotaClaimBudget
	}
	pass, cancel := context.WithTimeoutCause(ctx, budget, errStepBudget)
	defer cancel()
	if s.phoneQuotaSink != nil {
		if sms, minutes, err := s.store.PhoneInstanceQuotaUsed(pass); err != nil {
			s.stepFailed(pass, slog.LevelWarn, "phone_quota_gauge_failed", "error", err.Error())
		} else {
			s.phoneQuotaSink.SetPhoneInstanceQuotaUsed(sms, minutes)
		}
	}
	if s.phoneQuotaMail == nil || !s.phoneQuotaMail.Enabled() {
		return
	}
	// Claim one, send it, claim the next (T6 review), and claim only while the budget lives: a hung
	// mail server delays the pass by the warning in hand, and the others stay due for the next pass. A
	// claim the budget cuts off does not commit (store.ClaimPhoneQuotaWarning), so none is lost.
	for n := 0; n < phoneQuotaWarningsPerPass && pass.Err() == nil; n++ {
		w, ok, err := s.store.ClaimPhoneQuotaWarning(pass)
		if err != nil {
			s.stepFailed(pass, slog.LevelWarn, "phone_quota_warnings_failed", "error", err.Error())
			return
		}
		if !ok {
			return
		}
		s.sendPhoneQuotaWarning(ctx, w)
	}
}

// sendPhoneQuotaWarning mails one claimed warning to each of its recipients, each send bounded by
// phoneQuotaMailTimeout on the leader's context ctx — never by what is left of the pass's budget — and
// counts warn_80 once per 80 % warning sent.
//
// A stop of the leader before the server may hold the mail for any recipient gives the claim back
// (releasePhoneQuotaWarning): nobody received it, and the next leader sends it. A stop after that
// sends it to every remaining recipient AT ONCE, on contexts the stop does not cut, all within one
// window of phoneQuotaMailTimeout (finishPhoneQuotaWarning, iter-0232 round 4): the warning is never
// half sent and never sent twice, and the stop waits one window, not one per recipient. The server
// may hold the mail once a send succeeded, or failed without mailer.ErrNotAccepted (cut after the
// message's end was written); only a send that failed with it, during a stop, is one the stop cut
// off. A send that fails while the leader lives — its own bound, a refusal — is logged and not
// retried, as before.
func (s *Scheduler) sendPhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning) {
	subject, body := phoneQuotaWarningMail(w, s.phoneQuotaMail.BaseURL())
	sent := 0
	held := false // the server may hold the mail for a recipient: it is never given back
	for i := 0; i < len(w.Recipients); i++ {
		if stopping(ctx) {
			if !held {
				s.releasePhoneQuotaWarning(ctx, w)
				return
			}
			sent += s.finishPhoneQuotaWarning(ctx, w, w.Recipients[i:], subject, body)
			break
		}
		mctx, cancel := context.WithTimeout(ctx, phoneQuotaMailTimeout)
		err := s.phoneQuotaMail.SendContext(mctx, w.Recipients[i], subject, body)
		cancel()
		if err != nil {
			if !errors.Is(err, mailer.ErrNotAccepted) {
				held = true
			} else if stopping(ctx) {
				i-- // the stop cut this send off before the server took it: decided again above
				continue
			}
			s.phoneQuotaWarningNotSent(w, err)
			continue
		}
		sent++
		held = true
	}
	if w.Level == domain.PhoneQuotaWarn80 && s.phoneQuotaSink != nil {
		s.phoneQuotaSink.RecordPhoneQuotaEvent(w.Scope, string(domain.PhoneQuotaChannelKind(w.Kind)), "warn_80")
	}
	s.logger.Info("phone_quota_warning_sent", "scope", w.Scope, "project_id", w.ProjectID, "kind", w.Kind,
		"threshold_percent", w.Level, "recipients", sent)
}

// finishPhoneQuotaWarning sends a warning some recipient may already hold to the remaining recipients
// once the leader is stopping: every send at once, each on a context the stop does not cut, all ending
// with one window of phoneQuotaMailTimeout that opens now — so the loop's stop waits at most that
// window, whatever the number of recipients (iter-0232 round 4). A send that fails is logged and not
// retried. It returns how many were sent.
func (s *Scheduler) finishPhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning, recipients []string,
	subject, body string) int {
	window, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneQuotaMailTimeout)
	defer cancel()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		sent int
	)
	for _, to := range recipients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.phoneQuotaMail.SendContext(window, to, subject, body); err != nil {
				s.phoneQuotaWarningNotSent(w, err)
				return
			}
			mu.Lock()
			sent++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return sent
}

// phoneQuotaWarningNotSent is the WARN of one recipient's failed send.
func (s *Scheduler) phoneQuotaWarningNotSent(w domain.PhoneQuotaWarning, err error) {
	s.logger.Warn("phone_quota_warning_not_sent", "scope", w.Scope, "project_id", w.ProjectID,
		"kind", w.Kind, "threshold_percent", w.Level, "error", err.Error())
}

// releasePhoneQuotaWarning gives back the claim of a warning nobody received because the leader is
// stopping, on a context of its own bounded by phoneQuotaReleaseTimeout (the leader's has ended).
// Given back, the next leader sends it (INFO phone_quota_warning_released). Not given back because the
// counter was judged anew meanwhile, the new verdict stands and nothing is lost. A release that fails
// loses that month's warning, and phone_quota_warning_not_sent is its only record.
func (s *Scheduler) releasePhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneQuotaReleaseTimeout)
	defer cancel()
	released, err := s.store.ReleasePhoneQuotaWarning(rctx, w)
	if err != nil {
		s.logger.Warn("phone_quota_warning_not_sent", "scope", w.Scope, "project_id", w.ProjectID,
			"kind", w.Kind, "threshold_percent", w.Level, "error", err.Error())
		return
	}
	if released {
		s.logger.Info("phone_quota_warning_released", "scope", w.Scope, "project_id", w.ProjectID,
			"kind", w.Kind, "threshold_percent", w.Level)
	}
}

// purgeOrphanPhoneQuota is the hourly purge of the counters of deleted projects.
func (s *Scheduler) purgeOrphanPhoneQuota(ctx context.Context) {
	if n, err := s.store.PurgeOrphanPhoneQuotaUsage(ctx); err != nil {
		s.stepFailed(ctx, slog.LevelWarn, "purge_phone_quota_failed", "error", err.Error())
	} else if n > 0 {
		s.logger.Info("phone_quota_counters_purged", "count", n)
	}
}

// phoneQuotaWarningMail is a warning's subject and body (mock 1p, 6v-1…3): what was used of which limit
// in the month, what stops and until when, and where the limit is set — never a number, a code or a
// secret. A project's mail names the project; one on the instance's provider says the limit is the
// global admin's. The project's name is cleaned to one line and cut to alerttext.NameMax characters
// (FR-044 D4).
func phoneQuotaWarningMail(w domain.PhoneQuotaWarning, baseURL string) (subject, body string) {
	w.ProjectName = alerttext.Name(w.ProjectName, alerttext.NameMax)
	limitWord, unit, verb := "SMS", "SMS segments", "texted"
	if w.Kind == domain.PhoneQuotaCallMinutes {
		limitWord, unit, verb = "call-minute", "call minutes", "called"
	}
	project := w.Scope == domain.PhoneQuotaScopeProject
	if w.Level >= domain.PhoneQuotaWarn100 {
		subject = "[cerbix] Phone alerts: this month's " + limitWord + " limit is reached"
	} else {
		subject = fmt.Sprintf("[cerbix] Phone alerts: %d %% of this month's %s limit used", w.Level, limitWord)
	}
	if project {
		subject += " — project " + w.ProjectName
	}

	month := domain.PhoneQuotaMonthOf(w.Month)
	who, whose := "This cerbix instance", "its"
	if project {
		who = "Project " + w.ProjectName
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s has used %s of %s %s %s for %s %d (UTC).\n\n", who, domain.PhoneQuotaFigure(w.Used), whose,
		domain.PhoneQuotaFigure(w.Limit), unit, month.Month(), month.Year())
	alerts := "alerts"
	if project {
		alerts = "this project's alerts"
	}
	const after = " Each one is recorded on its incident and goes to its channel's fallback channel, if it has one.\n\n"
	if w.Level >= domain.PhoneQuotaWarn100 {
		fmt.Fprintf(&b, "%s are not %s until %s or a higher limit.%s", capitalize(alerts), verb, domain.PhoneQuotaResetText(w.Month), after)
	} else {
		fmt.Fprintf(&b, "When the limit is reached, %s are not %s until %s.%s", alerts, verb, domain.PhoneQuotaResetText(w.Month), after)
	}

	base := strings.TrimRight(baseURL, "/")
	tab, place := "telephony", "Settings → Administration → Telephony"
	if project {
		tab, place = "projecttelephony", "the project's Settings → Telephony"
	}
	where := place
	if base != "" {
		where = base + "/settings?tab=" + tab
	}
	if project && !w.OwnBlock {
		fmt.Fprintf(&b, "See the limit and usage: %s — the limit is set by a global admin, because this project uses the instance's provider.\n", where)
	} else {
		fmt.Fprintf(&b, "Change the limit: %s\n", where)
	}
	return subject, b.String()
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
