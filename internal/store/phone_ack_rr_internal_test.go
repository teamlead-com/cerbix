package store

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// I1 (final review): the service evaluator resolves under REPEATABLE READ, and a status callback
// that changed one of the incident's code rows after the snapshot must not raise 40001 for the
// evaluator's whole slice (P14: other projects ride the same transaction). The resolve commits with
// the code left open, and the leader's 5-minute pass closes it as a catch-up.
func TestServiceResolveUnderRepeatableReadSurvivesConcurrentCallback(t *testing.T) {
	w := newAckWorld(t)
	var svc string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO services (project_id, slug, name)
		VALUES ($1, 'checkout', 'Checkout') RETURNING id::text`, w.project).Scan(&svc); err != nil {
		t.Fatal(err)
	}
	inc := openServiceFixture(t, w.st, w.ctx, w.project, svc, "checkout is down", domain.ImpactMajor)
	health := w.seed(t, ackSeed{incidentID: inc.ID, serviceID: svc, alertKind: domain.PhoneAlertServiceHealth})
	// A second, untouched code of the same incident: the catch-up must close it too (it was rolled
	// back with the savepoint).
	step := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
	// Another incident's open code, which nothing here may close.
	elsewhere := w.manual(t, "")
	otherRow := w.seed(t, ackSeed{incidentID: elsewhere.ID, alertKind: domain.PhoneAlertEscalationStep})
	// An already-acknowledged incident whose code is still open (a close that lost a race earlier):
	// the catch-up closes it as well.
	acked := w.manual(t, "")
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET acknowledged_at = now(), acknowledged_by = 'x'
		 WHERE id = $1`, acked.ID); err != nil {
		t.Fatal(err)
	}
	ackedRow := w.seed(t, ackSeed{incidentID: acked.ID, alertKind: domain.PhoneAlertEscalationStep})

	// The evaluator's snapshot, taken before the callback commits.
	tx, err := w.st.pool.BeginTx(w.ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(w.ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(w.ctx, `SELECT statement_timestamp()`); err != nil {
		t.Fatal(err)
	}
	// Work the slice did for another service before this one (stands for other projects' rows).
	var marker string
	if err := tx.QueryRow(w.ctx, `INSERT INTO services (project_id, slug, name)
		VALUES ($1, 'other-in-slice', 'Other') RETURNING id::text`, w.project).Scan(&marker); err != nil {
		t.Fatal(err)
	}

	// A status callback on one of the incident's code rows commits after the snapshot.
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET callback_status = 'delivered'
		 WHERE id = $1`, health); err != nil {
		t.Fatal(err)
	}

	did, err := resolveServiceIncidentTx(w.ctx, tx, nil, nil, svc, "the service recovered")
	if err != nil || !did {
		t.Fatalf("resolve under REPEATABLE READ after a concurrent callback: %v %v; want the slice to go on", did, err)
	}
	if err := tx.Commit(w.ctx); err != nil {
		t.Fatalf("commit the slice: %v", err)
	}
	var status string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT status FROM incidents WHERE id = $1`, inc.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.IncidentResolved) {
		t.Fatalf("incident status %q; want resolved", status)
	}
	if n := w.count(t, `SELECT count(*) FROM services WHERE id = $1`, marker); n != 1 {
		t.Fatalf("the slice's other work was lost (%d rows)", n)
	}

	// The catch-up: the leader's pass closes the resolved and the acknowledged incidents' codes,
	// whatever their age, and nothing else.
	n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("catch-up closed %d; want 3", n)
	}
	w.wantOpen(t, "the callback's row", health, false)
	w.wantOpen(t, "the incident's other row", step, false)
	w.wantOpen(t, "the acknowledged incident's row", ackedRow, false)
	w.wantOpen(t, "another open incident's row", otherRow, true)
}
