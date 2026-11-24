package outbox

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c D20, D31 rules 1 and 3, P18 — a service alert whose only route is a phone channel kept a
// route by its live fallback while telephony is off: the snapshot's channel is counted in Resolved, its
// row says telephony_disabled, and the fallback's delivery is what credits the announcement — never a
// condemnation (which would re-announce). A failed fallback fails the event and credits nothing until
// its retry delivers it; a fallback that is not live leaves no route at all, and the alert is condemned
// as one with nobody to tell, as before.
func TestServiceAlertCreditedByItsFallback(t *testing.T) {
	onset := domain.OutboxEvent{ID: "e1", Topic: domain.TopicServiceAlert, Payload: payload(t, domain.ServiceAlert{
		ServiceID: "s1", ProjectID: "p1", ServiceSlug: "checkout", Signal: domain.ServiceSignalHealth,
		Firing: true, State: domain.ServiceAlertDown, Seq: 1, Recipients: []string{rigSMS}})}
	viaFallback := func(r *phoneRig, live bool) {
		tg := r.ps.targets[rigSMS]
		tg.NotRouteReason, tg.ViaFallback = domain.DeliverableTelephonyDisabled, live
		tg.FallbackChannelID, tg.FallbackLive = rigFallback, live
		r.ps.targets[rigSMS] = tg
	}

	t.Run("delivered", func(t *testing.T) {
		r := newPhoneRig(t)
		viaFallback(r, true)
		_, sms, _ := r.run(onset)
		if sms != 0 || r.fallback.Load() != 1 || len(r.fs.failed) != 0 {
			t.Fatalf("sms %d fallback posts %d failed %v; want the one fallback message and the event delivered",
				sms, r.fallback.Load(), r.fs.failReasons)
		}
		if len(r.fs.alertDelivered) != 1 || len(r.fs.condemned) != 0 || r.metrics.recipientMissing != 0 {
			t.Fatalf("credited %d condemned %d missing %d; want credited, as a delivered alert (D20)",
				len(r.fs.alertDelivered), len(r.fs.condemned), r.metrics.recipientMissing)
		}
		if rows := r.ps.rowsFor(rigSMS); len(rows) != 1 || rows[0].reason != domain.PhoneReasonTelephonyDisabled ||
			rows[0].fallback != domain.PhoneFallbackDelivered {
			t.Fatalf("rows %+v; want telephony_disabled, its fallback delivered", rows)
		}
	})

	t.Run("failed, then retried", func(t *testing.T) {
		r := newPhoneRig(t)
		viaFallback(r, true)
		r.fallbackFail.Store(true)
		r.run(onset)
		if len(r.fs.failed) != 1 || len(r.fs.alertDelivered) != 0 || len(r.fs.condemned) != 0 {
			t.Fatalf("failed %d credited %d condemned %d; want the event retried, neither credited nor condemned (P18)",
				len(r.fs.failed), len(r.fs.alertDelivered), len(r.fs.condemned))
		}
		r.fallbackFail.Store(false)
		ev := onset
		ev.Attempts = 2
		r.run(ev)
		if r.fallback.Load() != 2 || len(r.fs.alertDelivered) != 1 || len(r.fs.condemned) != 0 {
			t.Fatalf("after the retry: posts %d credited %d condemned %d; want the fallback redone once and credited",
				r.fallback.Load(), len(r.fs.alertDelivered), len(r.fs.condemned))
		}
	})

	t.Run("fallback not live: no route", func(t *testing.T) {
		r := newPhoneRig(t)
		viaFallback(r, false)
		r.run(onset)
		if r.fallback.Load() != 0 || len(r.fs.alertDelivered) != 0 || len(r.fs.condemned) != 1 {
			t.Fatalf("posts %d credited %d condemned %d; want no route: condemned, nothing posted",
				r.fallback.Load(), len(r.fs.alertDelivered), len(r.fs.condemned))
		}
		if rows := r.ps.rowsFor(rigSMS); len(rows) != 1 || rows[0].fallback != domain.PhoneFallbackUnavailable {
			t.Fatalf("rows %+v; want the reason recorded, its fallback unavailable", rows)
		}
	})
}
