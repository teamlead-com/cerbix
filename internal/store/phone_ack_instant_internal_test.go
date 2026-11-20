package store

import (
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2: of a monitor's DOWN rows that never got an incident_id, the close of its auto-incident
// takes only those of the incident's own outage or an earlier one. A monitor that recovered and fell
// again has DOWN rows of the new outage that are not attached yet, and a close that runs late — the
// leader's catch-up pass — must not take the new outage's code from the person who has just been sent
// it. The rows of the incident itself close whatever their age. Since revision 13 the outage is the
// monitor's sequence (incidents.monitor_seq; phone_ack_outage_internal_test.go holds the cases where
// only the sequence decides, and the time bound an incident without one keeps); the cases below hold
// under it as they did under revision 12's time bound. DB-gated; the rigs are
// phone_ack_internal_test.go's.

// ackSeedAt seeds s and sets its created_at to the instant `at` names in SQL ($1 = the row id).
func (w ackWorld) seedAt(t *testing.T, s ackSeed, at string, args ...any) string {
	t.Helper()
	id := w.seed(t, s)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET created_at = `+at+` WHERE id = $1`,
		append([]any{id}, args...)...); err != nil {
		t.Fatalf("set created_at: %v", err)
	}
	return id
}

// §11 "Backend of FR-041b": a monitor that recovered and fell again keeps the new outage's code when
// the old incident's close runs late — through the resolve's own close and through the catch-up pass.
func TestRecoveredAndFellAgainKeepsTheNewOutagesCode(t *testing.T) {
	t.Run("the resolve's own close", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "fell-again")
		other := w.monitor(t, "fell-again-other")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2})
		otherRow := w.seed(t, ackSeed{monitorID: other, monitorSeq: 1, age: 30 * time.Minute})
		// The new outage's DOWN: not attached, its transaction later than the resolve's instant.
		w.setSeq(t, m, 4)
		fresh := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: -time.Minute})

		if _, err := w.st.AddIncidentUpdateBySystem(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
			Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the old outage's unattached row", earlier, false)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "the new outage's unattached row", fresh, true)
		w.wantOpen(t, "another monitor's row", otherRow, true)
	})

	t.Run("the catch-up pass", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "fell-again-late")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		// Resolved at T = 5 minutes ago with its codes left open, as a close that gave up leaves them.
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents
			    SET status = 'resolved', resolved_at = now() - interval '5 minutes' WHERE id = $1`, inc.ID); err != nil {
			t.Fatal(err)
		}
		atT := w.seedAt(t, ackSeed{monitorID: m, monitorSeq: 2},
			`(SELECT resolved_at FROM incidents WHERE id = $2)`, inc.ID)
		// A row of the incident written after T: the incident's rows close whatever their age.
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2, age: time.Minute})
		// The monitor fell again: the new outage's DOWN, after T, not attached yet.
		w.setSeq(t, m, 4)
		fresh := w.seed(t, ackSeed{monitorID: m, monitorSeq: 4, age: time.Minute})
		afterT := w.seedAt(t, ackSeed{monitorID: m, monitorSeq: 4},
			`(SELECT resolved_at + interval '1 millisecond' FROM incidents WHERE id = $2)`, inc.ID)

		// Rows the pass must not reach: another monitor's (no incident of its own), a monitor whose
		// only incident is manual and resolved, a monitor whose auto-incident is still open and not
		// acknowledged — each created long before T.
		other := w.monitor(t, "fell-again-late-other")
		otherRow := w.seed(t, ackSeed{monitorID: other, monitorSeq: 1, age: 30 * time.Minute})
		mm := w.monitor(t, "fell-again-late-manual")
		man := w.manual(t, mm)
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`,
			man.ID); err != nil {
			t.Fatal(err)
		}
		manualMonitorRow := w.seed(t, ackSeed{monitorID: mm, monitorSeq: 1, age: 30 * time.Minute})
		mo := w.monitor(t, "fell-again-late-open")
		w.setSeq(t, mo, 2)
		w.openAuto(t, mo)
		openMonitorRow := w.seed(t, ackSeed{monitorID: mo, monitorSeq: 1, age: 30 * time.Minute})

		n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
		if err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the old outage's unattached row", earlier, false)
		w.wantOpen(t, "an unattached row created at the resolve's instant", atT, false)
		w.wantOpen(t, "the incident's own row written after T", own, false)
		w.wantOpen(t, "the new outage's unattached row", fresh, true)
		w.wantOpen(t, "an unattached row created just after the resolve's instant", afterT, true)
		w.wantOpen(t, "another monitor's row", otherRow, true)
		w.wantOpen(t, "the row of a monitor whose incident is manual", manualMonitorRow, true)
		w.wantOpen(t, "the row of a monitor whose auto-incident is open", openMonitorRow, true)
		if n != 3 {
			t.Fatalf("the pass closed %d; want 3", n)
		}
	})
}

// §5.2 on the acknowledge path: an unattached DOWN row created after acknowledged_at stays open, one
// created before it is closed — through the acknowledgement's own close and through the catch-up.
func TestAcknowledgeKeepsAnUnattachedCodeCreatedAfterIt(t *testing.T) {
	t.Run("the acknowledgement's own close", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "ack-instant")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2})
		fresh := w.seed(t, ackSeed{monitorID: m, monitorSeq: 3, age: -time.Minute})

		if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, inc.ID, w.user, w.actor); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the unattached row created before the acknowledgement", earlier, false)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "the unattached row created after the acknowledgement", fresh, true)
	})

	t.Run("the catch-up pass", func(t *testing.T) {
		w := newAckWorld(t)
		m := w.monitor(t, "ack-instant-late")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		earlier := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1, age: 30 * time.Minute})
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents
			    SET acknowledged_at = now() - interval '5 minutes', acknowledged_by = 'x' WHERE id = $1`, inc.ID); err != nil {
			t.Fatal(err)
		}
		own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 2, age: time.Minute})
		fresh := w.seed(t, ackSeed{monitorID: m, monitorSeq: 3, age: time.Minute})

		n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
		if err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the unattached row created before the acknowledgement", earlier, false)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "the unattached row created after the acknowledgement", fresh, true)
		if n != 2 {
			t.Fatalf("the pass closed %d; want 2", n)
		}
	})
}
