package telephony

import (
	"strconv"
	"strings"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// The replies of §5.2: ASCII only, durations and never a time of day. A subject
// arrives already labelled by SubjectLabel, as the alert SMS named it; "" when it
// has no label, and the reply then names the incident's reference alone.

// EmptyTwiML answers a number that gets no reply of any kind.
const EmptyTwiML = "<Response/>"

// SMSReplyTwiML wraps a reply text in the provider's response.
func SMSReplyTwiML(text string) string {
	return "<Response><Message>" + xmlEscape(text) + "</Message></Response>"
}

// GatherAnswer is the one spoken sentence that answers a key; the call ends after it.
func GatherAnswer(text, language string) string {
	return "<Response>" + sayTag(text, language) + "</Response>"
}

// SubjectLabel names a monitor or a service in a reply as the alert SMS named it (§5.2 revision 12):
// name is the name as that SMS rendered it (SMS.Subject — normalised, transliterated or not, shortened
// as it was shortened), and the label is "payments-api" or "service checkout". A name that is not
// ASCII — sent as written by a `unicode` instance — has no label at all (""): it is left out, not
// transliterated, since a transliteration is a name the person never saw and a reply stays ASCII.
// "ASCII" is GSM-7's: a backtick, ASCII but outside GSM-7, would turn the reply into UCS-2.
func SubjectLabel(name string, isService bool) string {
	name = normaliseName(name) // already normalised when rendered; a no-op then
	if name == "" || strings.IndexFunc(name, func(r rune) bool { return !isGSMASCII(r) }) >= 0 {
		return ""
	}
	if isService {
		return "service " + name
	}
	return name
}

// OpenCodeLabel is one open code in a list reply. Name is the subject's name as the reply names it — as
// the alert SMS recorded it, or the current name rendered by ReplySubjectName — and IsService whether
// the subject is a service; ReplySeveralOpen labels it (SubjectLabel), so a name that is not ASCII, or
// none, shows the code alone.
type OpenCodeLabel struct {
	Code      string
	Name      string
	IsService bool
}

// byName renders the acknowledger's name for an SMS ("" when it has none): transliterated, then cut
// to alerttext.PhoneNameMaxChars characters ending in ASCII "..." (FR-044 D4), so a reply stays GSM-7.
func byName(by string) string {
	return shorten([]rune(renderText(by, EncodingTransliterate)), alerttext.PhoneNameMaxChars)
}

// spokenName renders the acknowledger's name for a spoken answer ("" when it has none): normalised, not
// transliterated, and cut to alerttext.PhoneNameMaxChars characters without "…", which would be read
// aloud (FR-044 D4).
func spokenName(by string) string {
	return alerttext.CutPlain(normaliseName(by), alerttext.PhoneNameMaxChars)
}

// incidentOf names an incident by its reference and, when it has a label, its subject.
func incidentOf(ref, subj string) string {
	if subj == "" {
		return "incident " + ref + "."
	}
	return "incident " + ref + " " + subj + "."
}

func minutes(n int) string {
	if n == 1 {
		return "1 minute"
	}
	return strconv.Itoa(n) + " minutes"
}

func ReplyAcknowledged(ref, subj string) string { return "Acknowledged: " + incidentOf(ref, subj) }

// ReplyAlreadyAcknowledged names who did it only when by renders non-empty (R42).
func ReplyAlreadyAcknowledged(by, ref, subj string) string {
	if b := byName(by); b != "" {
		return "Already acknowledged by " + b + ": " + incidentOf(ref, subj)
	}
	return "Already acknowledged: " + incidentOf(ref, subj)
}

func ReplyAlreadyResolved(ref, subj string) string {
	return "Already resolved: " + incidentOf(ref, subj)
}

func ReplyNothingToAck(subj string) string {
	if subj == "" {
		return "Nothing to acknowledge: no open incident."
	}
	return "Nothing to acknowledge: " + subj + " has no open incident."
}

// ReplySeveralOpen lists at most three codes, newest first as given, then "and N more". Each name is cut
// to alerttext.PhoneNameMaxChars characters ending in ASCII "..." before it is labelled (FR-044 D4) — a
// name the alert SMS recorded too, and never the "service " prefix.
func ReplySeveralOpen(verb string, total int, newestFirst []OpenCodeLabel) string {
	shown := newestFirst
	if len(shown) > 3 {
		shown = shown[:3]
	}
	parts := make([]string, len(shown))
	for i, c := range shown {
		parts[i] = verb + " " + c.Code
		if subj := SubjectLabel(shorten([]rune(c.Name), alerttext.PhoneNameMaxChars), c.IsService); subj != "" {
			parts[i] += " " + subj
		}
	}
	s := strconv.Itoa(total) + " open: " + strings.Join(parts, ", ")
	if more := total - len(shown); more > 0 {
		s += " and " + strconv.Itoa(more) + " more"
	}
	return s
}

// BoundReply bounds a finished SMS reply (FR-044 D4): at most alerttext.SMSReplyMaxChars characters, the
// provider's limit for one message; a longer reply is cut there, ending in ASCII "...", and stays GSM-7.
// Every reply the inbound handler sends passes it before its segments are charged.
func BoundReply(text string) string { return shorten([]rune(text), alerttext.SMSReplyMaxChars) }

func ReplyWrongCode(verb, code string) string {
	return verb + " " + code + ": no open alert has this code."
}

func ReplyNoOpenCode() string { return "No open alert for this number." }

func ReplyAckPermissionGone(ref, subj string) string {
	return "Not acknowledged: you may no longer acknowledge " + incidentOf(ref, subj)
}

func ReplySnoozePermissionGone(ref, subj string) string {
	return "Not snoozed: you may no longer snooze " + incidentOf(ref, subj)
}

func ReplySnoozed(min int, ref, subj string) string {
	return "Snoozed for " + minutes(min) + ": " + incidentOf(ref, subj)
}

func ReplySnoozeShortened(min int, ref, subj string) string {
	return "Snoozed for " + minutes(min) + " - the 4 hour limit is reached: " + incidentOf(ref, subj)
}

func ReplySnoozeLimit(ref string) string {
	return "Not snoozed: incident " + ref + " has used its 4 hour snooze limit."
}

func ReplySnoozeNoLadder(ref string) string {
	return "Not snoozed: no escalation is scheduled for incident " + ref + "."
}

func ReplySnoozeAlreadyAcknowledged(ref, by string) string {
	if b := byName(by); b != "" {
		return "Not snoozed: incident " + ref + " is already acknowledged by " + b + "."
	}
	return "Not snoozed: incident " + ref + " is already acknowledged."
}

func ReplySnoozeAlreadyResolved(ref string) string {
	return "Not snoozed: incident " + ref + " is already resolved."
}

func ReplyNothingToSnooze(subj string) string {
	if subj == "" {
		return "Nothing to snooze: no open incident."
	}
	return "Nothing to snooze: " + subj + " has no open incident."
}

func ReplyMinutesOutOfRange(code string) string {
	return "SNOOZE takes 1 to 120 minutes, e.g. SNOOZE " + code + " 45"
}

// ReplyMinutesOutOfRangeNoCode is the range reply with several codes open (§5.2, revision 12): the
// range and the form of the command, naming no code.
func ReplyMinutesOutOfRangeNoCode() string {
	return "Minutes must be 1-120. Reply SNOOZE <code> <minutes>."
}

func ReplyHelp() string {
	return "cerbix: reply ACK <code> to acknowledge, or SNOOZE <code> <minutes> (1-120) to pause escalation. With one open alert the code can be left out."
}

// Spoken answers to a key (§5.2, mock 6q). The name of an acknowledger is
// normalised, not transliterated: it is spoken.
const (
	VoiceAcknowledged          = "Acknowledged."
	VoiceAlreadyResolved       = "This incident is already resolved."
	VoiceNothingToAck          = "There is nothing to acknowledge."
	VoiceAckPermissionGone     = "You may no longer acknowledge this incident."
	VoiceSnoozeLimit           = "Not snoozed. The 4 hour limit is reached."
	VoiceSnoozeNoLadder        = "Not snoozed. No escalation is scheduled."
	VoiceSnoozeAlreadyResolved = "Not snoozed. This incident is already resolved."
	VoiceSnoozePermissionGone  = "Not snoozed. You may no longer snooze this incident."
	VoiceNothingToSnooze       = "Not snoozed. There is nothing to snooze."
	VoiceGoodbye               = "Goodbye."
)

func VoiceAlreadyAcknowledged(by string) string {
	if b := spokenName(by); b != "" {
		return "Already acknowledged by " + b + "."
	}
	return "Already acknowledged."
}

func VoiceSnoozed(min int) string { return "Snoozed for " + minutes(min) + "." }

func VoiceSnoozeShortened(min int) string {
	return "Snoozed for " + minutes(min) + ". The 4 hour limit is reached."
}

func VoiceSnoozeAlreadyAcknowledged(by string) string {
	if b := spokenName(by); b != "" {
		return "Not snoozed. Already acknowledged by " + b + "."
	}
	return "Not snoozed. Already acknowledged."
}
