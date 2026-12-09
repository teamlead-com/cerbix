package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 2 (defect 14), migration 00127: a monitor's transition records, in its own
// transaction, that the reconciler owes it its work — the automatic incident opened on a DOWN, the
// open one resolved on an UP (bumpStateSequenceTx). The reconciler settles the debt when it has done
// that work; a stop or a failure between the transition's commit and the reconciler leaves it, and
// the scheduler's leader reconciles it from the monitor's state (ingest.Reconciler.RepairDue).
//
// iter-0232 round 3 (D-0297): the reconciler's open and resolve go through their own doors
// (OpenAutoIncidentOfTransition, ResolveAutoIncidentOfTransition), which judge the transition under the
// monitor's row lock in the writing transaction and settle the debt in that same transaction — a
// reconcile acting on an earlier read of the monitor never undoes what committed since.

// IncidentDue is one transition whose reconcile is still owed.
type IncidentDue struct {
	MonitorID string
	// Seq is the transition's state_sequence.
	Seq int64
	// Status is the monitor's status now.
	Status domain.MonitorStatus
	// Current: the due transition is still the monitor's latest (its state_sequence has not moved
	// on). A superseded one is only settled: the later flip recorded its own debt.
	Current bool
	// Covered: an automatic incident of the monitor, open or resolved since, already covers this
	// outage (its monitor_seq reached Seq) — the DOWN's incident was opened, and a person may have
	// resolved it by hand since; nothing is opened again.
	Covered bool
}

// ClaimDueIncidentReconciles claims up to limit transitions whose reconcile is owed and was due
// before before, oldest first, for one repair pass: each claimed debt is due again only a grace period
// later — its incident_due_at becomes this statement's clock — so a debt the pass cannot repair goes
// behind every other one and does not hold the queue (iter-0232 round 3, D-0297); a debt the pass
// repairs is settled. A monitor whose row another transaction holds is skipped, not waited for: the
// claim never takes part in a lock cycle, and the next pass finds it.
func (s *Store) ClaimDueIncidentReconciles(ctx context.Context, before time.Time, limit int) ([]IncidentDue, error) {
	rows, err := s.pool.Query(ctx, `
		WITH claimed AS (
		  SELECT id, incident_due_at AS was FROM monitors
		   WHERE incident_due_seq IS NOT NULL AND incident_due_at < $1
		   ORDER BY incident_due_at, id
		   LIMIT $2
		   FOR NO KEY UPDATE SKIP LOCKED)
		UPDATE monitors m SET incident_due_at = statement_timestamp()
		  FROM claimed c
		 WHERE m.id = c.id
		RETURNING m.id::text, m.incident_due_seq, m.status, m.incident_due_seq = m.state_sequence,
		          EXISTS (SELECT 1 FROM incidents i
		                   WHERE i.monitor_id = m.id AND i.source = $3 AND i.monitor_seq >= m.incident_due_seq),
		          c.was`, before, limit, string(domain.SourceAuto))
	if err != nil {
		return nil, fmt.Errorf("store: claim due incident reconciles: %w", err)
	}
	defer rows.Close()
	type claimed struct {
		d   IncidentDue
		was time.Time
	}
	var got []claimed
	for rows.Next() {
		var c claimed
		var status string
		if err := rows.Scan(&c.d.MonitorID, &c.d.Seq, &status, &c.d.Current, &c.d.Covered, &c.was); err != nil {
			return nil, fmt.Errorf("store: scan due incident reconcile: %w", err)
		}
		c.d.Status = domain.MonitorStatus(status)
		got = append(got, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: claim due incident reconciles: %w", err)
	}
	// RETURNING keeps no order: the oldest debt first, as claimed.
	sort.Slice(got, func(i, j int) bool {
		if !got[i].was.Equal(got[j].was) {
			return got[i].was.Before(got[j].was)
		}
		return got[i].d.MonitorID < got[j].d.MonitorID
	})
	out := make([]IncidentDue, 0, len(got))
	for _, c := range got {
		out = append(out, c.d)
	}
	return out, nil
}

// SettleIncidentDue clears the monitor's owed reconcile of the transition seq — only that one: a
// later flip's debt is its own — and reports whether seq is still the monitor's current transition.
// Settling one already settled, or a monitor deleted since, clears nothing; the latter is not current.
// The reconciler settles here a transition that owes no incident work (no automatic incident to open,
// a DOWN in maintenance), and publishes its live event only for a current one.
func (s *Store) SettleIncidentDue(ctx context.Context, monitorID string, seq int64) (bool, error) {
	var current bool
	err := s.pool.QueryRow(ctx, `
		WITH settled AS (
		  UPDATE monitors SET incident_due_seq = NULL, incident_due_at = NULL
		   WHERE id = $1 AND incident_due_seq = $2)
		SELECT state_sequence = $2 FROM monitors WHERE id = $1`, monitorID, seq).Scan(&current)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: settle due incident reconcile: %w", err)
	}
	return current, nil
}

// ErrTransitionNotOwed: the monitor transition a reconcile names owes no incident work any more — a
// later transition superseded it, its debt was settled (the work was done), the monitor is gone, or,
// for a DOWN, an automatic incident of its outage or a later one already exists, open or resolved by a
// person since. The door that answers it opened, resolved and published nothing; it settled the debt.
var ErrTransitionNotOwed = errors.New("store: the transition owes no reconcile")

// lockOwedTransitionTx takes the monitor's row FOR NO KEY UPDATE, held to the end of the transaction,
// and reports whether the transition seq still owes its reconcile: it is the monitor's current
// transition (state_sequence) and its debt stands (incident_due_seq). Every transition of the monitor
// writes the row under FOR UPDATE, so none commits between this judgement and the caller's write —
// the fence a reconcile acting on an earlier read of the monitor needs (iter-0232 round 3, D-0297).
// FOR NO KEY UPDATE, not FOR UPDATE: a foreign-key check of a row the caller writes (the incident's
// own) takes FOR KEY SHARE on the monitor, which it does not block. A monitor gone owes nothing.
//
// The caller holds the monitor's tenant first and takes the monitor's incident after: the order of
// the opener, of the reconciler's resolve and of a deletion of the monitor (lock_order.go).
func lockOwedTransitionTx(ctx context.Context, tx pgx.Tx, monitorID string, seq int64) (bool, error) {
	var owed bool
	err := tx.QueryRow(ctx, `SELECT state_sequence = $2 AND COALESCE(incident_due_seq = $2, false)
		  FROM monitors WHERE id = $1 FOR NO KEY UPDATE`, monitorID, seq).Scan(&owed)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock the monitor's transition: %w", err)
	}
	return owed, nil
}

// owedOpeningTx is lockOwedTransitionTx for the opening of a DOWN's automatic incident: the DOWN also
// owes no opening once an automatic incident of the monitor numbered with its outage or a later one
// exists — opened, and perhaps resolved by a person since; a second one is never opened for it. The
// incidents' monitor_seq cannot change meanwhile: only an opener raises it, holding the monitor's D32
// lock this transaction holds.
func owedOpeningTx(ctx context.Context, tx pgx.Tx, monitorID string, seq int64) (bool, error) {
	owed, err := lockOwedTransitionTx(ctx, tx, monitorID, seq)
	if err != nil || !owed {
		return false, err
	}
	var covered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM incidents
		  WHERE monitor_id = $1 AND `+autoIncidentSQL+` AND monitor_seq >= $2)`, monitorID, seq).Scan(&covered); err != nil {
		return false, fmt.Errorf("store: find the automatic incident of the outage: %w", err)
	}
	return !covered, nil
}

// settleOwedTx clears, in the caller's transaction, the monitor's owed reconcile of the transition
// seq — with the write that does its work, so the two commit together or not at all. seq 0 settles
// nothing: the write does the work of no transition.
func settleOwedTx(ctx context.Context, tx pgx.Tx, monitorID string, seq int64) error {
	if seq <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE monitors SET incident_due_seq = NULL, incident_due_at = NULL
		 WHERE id = $1 AND incident_due_seq = $2`, monitorID, seq); err != nil {
		return fmt.Errorf("store: settle the transition's reconcile: %w", err)
	}
	return nil
}
