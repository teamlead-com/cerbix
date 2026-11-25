package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §14, second pass, P1 (revision 14; the §11 row "Code review, second pass"): acknowledging
// or snoozing from a phone against a delete of the incident's project or organisation, in both
// orders, on PostgreSQL — no deadlock. The phone's doors write an audit row (a foreign key to the
// organisation) and a phone_actions row (foreign keys to the project, the incident, the person and
// the delivery); each check takes FOR KEY SHARE on the row it names. A delete takes the organisation
// or the project first and cascades into the incident; a door that held the incident and then asked
// for the project or the organisation was the other half of a cycle: 40P01. The doors now take the
// organisation and the project FOR KEY SHARE before the incident, a cascade's order from the top
// (lockPhoneActionTenantTx), so whichever side takes the top first goes through, and the other
// waits: the delete for the action to commit, or the action for the delete — and then finds its
// incident gone (ErrNotFound). DB-gated; real transactions on separate pool connections.

// phoneActionRig is one incident a person can act on by phone, and the action.
type phoneActionRig struct {
	st                     *Store
	ctx                    context.Context
	org, project, incident string
	act                    func() error // nil when the action wrote: acknowledged, or snoozed
}

func newPhoneActionRig(t *testing.T, action string) phoneActionRig {
	t.Helper()
	switch action {
	case "acknowledge":
		w := newAckWorld(t)
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "acknowledge",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		delivery := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
		return phoneActionRig{st: w.st, ctx: w.ctx, org: w.org, project: w.project, incident: inc.ID,
			act: func() error {
				res, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.user, w.actor,
					PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: delivery})
				if err == nil && res.Outcome != IncidentAckAcknowledged {
					return fmt.Errorf("outcome %s; want %s", res.Outcome, IncidentAckAcknowledged)
				}
				return err
			}}
	case "snooze":
		r := newMonitorSnoozeRig(t, snzLadder)
		p := snzNewPerson(t, r, "ada@example.com")
		var org string
		if err := r.st.pool.QueryRow(r.ctx, `SELECT org_id::text FROM projects WHERE id = $1`, r.projectID).
			Scan(&org); err != nil {
			t.Fatal(err)
		}
		return phoneActionRig{st: r.st, ctx: r.ctx, org: org, project: r.projectID, incident: r.incID,
			act: func() error {
				res, err := r.st.SnoozeIncidentByPrincipal(r.ctx, r.incID, 30, p.actor, p.sms())
				if err == nil && res.Outcome != IncidentSnoozed {
					return fmt.Errorf("outcome %s; want %s", res.Outcome, IncidentSnoozed)
				}
				return err
			}}
	}
	t.Fatalf("unknown phone action %q", action)
	return phoneActionRig{}
}

// wantGone asserts that the delete cascaded through the incident and everything the action wrote.
func (r phoneActionRig) wantGone(t *testing.T) {
	t.Helper()
	left := countSQL(t, r.st, r.ctx, `SELECT (SELECT count(*) FROM incidents WHERE id = $1)
		     + (SELECT count(*) FROM phone_actions WHERE incident_id = $1)
		     + (SELECT count(*) FROM projects WHERE id = $2)`, r.incident, r.project)
	if left != 0 {
		t.Fatalf("%d of the incident, its phone actions and its project remain; want the cascade to take all", left)
	}
}

// waitWaitsOnTx blocks until a backend waits for holder's transaction; an action that ends first
// fails the test with its answer.
func waitWaitsOnTx(t *testing.T, st *Store, ctx context.Context, holder pgx.Tx, done <-chan error) {
	t.Helper()
	var xid string
	if err := holder.QueryRow(ctx, `SELECT xid(pg_current_xact_id())::text`).Scan(&xid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("the phone action ended without waiting for the delete: %v", err)
		default:
		}
		var got int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
			 WHERE locktype = 'transactionid' AND NOT granted AND transactionid::text = $1`, xid).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the phone action does not wait for the delete")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPhoneActionAgainstADeleteOfItsProject(t *testing.T) {
	for _, action := range []string{"acknowledge", "snooze"} {
		for _, what := range []string{"project", "organization"} {
			t.Run(action+"/"+what+"/phone action first", func(t *testing.T) {
				r := newPhoneActionRig(t, action)
				// DeleteProject locks the project's row before it deletes it (deleteProjectLockSQL).
				stmts := []string{`DELETE FROM projects WHERE`, deleteProjectLockSQL}
				del := func() error { return r.st.deleteProjectOnce(r.ctx, r.org, r.project) }
				if what == "organization" {
					stmts = []string{`DELETE FROM organizations WHERE`}
					del = func() error { return r.st.deleteOrganizationOnce(r.ctx, r.org) }
				}
				deleted := make(chan error, 1)
				phoneActionStep = func(incidentID, step string) {
					if incidentID != r.incident || step != "incident_locked" {
						return
					}
					go func() { deleted <- del() }()
					// The delete has started and waits for a lock this action holds.
					waitLockWaitOf(t, r.st, r.ctx, stmts...)
				}
				t.Cleanup(func() { phoneActionStep = nil })
				actErr := r.act()
				phoneActionStep = nil
				delErr := <-deleted
				if actErr != nil || delErr != nil {
					t.Fatalf("the phone's %s: %v; the delete of the %s: %v; want both to go through",
						action, actErr, what, delErr)
				}
				r.wantGone(t)
			})

			t.Run(action+"/"+what+"/delete first", func(t *testing.T) {
				r := newPhoneActionRig(t, action)
				// The delete's first lock is the row it deletes, the top of its cascade: DELETE takes
				// it before it cascades anywhere. Taken here as its own statement, so the action can
				// be started between the lock and the cascade — the interleaving that deadlocked.
				lock := `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`
				stmt := `DELETE FROM projects WHERE id = $1 AND org_id = $2`
				args := []any{r.project, r.org}
				if what == "organization" {
					lock = `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`
					stmt = `DELETE FROM organizations WHERE id = $1`
					args = []any{r.org}
				}
				tx, err := r.st.pool.Begin(r.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(r.ctx) //nolint:errcheck // committed below
				if _, err := tx.Exec(r.ctx, lock, args[0]); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- r.act() }()
				waitWaitsOnTx(t, r.st, r.ctx, tx, done)
				_, delErr := tx.Exec(r.ctx, stmt, args...)
				if delErr == nil {
					delErr = tx.Commit(r.ctx)
				}
				actErr := <-done
				if delErr != nil || !errors.Is(actErr, ErrNotFound) {
					t.Fatalf("the delete of the %s: %v; the phone's %s: %v; want the delete through and "+
						"the action to find its incident gone (ErrNotFound)", what, delErr, action, actErr)
				}
				r.wantGone(t)
			})
		}
	}
}
