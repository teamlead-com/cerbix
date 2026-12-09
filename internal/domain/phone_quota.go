package domain

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// The monthly phone quota counter (FR-041c §6.1, §8): one `phone_quota_usage` row per (scope, month,
// kind), reserved with one conditional UPDATE before the provider is called (P13).

// Scope kinds of a counter: the instance's, or a project's.
const (
	PhoneQuotaScopeInstance = "instance"
	PhoneQuotaScopeProject  = "project"
)

// PhoneQuotaInstanceScopeID is the instance counter's scope_id. The key is NOT NULL, and the instance
// is not a row anywhere a key could name, so its counters carry this fixed id; migration 00122's
// phone_quota_usage_scope_id_chk holds the instance to it and keeps every project off it. A project's
// id is drawn by gen_random_uuid() (version 4), which never yields the nil UUID.
const PhoneQuotaInstanceScopeID = "00000000-0000-0000-0000-000000000000"

// What a counter counts.
const (
	PhoneQuotaSMSSegments = "sms_segments"
	PhoneQuotaCallMinutes = "call_minutes"
)

// The warning levels a counter records once each per month (§6.1): `warned` is the highest sent.
const (
	PhoneQuotaWarn80  = 80
	PhoneQuotaWarn100 = 100
)

// The notes of a `quota_exceeded` row (§4.5, §6.1): which scope refused it.
const (
	PhoneNoteQuotaProject  = "quota_project"
	PhoneNoteQuotaInstance = "quota_instance"
)

// PhoneQuotaKindOf is the counter a message of channel kind k counts in: an SMS's segments, a call's
// minutes.
func PhoneQuotaKindOf(k ChannelType) string {
	if k == ChannelVoice {
		return PhoneQuotaCallMinutes
	}
	return PhoneQuotaSMSSegments
}

// PhoneQuotaChannelKind is the channel kind of counter kind q — the `kind` label of
// cerbix_phone_quota_events_total (§9), whose values are the channel kinds.
func PhoneQuotaChannelKind(q string) ChannelType {
	if q == PhoneQuotaCallMinutes {
		return ChannelVoice
	}
	return ChannelSMS
}

// PhoneQuotaScopeOfNotes is the scope a `quota_exceeded` row's notes name (PhoneQuotaScopeProject or
// PhoneQuotaScopeInstance), "" when they name none.
func PhoneQuotaScopeOfNotes(notes []string) string {
	for _, n := range notes {
		switch n {
		case PhoneNoteQuotaProject:
			return PhoneQuotaScopeProject
		case PhoneNoteQuotaInstance:
			return PhoneQuotaScopeInstance
		}
	}
	return ""
}

// PhoneQuotaNote is the note of a refusal by scope.
func PhoneQuotaNote(scope string) string {
	if scope == PhoneQuotaScopeInstance {
		return PhoneNoteQuotaInstance
	}
	return PhoneNoteQuotaProject
}

// PhoneQuotaCharge is what a message that is not an alert reserves (§6.1 "What else counts"): a
// person's verification code and the instance's test SMS count in the instance's scope; a fixed-number
// channel's code in its project's — and, through the instance's provider, in the instance's too
// (owner, O3); a project's own test SMS in the project's; a reply to an inbound SMS in the scope of
// the route key it arrived on. ProjectID is "" when the project's scope is not charged; Instance says
// whether the instance's is. Through both, the project's is reserved first and given back when the
// instance's refuses, as for a delivery.
//
// Month is set by the store when it reserved — the first day of the UTC month the units went to — so
// that a give-back (a send the provider rejected or never answered, PLAN L10) returns them to the same
// month; zero when nothing was reserved.
type PhoneQuotaCharge struct {
	ProjectID string
	Instance  bool
	Kind      string // PhoneQuotaSMSSegments or PhoneQuotaCallMinutes
	Amount    int
	Month     time.Time
}

// Charges reports whether c names any scope and any amount.
func (c PhoneQuotaCharge) Charges() bool {
	return (c.ProjectID != "" || c.Instance) && c.Amount > 0
}

// ErrPhoneQuotaExceeded: a monthly quota cannot take the message (§6.1). Matched with errors.Is; the
// error itself is a *PhoneQuotaExceededError naming the scope that refused.
var ErrPhoneQuotaExceeded = errors.New("the monthly phone quota is spent")

// PhoneQuotaExceededError is a refusal by a quota (§6.1): the scope and kind that refused, its usage
// and limit at the refusal, and the month. Its Error names no figure; the API builds the sentence the
// person reads, with the figures only where the reader may read that scope's usage.
type PhoneQuotaExceededError struct {
	Scope     string // PhoneQuotaScopeProject or PhoneQuotaScopeInstance
	ProjectID string // the project of a project's scope; "" for the instance's
	Kind      string // PhoneQuotaSMSSegments or PhoneQuotaCallMinutes
	Used      int64
	Limit     int64
	Month     time.Time
}

func (e *PhoneQuotaExceededError) Error() string {
	return "the " + e.Scope + "'s monthly phone quota (" + e.Kind + ") is spent"
}

// Is makes errors.Is(err, ErrPhoneQuotaExceeded) true.
func (e *PhoneQuotaExceededError) Is(target error) bool { return target == ErrPhoneQuotaExceeded }

// PhoneQuotaMonthOf is the first instant of t's UTC month.
func PhoneQuotaMonthOf(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// PhoneQuotaCounter is one kind's counter as the usage read returns it (§6.1): what was used this
// month, the limit in force (nil for none) and the highest warning sent (nil, 80 or 100).
type PhoneQuotaCounter struct {
	Used   int64  `json:"used"`
	Limit  *int64 `json:"limit"`
	Warned *int   `json:"warned"`
}

// PhoneQuotaUsage is one scope's usage this month (§6.1 "The read-out"): the UTC month, when it
// resets, and its two counters.
type PhoneQuotaUsage struct {
	Month       time.Time // the first instant of the UTC month
	ResetsAt    time.Time // the first instant of the next one
	SMSSegments PhoneQuotaCounter
	CallMinutes PhoneQuotaCounter
}

// PhoneQuotaProjectUsage is a project on its own provider account in the instance's read (§6.1, PLAN
// L6): its name and slug and its counters against its own limits.
type PhoneQuotaProjectUsage struct {
	ProjectID   string
	Project     string
	Slug        string
	SMSSegments PhoneQuotaCounter
	CallMinutes PhoneQuotaCounter
}

// PhoneQuotaWarning is one warning mail the scheduler leader claimed (§6.1, O4): the scope and kind,
// the level (80 or 100), the counter at the claim, the month, the recipients' addresses and, for a
// project, its name and whether it is on its own provider account (who sets its limit).
type PhoneQuotaWarning struct {
	Scope       string // PhoneQuotaScopeProject or PhoneQuotaScopeInstance
	ProjectID   string
	ProjectName string
	OwnBlock    bool
	Kind        string
	Level       int
	Used        int64
	Limit       int64
	Month       time.Time
	Recipients  []string
	// Prior is the level the counter's `warned` held before this warning was claimed, 0 for none:
	// what giving the claim back restores (iter-0232 round 2, defect 13).
	Prior int
}

// PhoneQuotaFigure writes a quota figure as the messages print it: a comma between each group of three
// digits (1,000).
func PhoneQuotaFigure(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, s = "-", s[1:]
	}
	out := ""
	for len(s) > 3 {
		out = "," + s[len(s)-3:] + out
		s = s[:len(s)-3]
	}
	return sign + s + out
}

// PhoneQuotaResetText is when month's quotas reset, as the messages say it: "1 December, 00:00 UTC".
func PhoneQuotaResetText(month time.Time) string {
	next := PhoneQuotaMonthOf(month).AddDate(0, 1, 0)
	return fmt.Sprintf("%d %s, 00:00 UTC", next.Day(), next.Month())
}
