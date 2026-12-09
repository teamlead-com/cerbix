package domain

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// iter-0232 round 5: a result's text is kept as said and made storable, and a value a log line names
// is cut at a rune boundary, never inside one.
func TestAResultsTextIsMadeStorableAndALoggedValueIsCutAtARuneBoundary(t *testing.T) {
	hb := StorableResult(Heartbeat{Msg: "a\x00b\xffc", CanaryRunKey: "run\x00key",
		ProbeError: &ProbeError{Reason: "r\x00"}})
	if hb.Msg != "a�b�c" || hb.ProbeError.Reason != "r�" {
		t.Errorf("msg %q, reason %q: want each NUL and each run of bytes that are not UTF-8 replaced by U+FFFD", hb.Msg, hb.ProbeError.Reason)
	}
	if hb.CanaryRunKey != "run\x00key" {
		t.Errorf("canary_run_key %q was changed: it is the scheduler's own value, not a text to clean", hb.CanaryRunKey)
	}
	orig := &ProbeError{Reason: "r\x00"}
	_ = StorableResult(Heartbeat{ProbeError: orig})
	if orig.Reason != "r\x00" {
		t.Errorf("the caller's probe error was changed in place: %q", orig.Reason)
	}
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"short", 64, "short"},
		{strings.Repeat("y", 63) + "é", 64, strings.Repeat("y", 63)}, // é is two bytes: not split
		{"��", 4, "�"},
	} {
		if got := CutText(c.in, c.max); got != c.want || !utf8.ValidString(got) {
			t.Errorf("CutText(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

// iter-0232 round 5: one rule drops a result alone, whatever its transport — a canary_run_key
// PostgreSQL's text cannot hold.
func TestOneRuleDropsAResultWhoseRunKeyCannotBeHeld(t *testing.T) {
	for key, want := range map[string]string{
		"": "", "1700000000": "", "run\x00key": ResultDropUnstorableRunKey, "run\xffkey": ResultDropUnstorableRunKey,
	} {
		if got := ResultDropReason(Heartbeat{CanaryRunKey: key, Msg: "a\x00b"}); got != want {
			t.Errorf("ResultDropReason(run key %q) = %q, want %q (the message is cleaned, never a reason to drop)", key, got, want)
		}
	}
}
