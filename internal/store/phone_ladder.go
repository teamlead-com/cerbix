package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// "Has a ladder" (FR-041b §5.3, R34) in one place: the reservation (the SMS's SNOOZE mention, a call's
// key 2), the snooze door and the voice-retry claim all ask it, and all must answer as
// AdvanceEscalations selects (internal/store/escalation.go) — or a message offers a snooze the door
// then refuses (P9).

// incidentHasLadderSQL is a boolean SQL expression over the incident aliased `i`: whether the ladder
// runs for it. Only an automatic incident climbs one (both candidate queries require source = 'auto').
// A monitor's incident: the monitor has an escalation policy (the monitor ladder reads it live). A
// service's incident: the snapshot frozen at open exists AND the service still has a policy attached
// AND still owns paging — an operator who detached the policy stopped the ladder. Anything else has
// none. The ladder's transient conditions (a disabled or recovering monitor, a lapsed lease) are not
// part of it: they pause a ladder, they do not remove it.
const incidentHasLadderSQL = `(i.source = 'auto' AND CASE
	WHEN i.monitor_id IS NOT NULL THEN EXISTS (
	    SELECT 1 FROM monitors lm WHERE lm.id = i.monitor_id AND lm.escalation_policy_id IS NOT NULL)
	WHEN i.service_id IS NOT NULL THEN EXISTS (
	    SELECT 1 FROM incident_escalation_snapshots le JOIN services ls ON ls.id = i.service_id
	     WHERE le.incident_id = i.id AND ls.escalation_policy_id IS NOT NULL AND ls.owns_paging)
	ELSE false END)`

// subjectHasLadderTx reports whether a delivery's subject has a ladder (R34): its incident's
// (incidentHasLadderSQL) when incidentID names one; before the incident exists — or when the one named
// is gone — the monitor's policy while the monitor opens incidents automatically (without
// auto_incident no incident opens and AdvanceEscalations never runs a ladder for it, P9), else the
// service's policy while it owns paging. A burn alert, and a
// delivery without a subject, has none.
func subjectHasLadderTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, incidentID string) (bool, error) {
	if incidentID != "" {
		var has bool
		err := tx.QueryRow(ctx, `SELECT `+incidentHasLadderSQL+` FROM incidents i WHERE i.id = $1`, incidentID).Scan(&has)
		if err == nil {
			return has, nil
		}
		if !noRows(err) {
			return false, fmt.Errorf("store: incident ladder: %w", err)
		}
	}
	var has bool
	var err error
	switch {
	case domain.IsPhoneBurnAlert(in.AlertKind):
		return false, nil // no incident and no ladder of its own (§6.2)
	case in.MonitorID != "":
		// Before the incident: only a monitor that opens one automatically ever climbs a ladder.
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM monitors
			 WHERE id = $1 AND escalation_policy_id IS NOT NULL AND auto_incident)`, in.MonitorID).Scan(&has)
	case in.ServiceID != "":
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM services
			 WHERE id = $1 AND escalation_policy_id IS NOT NULL AND owns_paging)`, in.ServiceID).Scan(&has)
	default:
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: subject ladder: %w", err)
	}
	return has, nil
}
