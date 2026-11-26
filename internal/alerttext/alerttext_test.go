package alerttext

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNameStepsOfD4(t *testing.T) {
	family := "👨\u200D👩\u200D👧" // one emoji, joined by U+200D
	cases := []struct {
		name, in, want string
	}{
		{"plain unchanged", "API Gateway", "API Gateway"},
		{"two spaces kept", "API  Gateway", "API  Gateway"},
		{"no-break space kept", "API\u00A0Gateway", "API\u00A0Gateway"},
		{"outer spaces kept", "  api  ", "  api  "},
		{"joined emoji kept", "db " + family, "db " + family},
		{"non-joiner kept", "a\u200Cb", "a\u200Cb"},
		{"line feed one space", "a\nb", "a b"},
		{"CRLF run one space", "a\r\nb", "a b"},
		{"tab one space", "a\tb", "a b"},
		{"line separator", "a\u2028b", "a b"},
		{"paragraph separator", "a\u2029b", "a b"},
		{"mixed run one space", "a\n\u2028\t\rb", "a b"},
		{"DEL is Cc", "a\x7fb", "a b"},
		{"C1 control is Cc", "a\u0085b", "a b"},
		{"zero-width space dropped", "a\u200Bb", "ab"},
		{"bidi override dropped", "a\u202Eb", "ab"},
		{"BOM dropped", "\uFEFFab", "ab"},
		{"empty", "", "?"},
		{"spaces only", "   ", "?"},
		{"controls only", "\n\t", "?"},
		{"joiners only", "\u200D\u200C", "?"},
		{"no-break spaces only", "\u00A0\u00A0", "?"},
		{"format only", "\u200B", "?"},
	}
	for _, c := range cases {
		if got := Name(c.in, NameMax); got != c.want {
			t.Errorf("%s: Name(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestNameCut(t *testing.T) {
	exact := strings.Repeat("x", 120)
	if got := Name(exact, 120); got != exact {
		t.Fatalf("a name of exactly 120 changed: %q", got)
	}
	over := strings.Repeat("x", 121)
	if got := Name(over, 120); got != strings.Repeat("x", 119)+"…" {
		t.Fatalf("121 characters: %q", got)
	}
	if n := utf8.RuneCountInString(Name(strings.Repeat("é", 100000), 120)); n != 120 {
		t.Fatalf("a 100,000-character name cut to %d characters", n)
	}
	emoji := strings.Repeat("😀", 120) // 120 four-byte characters: counted as 120, not 480
	if got := Name(emoji, 120); got != emoji {
		t.Fatal("120 four-byte characters were cut")
	}
	// A joiner left at the cut is dropped with it.
	joined := strings.Repeat("a", 118) + "\u200D" + "bbbb"
	if got := Name(joined, 120); got != strings.Repeat("a", 118)+"…" {
		t.Fatalf("joiner at the cut: %q", got)
	}
	// The count is of the cleaned name: a break that becomes a space does not make it longer.
	if got := Name(strings.Repeat("y", 119)+"\u200B", 120); got != strings.Repeat("y", 119) {
		t.Fatalf("format character counted: %q", got)
	}
	if got := Name(strings.Repeat("t", 201), TitleMax); utf8.RuneCountInString(got) != 200 || !strings.HasSuffix(got, "…") {
		t.Fatalf("title cut: %q", got)
	}
}

func TestCutMachineDoors(t *testing.T) {
	if got := Cut("  short  ", 120); got != "  short  " {
		t.Fatalf("a value within the limit changed: %q", got)
	}
	padded := "  " + strings.Repeat("a", 120) + "  "
	if got := Cut(padded, 120); got != strings.Repeat("a", 120) {
		t.Fatalf("trimmed value that fits: %q", got)
	}
	long := "   " + strings.Repeat("b", 500)
	got := Cut(long, 120)
	if got != strings.Repeat("b", 119)+"…" {
		t.Fatalf("long value: %q", got)
	}
	if got := Cut("a\nb", 120); got != "a\nb" {
		t.Fatalf("Cut cleaned: %q", got)
	}
	if got := Cut(strings.Repeat("😀", 121), 120); utf8.RuneCountInString(got) != 120 {
		t.Fatalf("four-byte cut: %d", utf8.RuneCountInString(got))
	}
	if got := Cut(strings.Repeat("😀", 120), 120); got != strings.Repeat("😀", 120) {
		t.Fatal("120 four-byte characters were cut")
	}
}

func TestBoundChars(t *testing.T) {
	at := strings.Repeat("a", 4000)
	if BoundChars(at, 4000) != at {
		t.Fatal("4,000 characters cut")
	}
	got := BoundChars(at+"b", 4000)
	if utf8.RuneCountInString(got) != 4000 || !strings.HasSuffix(got, "…") {
		t.Fatalf("4,001 characters: %d", utf8.RuneCountInString(got))
	}
	// A four-byte character across the boundary is not split.
	s := strings.Repeat("a", 3998) + "😀😀"
	got = BoundChars(s, 3999)
	if !utf8.ValidString(got) || got != strings.Repeat("a", 3998)+"…" {
		t.Fatalf("split: %q", got[3990:])
	}
}

func TestBoundUTF16(t *testing.T) {
	at := strings.Repeat("a", 4096)
	if BoundUTF16(at, 4096) != at {
		t.Fatal("4,096 units cut")
	}
	got := BoundUTF16(at+"b", 4096)
	if UTF16Len(got) != 4096 || !strings.HasSuffix(got, "…") {
		t.Fatalf("4,097 units: %d", UTF16Len(got))
	}
	// A surrogate pair across the boundary: 4,094 + 2 + 2 units.
	s := strings.Repeat("a", 4094) + "😀😀"
	got = BoundUTF16(s, 4096)
	if !utf8.ValidString(got) || got != strings.Repeat("a", 4094)+"…" || UTF16Len(got) > 4096 {
		t.Fatalf("pair split or over: len %d", UTF16Len(got))
	}
	// 5,000 emoji: 10,000 units, bounded to at most 4,096 and still whole characters.
	got = BoundUTF16(strings.Repeat("😀", 5000), 4096)
	if UTF16Len(got) > 4096 || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("emoji: %d units", UTF16Len(got))
	}
	if strings.Count(got, "😀") != 2047 {
		t.Fatalf("emoji kept: %d", strings.Count(got, "😀"))
	}
}

func TestCutPlain(t *testing.T) {
	if got := CutPlain("short", 60); got != "short" {
		t.Fatal(got)
	}
	got := CutPlain(strings.Repeat("я", 61), 60)
	if got != strings.Repeat("я", 60) || strings.Contains(got, "…") {
		t.Fatalf("%q", got)
	}
	if got := CutPlain("😀😀", 1); got != "😀" {
		t.Fatalf("%q", got)
	}
}
