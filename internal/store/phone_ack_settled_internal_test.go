package store

import (
	"context"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2 revision 13: no ACK code is issued when the incident the delivery belongs to at
// reservation is already acknowledged or resolved — a repeated DOWN of an acknowledged incident, a
// re-sent event — on the first insert and on the re-arm alike; the message then carries no `ACK`
// suffix (P9, the dispatcher renders a code only when the reservation reports one), and no code is
// left open to make a bare `ACK` about another incident answer with a list. A row with no incident
// yet still gets one. DB-gated; the rigs are phone_ackcodes_internal_test.go's.

// settle acknowledges or resolves an incident directly, as a committed acknowledgement or resolve
// leaves it.
func (w acWorld) settle(t *testing.T, incidentID string, resolved bool) {
	t.Helper()
	sql := `UPDATE incidents SET acknowledged_at = now(), acknowledged_by = 'someone' WHERE id = $1`
	if resolved {
		sql = `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`
	}
	if _, err := w.st.pool.Exec(w.ctx, sql, incidentID); err != nil {
		t.Fatal(err)
	}
}

// stepSMS is a user-bound SMS escalation step of incidentID, the caller saying it may carry a code.
func (w acWorld) stepSMS(t *testing.T, incidentID, userID string) domain.PhoneReserveInput {
	t.Helper()
	return domain.PhoneReserveInput{
		ProjectID: w.project, ChannelID: w.channel, OutboxEventID: w.uuid(t), Kind: domain.ChannelSMS,
		AlertKind: domain.PhoneAlertEscalationStep, IncidentID: incidentID, EscalationStep: 1, UserID: userID,
		Number: pdNumber, AckEligible: true,
	}
}

// wantNoCode asserts a Proceed reservation that reports no code and a row that holds none.
func (w acWorld) wantNoCode(t *testing.T, what string, res domain.PhoneReservation) {
	t.Helper()
	if res.Status != domain.PhoneReservationProceed {
		t.Fatalf("%s: %+v; want Proceed", what, res)
	}
	if res.AckCode != "" {
		t.Fatalf("%s: the reservation reports code %q; want none", what, res.AckCode)
	}
	if code, open := w.ackOf(t, res.ID); code != "" || open {
		t.Fatalf("%s: the row holds code %q open=%v; want none", what, code, open)
	}
}

func (w acWorld) wantCode(t *testing.T, what string, res domain.PhoneReservation) {
	t.Helper()
	if res.Status != domain.PhoneReservationProceed || !domain.ValidPhoneAckCode(res.AckCode) {
		t.Fatalf("%s: %+v; want Proceed with a code", what, res)
	}
	if code, open := w.ackOf(t, res.ID); code != res.AckCode || !open {
		t.Fatalf("%s: the row holds %q open=%v; want %q open", what, code, open, res.AckCode)
	}
}

func TestNoAckCodeForAnIncidentSettledAtReservation(t *testing.T) {
	w := newAcWorld(t)
	user := w.uuid(t)

	t.Run("a repeated DOWN of an acknowledged incident", func(t *testing.T) {
		m := w.monitor(t, "settled-down-acked")
		w.setSeq(t, m, 1)
		inc := w.openAuto(t, m)
		w.wantCode(t, "the first DOWN", w.reserve(t, w.userSMS(t, m, user, pdNumber)))
		w.settle(t, inc.ID, false)
		res := w.reserve(t, w.userSMS(t, m, user, pdNumber))
		w.wantNoCode(t, "the repeated DOWN", res)
		if res.IncidentID != inc.ID {
			t.Fatalf("the repeated DOWN joined %q; want the incident %s", res.IncidentID, inc.ID)
		}
	})

	t.Run("a re-sent step of an acknowledged incident", func(t *testing.T) {
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "acked",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		w.settle(t, inc.ID, false)
		w.wantNoCode(t, "the step", w.reserve(t, w.stepSMS(t, inc.ID, user)))
	})

	t.Run("an event of a resolved incident", func(t *testing.T) {
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "resolved",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		w.settle(t, inc.ID, true)
		w.wantNoCode(t, "the step", w.reserve(t, w.stepSMS(t, inc.ID, user)))
	})

	t.Run("an open incident, and a DOWN before its incident opens, still get one", func(t *testing.T) {
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "open",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		w.wantCode(t, "a step of an open incident", w.reserve(t, w.stepSMS(t, inc.ID, user)))
		m := w.monitor(t, "settled-no-incident")
		w.setSeq(t, m, 1)
		res := w.reserve(t, w.userSMS(t, m, user, pdNumber))
		w.wantCode(t, "a DOWN with no incident yet", res)
		if res.IncidentID != "" {
			t.Fatalf("the DOWN joined %q; want no incident", res.IncidentID)
		}
	})

	t.Run("the re-arm of a row whose incident was acknowledged meanwhile", func(t *testing.T) {
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "rearm",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		in := w.stepSMS(t, inc.ID, user)
		first := w.reserve(t, in)
		w.wantCode(t, "the first attempt", first)
		w.finish(t, first.ID, domain.PhoneReasonProviderUnreachable)
		w.settle(t, inc.ID, false)
		again := w.reserve(t, in)
		if again.ID != first.ID || again.Attempts != 2 {
			t.Fatalf("the re-arm %+v; want the same row on its second attempt", again)
		}
		w.wantNoCode(t, "the re-arm", again)
	})

	t.Run("the re-arm of a DOWN row whose incident was resolved meanwhile", func(t *testing.T) {
		m := w.monitor(t, "settled-rearm-resolved")
		w.setSeq(t, m, 1)
		inc := w.openAuto(t, m)
		in := w.userSMS(t, m, user, pdNumber)
		first := w.reserve(t, in)
		w.wantCode(t, "the first attempt", first)
		w.finish(t, first.ID, domain.PhoneReasonProviderUnreachable)
		w.settle(t, inc.ID, true)
		again := w.reserve(t, in)
		if again.ID != first.ID || again.IncidentID != inc.ID {
			t.Fatalf("the re-arm %+v; want the same row, still of %s", again, inc.ID)
		}
		w.wantNoCode(t, "the re-arm", again)
	})
}

// The lock (§5.2 revision 13): an acknowledgement in flight — the incident locked FOR NO KEY UPDATE
// and acknowledged_at written, not committed — makes the reservation of an SMS of that incident
// wait, and once it commits the reservation sees it and issues no code. Without the wait the
// reservation would read the incident as open, mint a code, and leave it open on an acknowledged
// incident: the acknowledgement's own close ran before the row existed.
func TestNoAckCodeWaitsForAnAcknowledgementInFlight(t *testing.T) {
	w := newAcWorld(t)
	user := w.uuid(t)
	inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "in flight",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})

	ack, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ack.Rollback(w.ctx) //nolint:errcheck // committed below
	if _, err := ack.Exec(w.ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, inc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ack.Exec(w.ctx, `UPDATE incidents SET acknowledged_at = statement_timestamp(), acknowledged_by = 'someone'
		 WHERE id = $1`, inc.ID); err != nil {
		t.Fatal(err)
	}

	in := w.stepSMS(t, inc.ID, user)
	done := make(chan struct{})
	var res domain.PhoneReservation
	var rerr error
	go func() {
		defer close(done)
		res, rerr = w.st.ReservePhoneDelivery(w.ctx, in)
	}()
	w.doneOrWaitingOn(t, done, ack)
	if err := ack.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if rerr != nil {
		t.Fatalf("reserve: %v", rerr)
	}
	w.wantNoCode(t, "the reservation that met the acknowledgement in flight", res)
}

// Wave review I-1 (revision 13): the gate's lock on the incident must not make the reservation a side
// of a cycle with a delete of the incident's project or organisation. The delete locks the project
// (the organisation, then its projects) and cascades into the incident; the reservation's insert then
// needs FOR KEY SHARE on the project for its foreign-key check. Holding the incident FOR SHARE while
// that check waited for the delete, as the delete's cascade waited for the incident, was 40P01. The
// gate takes the project and the channel FOR KEY SHARE before the incident, a cascade's order from
// the top, so the delete waits for the reservation to commit and then cascades through its row.
func TestPhoneAckGateAgainstADeleteOfItsProject(t *testing.T) {
	for _, what := range []string{"project", "organization"} {
		t.Run(what, func(t *testing.T) {
			w := newAcWorld(t)
			inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "delete " + what,
				Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
			in := w.stepSMS(t, inc.ID, w.uuid(t))
			// DeleteProject locks the project's row before it deletes it (deleteProjectLockSQL).
			stmts := []string{`DELETE FROM projects WHERE`, deleteProjectLockSQL}
			del := func() error { return w.st.deleteProjectOnce(w.ctx, w.org, w.project, fixtureActor) }
			if what == "organization" {
				stmts = []string{`DELETE FROM organizations WHERE`, deleteOrganizationLockSQL, deleteOrganizationProjectsLockSQL}
				del = func() error { return w.st.deleteOrganizationOnce(w.ctx, w.org, fixtureActor) }
			}
			deleted := make(chan error, 1)
			phoneReserveStep = func(eventID, step string) {
				if eventID != in.OutboxEventID || step != "incident_locked" {
					return
				}
				go func() { deleted <- del() }()
				waitLockWaitOf(t, w.st, w.ctx, stmts...)
			}
			t.Cleanup(func() { phoneReserveStep = nil })
			res, err := w.st.ReservePhoneDelivery(w.ctx, in)
			phoneReserveStep = nil
			if err != nil {
				t.Fatalf("reserve: %v", err)
			}
			if err := <-deleted; err != nil {
				t.Fatalf("delete of the %s: %v", what, err)
			}
			w.wantGone(t, res.ID, inc.ID)
		})
	}
}

// waitLockWaitOf waits until a backend of st's own pool whose statement starts with one of prefixes
// waits for a lock that another backend of st's own pool holds (lockWaitersInStore): the lock is the
// code under test's, held inside its transaction by a step hook, so the test has no connection of its
// own to bind the probe to — the store's application name binds it instead.
func waitLockWaitOf(t *testing.T, st *Store, ctx context.Context, prefixes ...string) {
	t.Helper()
	deadline := time.Now().Add(lockWaitWithin)
	for {
		n, err := lockWaitersInStore(ctx, st, `EXISTS (SELECT 1 FROM unnest($2::text[]) p WHERE starts_with(a.query, p))`, prefixes)
		if err != nil {
			t.Error(err)
			return
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Error("the delete never waited for a lock")
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wantGone asserts that the delete cascaded through the reservation's row and its incident.
func (w acWorld) wantGone(t *testing.T, deliveryID, incidentID string) {
	t.Helper()
	var rows int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT (SELECT count(*) FROM phone_deliveries WHERE id = $1)
		     + (SELECT count(*) FROM incidents WHERE id = $2) + (SELECT count(*) FROM projects WHERE id = $3)`,
		deliveryID, incidentID, w.project).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("%d of the delivery, its incident and its project remain; want the cascade to take all", rows)
	}
}
