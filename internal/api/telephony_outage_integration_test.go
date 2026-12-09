package api_test

// FR-041b §3 D32 revision 14 on PostgreSQL, through the TelephonyRouter: a monitor that fell again
// while the incident of its earlier outage stayed open. The new outage's DOWN SMS is reserved
// unattached, with a code; the opener that finds the incident already open lets it cover the new
// outage (its monitor_seq raised, the outage's rows attached); a reply with that code acknowledges the
// incident and the code is closed with it (§11 row "Code review, second pass").

import (
	"errors"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// downOf is a DOWN SMS to p about monitorID of the outage seq, reserved by the real reservation and
// sent; it returns the row and its code.
func (d *inDB) downOf(p inPerson, monitorID string, seq int64) (string, string) {
	d.t.Helper()
	in := domain.PhoneReserveInput{ProjectID: d.project, ChannelID: p.sms, OutboxEventID: d.uuid(), Kind: domain.ChannelSMS,
		AlertKind: domain.PhoneAlertMonitorDown, MonitorID: monitorID, MonitorSeq: seq, UserID: p.id,
		Number: p.number, AckEligible: true}
	r, err := d.st.ReservePhoneDelivery(d.ctx, in)
	if err != nil || r.Status != domain.PhoneReservationProceed || r.AckCode == "" {
		d.t.Fatalf("reserve: %+v %v; want Proceed with a code", r, err)
	}
	if err := d.st.FinishPhoneDelivery(d.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		d.t.Fatalf("finish: %v", err)
	}
	return r.ID, r.AckCode
}

// rowState is the delivery's incident ("" for none) and whether its code is open.
func (d *inDB) rowState(id string) (incident string, open bool) {
	d.t.Helper()
	if err := d.conn.QueryRow(d.ctx, `SELECT COALESCE(incident_id::text, ''), ack_open FROM phone_deliveries WHERE id = $1`,
		id).Scan(&incident, &open); err != nil {
		d.t.Fatal(err)
	}
	return incident, open
}

func TestSMSAckOfANewOutageCoveredByTheOpenIncident(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", false)
	d.exec(`UPDATE monitors SET state_sequence = 2 WHERE id = $1`, mon)
	inc, ref := d.incident(mon, "")

	// The monitor recovered and fell again; the old incident's resolve never happened.
	d.exec(`UPDATE monitors SET state_sequence = 4 WHERE id = $1`, mon)
	row, code := d.downOf(ada, mon, 4)
	if got, _ := d.rowState(row); got != "" {
		t.Fatalf("the new outage's DOWN was reserved into the old incident %q; want unattached", got)
	}

	// The reconciler's opener finds the incident open and opens no second one.
	if _, err := testdb.OpenAutoIncident(d.ctx, d.conn, d.st, domain.Incident{ProjectID: d.project, MonitorID: mon, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); !errors.Is(err, store.ErrAlreadyOpen) {
		t.Fatalf("the opener: %v; want ErrAlreadyOpen", err)
	}
	var seq int64
	if err := d.conn.QueryRow(d.ctx, `SELECT monitor_seq FROM incidents WHERE id = $1`, inc).Scan(&seq); err != nil || seq != 4 {
		t.Fatalf("the open incident's monitor_seq = %d, %v; want 4", seq, err)
	}
	if got, open := d.rowState(row); got != inc || !open {
		t.Fatalf("the new outage's row: incident %q open %v; want %s, its code open", got, open, inc)
	}

	if got, want := d.send(ada.number, "ACK "+code), "Acknowledged: incident "+ref+" payments-api."; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
	if got, want := d.actions(inc), []string{"ack sms 0 " + row}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}
	if _, open := d.rowState(row); open {
		t.Error("the code stayed open after its incident was acknowledged")
	}
}
