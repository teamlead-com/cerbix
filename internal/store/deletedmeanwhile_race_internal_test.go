package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// iter-0232 round 6, item 10: a door that names a row through a foreign key, racing the deletion of
// that row. Each case forces one interleaving with a HOLDER on a row the deletion reaches only after
// it holds the row the writer names (forceDeletionRace, lock_order_internal_test.go): the deletion
// queues behind the holder; the writer queues behind the deletion — at its own lock of the row, or
// at its foreign key; the holder lets go and the deletion commits. Before, a door that had seen the
// row with an unlocked read (its own, or its handler's) met it gone at its foreign key: 23503, which
// the API answered 500. Each case names the answer the door gives now — the refusal its route
// already gives a row that does not exist — and every case checks that no side answered 40P01 and
// no retrying door ran twice.

// raceAgainst runs one forced interleaving, fails on any 40P01, retry or failed deletion, and answers
// the writer's error.
func raceAgainst(t *testing.T, st *Store, ctx context.Context, hold lockOrderHold, deletion, writer func(ctx context.Context) error) (writerErr error) {
	t.Helper()
	attempts := countAttempts(t, st)
	writerErr, deletionErr := forceDeletionRace(t, st, ctx, hold, deletion, writer)
	assertNoDeadlockRetry(t, attempts)
	if isDeadlock(writerErr) || isDeadlock(deletionErr) {
		t.Fatalf("40P01: writer %v; deletion %v", writerErr, deletionErr)
	}
	if deletionErr != nil {
		t.Fatalf("the deletion: %v", deletionErr)
	}
	return writerErr
}

// leavingUser is a person with a membership in an organization of their own — the row DeleteUser's
// cascade reaches while it holds the person's row, and the holder locks.
func leavingUser(t *testing.T, st *Store, ctx context.Context, email string) (userID string, hold lockOrderHold) {
	t.Helper()
	userID = phoneUser(t, st, ctx, email)
	org, err := st.CreateOrganization(ctx, "elsewhere-"+userID[:8], "Elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.CreateMembership(ctx, domain.Membership{UserID: userID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	return userID, holdRow("memberships", m.ID)
}

func withCipher(t *testing.T, st *Store) {
	t.Helper()
	c, err := secret.New(randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
}

func isFKViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == constraint
}

// The five doors the review named, each against DeleteUser, and the doors the sweep found that name
// a person: their session, and the actor of an audited or phone write.
func TestDoorsRacingAPersonsDeletionAnswerTheirRefusal(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, st *Store, ctx context.Context) (hold lockOrderHold, user string, writer func(ctx context.Context) error)
		check func(t *testing.T, err error)
	}{
		// SetUserPhone locks the person FOR NO KEY UPDATE before anything else: it waits for the
		// deletion and finds no one. Not reproduced — the answer was already ErrNotFound.
		{"SetUserPhone", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			withCipher(t, st)
			u, hold := leavingUser(t, st, ctx, "set-phone@example.com")
			return hold, u, func(ctx context.Context) error {
				_, _, err := st.SetUserPhone(ctx, u, "+15550100777", fixtureActor)
				return err
			}
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("SetUserPhone: %v, want ErrNotFound", err)
			}
		}},
		// SendUserPhoneCode locks the person's phone row FOR NO KEY UPDATE and writes nothing that
		// names the person: it waits for the deletion's cascade into that row and finds no number. Not
		// reproduced. The holder locks the phone row itself, the deletion's first wait there.
		{"SendUserPhoneCode", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			withCipher(t, st)
			u, _ := leavingUser(t, st, ctx, "send-code@example.com")
			mustSetPhone(t, st, ctx, u, "+15550100778")
			return lockOrderHold{`SELECT 1 FROM user_phones WHERE user_id = $1 FOR UPDATE`, u}, u, func(ctx context.Context) error {
				_, _, err := st.SendUserPhoneCode(ctx, u)
				return err
			}
		}, func(t *testing.T, err error) {
			if !errors.Is(err, domain.ErrPhoneNoNumber) {
				t.Fatalf("SendUserPhoneCode: %v, want ErrPhoneNoNumber", err)
			}
		}},
		// EnableTOTP locks the person FOR UPDATE first and finds no one: ErrNotFound, which the store
		// answered already. Its route answered it 500 (internal/api, TestRequestsRacingAPersonsDeletionAreNever500).
		{"EnableTOTP", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			withCipher(t, st)
			u, hold := leavingUser(t, st, ctx, "totp@example.com")
			if err := st.SetTOTPSecret(ctx, u, "JBSWY3DPEHPK3PXP"); err != nil {
				t.Fatal(err)
			}
			return hold, u, func(ctx context.Context) error {
				return st.EnableTOTP(ctx, u, "JBSWY3DPEHPK3PXP", []string{"hash-1"})
			}
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("EnableTOTP: %v, want ErrNotFound", err)
			}
		}},
		// CreateProjectMembership: the user's foreign key, already mapped to ErrUnknownUser. Not reproduced.
		{"CreateProjectMembership", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			lt := newLockOrderTenant(t, st, ctx, "")
			u, hold := leavingUser(t, st, ctx, "project-member@example.com")
			return hold, u, func(ctx context.Context) error {
				_, err := st.CreateProjectMembership(ctx, lt.project, u, domain.RoleViewer, fixtureActor)
				return err
			}
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrUnknownUser) {
				t.Fatalf("CreateProjectMembership: %v, want ErrUnknownUser", err)
			}
		}},
		// CreateMembership: the user's foreign key refuses it (23503). Reproduced in the store; its
		// route answers every store refusal with one 400, so the race was never a 500.
		{"CreateMembership", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			lt := newLockOrderTenant(t, st, ctx, "")
			u, hold := leavingUser(t, st, ctx, "member@example.com")
			return hold, u, func(ctx context.Context) error {
				_, err := st.CreateMembership(ctx, domain.Membership{UserID: u, OrgID: lt.org, Role: domain.RoleOrgAdmin}, fixtureActor)
				return err
			}
		}, func(t *testing.T, err error) {
			if !isFKViolation(err, "memberships_user_id_fkey") {
				t.Fatalf("CreateMembership: %v, want the user's foreign key", err)
			}
		}},
		// The sweep: a sign-in's session names the person (sessions_user_id_fkey).
		{"CreateSession", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			u, hold := leavingUser(t, st, ctx, "signing-in@example.com")
			return hold, u, func(ctx context.Context) error {
				_, err := st.CreateSession(ctx, u, "a-token-of-a-leaving-person", time.Now().Add(time.Hour))
				return err
			}
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("CreateSession: %v, want ErrNotFound", err)
			}
		}},
		// The sweep: an audited write names its actor (audit_logs_actor_user_id_fkey).
		{"UpdateMonitorByPrincipal/actor", func(t *testing.T, st *Store, ctx context.Context) (lockOrderHold, string, func(context.Context) error) {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			u, hold := leavingUser(t, st, ctx, "actor@example.com")
			m.Name = "renamed"
			return hold, u, func(ctx context.Context) error {
				_, err := st.UpdateMonitorByPrincipal(ctx, m, AuditActor{ActorUserID: u, Label: "actor@example.com"}, false, nil)
				return err
			}
		}, func(t *testing.T, err error) {
			if !ActingUserGone(err) {
				t.Fatalf("UpdateMonitorByPrincipal by a person deleted meanwhile: %v, want ActingUserGone", err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			hold, user, writer := c.setup(t, st, ctx)
			werr := raceAgainst(t, st, ctx, hold, func(ctx context.Context) error { return st.DeleteUser(ctx, user, fixtureActor) }, writer)
			c.check(t, werr)
		})
	}
}

// The sweep: an acknowledgement by phone names its person (phone_actions_user_id_fkey) and its actor
// (audit_logs_actor_user_id_fkey). Its route now answers the reply of a person whose permission is
// gone (internal/api, TestAPhoneActionOfAPersonDeletedMeanwhileIsPermissionGone).
func TestAPhoneAcknowledgementRacingThePersonsDeletionIsActingUserGone(t *testing.T) {
	ctx := raceCtx(t)
	st, hold, user, act := newPhoneActRig(t, ctx)
	werr := raceAgainst(t, st, ctx, hold, func(ctx context.Context) error { return st.DeleteUser(ctx, user, fixtureActor) }, act)
	if !ActingUserGone(werr) {
		t.Fatalf("acknowledgement by phone of a person deleted meanwhile: %v, want ActingUserGone", werr)
	}
}

// newPhoneActRig is an open incident a person can acknowledge by phone (the acknowledgement world's
// store), the person with a membership of their own for the holder, and the act.
func newPhoneActRig(t *testing.T, ctx context.Context) (*Store, lockOrderHold, string, func(ctx context.Context) error) {
	t.Helper()
	w := newAckWorld(t)
	inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "acknowledge",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
	delivery := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
	org, err := w.st.CreateOrganization(ctx, "elsewhere-ack", "Elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	m, err := w.st.CreateMembership(ctx, domain.Membership{UserID: w.user, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	return w.st, holdRow("memberships", m.ID), w.user, func(ctx context.Context) error {
		_, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(ctx, inc.ID, w.user, w.actor,
			PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: delivery})
		return err
	}
}

// The doors the sweep found that name a monitor, a service or an escalation policy, each against
// that row's deletion.
func TestDoorsRacingTheirReferencesDeletionAnswerTheirRefusal(t *testing.T) {
	type rig struct {
		hold     lockOrderHold
		deletion func(ctx context.Context) error
		writer   func(ctx context.Context) error
		// policy, when set: the writer's run before the deletion's policy lock comes first (see policyRig).
		policy string
	}
	// monitorRig: the organization's page shows the monitor, so its deletion locks that page — held.
	monitorRig := func(t *testing.T, st *Store, ctx context.Context, f projFixture, writer func(ctx context.Context) error) rig {
		actor := bindingRaceActor(t, st, ctx, f.orgID)
		if _, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageOrg, Name: "Shown", MonitorID: f.monitorID}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		return rig{holdRow("status_pages", f.pageOrg),
			func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, f.monitorID, actor) }, writer, ""}
	}
	// serviceRig: the project's page keeps a dormant binding to the service — held.
	serviceRig := func(t *testing.T, st *Store, ctx context.Context, f projFixture, writer func(ctx context.Context) error) rig {
		dormantServiceComponent(t, st, ctx, f.orgID, f.pageProj, f.serviceID)
		return rig{holdRow("status_pages", f.pageProj),
			func(ctx context.Context) error { return st.DeleteService(ctx, f.projectID, f.serviceID, fixtureActor) }, writer, ""}
	}
	// policyRig: another monitor names the policy, so its deletion's SET NULL writes that monitor. The
	// deletion takes that monitor before the policy and the policy only then (iter-0232 round 8, step 3);
	// once it holds the policy it waits for nothing of its own. So the hold is inside its cascade: a test
	// trigger on that monitor's SET NULL waits for an advisory lock the holder takes. The deletion then
	// holds the policy FOR UPDATE, and the writer's foreign key queues behind it. Before round 8 the
	// hold was the monitor itself, which the deletion asked for after the policy.
	policyRig := func(t *testing.T, st *Store, ctx context.Context, f projFixture, policy string, writer func(ctx context.Context) error) rig {
		other := newLockOrderMonitor(t, st, ctx, f.projectID, "other")
		exec(t, st, ctx, `UPDATE monitors SET escalation_policy_id = $2 WHERE id = $1`, other.ID, policy)
		key := testObjectName(t, "policy_cascade")
		plantTrigger(t, st, ctx, "policy_cascade", "BEFORE UPDATE", "monitors",
			"OLD.id = "+sqlLiteral(other.ID)+"::uuid AND OLD.escalation_policy_id IS NOT NULL AND NEW.escalation_policy_id IS NULL",
			"PERFORM pg_advisory_xact_lock(hashtext("+sqlLiteral(key)+"))")
		return rig{lockOrderHold{`SELECT 1 FROM (SELECT pg_advisory_xact_lock(hashtext($1))) held`, key},
			func(ctx context.Context) error { return st.DeleteEscalationPolicy(ctx, policy) }, writer, ""}
	}
	// policyFirstRig: the other interleaving the order makes possible — the deletion has taken the rows
	// that name the policy and waits for the policy itself (held FOR NO KEY UPDATE), and the writer,
	// whose foreign key only key-shares the policy, does not wait and commits. The deletion then finds
	// the writer's monitor naming the policy and sets it NULL: the writer answers nil, and no monitor
	// names the deleted policy.
	policyFirstRig := func(r rig, policy string) rig {
		r.hold = lockOrderHold{`SELECT 1 FROM escalation_policies WHERE id = $1 FOR NO KEY UPDATE`, policy}
		r.policy = policy
		return r
	}
	policyGone := func(t *testing.T, err error, policy string) {
		t.Helper()
		var gone EscalationPolicyNotInProjectError
		if !errors.As(err, &gone) || gone.PolicyID != policy {
			t.Fatalf("a monitor write naming a policy deleted meanwhile: %v, want EscalationPolicyNotInProjectError(%s)", err, policy)
		}
	}
	cases := []struct {
		name string
		run  func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(t *testing.T, err error))
	}{
		{"UpsertMonitorSLATarget", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			return monitorRig(t, st, ctx, f, func(ctx context.Context) error {
					_, err := st.UpsertMonitorSLATarget(ctx, f.monitorID, "30d", 99.9, false, nil)
					return err
				}), func(t *testing.T, err error) {
					if !errors.Is(err, ErrNotFound) {
						t.Fatalf("UpsertMonitorSLATarget: %v, want ErrNotFound", err)
					}
				}
		}},
		{"CreateIncidentByPrincipal/monitor", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "opener@example.com"), Label: "opener@example.com"}
			return monitorRig(t, st, ctx, f, func(ctx context.Context) error {
					_, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{ProjectID: f.projectID, MonitorID: f.monitorID,
						Title: "checkout is slow", Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor,
						Source: domain.SourceManual}, domain.ImpactBasisManual, "opened", "opener", actor)
					return err
				}), func(t *testing.T, err error) {
					if !errors.Is(err, ErrIncidentMonitorNotInProject) {
						t.Fatalf("CreateIncidentByPrincipal: %v, want ErrIncidentMonitorNotInProject", err)
					}
				}
		}},
		{"UpsertServiceSLATarget", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			return serviceRig(t, st, ctx, f, func(ctx context.Context) error {
					return st.UpsertServiceSLATarget(ctx, f.projectID, f.serviceID, "30d", 99.9)
				}), func(t *testing.T, err error) {
					if !errors.Is(err, ErrNotFound) {
						t.Fatalf("UpsertServiceSLATarget: %v, want ErrNotFound", err)
					}
				}
		}},
		{"RecordChangePhase", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			var cf changeFixture
			cf.projectID, cf.serviceID = f.projectID, f.serviceID
			in := changeInput(cf, "run-1", domain.ChangePhaseStarted, time.Now().Add(-time.Minute))
			return serviceRig(t, st, ctx, f, func(ctx context.Context) error {
					_, _, err := st.RecordChangePhase(ctx, in)
					return err
				}), func(t *testing.T, err error) {
					if !errors.Is(err, ErrNotFound) {
						t.Fatalf("RecordChangePhase: %v, want ErrNotFound", err)
					}
				}
		}},
		{"CreateMonitorWithLinksByPrincipal/escalation policy", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			p := newLockOrderPolicy(t, st, ctx, f.projectID, "duty")
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "creator@example.com"), Label: "creator@example.com"}
			return policyRig(t, st, ctx, f, p.ID, func(ctx context.Context) error {
					_, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: f.projectID,
						Name: "api", Type: domain.MonitorHTTP, Target: "https://api.example.com/", IntervalSeconds: 60,
						Region: domain.DefaultRegion, Enabled: true, EscalationPolicyID: p.ID}, MonitorLinks{}, actor)
					return err
				}), func(t *testing.T, err error) {
					policyGone(t, err, p.ID)
				}
		}},
		{"CreateMonitorWithLinksByPrincipal/escalation policy, before the policy's lock", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			p := newLockOrderPolicy(t, st, ctx, f.projectID, "duty")
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "creator@example.com"), Label: "creator@example.com"}
			return policyFirstRig(policyRig(t, st, ctx, f, p.ID, func(ctx context.Context) error {
					_, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: f.projectID,
						Name: "api", Type: domain.MonitorHTTP, Target: "https://api.example.com/", IntervalSeconds: 60,
						Region: domain.DefaultRegion, Enabled: true, EscalationPolicyID: p.ID}, MonitorLinks{}, actor)
					return err
				}), p.ID), func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("a create naming a policy whose deletion has not locked it yet: %v, want nil", err)
					}
				}
		}},
		{"UpdateMonitorByPrincipal/escalation policy, before the policy's lock", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			p := newLockOrderPolicy(t, st, ctx, f.projectID, "duty")
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "editor@example.com"), Label: "editor@example.com"}
			m, err := st.GetMonitor(ctx, f.monitorID)
			if err != nil {
				t.Fatal(err)
			}
			m.EscalationPolicyID = p.ID
			return policyFirstRig(policyRig(t, st, ctx, f, p.ID, func(ctx context.Context) error {
					_, err := st.UpdateMonitorByPrincipal(ctx, m, actor, false, nil)
					return err
				}), p.ID), func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("an edit naming a policy whose deletion has not locked it yet: %v, want nil", err)
					}
				}
		}},
		{"UpdateMonitorByPrincipal/escalation policy", func(t *testing.T, st *Store, ctx context.Context, f projFixture) (rig, func(*testing.T, error)) {
			p := newLockOrderPolicy(t, st, ctx, f.projectID, "duty")
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "editor@example.com"), Label: "editor@example.com"}
			m, err := st.GetMonitor(ctx, f.monitorID)
			if err != nil {
				t.Fatal(err)
			}
			m.EscalationPolicyID = p.ID
			return policyRig(t, st, ctx, f, p.ID, func(ctx context.Context) error {
					_, err := st.UpdateMonitorByPrincipal(ctx, m, actor, false, nil)
					return err
				}), func(t *testing.T, err error) {
					policyGone(t, err, p.ID)
				}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			f := seedProjection(t, st, ctx)
			r, check := c.run(t, st, ctx, f)
			if r.policy != "" {
				check(t, writerBeforeThePolicysLock(t, st, ctx, r.hold, r.policy, r.deletion, r.writer))
				return
			}
			werr := raceAgainst(t, st, ctx, r.hold, r.deletion, r.writer)
			check(t, werr)
		})
	}
}

// writerBeforeThePolicysLock runs policyFirstRig's interleaving: the holder takes hold (the policy FOR
// NO KEY UPDATE); the deletion queues behind it; the writer runs to its end without waiting; the
// holder lets go and the deletion commits. It returns the writer's answer, and fails when the writer
// waited, the deletion failed, a retrying door ran twice, or a monitor still names the policy.
func writerBeforeThePolicysLock(t *testing.T, st *Store, ctx context.Context, hold lockOrderHold, policy string,
	deletion, writer func(ctx context.Context) error) error {
	t.Helper()
	attempts := countAttempts(t, st)
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var pid, one int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRow(ctx, hold.sql, hold.arg).Scan(&one); err != nil {
		t.Fatalf("the holder's row (%s): %v", hold.sql, err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- deletion(ctx) }()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, deleted); err != nil || !ok {
		t.Fatalf("the deletion never queued at the policy (%v): the interleaving was not forced", err)
	}
	wrote := make(chan error, 1)
	go func() { wrote <- writer(ctx) }()
	var werr error
	select {
	case werr = <-wrote:
	case <-time.After(30 * time.Second):
		_ = holder.Rollback(ctx)
		t.Fatalf("the writer waited (for the deletion, or the holder) though the deletion holds no lock it needs; it answered %v", <-wrote)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	derr := <-deleted
	assertNoDeadlockRetry(t, attempts)
	if isDeadlock(werr) || isDeadlock(derr) {
		t.Fatalf("40P01: writer %v; deletion %v", werr, derr)
	}
	if derr != nil {
		t.Fatalf("the deletion: %v", derr)
	}
	if n := countRows(t, st, ctx, `SELECT count(*) FROM monitors WHERE escalation_policy_id = $1`, policy); n != 0 {
		t.Fatalf("%d monitors still name the deleted policy", n)
	}
	return werr
}

// The sweep: a service declaration naming a monitor that is not one of the project's — deleted before
// the declaration, deleted while it waited for the project's membership lock (which a monitor's
// deletion takes too), or never there. The declaration locks the monitors it names FOR KEY SHARE and
// skipped a missing one silently; the member references' deferred foreign key then refused the
// commit (23503) — answered 500, with no race needed.
func TestADeclarationNamingAMonitorNotInTheProjectIsRefused(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	other := newLockOrderMonitor(t, st, ctx, f.otherProj, "elsewhere")
	gone := newLockOrderMonitor(t, st, ctx, f.projectID, "gone")
	if err := st.DeleteMonitorByPrincipal(ctx, gone.ID, bindingRaceActor(t, st, ctx, f.orgID)); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"deleted": gone.ID, "of another project": other.ID,
		"never there": "6f1c1b8e-0d7a-4f7e-9c55-3c1f6a2b9d10"} {
		for _, sli := range [][]string{nil, {id}} {
			_, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID,
				domain.ServiceDeclaration{Monitors: []string{f.monitorID, id}, SLI: sli}, 0, DeclarationOptions{CreatedBy: "ops"}, fixtureActor)
			if !errors.Is(err, ErrDeclaredMonitorNotInProject) {
				t.Errorf("a declaration naming a monitor %s (in the SLI: %v): %v, want ErrDeclaredMonitorNotInProject", name, sli != nil, err)
			}
		}
	}
	if _, _, err := st.PutServiceDeclaration(ctx, f.projectID, f.serviceID,
		domain.ServiceDeclaration{Monitors: []string{f.monitorID}, SLI: []string{f.monitorID}}, 0, DeclarationOptions{CreatedBy: "ops"}, fixtureActor); err != nil {
		t.Fatalf("a declaration of the project's own monitor: %v", err)
	}
}

// TestActingUserForeignKeysExist: every constraint this round's mappings recognise by name is a
// foreign key of the schema, on the table and to the table the mapping says — a renamed one would
// make its mapping silently dead.
func TestActingUserForeignKeysExist(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	want := map[string][2]string{
		"sessions_user_id_fkey":              {"sessions", "users"},
		"monitors_escalation_policy_id_fkey": {"monitors", "escalation_policies"},
	}
	tables := map[string]string{
		"audit_logs_actor_user_id_fkey":                  "audit_logs",
		"phone_actions_user_id_fkey":                     "phone_actions",
		"service_gate_overrides_actor_user_id_fkey":      "service_gate_overrides",
		"service_gate_overrides_revoked_by_user_id_fkey": "service_gate_overrides",
	}
	for name := range actingUserForeignKeys {
		table, ok := tables[name]
		if !ok {
			t.Fatalf("acting-user foreign key %s has no expected table in this test", name)
		}
		want[name] = [2]string{table, "users"}
	}
	for name, rel := range want {
		var from, to string
		err := st.pool.QueryRow(ctx, `SELECT conrelid::regclass::text, confrelid::regclass::text
			  FROM pg_constraint WHERE contype = 'f' AND conname = $1`, name).Scan(&from, &to)
		if err != nil {
			t.Errorf("foreign key %s: %v", name, err)
			continue
		}
		if from != rel[0] || to != rel[1] {
			t.Errorf("foreign key %s is %s → %s, want %s → %s", name, from, to, rel[0], rel[1])
		}
	}
}
