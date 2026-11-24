package telephony

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.3 "The message": one line per phone channel, the line of its reason exactly as the table
// spells it, the channel's name normalised as a name is in an alert text, named lines in the order of
// the channels' names, and ONE quiet-hours line however many rows, naming nobody, first (§6.3,
// revision 15: so that it is never among the "N more").
func TestFallbackLines(t *testing.T) {
	want := map[string]string{
		domain.PhoneReasonTelephonyDisabled:          `📵 Not phoned via "Ann": phone alerts are off for this project. Sent here as its fallback.`,
		domain.PhoneReasonVoiceUnsupportedByProvider: `📵 Not phoned via "Ann": the provider in use cannot place calls. Sent here as its fallback.`,
		domain.PhoneReasonStormLimited:               `📵 Not phoned via "Ann": too many phone alerts in the last hour. Sent here as its fallback.`,
		domain.PhoneReasonQuotaExceeded:              `📵 Not phoned via "Ann": the monthly phone quota is spent. Sent here as its fallback.`,
		domain.PhoneReasonProviderRejected:           `📵 Not phoned via "Ann": the provider refused the message. Sent here as its fallback.`,
		domain.PhoneReasonOutcomeUnknown:             `📵 Possibly not phoned via "Ann": the provider did not confirm the message. Sent here as its fallback.`,
		domain.PhoneReasonQuietHoursDeferred:         `📵 Not phoned: quiet hours. Sent here as a fallback.`,
	}
	for _, reason := range domain.PhoneFallbackReasons() {
		got := FallbackLines([]FallbackEntry{{ChannelName: "Ann", ChannelID: "c1", Reason: reason}})
		if len(got) != 1 || got[0] != want[reason] {
			t.Errorf("%s: %q; want %q", reason, got, want[reason])
		}
	}
	if len(want) != len(domain.PhoneFallbackReasons()) {
		t.Fatalf("the table covers %d reasons; the handed set has %d", len(want), len(domain.PhoneFallbackReasons()))
	}

	// Five channels: two in quiet hours as ONE line naming nobody, first; three named in name order.
	got := FallbackLines([]FallbackEntry{
		{ChannelName: "Zoe", ChannelID: "c5", Reason: domain.PhoneReasonQuietHoursDeferred},
		{ChannelName: "bob\n‮on\tcall ", ChannelID: "c2", Reason: domain.PhoneReasonStormLimited},
		{ChannelName: "Ann", ChannelID: "c3", Reason: domain.PhoneReasonQuotaExceeded},
		{ChannelName: "Ann", ChannelID: "c1", Reason: domain.PhoneReasonOutcomeUnknown},
		{ChannelName: "Carl", ChannelID: "c4", Reason: domain.PhoneReasonQuietHoursDeferred},
	})
	wantLines := []string{
		`📵 Not phoned: quiet hours. Sent here as a fallback.`,
		`📵 Possibly not phoned via "Ann": the provider did not confirm the message. Sent here as its fallback.`,
		`📵 Not phoned via "Ann": the monthly phone quota is spent. Sent here as its fallback.`,
		`📵 Not phoned via "bob on call": too many phone alerts in the last hour. Sent here as its fallback.`,
	}
	if !reflect.DeepEqual(got, wantLines) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantLines, "\n"))
	}
	for _, l := range got {
		if strings.Contains(l, "Zoe") || strings.Contains(l, "Carl") {
			t.Fatalf("a quiet-hours line names its channel: %q", l)
		}
	}
	// A name that normalises to nothing is still a name.
	if got := FallbackLines([]FallbackEntry{{ChannelName: "​", Reason: domain.PhoneReasonStormLimited}}); len(got) != 1 ||
		!strings.Contains(got[0], `via "?"`) {
		t.Fatalf("empty name: %q", got)
	}
	// A reason that is not handed over has no line.
	if got := FallbackLines([]FallbackEntry{{ChannelName: "Ann", Reason: domain.PhoneReasonProviderUnreachable}}); len(got) != 0 {
		t.Fatalf("provider_unreachable: %q; want no line", got)
	}
}

// FR-041c §6.3 (revision 15): "At most ten lines, then `📵 … and N more phone channels were not
// phoned.`" — the quiet-hours line, when there is one, is the first of the ten (one line however many
// rows, so it is never among the "N more"); the named lines follow by name and are cut after the tenth
// line in all, and N counts the named phone channels whose lines were cut. Ten lines are all shown;
// eleven are ten and the count.
func TestFallbackLinesAtMostTen(t *testing.T) {
	named := func(n int, reason string) []FallbackEntry {
		var es []FallbackEntry
		for i := n; i >= 1; i-- { // reversed: the lines come out in name order whatever the input's
			id := fmt.Sprintf("c%02d", i)
			es = append(es, FallbackEntry{ChannelName: "person " + id, ChannelID: id, Reason: reason})
		}
		return es
	}
	line := func(i int) string {
		return fmt.Sprintf(`📵 Not phoned via "person c%02d": too many phone alerts in the last hour. Sent here as its fallback.`, i)
	}
	lines := func(n int) []string {
		var ls []string
		for i := 1; i <= n; i++ {
			ls = append(ls, line(i))
		}
		return ls
	}
	quiet := func(n int) []FallbackEntry {
		var es []FallbackEntry
		for i := 0; i < n; i++ {
			es = append(es, FallbackEntry{ChannelName: fmt.Sprintf("asleep %d", i), ChannelID: fmt.Sprintf("q%d", i),
				Reason: domain.PhoneReasonQuietHoursDeferred})
		}
		return es
	}
	// The spec's line, byte for byte: U+1F4F5, a space, U+2026, a space; "channels" whatever N is.
	more := func(n int) string {
		return "\U0001F4F5 \u2026 and " + fmt.Sprint(n) + " more phone channels were not phoned."
	}
	if more(1) != "📵 … and 1 more phone channels were not phoned." {
		t.Fatalf("the test's own line is not the spec's: %q", more(1))
	}

	cases := []struct {
		name    string
		entries []FallbackEntry
		want    []string
	}{
		{"ten named lines: all of them", named(10, domain.PhoneReasonStormLimited), lines(10)},
		{"eleven named lines: ten, and 1 more", named(11, domain.PhoneReasonStormLimited), append(lines(10), more(1))},
		{"thirty-five named lines: ten, and 25 more", named(35, domain.PhoneReasonStormLimited), append(lines(10), more(25))},
		{"nine named and the quiet line: ten lines, all of them, the quiet line first",
			append(named(9, domain.PhoneReasonStormLimited), quiet(3)...), append([]string{FallbackQuietHoursLine}, lines(9)...)},
		{"ten named and the quiet line of three rows: the quiet line, nine, and 1 more",
			append(named(10, domain.PhoneReasonStormLimited), quiet(3)...),
			append(append([]string{FallbackQuietHoursLine}, lines(9)...), more(1))},
		{"eleven named and the quiet line of two rows: the quiet line, nine, and 2 more",
			append(named(11, domain.PhoneReasonStormLimited), quiet(2)...),
			append(append([]string{FallbackQuietHoursLine}, lines(9)...), more(2))},
		{"twelve named and the quiet line: the quiet line first, nine named, and 3 more",
			append(quiet(1), named(12, domain.PhoneReasonStormLimited)...),
			append(append([]string{FallbackQuietHoursLine}, lines(9)...), more(3))},
		{"only quiet rows, forty of them: one line", quiet(40), []string{FallbackQuietHoursLine}},
	}
	for _, c := range cases {
		got := FallbackLines(c.entries)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
		if len(got) > 11 {
			t.Errorf("%s: %d lines; at most ten and the count", c.name, len(got))
		}
	}
}

// FR-041c §6.3 (revision 15): "a `<name>` longer than 60 characters is cut to 60 and ends in `…`". A
// character is a Unicode code point (a rune), never a byte; the cut is of the name as an alert text
// normalises it, so white space and format characters a name carries are judged after they are
// folded; a cut name is its first 59 runes and U+2026, 60 runes in all, valid UTF-8 whatever its script;
// a name of 60 runes or fewer is unchanged. The order of the lines stays that of the full (normalised)
// names, then the ids.
func TestFallbackLinesNameCut(t *testing.T) {
	nameIn := func(line string) string {
		const open, closing = `via "`, `": `
		i := strings.Index(line, open)
		j := strings.LastIndex(line, closing)
		if i < 0 || j < i {
			t.Fatalf("no name in %q", line)
		}
		return line[i+len(open) : j]
	}
	one := func(name string) string {
		got := FallbackLines([]FallbackEntry{{ChannelName: name, ChannelID: "c1", Reason: domain.PhoneReasonStormLimited}})
		if len(got) != 1 {
			t.Fatalf("%d lines for one channel", len(got))
		}
		if !utf8.ValidString(got[0]) {
			t.Fatalf("line is not valid UTF-8: %q", got[0])
		}
		if want := `📵 Not phoned via "` + nameIn(got[0]) + `": too many phone alerts in the last hour. Sent here as its fallback.`; got[0] != want {
			t.Fatalf("line %q; want the storm line around its name", got[0])
		}
		return nameIn(got[0])
	}
	runes := func(s string, n int) string { return strings.Repeat(s, n) }
	firstRunes := func(s string, n int) string { return string([]rune(s)[:n]) }

	cases := []struct {
		label, name, want string
	}{
		{"60 runes: unchanged", runes("a", 60), runes("a", 60)},
		{"61 runes: 59 and …", runes("a", 60) + "b", runes("a", 59) + "…"},
		{"500 runes: 59 and …", runes("x", 500), runes("x", 59) + "…"},
		{"Cyrillic, 70 runes of 2 bytes: cut at a rune", runes("ж", 70), runes("ж", 59) + "…"},
		{"CJK, 61 runes of 3 bytes: cut at a rune", runes("值", 61), runes("值", 59) + "…"},
		{"emoji, 61 runes of 4 bytes: cut at a rune", runes("🚨", 61), runes("🚨", 59) + "…"},
		{"mixed scripts, 100 runes", runes("aж值🚨", 25), firstRunes(runes("aж值🚨", 25), 59) + "…"},
		{"60 multibyte runes: unchanged", runes("🚨", 60), runes("🚨", 60)},
		// Normalisation first: 30 + 40 zero-width spaces (format characters, dropped) + 30 is 60 runes.
		{"over 60 before normalisation, 60 after: unchanged", runes("a", 30) + runes("\u200b", 40) + runes("b", 30),
			runes("a", 30) + runes("b", 30)},
		// White space runs fold to one space before the cut: 40 + "\n\t  " + 40 is 81 runes, then 59 and ….
		{"white space folded before the cut", runes("a", 40) + "\n\t  " + runes("b", 40),
			firstRunes(runes("a", 40)+" "+runes("b", 40), 59) + "…"},
		{"a name of 60 that ends in white space keeps 60 runes", " " + runes("c", 60) + "  ", runes("c", 60)},
	}
	for _, c := range cases {
		got := one(c.name)
		if got != c.want {
			t.Errorf("%s: %q (%d runes); want %q", c.label, got, utf8.RuneCountInString(got), c.want)
		}
		if n := utf8.RuneCountInString(got); n > 60 {
			t.Errorf("%s: %d runes; at most 60", c.label, n)
		}
	}

	// Order: by the full name, then the id — two names equal in their first 59 runes keep the order of
	// what follows, not of the id.
	long := runes("n", 70)
	got := FallbackLines([]FallbackEntry{
		{ChannelName: long + "b", ChannelID: "c1", Reason: domain.PhoneReasonStormLimited},
		{ChannelName: long + "a", ChannelID: "c2", Reason: domain.PhoneReasonQuotaExceeded},
	})
	if len(got) != 2 || !strings.Contains(got[0], "quota") || !strings.Contains(got[1], "too many") {
		t.Fatalf("order %q; want the name ending in a first", got)
	}
	if nameIn(got[0]) != runes("n", 59)+"…" || nameIn(got[1]) != runes("n", 59)+"…" {
		t.Fatalf("names %q, %q; want both cut", nameIn(got[0]), nameIn(got[1]))
	}
}
