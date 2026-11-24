package store

import (
	"context"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Final review (major): a phone channel's DELETE against a delivery that holds the channel FOR KEY
// SHARE and then locks the channel's existing delivery row — a reservation re-arming a
// provider_unreachable row, and RecordUnsentPhoneDelivery settling one. Both take project KEY SHARE →
// channel KEY SHARE → incident SHARE → the row. The DELETE used to take the channel FOR NO KEY UPDATE
// (compatible with KEY SHARE), then the delivery rows, then wait at its DELETE for the channel's KEY
// SHARE while the delivery waited for its row: 40P01. It now takes the channel FOR UPDATE before the
// rows, so it waits for the delivery and then finds its row.

// deleteLockWorld is a block project's SMS channel with an open incident and a provider_unreachable
// escalation-step row on it.
type deleteLockWorld struct {
	projectDeliveryWorld
	incident string
	in       domain.PhoneReserveInput
	rowID    string
}

func newDeleteLockWorld(t *testing.T) deleteLockWorld {
	t.Helper()
	w := deleteLockWorld{projectDeliveryWorld: newProjectDeliveryWorld(t)}
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'manual') RETURNING id::text`, w.withBlk).Scan(&w.incident); err != nil {
		t.Fatal(err)
	}
	w.in = w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk))
	w.in.IncidentID = w.incident
	r, err := w.st.ReservePhoneDelivery(w.ctx, w.in)
	if err != nil || r.Status != domain.PhoneReservationProceed {
		t.Fatalf("first reservation: %+v %v", r, err)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable}); err != nil {
		t.Fatal(err)
	}
	w.rowID = r.ID
	return w
}

// waitForLockWaiter waits until a backend of this database other than this one waits on a lock.
func (w deleteLockWorld) waitForLockWaiter(t *testing.T, label string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			 WHERE NOT l.granted AND a.datname = current_database() AND l.pid <> pg_backend_pid()`).Scan(&n); err != nil {
			t.Fatalf("%s: read pg_locks: %v", label, err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: nobody started waiting", label)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDeletePhoneChannelDoesNotDeadlockWithAReArmingReservation(t *testing.T) {
	w := newDeleteLockWorld(t)
	held, release := holdReservationAt(t, w.in.OutboxEventID, "incident_locked")
	reserved := make(chan error, 1)
	go func() {
		_, err := w.st.ReservePhoneDelivery(w.ctx, w.in)
		reserved <- err
	}()
	waitHeld(t, held)
	deleted := make(chan error, 1)
	go func() { deleted <- w.st.DeletePhoneChannel(w.ctx, w.chBlk, w.actor, nil) }()
	w.waitForLockWaiter(t, "delete")
	release()
	rerr, derr := <-reserved, <-deleted
	raceOutcome(t, 0, "re-arming reservation", rerr, domain.ErrPhoneChannelGone)
	raceOutcome(t, 0, "delete phone channel", derr)
	if n := w.count(t, `SELECT count(*) FROM notification_channels WHERE id = $1`, w.chBlk); n != 0 {
		t.Fatal("the channel outlived its delete")
	}
}

// RecordUnsentPhoneDelivery's order, held by hand between its references and its row: project KEY
// SHARE, channel KEY SHARE, incident SHARE — then the existing row.
func TestDeletePhoneChannelDoesNotDeadlockWithAnUnsentRecord(t *testing.T) {
	w := newDeleteLockWorld(t)
	tx, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // committed below on success
	if _, err := lockPhoneReferencesTx(w.ctx, tx, w.withBlk, w.chBlk, w.incident); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- w.st.DeletePhoneChannel(w.ctx, w.chBlk, w.actor, nil) }()
	w.waitForLockWaiter(t, "delete")
	_, err = tx.Exec(w.ctx, `UPDATE phone_deliveries SET reason = 'telephony_disabled', updated_at = now()
		 WHERE id = $1 AND reason = 'provider_unreachable'`, w.rowID)
	raceOutcome(t, 0, "unsent record", err)
	if err := tx.Commit(w.ctx); err != nil {
		t.Fatalf("commit the unsent record: %v", err)
	}
	raceOutcome(t, 0, "delete phone channel", <-deleted)
}
