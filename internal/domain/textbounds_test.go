package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// FR-044 §4.1, D1–D3: the two checks every door calls. Counted in code points; refused with
// `<field> must be at most <N> characters` and nothing before it.

func TestCheckNewTextCountsCodePoints(t *testing.T) {
	four := strings.Repeat("𝄞", alerttext.NameMax) // 120 four-byte characters: 480 bytes, 240 UTF-16 units
	cases := []struct {
		name  string
		value string
		max   int
		ok    bool
	}{
		{"empty", "", alerttext.NameMax, true},
		{"exactly the limit", strings.Repeat("a", alerttext.NameMax), alerttext.NameMax, true},
		{"one over", strings.Repeat("a", alerttext.NameMax+1), alerttext.NameMax, false},
		{"120 four-byte characters", four, alerttext.NameMax, true},
		{"121 four-byte characters", four + "𝄞", alerttext.NameMax, false},
		{"spaces count where the door stores them", " " + strings.Repeat("a", alerttext.NameMax), alerttext.NameMax, false},
		{"title at its limit", strings.Repeat("t", alerttext.TitleMax), alerttext.TitleMax, true},
		{"title one over", strings.Repeat("t", alerttext.TitleMax+1), alerttext.TitleMax, false},
		{"body at its limit", strings.Repeat("b", alerttext.BodyMax), alerttext.BodyMax, true},
		{"body one over", strings.Repeat("b", alerttext.BodyMax+1), alerttext.BodyMax, false},
	}
	for _, c := range cases {
		err := CheckNewText(TextFieldName, c.value, c.max)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestTextTooLongErrorSentence(t *testing.T) {
	for _, c := range []struct {
		field string
		max   int
		want  string
	}{
		{TextFieldName, alerttext.NameMax, "name must be at most 120 characters"},
		{TextFieldTitle, alerttext.TitleMax, "title must be at most 200 characters"},
		{TextFieldBody, alerttext.BodyMax, "body must be at most 10000 characters"},
	} {
		err := CheckNewText(c.field, strings.Repeat("x", c.max+1), c.max)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.field, err, c.want)
		}
		var tl TextTooLongError
		if !errors.As(err, &tl) || tl.Field != c.field || tl.Max != c.max {
			t.Errorf("%s: not a TextTooLongError naming the field and the limit: %#v", c.field, err)
		}
	}
}

// D3's three rules, and that rule 2 keeps the STORED value, not the one sent.
func TestCheckTextChangeAppliesTheThreeRules(t *testing.T) {
	max := alerttext.NameMax
	long := strings.Repeat("L", max+30)       // an old long name, over even when trimmed
	other := strings.Repeat("M", max+30)      // another long value
	short := strings.Repeat("s", max-10)      // within the limit
	padded := short + strings.Repeat(" ", 20) // a short name padded past the limit
	spacey := "  " + strings.Repeat("e", max) // over only by its outer spaces
	cases := []struct {
		name       string
		sent       string
		stored     string
		want       string
		wantRefuse bool
	}{
		{"rule 1: within the limit", short, long, short, false},
		{"rule 1: exactly the limit", strings.Repeat("x", max), long, strings.Repeat("x", max), false},
		{"rule 2: sent as stored", long, long, long, false},
		{"rule 2: other white space at the ends keeps the stored bytes", " \t" + long + "  ", long, long, false},
		{"rule 2: stored with spaces, sent without", long, "  " + long + " ", "  " + long + " ", false},
		{"rule 3: another long value", other, long, "", true},
		{"rule 3: a short stored name sent back padded", padded, short, "", true},
		{"rule 3: a long value over a short stored one", long, short, "", true},
		{"rule 1: over only by outer spaces, sent trimmed", strings.TrimSpace(spacey), spacey, strings.TrimSpace(spacey), false},
		{"rule 2: over only by outer spaces, sent as stored", spacey, spacey, spacey, false},
	}
	for _, c := range cases {
		got, err := CheckTextChange(TextFieldName, c.sent, c.stored, max)
		if c.wantRefuse {
			var tl TextTooLongError
			if !errors.As(err, &tl) || err.Error() != "name must be at most 120 characters" {
				t.Errorf("%s: err = %v, want the refusal", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: kept %q (%d), want %q (%d)", c.name, abbrev(got), len(got), abbrev(c.want), len(c.want))
		}
	}
}

// Sign-in (§4.1): each candidate trimmed before the fall-back to the next, then the machine cut.
func TestSignInDisplayName(t *testing.T) {
	if got := SignInDisplayName("   ", "alice"); got != "alice" {
		t.Errorf("a name of spaces = %q, want the username", got)
	}
	if got := SignInDisplayName("\t Alice Smith \n", "alice"); got != "Alice Smith" {
		t.Errorf("trimmed name = %q", got)
	}
	if got := SignInDisplayName("", "  ", "client-x"); got != "client-x" {
		t.Errorf("third candidate = %q", got)
	}
	if got := SignInDisplayName("", " "); got != "" {
		t.Errorf("no candidate = %q, want empty", got)
	}
	long := strings.Repeat("n", 500)
	got := SignInDisplayName(long, "alice")
	if want := strings.Repeat("n", alerttext.DisplayNameMax-1) + "…"; got != want {
		t.Errorf("a 500-character name = %d characters, want %d ending in …", len([]rune(got)), alerttext.DisplayNameMax)
	}
	exact := strings.Repeat("é", alerttext.DisplayNameMax)
	if got := SignInDisplayName(exact); got != exact {
		t.Errorf("a name of exactly the limit was changed")
	}
}

func abbrev(s string) string {
	if len(s) > 24 {
		return s[:12] + "…" + s[len(s)-12:]
	}
	return s
}
