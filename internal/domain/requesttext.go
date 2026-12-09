package domain

import (
	"strings"
	"unicode/utf8"
)

// UnstorableTextSentence is the one sentence a request's text that PostgreSQL's text cannot hold is
// refused with, on the API's routes and the sign-in routes alike (iter-0230 C, iter-0232 round 4).
// It names neither the value nor the field: the value may be long or private.
const UnstorableTextSentence = "a text value contains a NUL character or is not valid UTF-8"

// UnstorableText reports a text PostgreSQL's text cannot hold: a NUL character, or bytes that are
// not UTF-8.
func UnstorableText(v string) bool {
	return strings.ContainsRune(v, 0) || !utf8.ValidString(v)
}

// StorableText is v with every NUL character and every run of bytes that are not UTF-8 replaced by
// U+FFFD, a text PostgreSQL's text can hold: for a text the server keeps as an executor said it rather
// than refuses (a result's message, a probe error's reason; iter-0232 rounds 4 and 5).
func StorableText(v string) string {
	if !UnstorableText(v) {
		return v
	}
	return strings.ReplaceAll(strings.ToValidUTF8(v, "�"), "\x00", "�")
}

// CutText is v cut to at most max bytes at a rune boundary, for a value a log line names.
func CutText(v string, max int) string {
	if len(v) <= max {
		return v
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut]
}

// StorableResult is hb with the texts an executor says — the message and a probe error's reason —
// made storable by StorableText: kept as said, never refused, since what a target answered is the
// result (iter-0232 round 5). The results consumer applies it to every transport's results (the AMQP
// worker's, the in-process prober's, the pull agent's), and the agent's backfill, which does not pass
// through the consumer, applies the same. A canary's run key is not cleaned: it is the scheduler's
// own value carried back, and a result whose key cannot be held is dropped (ResultDropReason).
func StorableResult(hb Heartbeat) Heartbeat {
	hb.Msg = StorableText(hb.Msg)
	if hb.ProbeError != nil {
		pe := *hb.ProbeError
		pe.Reason = StorableText(pe.Reason)
		hb.ProbeError = &pe
	}
	return hb
}

// ResultDropUnstorableRunKey is the reason a result is dropped alone for when its canary_run_key holds
// a NUL or bytes that are not UTF-8: the reason of the WARN that names the drop and the label of
// cerbix_result_rejected_total.
const ResultDropUnstorableRunKey = "unstorable_canary_run_key"

// ResultDropReason is the one rule a result is dropped alone by, whatever its transport (iter-0232
// rounds 4 and 5): ResultDropUnstorableRunKey for a result whose canary_run_key PostgreSQL's text
// cannot hold, "" for a result to take. A run key is the scheduler's own value carried back, not a
// text to clean, so one that cannot be held did not come from the scheduler, and the store's canary
// release would refuse it and lose the result. The results consumer applies it to every result it
// takes; the agent door and the agent's backfill apply it before publishing or storing, so an agent's
// batch answers with the results it took.
func ResultDropReason(hb Heartbeat) string {
	if UnstorableText(hb.CanaryRunKey) {
		return ResultDropUnstorableRunKey
	}
	return ""
}
