package alerttext

import (
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	zwj  = '\u200D' // zero-width joiner: emoji sequences need it
	zwnj = '\u200C' // zero-width non-joiner: several scripts need it
)

// ellipsis ends a value that was cut (spec D2, D4 step 5, D5). It is one code point and one UTF-16
// code unit.
const ellipsis = "…"

// Name cleans and cuts a name for a chat, mail or webhook text (spec D4, steps 1–5):
//
//  1. a run of control characters (category Cc: line feed, carriage return, tab and the rest) and of
//     the line and paragraph separators U+2028 / U+2029 becomes one space;
//  2. format characters (category Cf) are dropped, except the joiners U+200D and U+200C;
//  3. ordinary spaces are left as they are — nothing is trimmed, runs are not collapsed;
//  4. a name that is empty once white space and the two joiners are taken out reads "?";
//  5. a name longer than max characters keeps its first max−1 and ends in "…", a joiner left at the
//     cut being dropped with it.
//
// A name within max that holds none of those characters and some visible one is returned unchanged,
// byte for byte (NFR-037).
func Name(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	inRun := false
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) || r == '\u2028' || r == '\u2029' {
			if !inRun {
				b.WriteByte(' ')
				inRun = true
			}
			continue
		}
		inRun = false
		b.WriteRune(r)
	}
	cleaned := strings.Map(func(r rune) rune {
		if r != zwj && r != zwnj && unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, b.String())

	visible := false
	for _, r := range cleaned {
		if !unicode.IsSpace(r) && r != zwj && r != zwnj {
			visible = true
			break
		}
	}
	if !visible {
		return "?"
	}
	if max < 1 || utf8.RuneCountInString(cleaned) <= max {
		return cleaned
	}
	kept := strings.TrimRight(firstRunes(cleaned, max-1), string([]rune{zwj, zwnj}))
	return kept + ellipsis
}

// Cut is the cut of the machine doors (spec D2): a value of at most max characters is returned as it
// is (a door keeps storing it as it does today); a longer one has the white space at its ends removed
// and, when it is still longer than max, keeps its first max−1 characters and ends in "…". It cleans
// nothing else.
func Cut(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	t := strings.TrimSpace(s)
	if utf8.RuneCountInString(t) <= max {
		return t
	}
	if max < 1 {
		return ""
	}
	return firstRunes(t, max-1) + ellipsis
}

// BoundChars is the belt of a finished text counted in characters (spec D5): a text longer than max
// code points loses its tail and ends in "…", at most max code points in all. A code point is never
// split.
func BoundChars(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	if max < 1 {
		return ""
	}
	return firstRunes(s, max-1) + ellipsis
}

// BoundUTF16 is the belt of a finished text counted in UTF-16 code units (spec D5, Telegram): a text
// longer than max units loses its tail and ends in "…", at most max units in all. A code point — and so
// a surrogate pair — is never split.
func BoundUTF16(s string, max int) string {
	if utf16Len(s) <= max {
		return s
	}
	if max < 1 {
		return ""
	}
	budget := max - 1 // "…" is one unit
	units := 0
	for i, r := range s {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1 // an invalid byte is sent as U+FFFD, one unit
		}
		if units+n > budget {
			return s[:i] + ellipsis
		}
		units += n
	}
	return s + ellipsis // not reached: the text was over max
}

// CutPlain keeps the first max code points of s, with no ellipsis: the cut of a spoken text, where "…"
// would be read aloud (spec D4, D5).
func CutPlain(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return firstRunes(s, max)
}

// UTF16Len reports the length of s in UTF-16 code units, the unit Telegram counts a text in.
func UTF16Len(s string) int { return utf16Len(s) }

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if l := utf16.RuneLen(r); l > 0 {
			n += l
		} else {
			n++
		}
	}
	return n
}

// firstRunes returns the first n code points of s.
func firstRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
