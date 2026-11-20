package store

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b revision 13 (§14, the external code review of the backend; §11 "Code review of the
// backend"): a later answer cancels a scheduled retry (P1-1, §5.4), and duration_s is written only by
// a callback whose status is terminal and was recorded (P1-2, §5.1). DB-gated.

// notDue asserts no retry of parent is listed, none can be claimed, and no retry row exists.
func (w rtWorld) notDue(t *testing.T, label, parent string) {
	t.Helper()
	due, err := w.st.DuePhoneRetries(w.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.ParentID == parent {
			t.Fatalf("%s: the retry is still listed due", label)
		}
	}
	if c := w.claim(t, parent); c.Status != domain.PhoneRetryNotClaimed {
		t.Fatalf("%s: claim %+v; want NotClaimed", label, c)
	}
	if kids := w.children(t, parent); len(kids) != 0 {
		t.Fatalf("%s: retry rows %+v; want none", label, kids)
	}
}

// answerKept asserts the row still holds the answer — its status, no provider code, its duration, no
// retry — and that the channel's read still returns the duration when the answer is `completed`.
func (w rtWorld) answerKept(t *testing.T, label, id, answer string, dur int) {
	t.Helper()
	r := w.cb(t, id)
	if strOr(r.callbackStatus) != answer || r.providerCode != nil || r.durationS == nil || *r.durationS != dur ||
		r.retryScheduled || r.retryClaimed {
		t.Fatalf("%s: status %s, code %s, duration %v, retry_at set %v, claimed %v; want %s, none, %d, no retry",
			label, strOr(r.callbackStatus), strOr(r.providerCode), r.durationS, r.retryScheduled, r.retryClaimed,
			answer, dur)
	}
	views, err := w.st.ListChannelPhoneDeliveries(w.ctx, w.voice, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.ID != id {
			continue
		}
		if answer == "completed" && (v.DurationS == nil || *v.DurationS != dur) {
			t.Fatalf("%s: the read returns duration_s %v; want %d", label, v.DurationS, dur)
		}
		return
	}
	t.Fatalf("%s: the channel's read does not list the row", label)
}

// P1-1, §5.4 "A later answer cancels it": `no-answer` schedules the retry; a later `completed` or
// `canceled` for the same row, before the retry is claimed, clears retry_at — without marking it
// claimed — and no second call is ever claimed for it.
func TestALaterAnswerCancelsTheScheduledRetry(t *testing.T) {
	w := newRtWorld(t)
	for _, answer := range []string{"completed", "canceled"} {
		t.Run(answer, func(t *testing.T) {
			mon := w.autoMonitor(t, "answered-"+answer)
			w.openAuto(t, mon)
			call := w.placed(t, w.callIn(t, mon))
			if res := w.callback(t, call, "no-answer", "", intp(0)); !res.RetryScheduled {
				t.Fatalf("no-answer did not schedule the retry: %+v", res)
			}
			if res := w.callback(t, call, answer, "", intp(30)); res.RetryScheduled || !res.Found {
				t.Fatalf("%s: %+v", answer, res)
			}
			r := w.cb(t, call)
			if r.retryScheduled || r.retryClaimed || strOr(r.callbackStatus) != answer {
				t.Fatalf("after %s: retry_at set %v, claimed %v, status %s; want cleared, unclaimed, %s",
					answer, r.retryScheduled, r.retryClaimed, strOr(r.callbackStatus), answer)
			}
			// Even pushed into the past, nothing is due: retry_at is NULL.
			w.lateBy(t, call, "1 minute")
			w.notDue(t, answer, call)
		})
	}

	// A claimed retry is not touched: its child row exists, and retry_at stays beside retry_claimed_at.
	mon := w.autoMonitor(t, "claimed-then-answered")
	w.openAuto(t, mon)
	parent, _ := w.scheduledCall(t, mon)
	if c := w.claim(t, parent); c.Status != domain.PhoneRetryProceed {
		t.Fatalf("claim: %+v", c)
	}
	w.callback(t, parent, "completed", "", nil)
	if r := w.cb(t, parent); !r.retryScheduled || !r.retryClaimed {
		t.Fatalf("a claimed retry after a late completed: retry_at set %v, claimed %v; want both kept",
			r.retryScheduled, r.retryClaimed)
	}
}

// P1-1, the owner's rulings for the reverse order: a retryable status (`no-answer`, `busy`, `failed`)
// arriving for a row whose stored status is `completed` or `canceled` does not replace it and writes
// nothing — no status, no provider code, no duration, no retry — however many copies arrive. A re-arm
// resets callback_status, so a later attempt of a re-sent row still gets its own retry.
func TestARetryableStatusAfterAnAnswerSchedulesNoRetry(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "late-after-answer")
	w.openAuto(t, mon)
	for _, c := range []struct{ answer, late string }{
		{"completed", "no-answer"}, {"completed", "busy"}, {"canceled", "failed"},
	} {
		call := w.placed(t, w.callIn(t, mon))
		w.callback(t, call, c.answer, "", intp(30))
		// The late callback, and a repeated copy of it.
		for copyN := 1; copyN <= 2; copyN++ {
			if res := w.callback(t, call, c.late, "30003", intp(0)); res.RetryScheduled || res.DurationWritten {
				t.Fatalf("%s #%d after %s: %+v; want nothing written", c.late, copyN, c.answer, res)
			}
			w.answerKept(t, c.late+" after "+c.answer, call, c.answer, 30)
		}
	}

	// no-answer schedules the retry, completed clears it, then the late no-answer arrives twice.
	call := w.placed(t, w.callIn(t, mon))
	w.callback(t, call, "no-answer", "", nil)
	w.callback(t, call, "completed", "", intp(30))
	for copyN := 1; copyN <= 2; copyN++ {
		if res := w.callback(t, call, "no-answer", "", intp(0)); res.RetryScheduled || res.DurationWritten {
			t.Fatalf("late no-answer #%d after a cancelled retry: %+v; want nothing written", copyN, res)
		}
		w.answerKept(t, "scheduled, completed, late no-answer", call, "completed", 30)
	}
	w.lateBy(t, call, "1 minute")
	w.notDue(t, "scheduled, completed, late no-answer", call)

	// The reviewer's scenario: a re-sent row's second attempt is answered, then the first attempt's
	// late no-answer arrives.
	in := w.callIn(t, mon)
	r := w.reserve(t, in)
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable}); err != nil {
		t.Fatal(err)
	}
	if again := w.reserve(t, in); again.Status != domain.PhoneReservationProceed || again.ID != r.ID {
		t.Fatalf("re-arm: %+v", again)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent,
		HTTPStatus: 201, Ref: "callref-2"}); err != nil {
		t.Fatal(err)
	}
	w.callback(t, r.ID, "completed", "", intp(42))
	if res := w.callback(t, r.ID, "no-answer", "", intp(0)); res.RetryScheduled {
		t.Fatalf("the first attempt's late no-answer after the second was answered: %+v; want no retry", res)
	}
	w.notDue(t, "re-sent, answered", r.ID)

	// A re-arm resets callback_status: the first attempt was answered, the re-armed one is not, and it
	// gets its own retry.
	in2 := w.callIn(t, mon)
	r2 := w.reserve(t, in2)
	if err := w.st.FinishPhoneDelivery(w.ctx, r2.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable}); err != nil {
		t.Fatal(err)
	}
	w.callback(t, r2.ID, "completed", "", intp(5))
	if again := w.reserve(t, in2); again.Status != domain.PhoneReservationProceed || again.ID != r2.ID {
		t.Fatalf("re-arm: %+v", again)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r2.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent,
		HTTPStatus: 201, Ref: "callref-3"}); err != nil {
		t.Fatal(err)
	}
	if res := w.callback(t, r2.ID, "no-answer", "", intp(0)); !res.RetryScheduled {
		t.Fatalf("the re-armed attempt's no-answer: %+v; want its own retry", res)
	}
}

// P1-2, §5.1: a status that is not terminal — or one that is malformed — writes no duration, even
// when it carries one; the `completed` after it writes the real one, and reports it (the quota seam).
func TestOnlyARecordedTerminalStatusWritesTheDuration(t *testing.T) {
	w := newRtWorld(t)
	mon := w.monitor(t, "payments-api")
	call := w.placed(t, w.callIn(t, mon))
	for _, c := range []struct {
		status string
		dur    int
	}{{"ringing", 5}, {"in-progress", 7}, {"queued", 1}, {"no answer!", 3}, {"", 9}} {
		if res := w.callback(t, call, c.status, "", intp(c.dur)); res.DurationWritten {
			t.Fatalf("status %q with a duration: %+v; want nothing written", c.status, res)
		}
		if r := w.cb(t, call); r.durationS != nil {
			t.Fatalf("status %q wrote duration_s %d", c.status, *r.durationS)
		}
	}
	if res := w.callback(t, call, "completed", "", intp(42)); !res.DurationWritten {
		t.Fatalf("completed: %+v; want the duration written", res)
	}
	if r := w.cb(t, call); r.durationS == nil || *r.durationS != 42 || strOr(r.callbackStatus) != "completed" {
		t.Fatalf("after completed: duration %v status %s; want 42, completed", r.durationS, strOr(r.callbackStatus))
	}
	// Write-once still holds.
	if res := w.callback(t, call, "completed", "", intp(43)); res.DurationWritten {
		t.Fatalf("a repeated completed: %+v; want nothing written", res)
	}

	// A non-terminal status that arrives after a terminal one is not recorded, and writes nothing.
	unanswered := w.placed(t, w.callIn(t, mon))
	w.callback(t, unanswered, "no-answer", "", nil)
	if res := w.callback(t, unanswered, "in-progress", "", intp(11)); res.DurationWritten {
		t.Fatalf("a late in-progress after no-answer: %+v", res)
	}
	if r := w.cb(t, unanswered); r.durationS != nil || strOr(r.callbackStatus) != "no-answer" {
		t.Fatalf("late in-progress: duration %v status %s", r.durationS, strOr(r.callbackStatus))
	}
	// A call nobody answered stores 0 (§5.1, §6.1).
	if res := w.callback(t, unanswered, "no-answer", "", intp(0)); !res.DurationWritten {
		t.Fatalf("no-answer with 0: %+v; want 0 written", res)
	}
	if r := w.cb(t, unanswered); r.durationS == nil || *r.durationS != 0 {
		t.Fatalf("no-answer: duration %v; want 0", r.durationS)
	}
}
