package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
)

const incidentColumns = "id, project_id, monitor_id, service_id, title, status, impact, source, external_key, started_at, resolved_at, acknowledged_at, acknowledged_by, escalation_step, last_escalated_at, created_at, updated_at"

// scanIncidentWithFlag scans the incident columns plus ONE trailing boolean. It exists because
// FR-026 needs to know whether a statement actually changed anything — an audit row means a change
// happened, and a retry must not manufacture history (D8).
func scanIncidentWithFlag(row pgx.Row) (domain.Incident, bool, error) {
	var (
		inc         domain.Incident
		monitorID   *string
		serviceID   *string
		externalKey *string
		resolved    *time.Time
		ackedAt     *time.Time
		ackedBy     *string
		lastEsc     *time.Time
		flag        *bool
	)
	if err := row.Scan(&inc.ID, &inc.ProjectID, &monitorID, &serviceID, &inc.Title, &inc.Status, &inc.Impact,
		&inc.Source, &externalKey, &inc.StartedAt, &resolved, &ackedAt, &ackedBy,
		&inc.EscalationStep, &lastEsc, &inc.CreatedAt, &inc.UpdatedAt, &flag); err != nil {
		return domain.Incident{}, false, err
	}
	inc.LastEscalatedAt = lastEsc
	if monitorID != nil {
		inc.MonitorID = *monitorID
	}
	if serviceID != nil {
		inc.ServiceID = *serviceID
	}
	if externalKey != nil {
		inc.ExternalKey = *externalKey
	}
	inc.ResolvedAt = resolved
	inc.AcknowledgedAt = ackedAt
	if ackedBy != nil {
		inc.AcknowledgedBy = *ackedBy
	}
	return inc, flag != nil && *flag, nil
}

func scanIncident(row pgx.Row) (domain.Incident, error) {
	var (
		inc         domain.Incident
		monitorID   *string
		serviceID   *string
		externalKey *string
		resolved    *time.Time
		ackedAt     *time.Time
		ackedBy     *string
		lastEsc     *time.Time
	)
	if err := row.Scan(&inc.ID, &inc.ProjectID, &monitorID, &serviceID, &inc.Title, &inc.Status, &inc.Impact,
		&inc.Source, &externalKey, &inc.StartedAt, &resolved, &ackedAt, &ackedBy,
		&inc.EscalationStep, &lastEsc, &inc.CreatedAt, &inc.UpdatedAt); err != nil {
		return domain.Incident{}, err
	}
	inc.LastEscalatedAt = lastEsc
	if monitorID != nil {
		inc.MonitorID = *monitorID
	}
	if serviceID != nil {
		inc.ServiceID = *serviceID
	}
	if externalKey != nil {
		inc.ExternalKey = *externalKey
	}
	inc.ResolvedAt = resolved
	inc.AcknowledgedAt = ackedAt
	if ackedBy != nil {
		inc.AcknowledgedBy = *ackedBy
	}
	return inc, nil
}

// AcknowledgeIncident marks an open incident as acknowledged (stopping escalation),
// idempotently: acknowledging an already-acked incident keeps the first ack. Returns
// the updated incident, or ErrNotFound if it is gone / already resolved.
// AcknowledgeIncidentByPrincipal is the ONLY door: nothing machine-driven acknowledges an incident,
// and a system door here would widen the unaudited surface for a caller that does not exist (D3). A
// future machine acknowledgement adds its door in the change that adds the caller. A phone's
// acknowledgement is this door too, with the channel stated (AcknowledgeIncidentByPrincipalViaPhone).
func (s *Store) AcknowledgeIncidentByPrincipal(ctx context.Context, id, by string, actor AuditActor) (domain.Incident, error) {
	res, err := s.acknowledgeIncident(ctx, id, by, actor, nil)
	if err != nil {
		return domain.Incident{}, err
	}
	if res.Outcome == IncidentAckAlreadyResolved {
		// Unchanged answer: a resolved incident is not acknowledgeable, and the caller has always
		// been told that as ErrNotFound.
		return domain.Incident{}, ErrNotFound
	}
	return res.Incident, nil
}

// acknowledgeIncident takes the actor BY VALUE, which is D3 and not a signature preference.
//
// It used to take a pointer with a live `actor != nil` branch, while its only caller passed the
// address of a value parameter — so the branch was unreachable and the guard that enumerates system
// doors could not see it, because that guard then counted DECLARATIONS and there was no
// `AcknowledgeIncidentBySystem` to count. An unaudited acknowledgement was one in-package caller
// away, and review is what stood between them. (Since iter-0232 round 5 the guard reads what an
// exported entry does and what it demands, with go/types: one that writes `incidents` or
// `incident_updates` — by its own statement, through a helper, through a named constant, on its
// caller's transaction — and takes no AuditActor, or that hands a writer anything but its own
// caller's actor, a nil kept in a variable included, is a system door by any name.)
//
// Deleting the branch would have earned nothing: the parameter would still accept `nil`, the future
// caller would still compile, and the failure would move from an unaudited write to a nil
// dereference. With the value parameter `nil` is a compile error, which is what makes this a
// property rather than a promise. Its two siblings keep the pointer because the reconciler's system
// doors (OpenAutoIncidentOfTransition, ResolveAutoIncidentOfTransition) are real callers that
// legitimately pass none.
//
// phone is the one pointer here, and it is not an attribution: nil is the API's door, exactly as it
// was; a ref is the phone's (FR-041b §5.2), which audits the channel, writes the phone_actions row
// and names the acknowledger. Both close the incident's ACK codes on the first acknowledgement (R32).
func (s *Store) acknowledgeIncident(ctx context.Context, id, by string, actor AuditActor,
	phone *PhoneActionRef) (IncidentAckResult, error) {
	// Same row, same rule as `AddIncidentUpdate`: lock, then read the clock, then write. A single
	// UPDATE looks atomic and is — but its `now()` is fixed when the statement's transaction began,
	// so an acknowledgement that waited behind a timeline update stamps `updated_at` BEFORE the
	// update it queued behind, walking the incident's own modification time backwards.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return IncidentAckResult{}, fmt.Errorf("store: begin acknowledge: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// A phone's acknowledgement first takes its organisation and project FOR KEY SHARE, the top of a
	// delete's cascade, before the incident (lockPhoneActionTenantTx); the API's takes the same two
	// (keyShareIncidentTenantTx, iter-0220). After the incident, on the first acknowledgement: the audit row (FOR KEY SHARE on the
	// organisation — on the phone's path already held — and on the actor), the delivery rows in id
	// order (closeIncidentAckCodesLockingTx, the phone's own delivery among them), and the
	// phone_actions row, whose key-share locks on the project, the incident and the delivery are then
	// held already. The person's is the one taken late, and is no side of a cycle: deleting a user
	// locks no organisation, project, incident or delivery row (phone_deliveries.user_id has no key).
	if phone != nil {
		ok, err := lockPhoneActionTenantTx(ctx, tx, id)
		if err != nil {
			return IncidentAckResult{}, err
		}
		if !ok {
			return IncidentAckResult{}, ErrNotFound
		}
	} else if err := keyShareIncidentTenantTx(ctx, tx, id); err != nil {
		// The API's acknowledgement takes its tenant first as well (iter-0220, lock_order.go): its
		// audit row asks for the organization after the incident is held.
		return IncidentAckResult{}, err
	}
	// FOR NO KEY UPDATE, not FOR UPDATE: it excludes every other writer of the row just the same, and
	// lets a foreign-key check on the incident through — the one a re-armed phone delivery makes while
	// holding the row that the code closing below must lock (closeIncidentAckCodesTx).
	locked, err := scanIncident(tx.QueryRow(ctx,
		`SELECT `+incidentColumns+` FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, id))
	if noRows(err) {
		return IncidentAckResult{}, ErrNotFound
	}
	if err != nil {
		return IncidentAckResult{}, fmt.Errorf("store: lock incident for acknowledge: %w", err)
	}
	if phone != nil && phoneActionStep != nil {
		phoneActionStep(id, "incident_locked")
	}
	if locked.Status.Terminal() {
		return IncidentAckResult{Outcome: IncidentAckAlreadyResolved, Incident: locked}, nil
	}
	if locked.AcknowledgedAt != nil {
		// D8a: a repeated acknowledgement is a genuine NO-OP. It used to rewrite `updated_at` on every
		// retry, so an audit row would have recorded a change that did not happen — and FR-026 may not
		// claim "an idempotent no-op audits nothing" while the write underneath is not idempotent. Now
		// it writes nothing at all, decided under the row lock, so a concurrent second acknowledgement
		// loses the same way; the row it answers with is the row as it stands.
		res := IncidentAckResult{Outcome: IncidentAckAlreadyAcknowledged, Incident: locked}
		if phone != nil {
			if res.AcknowledgedByName, err = acknowledgedByNameTx(ctx, tx, locked.AcknowledgedBy); err != nil {
				return IncidentAckResult{}, err
			}
		}
		return res, nil
	}
	var asOf time.Time
	if err := tx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&asOf); err != nil {
		return IncidentAckResult{}, fmt.Errorf("store: read acknowledge instant: %w", err)
	}
	// D8a: the guard stays in the statement as well, so the SQL is true on its own terms; under the
	// row lock nothing can have acknowledged it since the read above.
	row := tx.QueryRow(ctx,
		`UPDATE incidents
		    SET acknowledged_at = COALESCE(acknowledged_at, $3),
		        acknowledged_by = COALESCE(acknowledged_by, $2),
		        updated_at = CASE WHEN acknowledged_at IS NULL THEN $3 ELSE updated_at END
		  WHERE id = $1 AND status <> 'resolved'
		  RETURNING `+incidentColumns+", (acknowledged_at = $3) AS first_ack",
		id, by, asOf)
	inc, firstAck, err := scanIncidentWithFlag(row)
	if noRows(err) {
		return IncidentAckResult{}, ErrNotFound
	}
	if err != nil {
		return IncidentAckResult{}, fmt.Errorf("store: acknowledge incident: %w", err)
	}
	res := IncidentAckResult{Outcome: IncidentAckAcknowledged, Incident: inc}
	// An audit row means a change HAPPENED (D8): a retry must not manufacture history. The
	// `actor != nil` half of this condition is gone with the pointer (D3) — there was never a
	// caller that could satisfy it, and the parameter no longer admits one.
	if firstAck {
		target := IncidentAcknowledgeTarget(actor, inc.ID)
		if phone != nil {
			target = IncidentAcknowledgeViaTarget(actor, inc.ID, phone.Via)
		}
		if err := insertIncidentAudit(ctx, tx, inc.ProjectID, actor, IncidentAuditAcknowledge, target); err != nil {
			return IncidentAckResult{}, err
		}
		// The codes are closed BEFORE the phone_actions row is written, and the row's delivery — the
		// one the person acted through, whose code closes with them (§5.2, owner ruling on M1) — is
		// locked and closed in the same id-ordered pass: the row's foreign key takes a key-share lock
		// on that delivery, and taken first, out of id order, it would be a wait cycle with the D32
		// attachment or reencrypt's close of every code (closeIncidentAckCodesLockingTx).
		acting := ""
		if phone != nil {
			acting = phone.DeliveryID
		}
		if err := closeIncidentAckCodesLockingTx(ctx, tx, inc, inc.AcknowledgedAt, acting); err != nil {
			return IncidentAckResult{}, err
		}
		if phone != nil {
			if err := insertPhoneActionTx(ctx, tx, inc.ProjectID, inc.ID, by, domain.PhoneActionAck, nil, *phone); err != nil {
				return IncidentAckResult{}, err
			}
		}
	} else {
		res.Outcome = IncidentAckAlreadyAcknowledged
	}
	if phone != nil {
		if res.AcknowledgedByName, err = acknowledgedByNameTx(ctx, tx, inc.AcknowledgedBy); err != nil {
			return IncidentAckResult{}, err
		}
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return IncidentAckResult{}, fmt.Errorf("store: commit acknowledge: %w", cerr)
	}
	return res, nil
}

// ErrWrongIncidentDoor: a create reached a door that does not take that kind of incident.
var ErrWrongIncidentDoor = errors.New("store: wrong incident door")

// CreateIncidentByPrincipal is the door a person or a token comes through: the actor is a REQUIRED
// parameter, so forgetting it is a compile error rather than an unaudited write (D3). It takes the
// two incidents whose impact a PERSON (or an alerting source acting through a token) chose, and the
// caller states which: `basis` must be manual or alertmanager, so a fifth path cannot be added
// without stating what it is, and the impact must be present — the project default is never applied
// on this door (FR-042 §4.2). A service anchor still passes through (the confirming pass, §11).
// The incident and its opening timeline update commit in one transaction.
func (s *Store) CreateIncidentByPrincipal(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource,
	openingBody, author string, actor AuditActor) (domain.Incident, error) {
	if basis != domain.ImpactBasisManual && basis != domain.ImpactBasisAlertmanager {
		return domain.Incident{}, fmt.Errorf("%w: the principal door takes a manual or alertmanager basis, not %q",
			ErrWrongIncidentDoor, basis)
	}
	if inc.Impact == "" {
		return domain.Incident{}, fmt.Errorf("%w: a %s incident states its impact", ErrWrongIncidentDoor, basis)
	}
	return s.createIncident(ctx, inc, basis, openingBody, author, &actor, 0)
}

// OpenAutoIncidentOfTransition is the system door of the reconciler (iter-0232 round 3, D-0297), and
// the only one an automatic incident of a monitor opens through (round 4: the door that did the work
// of no transition is gone, its fixtures moved to test helpers). It takes no actor and writes no
// audit row — a machine incident's record is its own timeline, and auditing a flapping service would
// bury the log under its own heartbeat (D1, owner 2026-09-01). It takes ONE kind of incident: a
// monitor-anchored `auto` incident with no impact, which opens at its project's default impact, read
// in the inserting statement; a service auto-incident opens only through OpenServiceIncidentTx. It
// opens the monitor's automatic incident for the monitor's transition into down whose state_sequence
// is seq — and only while that transition still owes it, judged
// in the opening's own transaction under the monitor's row lock (lockOwedTransitionTx): the transition
// is still the monitor's latest, its owed reconcile still stands, and no automatic incident of this
// outage or a later one exists, open or resolved by a person since. Otherwise it opens nothing, settles
// the debt and answers ErrTransitionNotOwed. An opening, or an open incident of an earlier outage that
// goes on covering this one (ErrAlreadyOpen, as from the unique index), settles the debt in the same
// transaction.
func (s *Store) OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, openingBody, author string,
	seq int64) (domain.Incident, error) {
	if inc.Source != domain.SourceAuto || inc.MonitorID == "" || inc.ServiceID != "" || inc.Impact != "" {
		return domain.Incident{}, fmt.Errorf("%w: the system door takes a monitor-anchored auto incident with no impact",
			ErrWrongIncidentDoor)
	}
	if seq <= 0 {
		return domain.Incident{}, errors.New("store: an automatic incident of a transition names the transition's sequence")
	}
	// FR-044 D2: what the system composes (`<monitor> is down`, `Automatically opened: <message>`) is
	// cut, never refused — a refusal here would leave an outage without its incident. A value within
	// its limit is stored as it is.
	inc.Title = alerttext.Cut(inc.Title, alerttext.TitleMax)
	openingBody = alerttext.Cut(openingBody, alerttext.BodyMax)
	return s.createIncident(ctx, inc, domain.ImpactBasisProjectDefault, openingBody, author, nil, seq)
}

// createIncident writes an incident. owed is the monitor transition a system opening does the work of
// (OpenAutoIncidentOfTransition), 0 for every other opening.
func (s *Store) createIncident(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource,
	openingBody, author string, actor *AuditActor, owed int64) (domain.Incident, error) {
	if err := inc.Validate(); err != nil {
		return domain.Incident{}, fmt.Errorf("store: invalid incident: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: begin create incident: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The principal's door writes an audit row after the incident's insert holds the project, its
	// monitor or service: the tenant first (lock_order.go). The system's door writes none.
	if actor != nil {
		if err := keyShareTenantTx(ctx, tx, inc.ProjectID); err != nil {
			return domain.Incident{}, err
		}
		// Then the monitor the incident names, FOR KEY SHARE (step 4, before the incident's row; iter-0232
		// round 6, item 10). The handler checked it with a read of its own and the insert met it again
		// only at its foreign key: a deletion of the monitor that committed in between made the insert
		// 23503, answered 500. Gone, or not of the project, it is the refusal the handler gives a monitor
		// that is not in the project.
		if inc.MonitorID != "" {
			if !pgUUIDText(inc.MonitorID) || !pgUUIDText(inc.ProjectID) {
				return domain.Incident{}, ErrIncidentMonitorNotInProject
			}
			var one int
			err := tx.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 AND project_id = $2 FOR KEY SHARE`,
				inc.MonitorID, inc.ProjectID).Scan(&one)
			if noRows(err) {
				return domain.Incident{}, ErrIncidentMonitorNotInProject
			}
			if err != nil {
				return domain.Incident{}, fmt.Errorf("store: key-share the incident's monitor: %w", err)
			}
		}
	}

	// D32: the opening of a MONITOR's auto-incident — the system door, and only it: not a manual
	// incident, not an Alertmanager one, not a service's — is serialised with that monitor's phone
	// reservations by the monitor's lock, taken before the insert, and attaches their rows after it.
	// An opener that finds the monitor's auto-incident already open — still open once its lock is
	// granted — opens no second one: under the same lock that incident goes on covering the monitor's
	// current outage (D32 revision 14, raiseMonitorAutoIncidentTx), and the caller hears ErrAlreadyOpen,
	// as from the unique index. One resolved while the opener waited counts as none: a new one opens.
	attachPhone := actor == nil && inc.Source == domain.SourceAuto && inc.MonitorID != "" && inc.ServiceID == ""
	if attachPhone {
		if err := lockPhoneMonitorTx(ctx, tx, inc.MonitorID); err != nil {
			return domain.Incident{}, err
		}
		// Then the tenant (iter-0220, lock_order.go): the insert below checks the monitor and the
		// project in the order of their check triggers' NAMES, which an upgraded database does not
		// keep in creation order — with the monitor's first it held the monitor while it waited for
		// the project a deletion holds while it cascades into that monitor. Once per opening.
		if err := keyShareTenantTx(ctx, tx, inc.ProjectID); err != nil {
			return domain.Incident{}, err
		}
		// The transition this opening does the work of is judged here, under the monitor's row lock
		// held to the commit (iter-0232 round 3): no flip of the monitor commits between this judgement
		// and the opening. The monitor's row comes after its tenant and before its incident — the order
		// raiseMonitorAutoIncidentTx and a deletion of the monitor take them in.
		if owed > 0 {
			due, err := owedOpeningTx(ctx, tx, inc.MonitorID, owed)
			if err != nil {
				return domain.Incident{}, err
			}
			if !due {
				if err := settleOwedTx(ctx, tx, inc.MonitorID, owed); err != nil {
					return domain.Incident{}, err
				}
				if err := tx.Commit(ctx); err != nil {
					return domain.Incident{}, fmt.Errorf("store: commit a settled transition: %w", err)
				}
				return domain.Incident{}, ErrTransitionNotOwed
			}
		}
		covered, err := raiseMonitorAutoIncidentTx(ctx, tx, inc.MonitorID)
		if err != nil {
			return domain.Incident{}, err
		}
		if covered {
			if err := settleOwedTx(ctx, tx, inc.MonitorID, owed); err != nil {
				return domain.Incident{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				return domain.Incident{}, fmt.Errorf("store: commit the open auto-incident's outage: %w", err)
			}
			return domain.Incident{}, ErrAlreadyOpen
		}
	}

	var monitorID, serviceID, externalKey *string
	if inc.MonitorID != "" {
		monitorID = &inc.MonitorID
	}
	// The OTHER anchor (FR-022). Nothing here decides exclusivity: `incidents_one_anchor_chk` does, so a
	// caller that sets both is refused by the database rather than by whichever branch happens to run.
	if inc.ServiceID != "" {
		serviceID = &inc.ServiceID
	}
	if inc.ExternalKey != "" {
		externalKey = &inc.ExternalKey
	}
	// The impact is NULL for the system door, and the project's default fills it in the same statement
	// (FR-042 §4.2): no extra round trip, and the value read is the one this transaction sees.
	var impact *string
	if inc.Impact != "" {
		v := string(inc.Impact)
		impact = &v
	}
	row := tx.QueryRow(ctx,
		// An incident CREATED as resolved is stamped at creation. D-0020 promises `resolved_at` the
		// first time an incident reaches Resolved, and creation is one of those times: the API and
		// the new-incident form both offer the whole status list, so recording a historical outage
		// after the fact is a supported act. Without the stamp such an incident falls out of BOTH
		// status-page lists at once — the active one filters `status <> 'resolved'`, the recent one
		// `resolved_at IS NOT NULL` — so the operator writes it down and it appears nowhere.
		//
		// A monitor's auto-incident (attachPhone) stores the monitor's state_sequence of its opening, read
		// in this statement under the D32 lock taken above: the outage its unattached DOWN rows belong to
		// (FR-041b §5.2, §8 revision 13), raised later only while it stays open over a new outage (D32
		// revision 14, raiseMonitorAutoIncidentTx). Every other incident stores NULL.
		// lock-order: one service row, the incident's.
		`INSERT INTO incidents (project_id, monitor_id, service_id, title, status, impact, source, external_key,
		                        resolved_at, impact_basis, monitor_seq)
		 SELECT p.id, $2, $3, $4, $5, COALESCE($6::text, p.default_incident_impact), $7, $8,
		        CASE WHEN $5 = 'resolved' THEN statement_timestamp() ELSE NULL END,
		        jsonb_build_object('source', $9::text),
		        CASE WHEN $10::bool THEN (SELECT m.state_sequence FROM monitors m WHERE m.id = $2::uuid) END
		   FROM projects p
		  WHERE p.id = $1
		 RETURNING `+incidentColumns,
		inc.ProjectID, monitorID, serviceID, inc.Title, inc.Status, impact, inc.Source, externalKey, string(basis),
		attachPhone)
	created, err := scanIncident(row)
	if err != nil {
		if noRows(err) {
			return domain.Incident{}, fmt.Errorf("store: create incident: project %s: %w", inc.ProjectID, ErrNotFound)
		}
		// A partial unique index rejected a second OPEN incident for the same subject — a concurrent
		// down transition, or a duplicate Alertmanager delivery of one fingerprint, raced us. Benign
		// in both cases: exactly one is open, which is what the caller wanted.
		//
		// D8b: only `incidents_one_open_auto` was mapped here, so the external-key race reached the
		// generic error path and the receiver answered 500 — where the SEQUENTIAL duplicate, one
		// millisecond apart, answers 200 and "ignored". The winner of a race and the loser of a retry
		// are the same event, and the receiver now reports them the same way.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			(pgErr.ConstraintName == "incidents_one_open_auto" || pgErr.ConstraintName == "incidents_external_key_open_idx") {
			return domain.Incident{}, ErrAlreadyOpen
		}
		return domain.Incident{}, fmt.Errorf("store: create incident: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO incident_updates (incident_id, status, body, author) VALUES ($1,$2,$3,$4)`,
		created.ID, created.Status, openingBody, author); err != nil {
		return domain.Incident{}, fmt.Errorf("store: create opening update: %w", err)
	}
	if attachPhone {
		if err := attachMonitorPhoneDeliveriesTx(ctx, tx, created.ID, inc.MonitorID); err != nil {
			return domain.Incident{}, err
		}
	}
	// A SERVICE-anchored incident freezes its ladder here too. Only the principal door can reach this
	// branch now: a manual service-anchored incident keeps its ladder, the system door refuses a
	// service anchor, and a service auto-incident opens only through `OpenServiceIncidentTx`. An
	// incident that reached the table by a route that skipped the snapshot would silently never
	// escalate, and "the other door forgot" is the exact shape of three defects already fixed.
	if created.ServiceID != "" {
		if err := snapshotEscalationPolicyTx(ctx, tx, created.ID, created.ProjectID, created.ServiceID); err != nil {
			return domain.Incident{}, err
		}
	}
	// Enqueue the webhook event in the same transaction — the event is durable iff
	// the incident is (no dual-write).
	seq, err := nextIncidentEventSeqTx(ctx, tx, created.ID)
	if err != nil {
		return domain.Incident{}, err
	}
	payload, err := json.Marshal(domain.IncidentEvent{
		Type: domain.EventIncidentOpened, Incident: created, Seq: seq,
	})
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: marshal incident event: %w", err)
	}
	if err := enqueueOutboxTx(ctx, tx, domain.TopicIncidentEvent, payload); err != nil {
		return domain.Incident{}, err
	}
	// An ANCHORED open also enqueues its correlation attempt (FR-021 §14.3) in this
	// same transaction — its OWN topic, so webhook death never blocks correlation and
	// a correlation failure never blocks incident delivery. The topic is fenced: an
	// old delivery owner in a mixed-version fleet cannot claim it (enqueueOutboxTx
	// sets the class from domain.FencedTopic). Either anchor qualifies: FR-022 gives a
	// service incident its impact links, and an incident anchored to NEITHER (a manual
	// project-level record) has no position in the graph to compute links from.
	if created.MonitorID != "" || created.ServiceID != "" {
		corr, err := json.Marshal(domain.IncidentCorrelation{IncidentID: created.ID})
		if err != nil {
			return domain.Incident{}, fmt.Errorf("store: marshal incident correlation: %w", err)
		}
		if err := enqueueOutboxTx(ctx, tx, domain.TopicIncidentCorrelation, corr); err != nil {
			return domain.Incident{}, err
		}
	}
	// FR-026 D2: the audit row is written INSIDE the mutating transaction, so a create that cannot
	// be attributed does not happen (D7). The principal door always writes one; the system door
	// passes nil and writes none.
	if actor != nil {
		if err := insertIncidentAudit(ctx, tx, created.ProjectID, *actor,
			IncidentAuditCreate, IncidentCreateTarget(*actor, created)); err != nil {
			return domain.Incident{}, err
		}
	}
	// The transition's debt is settled with the incident that pays it: one commit, or neither.
	if err := settleOwedTx(ctx, tx, inc.MonitorID, owed); err != nil {
		return domain.Incident{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Incident{}, fmt.Errorf("store: commit create incident: %w", err)
	}
	return created, nil
}

// GetIncident returns an incident by id, or ErrNotFound — for an id that is not a uuid too, which
// names no incident (FR-041a review P2-9).
func (s *Store) GetIncident(ctx context.Context, id string) (domain.Incident, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+incidentColumns+` FROM incidents WHERE id = $1`, id)
	inc, err := scanIncident(row)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.Incident{}, ErrNotFound
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: get incident: %w", err)
	}
	return inc, nil
}

// IncidentRef returns an incident's short reference (FR-041a, D21), or ErrNotFound. The reference
// is NOT a field of domain.Incident: that type's JSON is the `incident` object of webhooks and outbox
// payloads, which stay unchanged for every project (P14), so the phone path reads it here.
func (s *Store) IncidentRef(ctx context.Context, id string) (string, error) {
	var ref string
	err := s.pool.QueryRow(ctx, `SELECT ref FROM incidents WHERE id = $1`, id).Scan(&ref)
	if noRows(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: incident ref: %w", err)
	}
	return ref, nil
}

// IncidentRefs returns the references of the given incidents keyed by id. An id with no incident is
// absent from the map; no ids is an empty map and no query.
func (s *Store) IncidentRefs(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text, ref FROM incidents WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: incident refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, ref string
		if err := rows.Scan(&id, &ref); err != nil {
			return nil, fmt.Errorf("store: scan incident ref: %w", err)
		}
		out[id] = ref
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate incident refs: %w", err)
	}
	return out, nil
}

// IncidentByRef returns the incident a reference names, or ErrNotFound. The input is normalized
// first (case, and the Crockford aliases I/L → 1, O → 0), so a reference typed by hand resolves; an
// input that is not a reference at all is not found rather than an error. Visibility is the
// caller's: this read is not scoped to a project.
func (s *Store) IncidentByRef(ctx context.Context, ref string) (domain.Incident, error) {
	norm, ok := domain.NormalizeIncidentRef(ref)
	if !ok {
		return domain.Incident{}, ErrNotFound
	}
	inc, err := scanIncident(s.pool.QueryRow(ctx, `SELECT `+incidentColumns+` FROM incidents WHERE ref = $1`, norm))
	if noRows(err) {
		return domain.Incident{}, ErrNotFound
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: incident by ref: %w", err)
	}
	return inc, nil
}

// autoIncidentSQL and incidentUnresolvedSQL are the two halves of "an open auto-incident": source
// auto, not yet resolved. openMonitorAutoIncidentFrom and the phone link (autoIncidentLink, FR-041a
// D32/R15) are built from them, so the three readers below cannot drift apart.
const (
	autoIncidentSQL       = `source = 'auto'`
	incidentUnresolvedSQL = `status <> 'resolved'`
)

// openMonitorAutoIncidentFrom selects the monitor's open auto-incident ($1 = the monitor id): source
// auto, not yet resolved, the newest. The lookup (FindOpenAutoIncidentByMonitor) and the reconciler's
// resolve (addIncidentUpdate under a transition fence), the phone deliveries' attachment and lookup (openMonitorAutoIncidentTx, FR-041a D32), the opener's raise
// (raiseMonitorAutoIncidentTx) and the phone link (autoIncidentLink) must mean the SAME incident —
// were one copy edited alone, a DOWN's phone rows would silently stop attaching, or its message link
// another incident — so the first three read this one text and the fourth its two fragments. A DOWN's
// lookup and link then keep it only when it is of the DOWN's own outage (D32 revision 14,
// incidentOfOutage), the same rule in both.
const openMonitorAutoIncidentFrom = `FROM incidents
		 WHERE monitor_id = $1 AND ` + autoIncidentSQL + ` AND ` + incidentUnresolvedSQL + `
		 ORDER BY started_at DESC LIMIT 1`

// FindOpenAutoIncidentByMonitor returns the currently-open auto-incident for a
// monitor (source auto, not yet resolved), or ErrNotFound. Used to avoid opening
// a duplicate while one is already active.
func (s *Store) FindOpenAutoIncidentByMonitor(ctx context.Context, monitorID string) (domain.Incident, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+incidentColumns+` `+openMonitorAutoIncidentFrom, monitorID)
	inc, err := scanIncident(row)
	if noRows(err) {
		return domain.Incident{}, ErrNotFound
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: find open auto incident: %w", err)
	}
	return inc, nil
}

// FindOpenIncidentByExternalKey returns the currently-open incident for a project
// correlated by external key (not yet resolved), or ErrNotFound. Used by the
// Alertmanager receiver to reuse/close the incident a prior "firing" alert opened.
//
// legacyKey is a second form the incident may be stored under, or "" for none: the raw form of an
// Alertmanager key over domain.AlertmanagerKeyRawMax characters, whose incident opened before
// FR-046 kept the raw key (D4). The caller passes it for such a key only — a shorter key is looked
// up in its one stored form, so a short key that spells a hash finds nothing of the long key's.
func (s *Store) FindOpenIncidentByExternalKey(ctx context.Context, projectID, key, legacyKey string) (domain.Incident, error) {
	keys := []string{key}
	if legacyKey != "" && legacyKey != key {
		keys = append(keys, legacyKey)
	}
	row := s.pool.QueryRow(ctx,
		`SELECT `+incidentColumns+` FROM incidents
		 WHERE project_id = $1 AND external_key = ANY($2::text[]) AND status <> 'resolved'
		 ORDER BY started_at DESC LIMIT 1`, projectID, keys)
	inc, err := scanIncident(row)
	if noRows(err) {
		return domain.Incident{}, ErrNotFound
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("store: find open incident by external key: %w", err)
	}
	return inc, nil
}

// ListIncidentsByProject lists a project's incidents, newest first.
func (s *Store) ListIncidentsByProject(ctx context.Context, projectID string) ([]domain.Incident, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+incidentColumns+` FROM incidents WHERE project_id = $1 ORDER BY started_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list incidents: %w", err)
	}
	defer rows.Close()
	var out []domain.Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan incident: %w", err)
		}
		out = append(out, inc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate incidents: %w", err)
	}
	return out, nil
}

const incidentUpdateColumns = "id, incident_id, status, body, author, created_at"

func scanIncidentUpdate(row pgx.Row) (domain.IncidentUpdate, error) {
	var u domain.IncidentUpdate
	if err := row.Scan(&u.ID, &u.IncidentID, &u.Status, &u.Body, &u.Author, &u.CreatedAt); err != nil {
		return domain.IncidentUpdate{}, err
	}
	return u, nil
}

// AddIncidentUpdate appends a timeline update and syncs the incident's status to
// it, stamping resolved_at when the incident first reaches Resolved — all in one
// transaction.
// AddIncidentUpdateByPrincipal and ResolveAutoIncidentOfTransition split the writer the API and the
// reconciler share. At the call site they looked identical, which is exactly why an actor ARGUMENT
// was the wrong shape: review cannot reliably catch a forgotten one, and a compiler can (D3). The
// reconciler's only update is that resolve; a system door for any other update had no machine caller
// and is gone (iter-0232 round 4 item 6).
func (s *Store) AddIncidentUpdateByPrincipal(ctx context.Context, upd domain.IncidentUpdate, actor AuditActor) (domain.IncidentUpdate, error) {
	return s.addIncidentUpdate(ctx, upd, &actor, nil)
}

// ResolveAutoIncidentOfTransition is the reconciler's resolve (iter-0232 round 3, D-0297): it resolves
// the monitor's open automatic incident for the monitor's transition into up whose state_sequence is
// seq — only while that transition still owes it, judged in the resolve's own transaction under the
// monitor's row lock (lockOwedTransitionTx): the transition is still the monitor's latest and its owed
// reconcile still stands. Otherwise it resolves nothing, settles the debt and answers
// ErrTransitionNotOwed. It answers the resolved incident's id, or "" when no automatic incident is
// open — none was, or a person resolved it first: the work is done either way — and settles the debt
// in the same transaction.
func (s *Store) ResolveAutoIncidentOfTransition(ctx context.Context, monitorID string, seq int64, body, author string) (string, error) {
	if seq <= 0 {
		return "", errors.New("store: a resolve of a transition names the transition's sequence")
	}
	upd := domain.IncidentUpdate{Status: domain.IncidentResolved, Body: alerttext.Cut(body, alerttext.BodyMax), Author: author}
	created, err := s.addIncidentUpdate(ctx, upd, nil, &transitionFence{monitorID: monitorID, seq: seq})
	if err != nil {
		return "", err
	}
	return created.IncidentID, nil
}

// transitionFence is the monitor transition a system resolve does the work of.
type transitionFence struct {
	monitorID string
	seq       int64
}

// addIncidentUpdate writes an incident update. fence, for the reconciler's resolve only, names the
// transition it does the work of: the incident is then the monitor's open automatic incident, found
// under the monitor's row lock, and upd.IncidentID is not read.
func (s *Store) addIncidentUpdate(ctx context.Context, upd domain.IncidentUpdate, actor *AuditActor,
	fence *transitionFence) (domain.IncidentUpdate, error) {
	if fence == nil {
		if err := upd.Validate(); err != nil {
			return domain.IncidentUpdate{}, fmt.Errorf("store: invalid incident update: %w", err)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: begin add update: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// settled ends a fenced resolve that has nothing to resolve: the transition's debt is settled and
	// the transaction commits with that alone.
	settled := func(err error) (domain.IncidentUpdate, error) {
		if serr := settleOwedTx(ctx, tx, fence.monitorID, fence.seq); serr != nil {
			return domain.IncidentUpdate{}, serr
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return domain.IncidentUpdate{}, fmt.Errorf("store: commit a settled transition: %w", cerr)
		}
		return domain.IncidentUpdate{}, err
	}
	if fence != nil {
		// The monitor's tenant, then the monitor's row — held to the commit, so no flip of the monitor
		// commits between the judgement below and the resolve — then its incident: the order of the
		// opener (createIncident) and of a deletion of the monitor (iter-0232 round 3).
		if err := keyShareMonitorTenantTx(ctx, tx, fence.monitorID); err != nil {
			return domain.IncidentUpdate{}, err
		}
		owed, err := lockOwedTransitionTx(ctx, tx, fence.monitorID, fence.seq)
		if err != nil {
			return domain.IncidentUpdate{}, err
		}
		if !owed {
			return settled(ErrTransitionNotOwed)
		}
		err = tx.QueryRow(ctx, `SELECT id::text `+openMonitorAutoIncidentFrom, fence.monitorID).Scan(&upd.IncidentID)
		if noRows(err) {
			return settled(nil)
		}
		if err != nil {
			return domain.IncidentUpdate{}, fmt.Errorf("store: find the open auto-incident: %w", err)
		}
		if err := upd.Validate(); err != nil {
			return domain.IncidentUpdate{}, fmt.Errorf("store: invalid incident update: %w", err)
		}
	}
	// An audited update takes its tenant before the incident: its audit row needs the organization
	// (lock_order.go). So does a resolve by the system's door: it closes the incident's ACK codes,
	// phone_deliveries rows under the project that a deletion's cascade may reach before the incident
	// (an upgraded database's trigger order), while this transaction holds the incident. Any other
	// system update writes no audit row and locks nothing above the incident — the reconciler's
	// notes stay as cheap as they were.
	if fence == nil && (actor != nil || upd.Status == domain.IncidentResolved) {
		if err := keyShareIncidentTenantTx(ctx, tx, upd.IncidentID); err != nil {
			return domain.IncidentUpdate{}, err
		}
	}

	// THE ORDER OF THESE THREE STEPS IS THE INVARIANT: lock, then read the clock, then write.
	//
	// (1) The incident row is locked before anything is decided. Every rule below is about the row's
	// CURRENT status, and a rule evaluated against a value read outside the lock is a rule about the
	// past. The API's pre-check is exactly that, which is why it is a courtesy and this is the
	// enforcement. FOR NO KEY UPDATE excludes every other writer of the row as FOR UPDATE did, and
	// lets a foreign-key check on the incident through: a resolve closes the incident's ACK codes
	// (FR-041b §5.2), and a phone delivery re-armed meanwhile holds its row while it checks this one.
	var current domain.IncidentStatus
	err = tx.QueryRow(ctx,
		`SELECT status FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, upd.IncidentID).Scan(&current)
	if noRows(err) {
		return domain.IncidentUpdate{}, ErrNotFound
	}
	if err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: lock incident: %w", err)
	}

	// The keep-current intent is resolved HERE, against the locked row, never by the caller. A
	// handler that reads the incident and posts its status back is publishing a value that was true
	// when it looked, and landing it later reverts whatever happened in between.
	next := upd.Status
	if next == "" {
		next = current
	}
	switch {
	case current.Terminal() && fence != nil:
		// A person resolved it while this resolve waited for its row: the recovery's work is done.
		return settled(nil)
	case current.Terminal():
		return domain.IncidentUpdate{}, ErrIncidentTerminal
	case !next.CanFollow(current):
		// Backwards. Sequentially or by race, the timeline would say the operators un-diagnosed
		// something, and the public page would show it.
		return domain.IncidentUpdate{}, fmt.Errorf("%w: %s cannot follow %s", ErrStatusRegression, next, current)
	}
	upd.Status = next

	// (2) ONE instant for everything this transaction writes, taken AFTER the lock. `now()` is the
	// transaction's start time, so a writer that waited on the lock would stamp its timeline entry
	// with a moment before the update it is actually following — the record would claim an order the
	// database did not have. `statement_timestamp()` in its own statement, after the wait, is the
	// first clock reading this writer is entitled to.
	var asOf time.Time
	if err := tx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&asOf); err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: read write instant: %w", err)
	}

	// (3) The writes, all carrying that instant. The status guard stays in the statement as well:
	// belt and braces cost nothing here, and it keeps the SQL true on its own terms.
	evInc, err := scanIncident(tx.QueryRow(ctx,
		`UPDATE incidents
		    SET status = $2,
		        updated_at = $3,
		        resolved_at = CASE WHEN $2 = 'resolved' AND resolved_at IS NULL THEN $3 ELSE resolved_at END
		  WHERE id = $1 AND status <> 'resolved'
		 RETURNING `+incidentColumns,
		upd.IncidentID, upd.Status, asOf))
	if err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: sync incident status: %w", err)
	}

	row := tx.QueryRow(ctx,
		`INSERT INTO incident_updates (incident_id, status, body, author, created_at)
		 VALUES ($1,$2,$3,$4,$5) RETURNING `+incidentUpdateColumns,
		upd.IncidentID, upd.Status, upd.Body, upd.Author, asOf)
	created, err := scanIncidentUpdate(row)
	if err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: add incident update: %w", err)
	}
	// The lifecycle event rides the same transaction as the fact it announces (no dual-write).
	// The event type follows the update's status.
	eventType := domain.EventIncidentUpdated
	if upd.Status == domain.IncidentResolved {
		eventType = domain.EventIncidentResolved
		// A resolve ends the incident's ACK codes (FR-041b §5.2) — a monitor's auto-incident's
		// recovery included, for the DOWN rows sent before it opened (P21) — of the incident's outage
		// or an earlier one by the monitor's sequence, never a later outage's (§8 revision 13).
		if err := closeIncidentAckCodesTx(ctx, tx, evInc, evInc.ResolvedAt); err != nil {
			return domain.IncidentUpdate{}, err
		}
	}
	seq, err := nextIncidentEventSeqTx(ctx, tx, upd.IncidentID)
	if err != nil {
		return domain.IncidentUpdate{}, err
	}
	payload, err := json.Marshal(domain.IncidentEvent{
		Type: eventType, Incident: evInc, Update: &created, Seq: seq,
	})
	if err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: marshal incident event: %w", err)
	}
	// The event is SCHEDULED on the same instant as the rows that caused it. Left on the default it
	// would carry the transaction's start, so a writer that waited would hand the outbox an event
	// due before the update it followed.
	if err := enqueueOutboxAtTx(ctx, tx, domain.TopicIncidentEvent, payload, asOf); err != nil {
		return domain.IncidentUpdate{}, err
	}
	// FR-026 D4: a resolve is NOT its own action — it is a status change whose TARGET names the
	// transition, so the vocabulary does not grow a word per state. A timeline note that changes
	// nothing is `incident.note`, and both ends of a transition are read from the row that was
	// LOCKED rather than from the request body (D5).
	if actor != nil {
		// `next` is the status the row will HOLD: an update that omits one means "keep the current",
		// and a transition to the empty string is not a thing that can be audited. `upd.Status` was
		// normalized to `next` above and reads the same today — this names the value it means, so a
		// future edit that moves that assignment cannot quietly turn every plain note into one.
		action, target := IncidentAuditNote, IncidentNoteTarget(*actor, upd.IncidentID)
		if next != current {
			action = IncidentAuditStatus
			target = IncidentStatusTarget(*actor, upd.IncidentID, current, next)
		}
		if err := insertIncidentAudit(ctx, tx, evInc.ProjectID, *actor, action, target); err != nil {
			return domain.IncidentUpdate{}, err
		}
	}
	// A fenced resolve settles the transition's debt with the resolve that pays it.
	if fence != nil {
		if err := settleOwedTx(ctx, tx, fence.monitorID, fence.seq); err != nil {
			return domain.IncidentUpdate{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.IncidentUpdate{}, fmt.Errorf("store: commit add update: %w", err)
	}
	return created, nil
}

// ListIncidentUpdates lists an incident's timeline in chronological order.
func (s *Store) ListIncidentUpdates(ctx context.Context, incidentID string) ([]domain.IncidentUpdate, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+incidentUpdateColumns+` FROM incident_updates WHERE incident_id = $1 ORDER BY created_at ASC`, incidentID)
	if err != nil {
		return nil, fmt.Errorf("store: list incident updates: %w", err)
	}
	defer rows.Close()
	var out []domain.IncidentUpdate
	for rows.Next() {
		u, err := scanIncidentUpdate(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan incident update: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate incident updates: %w", err)
	}
	return out, nil
}

const postmortemColumns = "id, incident_id, body, author, published_at, created_at, updated_at"

func scanPostmortem(row pgx.Row) (domain.Postmortem, error) {
	var p domain.Postmortem
	if err := row.Scan(&p.ID, &p.IncidentID, &p.Body, &p.Author, &p.PublishedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return domain.Postmortem{}, err
	}
	return p, nil
}

// UpsertPostmortemByPrincipal creates or replaces the postmortem attached to an incident. Like the
// acknowledgement it is PRINCIPAL-ONLY: nothing machine-driven writes a postmortem, and a system door
// here would widen the unaudited surface for a caller that does not exist (D3).
//
// It also gains a TRANSACTION it did not have (D2a). The audit row must be written in the mutating
// transaction, and a writer with no transaction cannot honour that — the requirement had to give it
// one rather than settle for a best-effort audit beside it.
func (s *Store) UpsertPostmortemByPrincipal(ctx context.Context, incidentID, body, author string, actor AuditActor) (domain.Postmortem, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Postmortem{}, fmt.Errorf("store: begin upsert postmortem: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The tenant before the incident: the audit row below needs the organization (lock_order.go).
	if err := keyShareIncidentTenantTx(ctx, tx, incidentID); err != nil {
		return domain.Postmortem{}, err
	}

	// D2a: lock the INCIDENT first, exactly as `addIncidentUpdate` does. The postmortem writer used
	// to own no transaction at all, and the version that gained one still took no lock: it upserted,
	// then read the tenant, so an unknown incident surfaced as a foreign-key error rather than
	// `ErrNotFound`, and the `created` flag was decided by whichever way the unique index happened
	// to serialize rather than by a read the writer holds. One lock answers all three.
	var projectID string
	if err := tx.QueryRow(ctx,
		`SELECT project_id FROM incidents WHERE id = $1 FOR UPDATE`, incidentID).Scan(&projectID); err != nil {
		if noRows(err) {
			return domain.Postmortem{}, ErrNotFound
		}
		return domain.Postmortem{}, fmt.Errorf("store: lock incident for postmortem: %w", err)
	}
	// `created` distinguishes the two target shapes of D5, read from the row rather than guessed:
	// xmax = 0 identifies a fresh INSERT inside an upsert.
	row := tx.QueryRow(ctx,
		`INSERT INTO postmortems (incident_id, body, author) VALUES ($1,$2,$3)
		 ON CONFLICT (incident_id)
		 DO UPDATE SET body = EXCLUDED.body, author = EXCLUDED.author, updated_at = now()
		 RETURNING `+postmortemColumns+", (xmax = 0) AS created",
		incidentID, body, author)
	var p domain.Postmortem
	var created bool
	if err := row.Scan(&p.ID, &p.IncidentID, &p.Body, &p.Author, &p.PublishedAt, &p.CreatedAt, &p.UpdatedAt, &created); err != nil {
		return domain.Postmortem{}, fmt.Errorf("store: upsert postmortem: %w", err)
	}
	if err := insertIncidentAudit(ctx, tx, projectID, actor,
		IncidentAuditPostmortem, IncidentPostmortemTarget(actor, incidentID, created)); err != nil {
		return domain.Postmortem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Postmortem{}, fmt.Errorf("store: commit postmortem: %w", err)
	}
	return p, nil
}

// GetPostmortem returns an incident's postmortem, or ErrNotFound.
func (s *Store) GetPostmortem(ctx context.Context, incidentID string) (domain.Postmortem, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+postmortemColumns+` FROM postmortems WHERE incident_id = $1`, incidentID)
	p, err := scanPostmortem(row)
	if noRows(err) {
		return domain.Postmortem{}, ErrNotFound
	}
	if err != nil {
		return domain.Postmortem{}, fmt.Errorf("store: get postmortem: %w", err)
	}
	return p, nil
}

// nextIncidentEventSeqTx advances the incident's lifecycle sequence and returns it. Every path that
// enqueues an `incident_event` calls it inside the same transaction as the fact, so the number in the
// payload and the number in the row can never disagree.
func nextIncidentEventSeqTx(ctx context.Context, tx pgx.Tx, incidentID string) (int64, error) {
	var seq int64
	if err := tx.QueryRow(ctx,
		`UPDATE incidents SET event_seq = event_seq + 1 WHERE id = $1 RETURNING event_seq`,
		incidentID).Scan(&seq); err != nil {
		return 0, fmt.Errorf("store: advance incident event sequence: %w", err)
	}
	return seq, nil
}
