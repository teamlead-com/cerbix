package store

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// M2 (final review): a re-arm (provider_unreachable → sending, D33) starts a new attempt, so the
// earlier attempt's callback state goes with its provider fields: callback_status, duration_s and an
// unclaimed retry_at. Otherwise the earlier attempt's no-answer retries a call the re-armed attempt
// got answered, and the re-armed call's own duration is never written.
func TestRearmResetsTheEarlierAttemptsCallbackState(t *testing.T) {
	w := newRtWorld(t)
	m := w.autoMonitor(t, "payments-api")
	in := w.callIn(t, m)
	r := w.reserve(t, in)
	if r.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve: %+v", r)
	}
	// The provider placed the call, but its answer never reached us: the attempt is unreachable, and
	// its no-answer callback arrives anyway and schedules the retry.
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable}); err != nil {
		t.Fatal(err)
	}
	if res := w.callback(t, r.ID, "no-answer", "", intp(0)); !res.RetryScheduled {
		t.Fatalf("no-answer did not schedule the retry: %+v", res)
	}

	// The outbox delivers the event again: the same row is re-armed for a new attempt.
	again := w.reserve(t, in)
	if again.Status != domain.PhoneReservationProceed || again.ID != r.ID {
		t.Fatalf("re-arm: %+v; want Proceed on row %s", again, r.ID)
	}
	got := w.cb(t, r.ID)
	if got.callbackStatus != nil || got.durationS != nil || got.retryScheduled || got.retryClaimed {
		t.Fatalf("after the re-arm: callback_status %s, duration_s %v, retry scheduled %v, claimed %v; "+
			"want the earlier attempt's callback state gone", strOr(got.callbackStatus), got.durationS,
			got.retryScheduled, got.retryClaimed)
	}

	// The re-armed call is answered: its duration is written, and nothing is retried.
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent,
		HTTPStatus: 201, Ref: "callref-2"}); err != nil {
		t.Fatal(err)
	}
	if res := w.callback(t, r.ID, "completed", "", intp(42)); !res.DurationWritten || res.RetryScheduled {
		t.Fatalf("the re-armed call's answer: %+v; want its duration written and no retry", res)
	}
	w.exec(t, `UPDATE phone_deliveries SET retry_at = retry_at - interval '1 hour' WHERE retry_at IS NOT NULL`)
	if due, err := w.st.DuePhoneRetries(w.ctx, 0); err != nil || len(due) != 0 {
		t.Fatalf("due retries after an answered re-armed call: %v %v; want none", due, err)
	}
}
