package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.3 — snooze by phone: `SNOOZE [<code>] [<minutes>]` or key 2 pauses an incident's ladder
// CLOCK. This door is the only writer of the four snooze columns of an incident; AdvanceEscalations
// (internal/store/escalation.go) only reads them, as
//
//	pause(T) = escalation_paused_total + (snoozed_at IS NULL ? 0 : min(T, snoozed_until) - snoozed_at)
//
// (and writes escalation_paused_at_step, the pause as it stood at its last page).
//
// INVARIANT (settle-and-replace): a new snooze first adds the running one's ELAPSED part —
// min(now, snoozed_until) - snoozed_at, never its unelapsed rest — to escalation_paused_total, and only
// then sets the new pair starting at now. So pause(T) never decreases across a replacement for any
// T ≥ now: the old snooze's contribution up to now moves into the total, and the new pair adds from
// now on. AdvanceEscalations relies on exactly that — it computes `pause(now()) -
// escalation_paused_at_step` for a repeat WITHOUT clamping it at zero, because paused_at_step is an
// earlier pause(…) value and the pause is monotone. A writer that overwrote the pair without settling
// (or settled the whole planned length) would break it; keep every write of these columns here.
//
// The order of the checks is R14's from "resolved" on — the permission and the incident's resolution
// are the caller's: resolved → already acknowledged → no ladder → the cap. Every refusal writes
// nothing (no column, no audit row, no phone_actions row) and is told apart by its outcome. A grant
// writes the columns, the audit row `incident.snooze` (IncidentSnoozeTarget, the minutes GRANTED) and
// the phone_actions row in one transaction — and neither updated_at, nor an outbox event, nor an
// incident_updates row (R13, P19): a snooze is the ladder's business, not the incident's history.

// IncidentSnoozeOutcome is what a snooze by phone found (§5.3). Only the first two write.
type IncidentSnoozeOutcome string

const (
	// IncidentSnoozed: granted as asked.
	IncidentSnoozed IncidentSnoozeOutcome = "snoozed"
	// IncidentSnoozeShortened: granted, shortened to the whole minutes the 4 h cap leaves.
	IncidentSnoozeShortened IncidentSnoozeOutcome = "shortened"
	// IncidentSnoozeLimitReached: less than one whole minute of the cap is left (R12).
	IncidentSnoozeLimitReached IncidentSnoozeOutcome = "limit_reached"
	// IncidentSnoozeNoLadder: no escalation is scheduled for the incident (incidentHasLadderSQL).
	IncidentSnoozeNoLadder            IncidentSnoozeOutcome = "no_ladder"
	IncidentSnoozeAlreadyAcknowledged IncidentSnoozeOutcome = "already_acknowledged"
	IncidentSnoozeAlreadyResolved     IncidentSnoozeOutcome = "already_resolved"
)

// IncidentSnoozeResult is the answer of the snooze door. GrantedMinutes is non-zero only for
// IncidentSnoozed and IncidentSnoozeShortened. Incident is the row as it stands after the call (its
// snooze columns are not part of domain.Incident, P14) — every field but Impact, which this door never
// reads and leaves empty (NFR-035: impact is a classification, not a control; snoozeIncidentColumns).
// AcknowledgedByName names the acknowledger on
// IncidentSnoozeAlreadyAcknowledged — "" when that person no longer exists or has no name (R42).
type IncidentSnoozeResult struct {
	Outcome            IncidentSnoozeOutcome
	GrantedMinutes     int
	Incident           domain.Incident
	AcknowledgedByName string
}

// SnoozeIncidentByPrincipal snoozes an incident's ladder for `minutes` (domain.SnoozeMinMinutes to
// domain.SnoozeMaxMinutes) for the person who replied to a phone alert — actor, who must be a user:
// a snooze by phone is a person's, and its phone_actions row names them. ErrNotFound only for an
// incident that does not exist — or no longer does, its project or organisation deleted while this
// call waited for it (lockPhoneActionTenantTx); every other refusal is an outcome. The permission
// check is the caller's (the acknowledge endpoint's, P11).
//
// The cap (§5.3, R12, Q8) is on pause(now): the settled total plus the part of a running snooze that
// has ELAPSED — what the replacement settles — not that snooze's planned end (snoozeCapPauseSQL). A
// request is granted min(minutes, whole minutes left); with under one whole minute left it is
// refused. So a reply sent right after a shortened grant is granted what that snooze has not spent;
// the pause at the end of any granted snooze never exceeds the cap.
func (s *Store) SnoozeIncidentByPrincipal(ctx context.Context, incidentID string, minutes int, actor AuditActor,
	ref PhoneActionRef) (IncidentSnoozeResult, error) {
	if err := ref.valid(); err != nil {
		return IncidentSnoozeResult{}, err
	}
	if err := actor.valid(); err != nil {
		return IncidentSnoozeResult{}, err
	}
	if actor.ActorUserID == "" || actor.ViaToken {
		return IncidentSnoozeResult{}, fmt.Errorf("store: a snooze by phone is a person's, not a token's")
	}
	if minutes < domain.SnoozeMinMinutes || minutes > domain.SnoozeMaxMinutes {
		return IncidentSnoozeResult{}, fmt.Errorf("store: a snooze is %d to %d minutes, not %d",
			domain.SnoozeMinMinutes, domain.SnoozeMaxMinutes, minutes)
	}
	if !validJobUUID(incidentID) {
		return IncidentSnoozeResult{}, ErrNotFound
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return IncidentSnoozeResult{}, fmt.Errorf("store: begin snooze: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The organisation and the project first, FOR KEY SHARE (lockPhoneActionTenantTx): the audit row
	// and the phone_actions row below need them, and a delete of either holds it before it cascades
	// into the incident.
	ok, err := lockPhoneActionTenantTx(ctx, tx, incidentID)
	if err != nil {
		return IncidentSnoozeResult{}, err
	}
	if !ok {
		return IncidentSnoozeResult{}, ErrNotFound
	}
	// FOR NO KEY UPDATE, as acknowledge and both resolve paths: it excludes every other writer of the
	// row (another snooze, the ladder's FOR UPDATE, an acknowledgement) and lets through the
	// foreign-key check a re-armed phone delivery makes on the incident while holding its own row.
	locked, err := scanSnoozeIncident(tx.QueryRow(ctx,
		`SELECT `+snoozeIncidentColumns+` FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, incidentID))
	if noRows(err) {
		return IncidentSnoozeResult{}, ErrNotFound
	}
	if err != nil {
		return IncidentSnoozeResult{}, fmt.Errorf("store: lock incident for snooze: %w", err)
	}
	if phoneActionStep != nil {
		phoneActionStep(incidentID, "incident_locked")
	}
	res := IncidentSnoozeResult{Incident: locked}
	if locked.Status.Terminal() {
		res.Outcome = IncidentSnoozeAlreadyResolved
		return res, nil
	}
	if locked.AcknowledgedAt != nil {
		res.Outcome = IncidentSnoozeAlreadyAcknowledged
		if res.AcknowledgedByName, err = acknowledgedByNameTx(ctx, tx, locked.AcknowledgedBy); err != nil {
			return IncidentSnoozeResult{}, err
		}
		return res, nil
	}

	// Lock, then read the clock (as acknowledgeIncident does): this statement starts after the lock
	// was granted, so its instant is after every snooze that committed before it — the settle below
	// never sees a snoozed_at later than its own now. The pause the cap counts is read at that same
	// instant (snoozeCapPauseSQL).
	var hasLadder bool
	var now time.Time
	var pausedUS int64
	if err := tx.QueryRow(ctx, `SELECT `+incidentHasLadderSQL+`, statement_timestamp(), `+snoozeCapPauseSQL+`
		  FROM incidents i WHERE i.id = $1`, incidentID).Scan(&hasLadder, &now, &pausedUS); err != nil {
		return IncidentSnoozeResult{}, fmt.Errorf("store: read the incident's ladder and pause: %w", err)
	}
	if !hasLadder {
		res.Outcome = IncidentSnoozeNoLadder
		return res, nil
	}
	granted := snoozeGrant(minutes, time.Duration(pausedUS)*time.Microsecond)
	if granted == 0 {
		res.Outcome = IncidentSnoozeLimitReached
		return res, nil
	}

	// Settle, then replace (the invariant above). GREATEST guards only a wall clock stepped back
	// between two snoozes: the settled part is then zero rather than a CHECK violation. updated_at is
	// not touched (R13).
	inc, err := scanSnoozeIncident(tx.QueryRow(ctx, `UPDATE incidents
		    SET escalation_paused_total = escalation_paused_total + CASE
		            WHEN escalation_snoozed_at IS NULL THEN interval '0'
		            ELSE GREATEST(interval '0', LEAST($2::timestamptz, escalation_snoozed_until) - escalation_snoozed_at) END,
		        escalation_snoozed_at = $2::timestamptz,
		        escalation_snoozed_until = $2::timestamptz + make_interval(mins => $3)
		  WHERE id = $1
		  RETURNING `+snoozeIncidentColumns, incidentID, now, granted))
	if err != nil {
		return IncidentSnoozeResult{}, fmt.Errorf("store: snooze incident: %w", err)
	}
	if err := insertIncidentAudit(ctx, tx, inc.ProjectID, actor, IncidentAuditSnooze,
		IncidentSnoozeTarget(actor, inc.ID, granted, ref.Via)); err != nil {
		return IncidentSnoozeResult{}, err
	}
	// No delivery row is locked before this insert, so its foreign key's key-share lock on the one
	// delivery it names is the only phone_deliveries lock this transaction takes — no order to keep.
	// A future change that also locks delivery rows here locks them in id order BEFORE this insert
	// (closeIncidentAckCodesLockingTx). Its other key-share locks are held already: the project and
	// the incident from above, the person from the audit row.
	if err := insertPhoneActionTx(ctx, tx, inc.ProjectID, inc.ID, actor.ActorUserID, domain.PhoneActionSnooze,
		&granted, ref); err != nil {
		return IncidentSnoozeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return IncidentSnoozeResult{}, fmt.Errorf("store: commit snooze: %w", err)
	}
	res.Incident = inc
	res.GrantedMinutes = granted
	res.Outcome = IncidentSnoozed
	if granted < minutes {
		res.Outcome = IncidentSnoozeShortened
	}
	return res, nil
}

// snoozeCapPauseSQL is what the cap counts (§5.3, Q8): pause(statement_timestamp()) of incident i, in
// whole microseconds — the settled total and the ELAPSED part of a running snooze, min(T, until) - at,
// exactly as the settle below adds it (its GREATEST included), never the snooze's planned end. An
// expired snooze counts in full. Read in the statement that reads the door's `now`, so the two are
// one instant and a grant g ≤ cap - pause(now) leaves the pause at the new snooze's end, settled + g,
// within the cap.
const snoozeCapPauseSQL = `(EXTRACT(EPOCH FROM (i.escalation_paused_total + CASE
	    WHEN i.escalation_snoozed_at IS NULL THEN interval '0'
	    ELSE GREATEST(interval '0', LEAST(statement_timestamp(), i.escalation_snoozed_until) - i.escalation_snoozed_at)
	    END)) * 1000000)::bigint`

// snoozeIncidentColumns is incidentColumns WITHOUT impact. NFR-035 allows only creation, rendering,
// audit and the rise step to read an incident's impact (TestNothingButCreationRenderingAuditAndTheRiseReadsIncidentImpact); a snooze decides on status, acknowledgement, the ladder and the pause, and
// must not be able to decide on impact — so it does not select it. Keep it in incidentColumns' order
// minus impact, and scanSnoozeIncident with it.
const snoozeIncidentColumns = "id, project_id, monitor_id, service_id, title, status, source, external_key, " +
	"started_at, resolved_at, acknowledged_at, acknowledged_by, escalation_step, last_escalated_at, created_at, updated_at"

// scanSnoozeIncident scans snoozeIncidentColumns into a domain.Incident whose Impact stays empty.
func scanSnoozeIncident(row pgx.Row) (domain.Incident, error) {
	var (
		inc                      domain.Incident
		monitorID, serviceID     *string
		externalKey, ackedBy     *string
		resolved, ackedAt, lastE *time.Time
	)
	if err := row.Scan(&inc.ID, &inc.ProjectID, &monitorID, &serviceID, &inc.Title, &inc.Status,
		&inc.Source, &externalKey, &inc.StartedAt, &resolved, &ackedAt, &ackedBy,
		&inc.EscalationStep, &lastE, &inc.CreatedAt, &inc.UpdatedAt); err != nil {
		return domain.Incident{}, err
	}
	if monitorID != nil {
		inc.MonitorID = *monitorID
	}
	if serviceID != nil {
		inc.ServiceID = *serviceID
	}
	if externalKey != nil {
		inc.ExternalKey = *externalKey
	}
	if ackedBy != nil {
		inc.AcknowledgedBy = *ackedBy
	}
	inc.ResolvedAt, inc.AcknowledgedAt, inc.LastEscalatedAt = resolved, ackedAt, lastE
	return inc, nil
}

// snoozeGrant is R12: the whole minutes granted for a request of `asked` minutes when the cap counts
// `paused` of pause (snoozeCapPauseSQL) — min(asked, floor((SnoozeCap - paused) / 1 min)), and 0 when
// under one whole minute is left.
func snoozeGrant(asked int, paused time.Duration) int {
	left := int((domain.SnoozeCap - paused) / time.Minute)
	if left <= 0 {
		return 0
	}
	return min(asked, left)
}
