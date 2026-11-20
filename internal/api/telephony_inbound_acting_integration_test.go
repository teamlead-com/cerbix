package api_test

// FR-041b §5.2, owner ruling on the second-pass review's M1 (revision 14 wave), on PostgreSQL through
// the TelephonyRouter and the real store: a monitor that fell again while its earlier auto-incident is
// still open has its new outage's DOWN reserved unattached (D32 revision 14), with a code. A reply with
// that code acts on the subject's open auto-incident (§5.2, R33 — unchanged), and an acknowledgement made
// from a phone closes the code of the delivery it acted through, in the same transaction; a snooze closes
// no code.

import (
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// laterOutageDown moves the monitor to outage 2 and sends p its DOWN, which the reservation leaves
// unattached while the outage-1 incident is open. It returns the row and its code.
func (d *inDB) laterOutageDown(p inPerson, monitorID string) (string, string) {
	d.t.Helper()
	d.exec(`UPDATE monitors SET state_sequence = 2 WHERE id = $1`, monitorID)
	row, code := d.alertOfOutage(p, domain.ChannelSMS, domain.PhoneAlertMonitorDown, monitorID, "", "", 2)
	if n := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND incident_id IS NULL AND ack_open`, row); n != 1 {
		d.t.Fatal("the later outage's DOWN is not an unattached open code")
	}
	return row, code
}

func (d *inDB) codeOpen(row string) bool {
	d.t.Helper()
	return d.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND ack_open`, row) == 1
}

func TestSMSAckClosesTheCodeItActedThrough(t *testing.T) {
	d := newInDB(t)

	t.Run("ACK <code> of the later outage", func(t *testing.T) {
		ada := d.person("ada@example.com", "Ada Park")
		mon := d.monitor("payments-api", true)
		inc, ref := d.incident(mon, "")
		own, _ := d.down(ada, mon)
		fresh, code := d.laterOutageDown(ada, mon)
		// Another alert of Ada's stays open, so a closed code is judged among open ones: a wrong code.
		other := d.monitor("ledger-api", true)
		d.incident(other, "")
		otherRow, _ := d.down(ada, other)

		if got, want := d.send(ada.number, "ACK "+code), telephony.ReplyAcknowledged(ref, "payments-api"); got != want {
			t.Errorf("ACK <code> = %q, want %q", got, want)
		}
		if n := d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_by = $2`, inc, ada.id); n != 1 {
			t.Error("the open incident is not acknowledged by the person")
		}
		if got := d.actions(inc); len(got) != 1 || got[0] != "ack sms 0 "+fresh {
			t.Errorf("phone actions = %v, want one ack naming the replied-to row", got)
		}
		if d.codeOpen(fresh) {
			t.Error("the replied-to code is still open")
		}
		if d.codeOpen(own) {
			t.Error("the incident's own code is still open")
		}
		if !d.codeOpen(otherRow) {
			t.Error("another incident's code was closed")
		}

		before := d.totalWrites()
		if got, want := d.send(ada.number, "ACK "+code), telephony.ReplyWrongCode("ACK", code); got != want {
			t.Errorf("a second ACK <code> = %q, want %q", got, want)
		}
		if d.m.last() != "sms/wrong_code" {
			t.Errorf("metric = %q", d.m.last())
		}
		if d.totalWrites() != before {
			t.Error("the second ACK wrote")
		}
	})

	t.Run("bare ACK with that one code open", func(t *testing.T) {
		bea := d.person("bea@example.com", "Bea")
		mon := d.monitor("auth-api", true)
		inc, ref := d.incident(mon, "")
		fresh, _ := d.laterOutageDown(bea, mon)

		if got, want := d.send(bea.number, "ACK"), telephony.ReplyAcknowledged(ref, "auth-api"); got != want {
			t.Errorf("ACK = %q, want %q", got, want)
		}
		if n := d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_by = $2`, inc, bea.id); n != 1 {
			t.Error("the open incident is not acknowledged by the person")
		}
		if d.codeOpen(fresh) {
			t.Error("the code a bare ACK acted through is still open")
		}
		// No code is open any more: the answer any closed code gets when it was the last one.
		if got, want := d.send(bea.number, "ACK"), telephony.ReplyNoOpenCode(); got != want {
			t.Errorf("a second ACK = %q, want %q", got, want)
		}
	})

	t.Run("SNOOZE <code> 30 closes nothing; a later ACK <code> acknowledges", func(t *testing.T) {
		cid := d.person("cid@example.com", "Cid")
		mon := d.monitor("search-api", true)
		inc, ref := d.incident(mon, "")
		fresh, code := d.laterOutageDown(cid, mon)

		if got, want := d.send(cid.number, "SNOOZE "+code+" 30"), telephony.ReplySnoozed(30, ref, "search-api"); got != want {
			t.Errorf("SNOOZE <code> 30 = %q, want %q", got, want)
		}
		if !d.codeOpen(fresh) {
			t.Error("the snooze closed the code")
		}
		if got, want := d.send(cid.number, "ACK "+code), telephony.ReplyAcknowledged(ref, "search-api"); got != want {
			t.Errorf("ACK <code> after the snooze = %q, want %q", got, want)
		}
		if n := d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_by = $2`, inc, cid.id); n != 1 {
			t.Error("the open incident is not acknowledged by the person")
		}
		if got := d.actions(inc); len(got) != 2 || got[0] != "snooze sms 30 "+fresh || got[1] != "ack sms 0 "+fresh {
			t.Errorf("phone actions = %v, want the snooze then the ack, both naming the row", got)
		}
		if d.codeOpen(fresh) {
			t.Error("the code is still open after the ACK")
		}
	})

	t.Run("ACK <code> of the incident's own outage, as before", func(t *testing.T) {
		dan := d.person("dan@example.com", "Dan")
		mon := d.monitor("billing-api", true)
		inc, ref := d.incident(mon, "")
		own, code := d.down(dan, mon)
		fresh, _ := d.laterOutageDown(dan, mon)

		if got, want := d.send(dan.number, "ACK "+code), telephony.ReplyAcknowledged(ref, "billing-api"); got != want {
			t.Errorf("ACK <code> = %q, want %q", got, want)
		}
		if got := d.actions(inc); len(got) != 1 || got[0] != "ack sms 0 "+own {
			t.Errorf("phone actions = %v, want one ack naming the own row", got)
		}
		if d.codeOpen(own) {
			t.Error("the incident's own code is still open")
		}
		if !d.codeOpen(fresh) {
			t.Error("the later outage's code, which nobody replied to, was closed")
		}
	})
}
