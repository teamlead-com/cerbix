package store

import (
	"context"
	"errors"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 6, item 9 (P1-3): a component's create and a composite's successor name a monitor or
// a service that a deletion can remove between the writer's check and its write. Each case forces one
// interleaving with a HOLDER transaction on a status page (forceDeletionRace, lock_order_internal_test.go):
//
//   - "deletion first": the deletion holds the binding and queues behind the holder at a page it must
//     lock (a page that shows the monitor, or keeps a dormant binding to the service); the writer
//     queues behind the deletion. The holder lets go, the deletion commits. Before, the writer had
//     passed its unlocked check and its foreign key then met the row gone: 23503, which the API
//     answered 500. Now the writer waits for the binding before it is checked, and is refused as a
//     binding that does not exist.
//   - "writer first": the writer queues behind the holder at its own page, which already shows the
//     monitor or keeps a dormant binding to the service; the deletion queues behind the writer. Before,
//     the writer held the page and its foreign key waited for the binding the deletion held, while the
//     deletion waited for the page: 40P01. Now the writer holds the binding FOR KEY SHARE before the
//     page, so the deletion waits for it to commit and then goes on as it would after any create.
//
// Neither side answers 40P01, and no retrying door runs twice (assertNoDeadlockRetry): every door here
// is called through its exported, retrying entry, and a retry would have hidden the cycle.

// bindingRaceActor is a person to audit the monitor deletion as.
func bindingRaceActor(t *testing.T, st *Store, ctx context.Context, orgID string) AuditActor {
	t.Helper()
	u := phoneUser(t, st, ctx, "binding-race@example.com")
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: u, OrgID: orgID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	return AuditActor{ActorUserID: u, Label: "binding-race@example.com"}
}

// dormantServiceComponent is a component on pageID that once rendered serviceID and was converted to
// a manual statement: a dormant binding, which DeleteService clears holding the page.
func dormantServiceComponent(t *testing.T, st *Store, ctx context.Context, orgID, pageID, serviceID string) {
	t.Helper()
	c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: pageID, Name: "Dormant", ServiceID: serviceID}, fixtureActor)
	if err != nil {
		t.Fatalf("service component: %v", err)
	}
	target := ComponentConversionTarget{Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational}
	plan, err := st.PreviewComponentConversion(ctx, orgID, c.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConfirmComponentConversion(ctx, orgID, c.ID, target, plan.Revision, plan.PageGeneration, convActor); err != nil {
		t.Fatal(err)
	}
	var dormant string
	if err := st.pool.QueryRow(ctx, `SELECT COALESCE(service_id::text, '') FROM components WHERE id = $1`, c.ID).Scan(&dormant); err != nil || dormant != serviceID {
		t.Fatalf("the fixture's binding is not dormant (%q): %v", dormant, err)
	}
}

// bindingRace runs one forced interleaving: first queues behind the holder of pageID, second behind
// first (or the holder). It fails on any 40P01 and on any retry, and returns both answers.
func bindingRace(t *testing.T, st *Store, ctx context.Context, pageID string, first, second func(ctx context.Context) error) (firstErr, secondErr error) {
	t.Helper()
	attempts := countAttempts(t, st)
	secondErr, firstErr = forceDeletionRace(t, st, ctx, holdRow("status_pages", pageID), first, second)
	assertNoDeadlockRetry(t, attempts)
	if isDeadlock(firstErr) || isDeadlock(secondErr) {
		t.Fatalf("40P01: first %v; second %v", firstErr, secondErr)
	}
	return firstErr, secondErr
}

func componentsOn(t *testing.T, st *Store, ctx context.Context, pageID string) int {
	t.Helper()
	return retryCountRows(t, st, ctx, `SELECT count(*) FROM components WHERE status_page_id = $1`, pageID)
}

func TestCreateComponentRacingTheBindingsDeletionIsNeverAServerError(t *testing.T) {
	t.Run("monitor/deletion first", func(t *testing.T) {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		f := seedProjection(t, st, ctx)
		actor := bindingRaceActor(t, st, ctx, f.orgID)
		// The organization's page shows the monitor: its deletion locks that page, holding the monitor.
		if _, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageOrg, Name: "Shown", MonitorID: f.monitorID}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		derr, werr := bindingRace(t, st, ctx, f.pageOrg,
			func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, f.monitorID, actor) },
			func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Payments API", MonitorID: f.monitorID}, fixtureActor)
				return err
			})
		if derr != nil {
			t.Fatalf("DeleteMonitorByPrincipal: %v", derr)
		}
		if !errors.Is(werr, ErrComponentBindingNotFound) {
			t.Fatalf("CreateComponent after the monitor's deletion: %v, want ErrComponentBindingNotFound", werr)
		}
		if n := componentsOn(t, st, ctx, f.pageProj); n != 0 {
			t.Fatalf("%d component(s) on the project's page, want none", n)
		}
	})
	t.Run("monitor/writer first", func(t *testing.T) {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		f := seedProjection(t, st, ctx)
		actor := bindingRaceActor(t, st, ctx, f.orgID)
		// The writer's own page already shows the monitor: the deletion must lock it too.
		if _, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Shown", MonitorID: f.monitorID}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		werr, derr := bindingRace(t, st, ctx, f.pageProj,
			func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Payments API", MonitorID: f.monitorID}, fixtureActor)
				return err
			},
			func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, f.monitorID, actor) })
		if werr != nil || derr != nil {
			t.Fatalf("CreateComponent %v; DeleteMonitorByPrincipal %v; want both to succeed", werr, derr)
		}
		// The deletion came after the create and released both components, the new one included.
		if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM components
			  WHERE status_page_id = $1 AND source = 'manual' AND monitor_id IS NULL`, f.pageProj); n != 2 {
			t.Fatalf("%d released component(s) on the project's page, want 2", n)
		}
	})
	t.Run("service/deletion first", func(t *testing.T) {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		f := seedProjection(t, st, ctx)
		dormantServiceComponent(t, st, ctx, f.orgID, f.pageProj, f.serviceID)
		derr, werr := bindingRace(t, st, ctx, f.pageProj,
			func(ctx context.Context) error { return st.DeleteService(ctx, f.projectID, f.serviceID, fixtureActor) },
			func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageOrg, Name: "Checkout", ServiceID: f.serviceID}, fixtureActor)
				return err
			})
		if derr != nil {
			t.Fatalf("DeleteService: %v", derr)
		}
		if !errors.Is(werr, ErrComponentBindingNotFound) {
			t.Fatalf("CreateComponent after the service's deletion: %v, want ErrComponentBindingNotFound", werr)
		}
		if n := componentsOn(t, st, ctx, f.pageOrg); n != 0 {
			t.Fatalf("%d component(s) on the organization's page, want none", n)
		}
	})
	t.Run("service/writer first", func(t *testing.T) {
		st, _ := serviceSchemaStore(t)
		ctx := raceCtx(t)
		f := seedProjection(t, st, ctx)
		dormantServiceComponent(t, st, ctx, f.orgID, f.pageOrg, f.serviceID)
		werr, derr := bindingRace(t, st, ctx, f.pageOrg,
			func(ctx context.Context) error {
				_, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageOrg, Name: "Checkout", ServiceID: f.serviceID}, fixtureActor)
				return err
			},
			func(ctx context.Context) error { return st.DeleteService(ctx, f.projectID, f.serviceID, fixtureActor) })
		if werr != nil {
			t.Fatalf("CreateComponent: %v", werr)
		}
		// The deletion came after a create that renders the service: its own refusal.
		if !errors.Is(derr, ErrServiceRendered) {
			t.Fatalf("DeleteService after the component's create: %v, want ErrServiceRendered", derr)
		}
	})
}

func TestSetMonitorSuccessorRacingTheServicesDeletionIsNeverAServerError(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	f := seedProjection(t, st, ctx)
	comp := newComposite(t, st, ctx, f.projectID, "edge", "all", "", []string{f.monitorID})
	dormantServiceComponent(t, st, ctx, f.orgID, f.pageProj, f.serviceID)
	derr, serr := bindingRace(t, st, ctx, f.pageProj,
		func(ctx context.Context) error { return st.DeleteService(ctx, f.projectID, f.serviceID, fixtureActor) },
		func(ctx context.Context) error {
			_, err := st.SetMonitorSuccessor(ctx, f.projectID, comp.ID, f.serviceID, convActor)
			return err
		})
	if derr != nil {
		t.Fatalf("DeleteService: %v", derr)
	}
	if !errors.Is(serr, ErrSuccessorNotAService) {
		t.Fatalf("SetMonitorSuccessor after the service's deletion: %v, want ErrSuccessorNotAService", serr)
	}
	if n := retryCountRows(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1 AND superseded_by_service_id IS NULL`, comp.ID); n != 1 {
		t.Fatal("the composite names a successor after the service's deletion")
	}
}
