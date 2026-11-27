package domain

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// FR-044 / NFR-037 (func-alert-text-bounds.md §3 D1–D3, §4.1): the length checks of the doors a
// person or a file enters a name, a title or a body by. The limits are alerttext's (NameMax,
// DisplayNameMax, TitleMax, BodyMax); every door passes the one it bounds.
//
// They are deliberately NOT part of any type's Validate(): the store calls Validate() again inside
// every update and has no stored value to compare with, so a limit there would refuse pausing a
// monitor whose old name is long (§4.1). Each door calls a check itself, on the value AS THE DOOR
// STORES IT — after trimming where the door trims today, as sent where it stores the value as sent
// (D1) — so every value a door accepts is within the limit as stored.

// The field word of a refusal, and nothing before it (D2): FR-044's three below, and FR-046's (the
// Field* words of fieldbounds.go) — any JSON key of a bounded field.
const (
	TextFieldName  = "name"
	TextFieldTitle = "title"
	TextFieldBody  = "body"
)

// TextTooLongError is a value over its limit at a door a person or a file supplied it by (D2). The
// API answers it with 400 and its sentence, `<field> must be at most <N> characters` — or `… bytes`
// for a limit counted in bytes (FR-046 §4.2). Unit is UnitCharacters or UnitBytes; empty reads as
// characters.
type TextTooLongError struct {
	Field string
	Max   int
	Unit  string
}

func (e TextTooLongError) Error() string {
	unit := e.Unit
	if unit == "" {
		unit = UnitCharacters
	}
	return fmt.Sprintf("%s must be at most %d %s", e.Field, e.Max, unit)
}

// textCounter is how a limit is counted: code points, or bytes.
type textCounter struct {
	unit  string
	count func(string) int
}

var (
	countCharacters = textCounter{UnitCharacters, utf8.RuneCountInString}
	countBytes      = textCounter{UnitBytes, func(s string) int { return len(s) }}
)

// CheckNewText checks a value set on a new entity: within max code points, or refused.
func CheckNewText(field, value string, max int) error {
	return checkNew(countCharacters, field, value, max)
}

// CheckNewTextBytes is CheckNewText counted in bytes (FR-046 §4.2: the OIDC issuer).
func CheckNewTextBytes(field, value string, max int) error {
	return checkNew(countBytes, field, value, max)
}

func checkNew(c textCounter, field, value string, max int) error {
	if c.count(value) > max {
		return TextTooLongError{Field: field, Max: max, Unit: c.unit}
	}
	return nil
}

// CheckTextChange checks a value written to an existing entity against the one it has (D3) and
// returns the value to store:
//
//  1. a value within max code points is accepted and stored;
//  2. a value over the limit is accepted only when the stored value is itself over the limit and the
//     two are equal once the white space at their ends is removed — and then the STORED value is
//     returned, so the write keeps it as it is (on a door that trims too);
//  3. any other value over the limit is refused.
//
// So an old long name survives every edit of the entity's other fields, and no write makes a stored
// value longer than the limit: a short name sent back padded with spaces is refused by rule 3.
func CheckTextChange(field, sent, stored string, max int) (string, error) {
	return checkChange(countCharacters, field, sent, stored, max)
}

// CheckTextChangeBytes is CheckTextChange counted in bytes (FR-046 §4.2).
func CheckTextChangeBytes(field, sent, stored string, max int) (string, error) {
	return checkChange(countBytes, field, sent, stored, max)
}

func checkChange(c textCounter, field, sent, stored string, max int) (string, error) {
	if c.count(sent) <= max {
		return sent, nil
	}
	if c.count(stored) > max && strings.TrimSpace(sent) == strings.TrimSpace(stored) {
		return stored, nil
	}
	return "", TextTooLongError{Field: field, Max: max, Unit: c.unit}
}

// SignInDisplayName is a display name from an identity provider's token (§4.1, D2): each candidate,
// in order, has the white space at its ends removed BEFORE the fall-back to the next, so a name of
// spaces does not hide the username; the first non-empty one is cut by the machine cut to
// DisplayNameMax. A sign-in is never refused for its display name. No candidate left gives "".
func SignInDisplayName(candidates ...string) string {
	for _, c := range candidates {
		if t := strings.TrimSpace(c); t != "" {
			return alerttext.Cut(t, alerttext.DisplayNameMax)
		}
	}
	return ""
}
