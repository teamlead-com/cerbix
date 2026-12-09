package store

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2, §5.5 — what a phone does to an incident, and the ACK codes it leaves behind.
//
// An acknowledgement from a phone goes through the PRINCIPAL door with the person as principal: the
// inbound handlers live in internal/api, where TestTheAPINeverCallsASystemDoor forbids the system
// door, and there is none to call (no `…BySystem` is added here). It differs from the API's door in
// three ways and no other: its audit target says which channel it came from (`· via=sms|voice`), it
// writes a phone_actions row in the same transaction, and its result says what happened — acknowledged
// now, already acknowledged and by whom, already resolved — so the reply can say which.
//
// An ACK code is open (`ack_open`) until the incident is acknowledged or resolved, an acknowledgement
// from a phone acts through it, or 24 hours pass.
// Every path that closes one locks the rows in id order — the D32 attachment's order (R15) — and
// keeps the code on the row, so a delivery's `ack` reads `closed` rather than `none`.

// PhoneActionRef is how a phone action reached the store: the channel (domain.PhoneViaSMS or
// domain.PhoneViaVoice) and the delivery it answers ("" when none is known; stored as NULL).
type PhoneActionRef struct {
	Via        string
	DeliveryID string
}

func (r PhoneActionRef) valid() error {
	switch r.Via {
	case domain.PhoneViaSMS, domain.PhoneViaVoice:
		return nil
	}
	return fmt.Errorf("store: a phone action comes via sms or voice, not %q", r.Via)
}

// IncidentAckOutcome is what an acknowledgement by phone found (§5.2): only the first writes.
type IncidentAckOutcome string

const (
	IncidentAckAcknowledged        IncidentAckOutcome = "acknowledged"
	IncidentAckAlreadyAcknowledged IncidentAckOutcome = "already_acknowledged"
	IncidentAckAlreadyResolved     IncidentAckOutcome = "already_resolved"
)

// IncidentAckResult is the answer of the phone's acknowledge door. Incident is the row as it stands
// after the call. AcknowledgedByName names whoever acknowledged it, as every phone surface names a
// person (recipientNameSQL); "" when that person no longer exists or has no name (R42), and on an
// incident nobody acknowledged.
type IncidentAckResult struct {
	Outcome            IncidentAckOutcome
	Incident           domain.Incident
	AcknowledgedByName string
}

// AcknowledgeIncidentByPrincipalViaPhone acknowledges an incident for the person who answered a
// phone alert, with userID as the acknowledger and actor as the audited principal. ErrNotFound only
// for an incident that does not exist — or no longer does, its project or organisation deleted while
// this call waited for it (lockPhoneActionTenantTx); a resolved or already acknowledged incident is
// an outcome, and writes nothing. On the first acknowledgement one transaction writes the incident,
// the audit row `incident.acknowledge` with IncidentAcknowledgeViaTarget, the phone_actions row and
// the closing of the incident's ACK codes and of the code of ref's delivery, the one the person acted
// through (closeIncidentAckCodesLockingTx). The permission check is the caller's (the acknowledge
// endpoint's).
func (s *Store) AcknowledgeIncidentByPrincipalViaPhone(ctx context.Context, incidentID, userID string,
	actor AuditActor, ref PhoneActionRef) (IncidentAckResult, error) {
	if err := ref.valid(); err != nil {
		return IncidentAckResult{}, err
	}
	return s.acknowledgeIncident(ctx, incidentID, userID, actor, &ref)
}

// lockPhoneActionTenantTx takes FOR KEY SHARE on the organisation and then the project of incident
// incidentID, BEFORE the caller locks the incident — the phone's two doors, acknowledgement and snooze
// (FR-041b §14 second pass, P1). false when the incident, its project or its organisation is gone (the
// locks taken up to it are kept); the caller answers ErrNotFound.
//
// Both doors write, after the incident's lock, an audit row whose foreign key takes FOR KEY SHARE on
// the organisation, and a phone_actions row whose foreign keys take it on the project (and on the
// incident the door holds, the person, the delivery). A delete of the project or of the organisation
// holds the row it deletes first and cascades from there into the incident: asked for after the
// incident, either key-share lock was the other half of a wait cycle — 40P01. Taken here first, top
// down as the cascade goes, whichever transaction reaches the top first goes through, and the other
// waits at the top holding nothing the first one needs: the delete for the action to commit, or the
// action for the delete, to find no row once it commits.
//
// The project goes through lockPhoneReferencesTx, the reservation's and the retry claim's own lock of
// it (no channel, and the incident the door locks itself, FOR NO KEY UPDATE). The organisation comes
// first because the audit row needs it and neither of those writes one. The ids are read without a
// lock: an incident never changes project and a project never changes organisation, so the rows
// locked are the incident's for as long as it exists.
//
// The API's acknowledgement does not come here (P14): it writes no phone_actions row, and gains no lock.
func lockPhoneActionTenantTx(ctx context.Context, tx pgx.Tx, incidentID string) (bool, error) {
	var orgID, projectID string
	err := tx.QueryRow(ctx, `SELECT p.org_id::text, p.id::text
		  FROM incidents i JOIN projects p ON p.id = i.project_id WHERE i.id = $1`, incidentID).Scan(&orgID, &projectID)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: find the incident's project: %w", err)
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR KEY SHARE`, orgID).Scan(&one)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock the incident's organisation: %w", err)
	}
	return lockPhoneReferencesTx(ctx, tx, projectID, "", "")
}

// phoneActionStep is a test-only seam: called with the incident's id and the step a phone's
// acknowledgement or snooze reached ("incident_locked": the incident's row lock is granted, nothing
// written yet). nil in production, and never called on the API's own acknowledgement. It is a package
// variable, so a test that sets it must not run in parallel (no t.Parallel()) with any other test that
// acknowledges or snoozes by phone.
var phoneActionStep func(incidentID, step string)

// insertPhoneActionTx records one phone action (§5.5) inside the caller's transaction: action is
// domain.PhoneActionAck (minutes nil) or domain.PhoneActionSnooze (the minutes granted, 1–120). The
// table's CHECKs refuse any other shape; an empty user or delivery is stored as NULL.
func insertPhoneActionTx(ctx context.Context, tx pgx.Tx, projectID, incidentID, userID string, action string,
	minutes *int, ref PhoneActionRef) error {
	if err := ref.valid(); err != nil {
		return err
	}
	switch action {
	case domain.PhoneActionAck, domain.PhoneActionSnooze:
	default:
		return fmt.Errorf("store: unknown phone action %q", action)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO phone_actions (project_id, incident_id, user_id, delivery_id, action, via, minutes)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, $6, $7)`,
		projectID, incidentID, userID, ref.DeliveryID, action, ref.Via, minutes); err != nil {
		return fmt.Errorf("store: record phone action: %w", err)
	}
	return nil
}

// acknowledgedByNameTx names the acknowledger of an incident by `acknowledged_by`. The column is free
// text (the API stores its principal's user id), so a value that is not a uuid names nobody: it is
// checked here rather than cast in SQL, where a failed cast would fail the statement and a text
// comparison would not use the users primary key.
func acknowledgedByNameTx(ctx context.Context, tx pgx.Tx, acknowledgedBy string) (string, error) {
	if !validJobUUID(acknowledgedBy) {
		return "", nil
	}
	var name *string
	err := tx.QueryRow(ctx, `SELECT `+recipientNameSQL("u")+` FROM users u WHERE u.id = $1::uuid`,
		acknowledgedBy).Scan(&name)
	if noRows(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: name the acknowledger: %w", err)
	}
	if name == nil {
		return "", nil
	}
	return *name, nil
}

// unattachedCodeOfOutageSQL is the one rule (§5.2, §8 revision 13) by which the close of a monitor's
// auto-incident `i` takes the monitor's DOWN row `d` that never got an incident_id: the row belongs to
// the incident's own outage or an earlier one — its monitor_seq is not greater than the incident's
// (incidents.monitor_seq, the monitor's state_sequence at the opening — raised when the open incident
// goes on covering a later outage, D32 revision 14 — the number D32 attaches rows by). A monitor that
// recovered and fell again has DOWN rows of the new outage that are not attached yet, and the old
// incident may be acknowledged or resolved after they were written — by hand, or by the leader's
// catch-up — so no bound by time keeps them out; the sequence does. (A phone's acknowledgement also
// closes the one row it acted through, whatever its outage: closeIncidentAckCodesLockingTx.)
//
// An incident opened before the column existed has no number, and keeps revision 12's time bound:
// rows created no later than `instant`, the SQL of the instant that incident's close used. So does a
// row without one (a DOWN is always written with its event's sequence; D32 never attaches one without
// it either). Both closes use this text — closeIncidentAckCodesLockingTx and the third statement of
// ClosePhoneAckCodes — so they cannot drift apart.
func unattachedCodeOfOutageSQL(instant string) string {
	return `(CASE WHEN i.monitor_seq IS NOT NULL AND d.monitor_seq IS NOT NULL
	              THEN d.monitor_seq <= i.monitor_seq
	              ELSE d.created_at <= ` + instant + ` END)`
}

// closeIncidentAckCodesTx closes the open ACK codes an acknowledgement or a resolve of inc ends
// (§5.2): the rows of the incident, whatever their age, and, for a monitor's auto-incident, the
// monitor's DOWN rows that never got an incident_id — sent before the incident opened, or in an
// earlier outage (D32 attaches only the current one's) — of the incident's own outage or an earlier
// one (unattachedCodeOfOutageSQL). `at` is the incident's own stored instant of that close —
// acknowledged_at on the acknowledge path, resolved_at on both resolve paths — which bounds those rows
// only for an incident without a monitor_seq. The code stays on the row. See
// closeIncidentAckCodesLockingTx for the locks.
func closeIncidentAckCodesTx(ctx context.Context, tx pgx.Tx, inc domain.Incident, at *time.Time) error {
	return closeIncidentAckCodesLockingTx(ctx, tx, inc, at, "")
}

// closeIncidentAckCodesLockingTx is closeIncidentAckCodesTx that also locks AND closes the delivery
// row acting ("" for none) in the same id-ordered pass. The phone's acknowledgement passes the
// delivery its phone_actions row names — the one the reply or the keypress acted through — for two
// reasons. Its code closes with the acknowledgement it made (§5.2, owner ruling on the second-pass
// review's M1): a reply to a later outage's DOWN that D32 left unattached acts on the subject's open
// auto-incident (R33), whose own close takes only its outage and earlier ones, so without this the
// replied code stayed open until the leader's catch-up. A call's row has no code and stays as it is.
// And the phone_actions row's foreign key takes FOR KEY SHARE on the delivery: a key-share lock taken
// outside the id order is a wait cycle with any multi-row writer that locks delivery rows in id order
// (the D32 attachment, reencrypt's close of every code) — it would hold the delivery and wait for a
// lower row this statement holds. Locked here, in order, the later key-share lock is one this
// transaction already holds.
//
// The rows are locked in id order first (R15), as the D32 attachment and the leader's passes lock
// theirs, so this statement is no side of a wait cycle among the writers of phone_deliveries — as
// long as the caller locks no other delivery row after it.
//
// Callers — the acknowledgement and both resolve paths — hold the incident's row lock FOR NO KEY
// UPDATE, not FOR UPDATE: a delivery row being re-armed is locked by its reservation, which then points
// it at this incident — a foreign-key check that takes FOR KEY SHARE on the incident. FOR UPDATE would
// make that check wait for this transaction while this statement waits for the row: 40P01. The
// incident's monitor_seq is read here, from the row the caller holds: it is written by the opening and
// raised only by an opener that, holding the monitor's D32 lock, the project and the monitor, takes the
// incident FOR NO KEY UPDATE and judges it again once that lock is granted (raiseMonitorAutoIncidentTx).
// The two row locks conflict, so this statement reads the number as it stands for the caller's whole
// transaction: a raise committed before the caller's lock was granted, or it waits until the caller
// commits — then it goes ahead after an acknowledgement, and after a resolve the opener judges the
// incident resolved and does not raise it.
func closeIncidentAckCodesLockingTx(ctx context.Context, tx pgx.Tx, inc domain.Incident, at *time.Time,
	acting string) error {
	if at == nil {
		return fmt.Errorf("store: close the ACK codes of incident %s: no acknowledge or resolve instant", inc.ID)
	}
	monitorID := ""
	if inc.Source == domain.SourceAuto && inc.MonitorID != "" && inc.ServiceID == "" {
		monitorID = inc.MonitorID
	}
	unattached := `(d.monitor_id = NULLIF($2, '')::uuid AND d.incident_id IS NULL
		                 AND d.alert_kind = '` + domain.PhoneAlertMonitorDown + `'
		                 AND ` + unattachedCodeOfOutageSQL(`$4::timestamptz`) + `)`
	// The acting row is in the locked set whether or not it is open (for its phone_actions row's
	// key-share lock), and closes only when it is: a closed code or a call's row is left as it is.
	if _, err := tx.Exec(ctx, `WITH c AS (
		    SELECT d.id, d.ack_open AS closes
		      FROM phone_deliveries d
		      CROSS JOIN (SELECT monitor_seq FROM incidents WHERE id = $1) i
		     WHERE (d.ack_open AND (d.incident_id = $1 OR `+unattached+`))
		        OR d.id = NULLIF($3, '')::uuid
		     ORDER BY d.id FOR UPDATE OF d)
		UPDATE phone_deliveries d SET ack_open = false
		  FROM c WHERE d.id = c.id AND c.closes`, inc.ID, monitorID, acting, *at); err != nil {
		return fmt.Errorf("store: close the incident's ACK codes: %w", err)
	}
	return nil
}

// closeIncidentAckCodesDeferrableTx is closeIncidentAckCodesTx in a savepoint that gives up on
// SQLSTATE 40001 alone — a delivery row changed after a REPEATABLE READ snapshot — and leaves the
// codes to the leader's catch-up pass (ClosePhoneAckCodes). Every other error is returned. The log
// line names the incident only: never a code, a number or a route key.
func closeIncidentAckCodesDeferrableTx(ctx context.Context, tx pgx.Tx, log *slog.Logger, inc domain.Incident,
	at *time.Time) error {
	sp, err := beginUnder(ctx, tx)
	if err != nil {
		return fmt.Errorf("store: begin ACK code savepoint: %w", err)
	}
	if cerr := closeIncidentAckCodesTx(ctx, sp, inc, at); cerr != nil {
		if !isSerializationFailure(cerr) {
			_ = sp.Rollback(ctx)
			return cerr
		}
		if rerr := sp.Rollback(ctx); rerr != nil {
			return fmt.Errorf("store: roll back ACK code savepoint: %w", rerr)
		}
		if log != nil {
			log.Info("phone ACK codes left to the catch-up pass: a delivery row changed after the snapshot",
				"incident_id", inc.ID)
		}
		return nil
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("store: release ACK code savepoint: %w", err)
	}
	return nil
}

// phoneAckCloseBatch is how many codes one statement of the leader's pass closes.
const phoneAckCloseBatch = 1000

// ClosePhoneAckCodes is the leader's pass of R16: it closes every ACK code older than olderThan (a
// non-positive value is domain.PhoneAckCodeTTL), in batches of phoneAckCloseBatch, each its own
// statement. It never waits for a row (FOR UPDATE SKIP LOCKED, in id order): a row another
// transaction holds is left to the next pass, so the pass is no side of a wait cycle (FR-041a review
// P1-3). The lookups apply the same age limit, so a code past it is never offered meanwhile.
//
// It is also the catch-up for the closes an acknowledgement or a resolve did not make: the service
// resolve gives up on a code close that raced a delivery-row write under its REPEATABLE READ snapshot
// (closeIncidentAckCodesDeferrableTx), and a reservation that started before a close and committed
// after it is not among the rows that close saw. Under the same rule as the close (§5.2, §8 revision
// 13): every open code of an incident that is resolved or acknowledged, whatever its age; and a
// monitor's open DOWN code without an incident when the monitor has an auto-incident acknowledged or
// resolved whose outage the row belongs to (unattachedCodeOfOutageSQL, the close's own text) — for an
// incident without a monitor_seq, the instant its close used: COALESCE(resolved_at, acknowledged_at).
// Incidents are only read, never locked: the pass never waits on one. Returns the number closed by
// all three.
func (s *Store) ClosePhoneAckCodes(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		olderThan = domain.PhoneAckCodeTTL
	}
	total := 0
	for _, q := range []struct {
		name, sql string
		args      []any
	}{
		{"close phone ACK codes", `WITH c AS (
			    SELECT id FROM phone_deliveries
			     WHERE ack_open AND created_at < now() - make_interval(secs => $2)
			     ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED)
			UPDATE phone_deliveries d SET ack_open = false
			  FROM c WHERE d.id = c.id`, []any{phoneAckCloseBatch, olderThan.Seconds()}},
		{"close settled incidents' ACK codes", `WITH c AS (
			    SELECT d.id FROM phone_deliveries d
			      JOIN incidents i ON i.id = d.incident_id
			     WHERE d.ack_open AND (i.status = 'resolved' OR i.acknowledged_at IS NOT NULL)
			     ORDER BY d.id LIMIT $1 FOR UPDATE OF d SKIP LOCKED)
			UPDATE phone_deliveries d SET ack_open = false
			  FROM c WHERE d.id = c.id`, []any{phoneAckCloseBatch}},
		{"close settled monitors' unattached ACK codes", `WITH c AS (
			    SELECT d.id FROM phone_deliveries d
			     WHERE d.ack_open AND d.incident_id IS NULL
			       AND d.alert_kind = '` + domain.PhoneAlertMonitorDown + `'
			       AND EXISTS (SELECT 1 FROM incidents i
			                    WHERE i.monitor_id = d.monitor_id AND i.service_id IS NULL AND i.source = 'auto'
			                      AND (i.status = 'resolved' OR i.acknowledged_at IS NOT NULL)
			                      AND ` + unattachedCodeOfOutageSQL(`COALESCE(i.resolved_at, i.acknowledged_at)`) + `)
			     ORDER BY d.id LIMIT $1 FOR UPDATE OF d SKIP LOCKED)
			UPDATE phone_deliveries d SET ack_open = false
			  FROM c WHERE d.id = c.id`, []any{phoneAckCloseBatch}},
	} {
		for {
			tag, err := s.pool.Exec(ctx, q.sql, q.args...)
			if err != nil {
				return total, fmt.Errorf("store: %s: %w", q.name, err)
			}
			n := int(tag.RowsAffected())
			total += n
			if n < phoneAckCloseBatch {
				break
			}
		}
	}
	return total, nil
}

// closeAllPhoneAckCodes closes every open ACK code (D35): `cerbix reencrypt` recomputes the numbers'
// hashes, and a code issued under a hash of the old key could no longer be matched once that key is
// removed. The rows are locked in id order (R15). Returns the number closed.
func (s *Store) closeAllPhoneAckCodes(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `WITH c AS (
		    SELECT id FROM phone_deliveries WHERE ack_open ORDER BY id FOR UPDATE)
		UPDATE phone_deliveries d SET ack_open = false
		  FROM c WHERE d.id = c.id`)
	if err != nil {
		return 0, fmt.Errorf("store: close every phone ACK code: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
