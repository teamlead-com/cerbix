package telephony

import (
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// FallbackEntry is one phone delivery handed to a fallback channel (FR-041c §6.3): the phone channel's
// name as it is now, its id (the tie-break of two equal names), and the row's reason.
type FallbackEntry struct {
	ChannelName string
	ChannelID   string
	Reason      string
}

// fallbackReasonText is, per reason handed over, what follows the channel's name in its line (§6.3
// "The message"). The words say "for this project" and "the provider in use", never "this instance":
// under a project's own block the other would be false (§6.5).
var fallbackReasonText = map[string]string{
	domain.PhoneReasonTelephonyDisabled:          "phone alerts are off for this project",
	domain.PhoneReasonVoiceUnsupportedByProvider: "the provider in use cannot place calls",
	domain.PhoneReasonStormLimited:               "too many phone alerts in the last hour",
	domain.PhoneReasonQuotaExceeded:              "the monthly phone quota is spent",
	domain.PhoneReasonProviderRejected:           "the provider refused the message",
	domain.PhoneReasonOutcomeUnknown:             "the provider did not confirm the message",
}

// FallbackQuietHoursLine is the one line of every row deferred by quiet hours, however many: it names
// no channel — phone channels are named after people, and whose night it is is nobody's business in a
// team's channel (§6.3, D22).
const FallbackQuietHoursLine = "📵 Not phoned: quiet hours. Sent here as a fallback."

// FallbackMaxLines is how many reason lines a fallback message holds at most (§6.3, revision 15): a chat
// channel caps one message (4096 characters in Telegram), and a message that never fits would fail on
// every attempt. Past it the message says how many more were not phoned (fallbackMoreLine).
const FallbackMaxLines = 10

// FallbackMaxNameRunes is how many characters — Unicode code points, never bytes — a channel's name
// takes in a fallback line at most (§6.3, revision 15): a stored name may be longer than any door's
// limit (FR-044 D1: old rows keep their length), and ten lines of long names would not fit a chat
// message either. A longer name is its first FallbackMaxNameRunes-1 characters and "…", so
// FallbackMaxNameRunes in all. It is FR-044's phone bound, alerttext.PhoneNameMaxChars.
const FallbackMaxNameRunes = alerttext.PhoneNameMaxChars

// fallbackLineName is a name as a fallback line carries it: normalised as a name is in an alert text,
// then cut at FallbackMaxNameRunes characters, at a rune boundary, ending in "…".
func fallbackLineName(normalised string) string {
	if utf8.RuneCountInString(normalised) <= FallbackMaxNameRunes {
		return normalised
	}
	r := []rune(normalised)
	return string(r[:FallbackMaxNameRunes-1]) + "…"
}

// fallbackMoreLine is the line that follows the tenth when lines were cut (§6.3), n the named phone
// channels whose lines were: the spec's words, "channels" whatever n is.
func fallbackMoreLine(n int) string {
	return "📵 … and " + strconv.Itoa(n) + " more phone channels were not phoned."
}

// FallbackLines are the reason lines that open a fallback message (§6.3 "The message"): when any row
// was deferred by quiet hours, FallbackQuietHoursLine once, first; then one line per other phone
// channel, in the order of the channels' names (then ids), each name normalised as a name is in an
// alert text — line breaks and white space runs to one space, control and format characters dropped,
// never empty — and cut to FallbackMaxNameRunes characters (fallbackLineName). The order is that of
// the full normalised names, before the cut. No line carries a number, a window, a time zone, a quota
// figure or a code. A reason that is not handed over has no line.
//
// At most FallbackMaxLines of them (§6.3): the quiet-hours line, being first, is never cut; past the
// tenth line the named lines are cut, in their order, and one more line says how many phone channels
// the cut lines stood for, one per cut line. So a message has at most eleven reason lines.
func FallbackLines(entries []FallbackEntry) []string {
	type named struct{ name, id, line string }
	var lines []named
	quiet := 0
	for _, e := range entries {
		if e.Reason == domain.PhoneReasonQuietHoursDeferred {
			quiet++
			continue
		}
		text, ok := fallbackReasonText[e.Reason]
		if !ok {
			continue
		}
		name := displayName(e.ChannelName, EncodingUnicode)
		verb := "Not phoned"
		if e.Reason == domain.PhoneReasonOutcomeUnknown {
			verb = "Possibly not phoned"
		}
		lines = append(lines, named{name: name, id: e.ChannelID,
			line: "📵 " + verb + ` via "` + fallbackLineName(name) + `": ` + text + ". Sent here as its fallback."})
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].name != lines[j].name {
			return lines[i].name < lines[j].name
		}
		return lines[i].id < lines[j].id
	})
	out := make([]string, 0, FallbackMaxLines+1)
	if quiet > 0 {
		out = append(out, FallbackQuietHoursLine)
	}
	cut := 0
	for _, l := range lines {
		if len(out) == FallbackMaxLines {
			cut++
			continue
		}
		out = append(out, l.line)
	}
	if cut > 0 {
		out = append(out, fallbackMoreLine(cut))
	}
	return out
}

// LinkBase is the first of candidates — the telephony group's public_base_url, then mail's — that can
// carry an incident link (LinkBaseRenders), trimmed; "" when none can. It is the one choice of base for
// every phone message and every fallback that links an incident.
func LinkBase(candidates ...string) string {
	for _, c := range candidates {
		if u := strings.TrimSpace(c); u != "" && LinkBaseRenders(u) {
			return u
		}
	}
	return ""
}

// IncidentLink is the incident's short link under base, as an alert text carries it — base without its
// trailing slashes, "/i/", the normalised reference — or "" when there is no base that can carry it or no
// well-formed reference.
func IncidentLink(base, ref string) string {
	base = strings.TrimRight(LinkBase(base), "/")
	norm, ok := domain.NormalizeIncidentRef(ref)
	if base == "" || !ok {
		return ""
	}
	return base + "/i/" + norm
}
