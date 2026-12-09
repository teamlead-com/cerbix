package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// actingUserForeignKeys are the foreign keys through which a write names the PERSON WHO ACTS — the
// request's own principal — rather than a person the request is about: the audit row's actor, the
// person who acknowledged or snoozed by phone, the person who granted or revoked a gate override.
// TestActingUserForeignKeysExist checks every name against the schema.
var actingUserForeignKeys = map[string]bool{
	"audit_logs_actor_user_id_fkey":                  true,
	"phone_actions_user_id_fkey":                     true,
	"service_gate_overrides_actor_user_id_fkey":      true,
	"service_gate_overrides_revoked_by_user_id_fkey": true,
}

// ActingUserGone reports whether err is a write refused because the person acting was deleted while
// it ran (iter-0232 round 6, item 10): the request was authenticated, DeleteUser then held the user's
// row, and the write's foreign key on its actor met the row gone at its commit (23503). Nothing of the
// write is kept — the foreign key aborted its transaction — and the person no longer exists: their
// next request is not authenticated either. It is recognised by the code and the constraint, never
// by the message.
func ActingUserGone(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" && actingUserForeignKeys[pgErr.ConstraintName]
}

// keyShareMonitorRowTx takes one monitor FOR KEY SHARE — a single row by its primary key — for a
// write that names it only through a foreign key (iter-0232 round 6, item 10). ErrNotFound for a
// monitor that does not exist, was deleted before the lock was granted, or whose id is not a uuid
// (decided before the query: its 22P02 would abort the transaction).
func keyShareMonitorRowTx(ctx context.Context, tx pgx.Tx, monitorID string) error {
	if !pgUUIDText(monitorID) {
		return ErrNotFound
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR KEY SHARE`, monitorID).Scan(&one)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: key-share the monitor: %w", err)
	}
	return nil
}

// keyShareServiceInProjectTx takes one service of the project FOR KEY SHARE — a single row by its
// primary key — for a write that names it only through a foreign key (iter-0232 round 6, item 10).
// ErrNotFound for a service that does not exist, is not of the project, was deleted before the lock
// was granted, or whose id is not a uuid — what serviceExistsOn answers for each.
func keyShareServiceInProjectTx(ctx context.Context, tx pgx.Tx, projectID, serviceID string) error {
	if !pgUUIDText(serviceID) || !pgUUIDText(projectID) {
		return ErrNotFound
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM services WHERE id = $1 AND project_id = $2 FOR KEY SHARE`,
		serviceID, projectID).Scan(&one)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: key-share the service: %w", err)
	}
	return nil
}

// EscalationPolicyNotInProjectError is a monitor's create or edit naming an escalation policy that
// is gone: the handler checked it with a read of its own, and a deletion of the policy committed
// before the write's foreign key met it (iter-0232 round 6, item 10). PolicyID is the one requested.
type EscalationPolicyNotInProjectError struct{ PolicyID string }

func (e EscalationPolicyNotInProjectError) Error() string {
	return "store: escalation policy " + e.PolicyID + " is not in this project"
}

// escalationPolicyGone is EscalationPolicyNotInProjectError for err when err is the monitor's
// escalation policy foreign key refusing a write (23503), nil for any other err.
//
// A mapping, not a lock: DeleteEscalationPolicy deletes the policy and then, through the foreign
// key's SET NULL, writes the monitors that name it. A write that names the policy for a monitor that
// did not name it already holds no row that deletion waits for, and one that already named it is
// not checked again — so the only race is the refusal itself, never a cycle.
func escalationPolicyGone(err error, policyID string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "monitors_escalation_policy_id_fkey" {
		return EscalationPolicyNotInProjectError{PolicyID: policyID}
	}
	return nil
}

// ErrDeclaredMonitorNotInProject is a service declaration naming a monitor that is not one of the
// project's: deleted, of another project, or never there (iter-0232 round 6, item 10).
var ErrDeclaredMonitorNotInProject = errors.New("store: a declared monitor is not in this project")
