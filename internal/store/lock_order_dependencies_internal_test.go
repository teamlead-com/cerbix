package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 4, item 10 (P1-1): replacing a monitor's dependency edges and deleting a monitor
// take their locks in ONE order — the service-membership advisory lock (a deletion only), the
// dependency graph's advisory lock, the tenant, then the rows — and the new parents are checked under
// their row locks, FOR KEY SHARE in id order, before the old edges are deleted.
//
// Before, the deletion of a parent took no graph lock and the update checked its parents with an
// unlocked count and key-shared them only through its INSERT's foreign key, after deleting its old
// edge rows. So the deletion, holding the parent FOR UPDATE, waited in its cascade for the edge row
// the update had deleted while the update waited for the parent (40P01); or, when the deletion's
// cascade reached the edge first, the update's INSERT met a parent already gone (23503). Both were a
// 500. With a service declaring both monitors the deletion also key-shares the child (the service's
// remaining member) while it holds the parent, closing the same cycle from the other side.
//
// Each case forces its interleaving with a HOLDER transaction (forceChainRace): the first step queues
// behind the holder, the second behind the first, then the holder lets go. A parent deleted in the
// race is the update's ErrDependencyForeign — the API's 400 "dependencies must be other monitors of
// the same project" — never a 40P01 or a 23503.
func TestDependencyUpdateDoesNotDeadlockWithMonitorDeletion(t *testing.T) {
	type world struct {
		lt                   lockOrderTenant
		child, parent, other domain.Monitor
	}
	for _, tc := range []struct {
		name string
		// service: a UI-owned service declares the parent and the child, so deleting the parent
		// retires it from the service's declaration and key-shares the child.
		service bool
		hold    func(w world) lockOrderHold
		// deleteFirst: the deletion queues behind the holder first, the update second; otherwise the
		// update first.
		deleteFirst bool
	}{
		{"the parent held, the deletion first", false, func(w world) lockOrderHold { return holdMonitor(w.parent.ID) }, true},
		{"the parent held, the deletion first, with a service", true, func(w world) lockOrderHold { return holdMonitor(w.parent.ID) }, true},
		{"the edge held, the deletion first", false, func(w world) lockOrderHold { return holdChildEdges(w.child.ID) }, true},
		{"the edge held, the deletion first, with a service", true, func(w world) lockOrderHold { return holdChildEdges(w.child.ID) }, true},
		{"the child held, the update first, with a service", true, func(w world) lockOrderHold { return holdMonitor(w.child.ID) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := serviceSchemaStore(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			w := world{lt: newLockOrderTenant(t, st, ctx, "")}
			w.parent = newLockOrderMonitor(t, st, ctx, w.lt.project, "db")
			w.child = newLockOrderMonitor(t, st, ctx, w.lt.project, "web")
			w.other = newLockOrderMonitor(t, st, ctx, w.lt.project, "cache")
			if err := st.ReplaceMonitorDependenciesForTest(ctx, w.child.ID, w.lt.project, []string{w.parent.ID}); err != nil {
				t.Fatal(err)
			}
			var serviceID string
			if tc.service {
				svc, err := st.CreateService(ctx, domain.Service{ProjectID: w.lt.project, Slug: "checkout", Name: "Checkout"})
				if err != nil {
					t.Fatal(err)
				}
				serviceID = svc.ID
				if _, _, err := st.PutServiceDeclaration(ctx, w.lt.project, svc.ID, domain.ServiceDeclaration{
					Monitors: []string{w.parent.ID, w.child.ID}, SLI: []string{w.parent.ID, w.child.ID},
				}, 0, DeclarationOptions{CreatedBy: "test"}, fixtureActor); err != nil {
					t.Fatal(err)
				}
			}
			// The update keeps the parent and adds another: its old edge row is deleted, then both
			// parents are key-shared.
			parents := []string{w.parent.ID, w.other.ID}
			update := func(ctx context.Context) error {
				_, err := st.UpdateMonitorByPrincipal(ctx, w.child, w.lt.actor, false, &parents)
				return err
			}
			// One attempt of the deletion, not the retrying door: a retry would hide a 40P01 whenever
			// PostgreSQL picked the deletion as its victim (assertNoDeadlockRetry below catches a door
			// that retried anyway).
			deletion := func(ctx context.Context) error { return st.deleteMonitorByPrincipalOnce(ctx, w.parent.ID, w.lt.actor) }

			attempts := countAttempts(t, st)
			var werr, derr error
			if tc.deleteFirst {
				errs := forceChainRace(t, st, ctx, tc.hold(w), deletion, update)
				derr, werr = errs[0], errs[1]
			} else {
				errs := forceChainRace(t, st, ctx, tc.hold(w), update, deletion)
				werr, derr = errs[0], errs[1]
			}
			assertNoDeadlockRetry(t, attempts)
			if derr != nil {
				t.Fatalf("the deletion answered %v, want nil (the update answered %v)", derr, werr)
			}
			if tc.deleteFirst {
				if !errors.Is(werr, ErrDependencyForeign) {
					t.Fatalf("the update after the parent's deletion answered %v, want ErrDependencyForeign", werr)
				}
			} else if werr != nil {
				t.Fatalf("the update before the parent's deletion answered %v, want nil", werr)
			}
			var parentLeft, edgesToParent int
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM monitors WHERE id = $1`, w.parent.ID).Scan(&parentLeft); err != nil {
				t.Fatal(err)
			}
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM monitor_dependencies WHERE depends_on_id = $1`, w.parent.ID).Scan(&edgesToParent); err != nil {
				t.Fatal(err)
			}
			if parentLeft != 0 || edgesToParent != 0 {
				t.Fatalf("after the deletion: %d parent rows, %d edges to it, want none", parentLeft, edgesToParent)
			}
			// The child keeps what the winner left: nothing when the update was refused (its old edge
			// went with the parent), the other parent when it committed first.
			var childEdges []string
			if err := st.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(depends_on_id::text ORDER BY depends_on_id), '{}')
				 FROM monitor_dependencies WHERE monitor_id = $1`, w.child.ID).Scan(&childEdges); err != nil {
				t.Fatal(err)
			}
			wantEdges := 0
			if !tc.deleteFirst {
				wantEdges = 1
			}
			if len(childEdges) != wantEdges || (wantEdges == 1 && childEdges[0] != w.other.ID) {
				t.Fatalf("the child's edges are %v, want %d (the other parent only)", childEdges, wantEdges)
			}
			if tc.service {
				var declares bool
				if err := st.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_member_refs
					 WHERE service_id = $1 AND monitor_id = $2)`, serviceID, w.parent.ID).Scan(&declares); err != nil {
					t.Fatal(err)
				}
				if declares {
					t.Fatal("the service still declares the deleted parent")
				}
			}
		})
	}
}

// holdChildEdges is the holder's lock on a monitor's dependency rows: the rows the update deletes and
// a parent's deletion cascades into.
func holdChildEdges(childID string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM monitor_dependencies WHERE monitor_id = $1 FOR UPDATE`, childID}
}
