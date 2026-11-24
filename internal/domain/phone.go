package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Phone channel types (FR-041a §4.3).
const (
	ChannelSMS   ChannelType = "sms"
	ChannelVoice ChannelType = "voice"
)

// IsPhoneChannelType reports whether t is an SMS or voice channel.
func IsPhoneChannelType(t ChannelType) bool { return t == ChannelSMS || t == ChannelVoice }

// Recipient modes of a phone channel.
const (
	PhoneRecipientUser   = "user"
	PhoneRecipientNumber = "number"
)

// Closed set of phone delivery statuses/reasons (§4.5): part (a)'s, part (b)'s incident_settled and
// part (c)'s quota_exceeded and quiet_hours_deferred.
const (
	PhoneReasonSending                    = "sending"
	PhoneReasonSent                       = "sent"
	PhoneReasonProviderUnreachable        = "provider_unreachable"
	PhoneReasonProviderRejected           = "provider_rejected"
	PhoneReasonOutcomeUnknown             = "outcome_unknown"
	PhoneReasonNotDeliverable             = "not_deliverable"
	PhoneReasonVoiceUnsupportedByProvider = "voice_unsupported_by_provider"
	PhoneReasonTelephonyDisabled          = "telephony_disabled"
	PhoneReasonStormLimited               = "storm_limited"
	// PhoneReasonIncidentSettled (part b, §5.4): a voice retry whose incident was acknowledged or
	// resolved before it was due. The row is closed with it and no call is placed.
	PhoneReasonIncidentSettled = "incident_settled"
	// PhoneReasonQuotaExceeded (part c, §6.1): a monthly quota of the project or the instance cannot
	// take the next message; `notes` say which (quota_project | quota_instance).
	PhoneReasonQuotaExceeded = "quota_exceeded"
	// PhoneReasonQuietHoursDeferred (part c, §6.4): the recipient's quiet hours, an alert D17 does not
	// let through. Not queued for the morning.
	PhoneReasonQuietHoursDeferred = "quiet_hours_deferred"
)

var phoneReasons = map[string]bool{
	PhoneReasonSending: true, PhoneReasonSent: true, PhoneReasonProviderUnreachable: true,
	PhoneReasonProviderRejected: true, PhoneReasonOutcomeUnknown: true, PhoneReasonNotDeliverable: true,
	PhoneReasonVoiceUnsupportedByProvider: true, PhoneReasonTelephonyDisabled: true, PhoneReasonStormLimited: true,
	PhoneReasonIncidentSettled: true, PhoneReasonQuotaExceeded: true, PhoneReasonQuietHoursDeferred: true,
}

// ValidPhoneReason reports whether r is in the closed reason set.
func ValidPhoneReason(r string) bool { return phoneReasons[r] }

// phoneFallbackReasons are the reasons handed to a phone channel's fallback (§6.3): the five
// deliberately not phoned and, by the owner's decision of 2026-11-23, the two the provider did not
// take. provider_unreachable is not one (the outbox retries the phone), and neither is
// not_deliverable (that channel was never a route). Migration 00122's
// phone_deliveries_fallback_reason_chk spells the same set: a fallback_status exists only on them.
var phoneFallbackReasons = []string{
	PhoneReasonTelephonyDisabled, PhoneReasonVoiceUnsupportedByProvider, PhoneReasonStormLimited,
	PhoneReasonQuotaExceeded, PhoneReasonQuietHoursDeferred, PhoneReasonProviderRejected, PhoneReasonOutcomeUnknown,
}

// PhoneFallbackReasons returns the reasons handed to the fallback (§6.3), a fresh slice each call.
func PhoneFallbackReasons() []string { return append([]string(nil), phoneFallbackReasons...) }

// IsPhoneFallbackReason reports whether a row closed with reason r is handed to its fallback (§6.3).
func IsPhoneFallbackReason(r string) bool {
	for _, h := range phoneFallbackReasons {
		if h == r {
			return true
		}
	}
	return false
}

// The outcome of a delivery handed to its fallback (§4.5, §6.3): `phone_deliveries.fallback_status`,
// beside the reason and never instead of it; NULL on a row whose reason is not handed over.
const (
	// PhoneFallbackNone: the channel names no fallback.
	PhoneFallbackNone = "none"
	// PhoneFallbackDelivered: the fallback accepted it — what makes the delivery count as Delivered
	// (D20). Only such a row stores which channel took it (fallback_channel_id, L3).
	PhoneFallbackDelivered = "delivered"
	// PhoneFallbackFailed: the fallback's delivery failed; the outbox retry redoes only the fallback.
	PhoneFallbackFailed = "failed"
	// PhoneFallbackUnavailable: the fallback is deleted, disabled or itself a phone channel.
	PhoneFallbackUnavailable = "unavailable"
)

// ValidPhoneFallbackStatus reports whether s is one of the four fallback outcomes.
func ValidPhoneFallbackStatus(s string) bool {
	switch s {
	case PhoneFallbackNone, PhoneFallbackDelivered, PhoneFallbackFailed, PhoneFallbackUnavailable:
		return true
	}
	return false
}

// Which account sent a delivery row (`phone_deliveries.provider_scope`, PLAN L1): the instance's
// provider or a project's own block (§6.5). It decides which quota a give-back or a call's minute
// adjustment goes to (§6.1), which codes a removed block closes, and which route key may answer for
// the row (§5.1). The values are the route key's scopes (R3).
const (
	PhoneProviderScopeInstance = TelephonyRouteScopeInstance
	PhoneProviderScopeProject  = TelephonyRouteScopeProject
)

// Notes: informational annotations on a delivery, not reasons.
const (
	PhoneNoteNoIncidentRef        = "no_incident_ref"
	PhoneNoteNoPublicURL          = "no_public_url"
	PhoneNoteLinkOmitted          = "link_omitted"
	PhoneNoteNoVerifiedNumber     = "no_verified_number"
	PhoneNoteRecipientNotEligible = "recipient_not_eligible"
	// PhoneNoteStormPerIncident and PhoneNoteStormPerNumber name the storm limit that refused a
	// `storm_limited` row (§4.5, §6.2) — the per-incident one includes its monitor-counted form. The
	// limit's value is never recorded.
	PhoneNoteStormPerIncident = "storm_per_incident"
	PhoneNoteStormPerNumber   = "storm_per_number"
)

// Reasons of the channel DTO's deliverable.reason (R11).
const (
	DeliverableDisabled                   = "disabled"
	DeliverableTelephonyDisabled          = "telephony_disabled"
	DeliverableVoiceUnsupportedByProvider = "voice_unsupported_by_provider"
	DeliverableNumberUnverified           = "number_unverified"
	DeliverableNoVerifiedNumber           = "no_verified_number"
	DeliverableRecipientNotEligible       = "recipient_not_eligible"
	DeliverableRecipientDeleted           = "recipient_deleted"
)

// ChannelDeliverable is a phone channel's answer to "is this a route" (D31 rule 1), with the reason
// (one of the Deliverable* constants above) when it is not (R11). Via is DeliverableViaFallback on a
// channel that is a route only through its live fallback (FR-041c §6.3): Route is then true and Reason
// is the telephony reason that would otherwise disqualify it.
type ChannelDeliverable struct {
	Route  bool   `json:"route"`
	Reason string `json:"reason,omitempty"`
	Via    string `json:"via,omitempty"`
}

var (
	e164Strip = strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "")
	e164Re    = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
)

// ErrInvalidPhone is returned for input that is not an E.164 number. It never
// carries the input (P3).
var ErrInvalidPhone = errors.New("invalid phone number")

// NormalizeE164 strips spaces, dashes, dots and parentheses and requires E.164.
func NormalizeE164(input string) (string, error) {
	s := e164Strip.Replace(input)
	if !e164Re.MatchString(s) {
		return "", ErrInvalidPhone
	}
	return s, nil
}

var twoDigitCodes = map[string]bool{}

func init() {
	for _, c := range strings.Split("20,27,30,31,32,33,34,36,39,40,41,43,44,45,46,47,48,49,51,52,53,54,55,56,57,58,60,61,62,63,64,65,66,81,82,84,86,90,91,92,93,94,95,98", ",") {
		twoDigitCodes[c] = true
	}
}

// MaskPhone renders "+<calling code>•••••<last 4 digits>" of an E.164 number,
// or "" for input that is not one.
func MaskPhone(e164 string) string {
	if !e164Re.MatchString(e164) {
		return ""
	}
	digits := e164[1:]
	n := 3
	switch {
	case digits[0] == '1' || digits[0] == '7':
		n = 1
	case twoDigitCodes[digits[:2]]:
		n = 2
	}
	return "+" + digits[:n] + "•••••" + digits[len(digits)-4:]
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NormalizeIncidentRef upper-cases s, folds the Crockford aliases (I, L -> 1;
// O -> 0) and reports whether the result is exactly 8 characters of the alphabet.
func NormalizeIncidentRef(s string) (string, bool) {
	if len(s) != 8 {
		return "", false
	}
	b := []byte(s)
	for i, ch := range b {
		if ch >= 0x80 {
			return "", false
		}
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		switch ch {
		case 'I', 'L':
			ch = '1'
		case 'O':
			ch = '0'
		}
		if strings.IndexByte(crockford, ch) < 0 {
			return "", false
		}
		b[i] = ch
	}
	return string(b), true
}

// UserPhone is a person's own number as every reader sees it (§4.2, D35): the mask, never the
// number — the owner's own `GET /api/v1/me` included. Language nil means the instance's voice
// language.
type UserPhone struct {
	NumberMasked string  `json:"number_masked"`
	Verified     bool    `json:"verified"`
	Language     *string `json:"language"`
	// QuietHours are the person's quiet hours (FR-041c §6.4), nil without. They are the person's own
	// business: a UserPhone is answered only to its owner (GET /api/v1/me and the owner's phone
	// writes), and nothing else carries them.
	QuietHours *UserQuietHours `json:"quiet_hours"`
}

// QuietHours is a person's quiet-hours window (FR-041c §6.4): wall-clock `HH:MM` times in an IANA
// zone, the start inclusive and the end exclusive. A window whose start is later than its end
// crosses midnight. Stored as this JSON in user_phones.quiet_hours.
type QuietHours struct {
	TZ    string `json:"tz"`
	Start string `json:"start"`
	End   string `json:"end"`
}

// UserQuietHours is the window as its owner reads it, with Active — whether it is in force now —
// computed by the server at the read, in PostgreSQL, the engine that evaluates it for a delivery
// (§6.4 "In force now", PLAN L9).
type UserQuietHours struct {
	QuietHours
	Active bool `json:"active"`
}

// UserPhonePreferences is one write of a person's phone preferences (PATCH
// /api/v1/me/phone/preferences, §4.2, §6.4): a field whose Set flag is false is left as it is; a set
// nil clears it.
type UserPhonePreferences struct {
	SetLanguage   bool
	Language      *string
	SetQuietHours bool
	QuietHours    *QuietHours
}

// Refusals of a quiet-hours write (§6.4). ErrQuietHoursInvalid wraps the shape errors of
// QuietHours.Validate; ErrQuietHoursUnknownZone is the store's: the zone is not one the database
// can load, which is the engine that evaluates the window (PLAN L9).
var (
	ErrQuietHoursInvalid     = errors.New("quiet hours are invalid")
	ErrQuietHoursUnknownZone = errors.New("quiet_hours.tz must be an IANA time zone name such as Europe/Berlin")
)

// maxQuietHoursZoneLen bounds a zone name before the database is asked about it; the longest IANA
// name is about 30 characters.
const maxQuietHoursZoneLen = 64

var (
	quietHoursTimeRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	quietHoursZoneRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+\-/]*$`)
)

// Validate checks the window's shape (§6.4): a zone name of the IANA shape — whether the server can
// load it is the store's question, asked of the engine that evaluates it (PLAN L9) — start and end
// `HH:MM` from 00:00 to 23:59, and start ≠ end, which would mean "never" or "always", and neither is
// what a person typing it meant. The error wraps ErrQuietHoursInvalid and names the field.
func (q QuietHours) Validate() error {
	switch {
	case q.TZ == "" || len(q.TZ) > maxQuietHoursZoneLen || !quietHoursZoneRe.MatchString(q.TZ):
		return fmt.Errorf("%w: %s", ErrQuietHoursInvalid, ErrQuietHoursUnknownZone.Error())
	case !quietHoursTimeRe.MatchString(q.Start):
		return fmt.Errorf("%w: quiet_hours.start must be a time HH:MM from 00:00 to 23:59", ErrQuietHoursInvalid)
	case !quietHoursTimeRe.MatchString(q.End):
		return fmt.Errorf("%w: quiet_hours.end must be a time HH:MM from 00:00 to 23:59", ErrQuietHoursInvalid)
	case q.Start == q.End:
		return fmt.Errorf("%w: quiet_hours.start and quiet_hours.end must differ", ErrQuietHoursInvalid)
	}
	return nil
}

// The rules of D17 (and D23) that let an alert through a person's quiet hours, as a delivery that rang
// through — a call or an SMS — names them in its notes (§6.4): `quiet_hours_broken:<rule>`.
const (
	// QuietHoursRuleCritical: rule 1 — the alert belongs to an open incident whose impact is critical
	// (for a monitor's DOWN: the project's default impact, the monitor opening its own incidents).
	QuietHoursRuleCritical = "critical"
	// QuietHoursRuleEscalationStep: rule 2 — an escalation step, whatever the incident's impact.
	QuietHoursRuleEscalationStep = "escalation_step"
	// QuietHoursRuleUnknownCritical: rule 3 (D23) — a service alert for `unknown` whose incident's
	// frozen mapping grades `down` as critical.
	QuietHoursRuleUnknownCritical = "unknown_critical"
)

// PhoneNoteQuietHoursBrokenPrefix starts the note of a call or an SMS that rang through quiet hours (§4.5, §6.4).
const PhoneNoteQuietHoursBrokenPrefix = "quiet_hours_broken:"

// PhoneNoteQuietHoursBroken is the note of a call or an SMS let through quiet hours by rule.
func PhoneNoteQuietHoursBroken(rule string) string { return PhoneNoteQuietHoursBrokenPrefix + rule }

// Subjects of a verification code: a person's own number, or a `number`-mode channel's (R6).
const (
	PhoneSubjectUser    = "user"
	PhoneSubjectChannel = "channel"
)

// Verification codes (§4.2, R5, R6). The hourly limit is counted on the REQUESTER — the principal
// who asks for the code (a person's user id, an API token's "apitoken:<id>") — across every number
// it verifies: its own and every `number` channel's (FR-041a review P2-3). The daily limit is the
// number's, across every requester.
const (
	PhoneCodeTTL                  = 10 * time.Minute
	PhoneCodeMaxAttempts          = 5
	PhoneCodesPerRequesterPerHour = 3
	PhoneCodesPerNumberPerDay     = 10
)

// Refusals of the phone-number writes. None of them carries the number (P3).
var (
	// ErrPhoneKeyMissing: a number is stored only as ciphertext and a keyed hash, both of which
	// need the at-rest key (D29).
	ErrPhoneKeyMissing = errors.New("phone numbers need security.encryption_key to be configured")
	// ErrPhoneNumberInUse: the number is another user's (one number, one person).
	ErrPhoneNumberInUse = errors.New("this number is registered to another user")
	// ErrPhoneSendLimited: R6 — 3 codes per requester per hour, 10 per number per day.
	ErrPhoneSendLimited = errors.New("too many verification codes were requested; try again later")
	// ErrPhoneCodeIncorrect: the code does not match the active one (the attempt is counted).
	ErrPhoneCodeIncorrect = errors.New("the verification code is incorrect")
	// ErrPhoneCodeExpired: the subject's latest code expired or was used, or there is none. A code
	// replaced by a newer send is NOT this: only the latest code is judged, so an older one is a
	// mismatch against it — ErrPhoneCodeIncorrect, with the attempt counted on the newer code.
	ErrPhoneCodeExpired = errors.New("the verification code has expired; request a new one")
	// ErrPhoneCodeAttemptsExhausted: five incorrect attempts end a code.
	ErrPhoneCodeAttemptsExhausted = errors.New("too many incorrect attempts; request a new code")
	// ErrPhoneNotHuman: machine users have no phone (§4.2).
	ErrPhoneNotHuman = errors.New("only a person can have a phone number")
	// ErrPhoneNoNumber: a new code is sent to the STORED number, and there is none (§4.2).
	ErrPhoneNoNumber = errors.New("no phone number is stored; enter your number first")
	// ErrPhoneAlreadyVerified: the stored number needs no code (§4.2).
	ErrPhoneAlreadyVerified = errors.New("this phone number is already verified")
)

// Refusals of the phone-channel writes (§4.2, §4.3, D3, D27, D28). None of them carries a number.
var (
	// ErrPhoneTelephonyDisabled: no phone channel is created or enabled while telephony is off (D27).
	ErrPhoneTelephonyDisabled = errors.New("phone alerts are turned off on this instance")
	// ErrPhoneVoiceUnsupported: the provider in force cannot place calls (D3).
	ErrPhoneVoiceUnsupported = errors.New("the telephony provider in force sends SMS only; a voice channel cannot be created or enabled")
	// ErrPhoneRecipientNotEligible: a `user` channel phones a person who reaches its project (§4.3).
	ErrPhoneRecipientNotEligible = errors.New("the recipient must be a person with access to the channel's project")
	// ErrPhoneRecipientFixed: a channel's recipient mode is fixed at creation (§4.3).
	ErrPhoneRecipientFixed = errors.New("a phone channel's recipient mode is fixed at creation; create another channel")
	// ErrPhoneNumberUnverified: a `number` channel is enabled only once its number is verified (§4.2).
	ErrPhoneNumberUnverified = errors.New("verify the channel's number before enabling it")
	// ErrPhoneChannelNotNumber: only a `number` channel has a number of its own to verify.
	ErrPhoneChannelNotNumber = errors.New("only a phone channel with its own number is verified this way")
)

// PhoneRecipient is one person a `user` channel of a project may phone (§4.3): never a number, not
// even masked — only whether the person has a verified one.
type PhoneRecipient struct {
	UserID        string `json:"user_id"`
	DisplayName   string `json:"display_name"`
	Email         string `json:"email"`
	PhoneVerified bool   `json:"phone_verified"`
}

var (
	// phoneLanguageRe is the BCP-47-ish shape the voice language of the settings has.
	phoneLanguageRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	phoneCodeRe     = regexp.MustCompile(`^[0-9]{6}$`)
)

// maxPhoneLanguageLen bounds a stored language tag; real tags are far shorter.
const maxPhoneLanguageLen = 35

// ValidPhoneLanguage reports whether s may be a person's alert language.
func ValidPhoneLanguage(s string) bool {
	return len(s) <= maxPhoneLanguageLen && phoneLanguageRe.MatchString(s)
}

// ValidPhoneCode reports whether s has the shape of a verification code: six ASCII digits.
func ValidPhoneCode(s string) bool { return phoneCodeRe.MatchString(s) }

// RecipientName is the display name of a `user` channel's recipient as the channel answers with it
// (§4.3): absent when Present is false (omitzero), null when Present and Name is nil (the user is
// deleted), else the name.
type RecipientName struct {
	Present bool
	Name    *string
}

// IsZero reports an absent name, which `omitzero` leaves out of the JSON.
func (n RecipientName) IsZero() bool { return !n.Present }

// MarshalJSON writes the name, or null.
func (n RecipientName) MarshalJSON() ([]byte, error) {
	if n.Name == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Name)
}

// UnmarshalJSON reads a name or null; either is present.
func (n *RecipientName) UnmarshalJSON(b []byte) error {
	n.Present, n.Name = true, nil
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	n.Name = &s
	return nil
}

// OnlyRouteFor is one phone channel's `only_route_for` (§4.3): at most 50 services, ordered by
// project name then slug, and how many there are in all.
type OnlyRouteFor struct {
	Services []ServiceWithoutRoute
	Total    int
}

// SetOnlyRouteFor puts o on the channel: an empty list, never null, for a channel that is nobody's
// only route.
func (c *NotificationChannel) SetOnlyRouteFor(o OnlyRouteFor) {
	services := o.Services
	if services == nil {
		services = []ServiceWithoutRoute{}
	}
	total := o.Total
	c.OnlyRouteFor, c.OnlyRouteForTotal = &services, &total
}
