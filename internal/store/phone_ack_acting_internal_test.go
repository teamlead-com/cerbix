package store

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2, owner ruling on the second-pass review's M1 (revision 14 wave): an acknowledgement made
// from a phone closes the code of the delivery it acted through — the row its phone_actions row names —
// in the same transaction as the acknowledgement. The reply's target is unchanged (§5.2, R33): a reply to
// a later outage's DOWN, reserved unattached (D32 revision 14) while the earlier outage's auto-incident is
// still open, acknowledges that incident; the incident's own close takes only its outage and earlier ones
// (incidents.monitor_seq), so without this rule the replied code stayed open until the leader's catch-up.
// The DOWN rows are written by the REAL reservation (ReservePhoneDelivery). DB-gated.

func TestPhoneAckClosesTheCodeItActedThrough(t *testing.T) {
	// The old outage's incident is open (seq 2) with its own DOWN; the monitor recovered and fell again
	// (seq 4), and that outage's DOWN was reserved unattached.
	setup := func(t *testing.T, w ackWorld, name string) (inc domain.Incident, own, fresh domain.PhoneReservation) {
		t.Helper()
		m := w.monitor(t, name)
		w.setSeq(t, m, 2)
		inc = w.openAuto(t, m)
		own = w.reserveDown(t, m, 2)
		if own.IncidentID != inc.ID {
			t.Fatalf("the incident's own DOWN was reserved into %q; want %s", own.IncidentID, inc.ID)
		}
		w.setSeq(t, m, 4)
		fresh = w.reserveDown(t, m, 4)
		if fresh.IncidentID != "" {
			t.Fatalf("the new outage's DOWN was reserved into %q; want unattached", fresh.IncidentID)
		}
		return inc, own, fresh
	}

	t.Run("a reply to the later outage's code closes that code", func(t *testing.T) {
		w := newAckWorld(t)
		inc, own, fresh := setup(t, w, "acting-later")
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: fresh.ID})
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q; want %q", res.Outcome, IncidentAckAcknowledged)
		}
		w.wantOpen(t, "the incident's own DOWN", own.ID, false)
		w.wantOpen(t, "the replied-to DOWN of the later outage", fresh.ID, false)
		if got := w.actions(t, inc.ID); len(got) != 1 || got[0].deliveryID != fresh.ID || got[0].action != domain.PhoneActionAck {
			t.Fatalf("phone actions %+v; want one ack naming %s", got, fresh.ID)
		}
	})

	t.Run("a reply to the incident's own code closes exactly what it closed before", func(t *testing.T) {
		w := newAckWorld(t)
		inc, own, fresh := setup(t, w, "acting-own")
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: own.ID})
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q; want %q", res.Outcome, IncidentAckAcknowledged)
		}
		w.wantOpen(t, "the incident's own DOWN", own.ID, false)
		w.wantOpen(t, "the later outage's DOWN nobody replied to", fresh.ID, true)
	})

	t.Run("a keypress on a call closes no code", func(t *testing.T) {
		w := newAckWorld(t)
		inc, own, fresh := setup(t, w, "acting-call")
		call := w.seed(t, ackSeed{monitorID: inc.MonitorID, monitorSeq: 4, voice: true})
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: call})
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q; want %q", res.Outcome, IncidentAckAcknowledged)
		}
		if hasCode, open := w.ackOf(t, call); hasCode || open {
			t.Fatalf("the call row: code %v, open %v; want neither", hasCode, open)
		}
		w.wantOpen(t, "the incident's own DOWN", own.ID, false)
		w.wantOpen(t, "the later outage's DOWN nobody replied to", fresh.ID, true)
	})
}
