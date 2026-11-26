package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.1, §9, O4 — the leader's quota pass. Every phoneQuotaEvery it publishes the instance's
// counters as the gauge cerbix_phone_instance_quota_used{kind}, and claims the warnings due — 80 % and
// 100 % of a limit, or a first refusal (O4), each once per month per scope and kind — and mails each to
// its recipients; every phoneQuotaPurgeEvery it purges the counters of projects that no longer exist.
//
// The store claims ONE warning at a time, by a compare-and-set on the counter's `warned`, committed
// BEFORE its mail is sent, and the next is claimed only after that mail went — outside every transaction: two leaders never both send one, and a crash
// between the claim and the send loses that warning for the month rather than sending it twice — the
// "Quota spent" rows and the usage reads remain its trace. A failed send is logged and not retried, for
// the same reason. While mail cannot be sent (no SMTP configured) nothing is claimed, so the warning is
// still due once it can be.

const (
	phoneQuotaEvery      = time.Minute
	phoneQuotaPurgeEvery = time.Hour
	// phoneQuotaMailTimeout bounds one warning mail: the pass sends a handful a month.
	phoneQuotaMailTimeout = 15 * time.Second
	// phoneQuotaWarningsPerPass bounds the claims of one pass (two kinds per scope, two levels).
	phoneQuotaWarningsPerPass = 100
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

// runPhoneQuotaPass is one pass: the gauge, then the warnings.
func (s *Scheduler) runPhoneQuotaPass(ctx context.Context) {
	if s.phoneQuotaSink != nil {
		if sms, minutes, err := s.store.PhoneInstanceQuotaUsed(ctx); err != nil {
			s.logger.Warn("phone_quota_gauge_failed", "error", err.Error())
		} else {
			s.phoneQuotaSink.SetPhoneInstanceQuotaUsed(sms, minutes)
		}
	}
	if s.phoneQuotaMail == nil || !s.phoneQuotaMail.Enabled() {
		return
	}
	// Claim one, send it, claim the next (T6 review): a hung mail server that eats the pass's budget
	// loses at most the warning in hand; the others stay due for the next pass.
	for n := 0; n < phoneQuotaWarningsPerPass && ctx.Err() == nil; n++ {
		w, ok, err := s.store.ClaimPhoneQuotaWarning(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warn("phone_quota_warnings_failed", "error", err.Error())
			}
			return
		}
		if !ok {
			return
		}
		s.sendPhoneQuotaWarning(ctx, w)
	}
}

// sendPhoneQuotaWarning mails one claimed warning to each of its recipients, each send bounded, and
// counts warn_80 once per 80 % warning.
func (s *Scheduler) sendPhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning) {
	if w.Level == domain.PhoneQuotaWarn80 && s.phoneQuotaSink != nil {
		s.phoneQuotaSink.RecordPhoneQuotaEvent(w.Scope, string(domain.PhoneQuotaChannelKind(w.Kind)), "warn_80")
	}
	subject, body := phoneQuotaWarningMail(w, s.phoneQuotaMail.BaseURL())
	sent := 0
	for _, to := range w.Recipients {
		mctx, cancel := context.WithTimeout(ctx, phoneQuotaMailTimeout)
		err := s.phoneQuotaMail.SendContext(mctx, to, subject, body)
		cancel()
		if err != nil {
			s.logger.Warn("phone_quota_warning_not_sent", "scope", w.Scope, "project_id", w.ProjectID,
				"kind", w.Kind, "level", w.Level, "error", err.Error())
			continue
		}
		sent++
	}
	s.logger.Info("phone_quota_warning_sent", "scope", w.Scope, "project_id", w.ProjectID, "kind", w.Kind,
		"level", w.Level, "recipients", sent)
}

// purgeOrphanPhoneQuota is the hourly purge of the counters of deleted projects.
func (s *Scheduler) purgeOrphanPhoneQuota(ctx context.Context) {
	if n, err := s.store.PurgeOrphanPhoneQuotaUsage(ctx); err != nil {
		s.logger.Warn("purge_phone_quota_failed", "error", err.Error())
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
