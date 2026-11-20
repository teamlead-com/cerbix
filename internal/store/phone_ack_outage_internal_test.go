package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2 / §8 revision 13: an unattached code belongs to the outage of the monitor's sequence.
// A monitor's auto-incident stores the monitor's state_sequence at its opening
// (incidents.monitor_seq), and of the monitor's DOWN rows without an incident_id the close of that
// incident takes only those whose monitor_seq is not greater — whenever and by whom the incident is
// acknowledged or resolved. An incident without the number (opened before the column existed) keeps
// revision 12's time bound. DB-gated; the rigs are phone_ack_internal_test.go's.

// incidentMonitorSeq reads incidents.monitor_seq; ok is false for NULL.
func (w ackWorld) incidentMonitorSeq(t *testing.T, id string) (seq int64, ok bool) {
	t.Helper()
	var v *int64
	if err := w.st.pool.QueryRow(w.ctx, `SELECT monitor_seq FROM incidents WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatalf("monitor_seq of %s: %v", id, err)
	}
	if v == nil {
		return 0, false
	}
	return *v, true
}

// forgetMonitorSeq makes inc an incident opened before the column existed.
func (w ackWorld) forgetMonitorSeq(t *testing.T, id string) {
	t.Helper()
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET monitor_seq = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// §8: the opening of a monitor's auto-incident writes the monitor's state_sequence; every other
// incident has none; and the number is never serialised (P14).
func TestIncidentMonitorSeqIsWrittenOnlyByTheAutoIncidentsOpening(t *testing.T) {
	w := newAckWorld(t)
	m := w.monitor(t, "seq-at-opening")
	w.setSeq(t, m, 7)
	auto := w.openAuto(t, m)
	if seq, ok := w.incidentMonitorSeq(t, auto.ID); !ok || seq != 7 {
		t.Fatalf("auto-incident monitor_seq = %d (set %v); want 7", seq, ok)
	}
	// The monitor moves on; the incident keeps the number of its opening.
	w.setSeq(t, m, 9)
	if seq, _ := w.incidentMonitorSeq(t, auto.ID); seq != 7 {
		t.Fatalf("auto-incident monitor_seq = %d after the monitor moved on; want 7", seq)
	}
	man := w.manual(t, m)
	if _, ok := w.incidentMonitorSeq(t, man.ID); ok {
		t.Fatal("a manual incident of the monitor has a monitor_seq")
	}
	plain := w.manual(t, "")
	if _, ok := w.incidentMonitorSeq(t, plain.ID); ok {
		t.Fatal("an incident without a monitor has a monitor_seq")
	}

	got, err := w.st.GetIncident(w.ctx, auto.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "monitor_seq") || strings.Contains(strings.ToLower(string(raw)), "monitorseq") {
		t.Fatalf("an incident serialises its monitor_seq: %s", raw)
	}
}

// reserveDown reserves, through the REAL reservation (ReservePhoneDelivery, with codes on), a DOWN SMS
// of the monitor's outage seq to the world's person, and returns it with its code.
func (w ackWorld) reserveDown(t *testing.T, monitorID string, seq int64) domain.PhoneReservation {
	t.Helper()
	ac := acWorld{w.phoneDeliveryWorld}
	ac.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000})
	ac.inbound(t, acActive)
	res := w.reserve(t, ac.downSMS(t, monitorID, w.user, seq))
	if res.Status != domain.PhoneReservationProceed || res.AckCode == "" {
		t.Fatalf("the DOWN of outage %d: %+v; want Proceed with a code", seq, res)
	}
	return res
}

// §11 "Code review of the backend" and "Code review, second pass": the old incident resolved BY HAND
// after the new outage's DOWN row was reserved leaves that row's code open — the row was reserved
// unattached (D32 revision 14: an open incident of another outage is not the row's) and the close takes
// only the incident's own outage and earlier ones (incidents.monitor_seq); without the number the time
// bound still decides; rows of the incident's own outage and of an earlier one still close. The new
// outage's row is written by the real reservation while the old incident is open: revision 13's test
// wrote it past the reservation and so never met the attachment that took it.
func TestResolvedByHandAfterTheNewOutagesDownKeepsItsCode(t *testing.T) {
	resolveByHand := func(t *testing.T, w ackWorld, id string) {
		t.Helper()
		if _, err := w.st.AddIncidentUpdateByPrincipal(w.ctx, domain.IncidentUpdate{IncidentID: id,
			Status: domain.IncidentResolved, Body: "fixed", Author: "ada"}, w.actor); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("with monitor_seq", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "by-hand-seq")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2, age: 20 * time.Minute})
		// The outage's own DOWN that D32 never attached (written before the incident opened).
		ownUnattached := w.seed(t, ackSeed{monitorID: m, monitorSeq: 2, age: 25 * time.Minute})
		// The monitor recovered and fell again while the old incident stayed open; the new outage's DOWN
		// is reserved BEFORE the person resolves the old incident.
		w.setSeq(t, m, 4)
		res := w.reserveDown(t, m, 4)
		if res.IncidentID != "" {
			t.Fatalf("the new outage's DOWN was reserved into the old incident %q; want unattached", res.IncidentID)
		}
		fresh := res.ID

		resolveByHand(t, w, inc.ID)
		w.wantOpen(t, "the earlier outage's unattached row", earlier, false)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "the incident's outage's unattached row", ownUnattached, false)
		w.wantOpen(t, "the new outage's DOWN written before the resolve", fresh, true)
	})

	// An incident without the number takes a DOWN reserved while it is open (it attaches as before, D32),
	// so the unattached rows its close meets are seeded: rows that never met it open.
	t.Run("without monitor_seq: the time bound", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "by-hand-null")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		w.forgetMonitorSeq(t, inc.ID)
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2, age: 20 * time.Minute})
		w.setSeq(t, m, 4)
		before := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: time.Minute})
		after := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: -time.Minute})

		resolveByHand(t, w, inc.ID)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "an unattached row created before the resolve", before, false)
		w.wantOpen(t, "an unattached row created after the resolve", after, true)
	})

	t.Run("the acknowledgement's close, with monitor_seq", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "by-hand-ack")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		w.setSeq(t, m, 4)
		res := w.reserveDown(t, m, 4)
		if res.IncidentID != "" {
			t.Fatalf("the new outage's DOWN was reserved into the old incident %q; want unattached", res.IncidentID)
		}
		fresh := res.ID
		if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, inc.ID, w.user, w.actor); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the earlier outage's unattached row", earlier, false)
		w.wantOpen(t, "a later outage's DOWN written before the acknowledgement", fresh, true)
	})
}

// The same rule through the leader's catch-up (ClosePhoneAckCodes): an incident resolved at T, with a
// later outage's DOWN written before T and left open by the resolve's own close.
func TestTheCatchUpClosesUnattachedCodesByTheMonitorsSequence(t *testing.T) {
	setup := func(t *testing.T, w ackWorld, name string) (m string, inc domain.Incident) {
		t.Helper()
		m = w.monitor(t, name)
		w.setSeq(t, m, 2)
		inc = w.openAuto(t, m)
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents
			    SET status = 'resolved', resolved_at = now() - interval '5 minutes' WHERE id = $1`, inc.ID); err != nil {
			t.Fatal(err)
		}
		return m, inc
	}

	t.Run("with monitor_seq", func(t *testing.T) {
		w := newAckWorld(t)
		m, _ := setup(t, w, "catchup-seq")
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		// The incident's outage's DOWN, written after T: its own outage, closed whatever its age.
		ownLate := w.seed(t, ackSeed{monitorID: m, monitorSeq: 2, age: time.Minute})
		// The new outage's DOWN, written ten minutes ago — before T.
		w.setSeq(t, m, 4)
		fresh := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: 10 * time.Minute})

		n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
		if err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the earlier outage's unattached row", earlier, false)
		w.wantOpen(t, "the incident's outage's row written after T", ownLate, false)
		w.wantOpen(t, "the new outage's DOWN written before T", fresh, true)
		if n != 2 {
			t.Fatalf("the pass closed %d; want 2", n)
		}
	})

	t.Run("without monitor_seq: the time bound", func(t *testing.T) {
		w := newAckWorld(t)
		m, inc := setup(t, w, "catchup-null")
		w.forgetMonitorSeq(t, inc.ID)
		w.setSeq(t, m, 4)
		before := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: 10 * time.Minute})
		after := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: time.Minute})

		n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
		if err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "an unattached row created before T", before, false)
		w.wantOpen(t, "an unattached row created after T", after, true)
		if n != 1 {
			t.Fatalf("the pass closed %d; want 1", n)
		}
	})
}
