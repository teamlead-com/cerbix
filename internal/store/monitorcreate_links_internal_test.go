package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 4, item 7: a monitor's create writes the monitor, its dependency edges, its channel
// links and its monitor.create audit record in ONE transaction (CreateMonitorWithLinksByPrincipal).

type createLinksWorld struct {
	lt             lockOrderTenant
	parent         domain.Monitor
	ch1, ch2       string
	foreignCh      string
	foreignMonitor domain.Monitor
}

func newCreateLinksWorld(t *testing.T, st *Store, ctx context.Context) createLinksWorld {
	t.Helper()
	w := createLinksWorld{lt: newLockOrderTenant(t, st, ctx, "")}
	w.parent = newLockOrderMonitor(t, st, ctx, w.lt.project, "db")
	channel := func(projectID, name string) string {
		ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: projectID, Type: domain.ChannelWebhook,
			Name: name, Config: map[string]string{"url": "https://hooks.example.test/" + name}, Enabled: true})
		if err != nil {
			t.Fatalf("channel %s: %v", name, err)
		}
		return ch.ID
	}
	w.ch1, w.ch2 = channel(w.lt.project, "one"), channel(w.lt.project, "two")
	other, err := st.CreateProject(ctx, w.lt.org, "lo-other", "Other")
	if err != nil {
		t.Fatal(err)
	}
	w.foreignCh = channel(other.ID, "foreign")
	w.foreignMonitor = newLockOrderMonitor(t, st, ctx, other.ID, "foreign")
	return w
}

func createLinksMonitor(projectID, name string) domain.Monitor {
	return domain.Monitor{RecoveryThreshold: 1, ProjectID: projectID, Name: name, Type: domain.MonitorHTTP,
		Target: "https://" + name + ".example.com/", IntervalSeconds: 60, Region: domain.DefaultRegion, Enabled: true}
}

// createLinksFootprint counts what a create named `name` left: monitors, their edges and links, and
// every monitor.create audit record.
func createLinksFootprint(t *testing.T, st *Store, ctx context.Context, projectID, name string) [4]int {
	t.Helper()
	var f [4]int
	for i, q := range []string{
		`SELECT count(*) FROM monitors WHERE project_id = $1 AND name = $2`,
		`SELECT count(*) FROM monitor_dependencies d JOIN monitors m ON m.id = d.monitor_id WHERE m.project_id = $1 AND m.name = $2`,
		`SELECT count(*) FROM monitor_notifications n JOIN monitors m ON m.id = n.monitor_id WHERE m.project_id = $1 AND m.name = $2`,
	} {
		if err := st.pool.QueryRow(ctx, q, projectID, name).Scan(&f[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1`, string(MonitorAuditCreate)).Scan(&f[3]); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCreateMonitorWithLinksIsOneTransaction(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	w := newCreateLinksWorld(t, st, ctx)

	t.Run("the monitor, its edges and its links", func(t *testing.T) {
		before := createLinksFootprint(t, st, ctx, w.lt.project, "web")
		created, err := st.CreateMonitorWithLinksByPrincipal(ctx, createLinksMonitor(w.lt.project, "web"), MonitorLinks{
			DependsOn:              []string{w.parent.ID, w.parent.ID},
			NotificationChannelIDs: []string{w.ch1, strings.ToUpper(w.ch2), w.ch1},
		}, w.lt.actor)
		if err != nil {
			t.Fatal(err)
		}
		if len(created.DependsOn) != 1 || created.DependsOn[0] != w.parent.ID {
			t.Fatalf("created.DependsOn = %v, want [%s]", created.DependsOn, w.parent.ID)
		}
		got, err := st.GetMonitor(ctx, created.ID)
		if err != nil || len(got.DependsOn) != 1 || got.DependsOn[0] != w.parent.ID {
			t.Fatalf("stored depends_on = %v (%v), want [%s]", got.DependsOn, err, w.parent.ID)
		}
		after := createLinksFootprint(t, st, ctx, w.lt.project, "web")
		if after != [4]int{1, 1, 2, before[3] + 1} {
			t.Fatalf("footprint = %v (before %v), want one monitor, one edge, two links, one more monitor.create", after, before)
		}
	})

	deleted := newLockOrderMonitor(t, st, ctx, w.lt.project, "gone")
	if err := st.DeleteMonitorByPrincipal(ctx, deleted.ID, w.lt.actor); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		links MonitorLinks
		want  error
	}{
		// Each refusal comes after the monitor's insert (and, where there is a parent, after its
		// edge): the whole create rolls back.
		{"a channel of another project", MonitorLinks{DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{w.ch1, w.foreignCh}}, ErrRoutingReferenceNotInProject},
		{"a channel that does not exist", MonitorLinks{DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{"00000000-0000-4000-8000-000000000001"}}, ErrRoutingReferenceNotInProject},
		{"a channel id that is not a uuid", MonitorLinks{NotificationChannelIDs: []string{w.ch1, "nope"}}, ErrRoutingReferenceNotInProject},
		{"an empty channel id", MonitorLinks{NotificationChannelIDs: []string{""}}, ErrRoutingReferenceNotInProject},
		{"a parent of another project", MonitorLinks{DependsOn: []string{w.foreignMonitor.ID}, NotificationChannelIDs: []string{w.ch1}}, ErrDependencyForeign},
		{"a parent deleted meanwhile", MonitorLinks{DependsOn: []string{w.parent.ID, deleted.ID}}, ErrDependencyForeign},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := createLinksFootprint(t, st, ctx, w.lt.project, "refused")
			_, err := st.CreateMonitorWithLinksByPrincipal(ctx, createLinksMonitor(w.lt.project, "refused"), tc.links, w.lt.actor)
			if !errors.Is(err, tc.want) {
				t.Fatalf("create = %v, want %v", err, tc.want)
			}
			if after := createLinksFootprint(t, st, ctx, w.lt.project, "refused"); after != [4]int{0, 0, 0, before[3]} {
				t.Fatalf("a refused create left %v (before %v): want no monitor, edge, link or audit record", after, before)
			}
		})
	}
}

// The create's lock order against the deletions of its tenant: the graph's advisory lock, then the
// tenant, then the rows — so a deletion that came first is waited for holding nothing.
func TestCreateMonitorWithLinksDoesNotDeadlockWithDeletions(t *testing.T) {
	runLockOrderCases(t, []lockOrderCase{
		{"CreateMonitorWithLinksByPrincipal", []string{byOrgDeletion, byProjectDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			w := newCreateLinksWorld(t, st, ctx)
			return w.lt.rig(func(ctx context.Context) error {
				_, err := st.CreateMonitorWithLinksByPrincipal(ctx, createLinksMonitor(w.lt.project, "web"), MonitorLinks{
					DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{w.ch1, w.ch2}}, w.lt.actor)
				return err
			})
		}},
	})
}

// A create naming a parent against the parent's deletion (item 10's order on the create): the deletion
// first, the create waits at the graph's advisory lock and then finds the parent gone —
// ErrDependencyForeign, nothing created; the create first, the deletion waits and then deletes the
// parent and the new edge with it.
func TestCreateWithAParentDoesNotDeadlockWithTheParentsDeletion(t *testing.T) {
	for _, deleteFirst := range []bool{true, false} {
		name := "the create first"
		if deleteFirst {
			name = "the deletion first"
		}
		t.Run(name, func(t *testing.T) {
			st, ctx := serviceSchemaStore(t)
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			w := newCreateLinksWorld(t, st, ctx)
			create := func(ctx context.Context) error {
				_, err := st.CreateMonitorWithLinksByPrincipal(ctx, createLinksMonitor(w.lt.project, "web"), MonitorLinks{
					DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{w.ch1}}, w.lt.actor)
				return err
			}
			deletion := func(ctx context.Context) error { return st.deleteMonitorByPrincipalOnce(ctx, w.parent.ID, w.lt.actor) }
			attempts := countAttempts(t, st)
			var cerr, derr error
			if deleteFirst {
				// The holder takes the parent: the deletion queues there holding the graph's lock, the
				// create queues at that lock.
				errs := forceChainRace(t, st, ctx, holdMonitor(w.parent.ID), deletion, create)
				derr, cerr = errs[0], errs[1]
			} else {
				// The holder takes the channel: the create queues at its key share holding the graph's
				// lock and the parent, the deletion queues at that lock.
				hold := lockOrderHold{`SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, w.ch1}
				errs := forceChainRace(t, st, ctx, hold, create, deletion)
				cerr, derr = errs[0], errs[1]
			}
			assertNoDeadlockRetry(t, attempts)
			if derr != nil {
				t.Fatalf("the deletion answered %v (the create %v)", derr, cerr)
			}
			if deleteFirst && !errors.Is(cerr, ErrDependencyForeign) {
				t.Fatalf("the create after the parent's deletion answered %v, want ErrDependencyForeign", cerr)
			}
			if !deleteFirst && cerr != nil {
				t.Fatalf("the create before the parent's deletion answered %v, want nil", cerr)
			}
			f := createLinksFootprint(t, st, ctx, w.lt.project, "web")
			wantMonitors, wantLinks := 0, 0
			if !deleteFirst {
				wantMonitors, wantLinks = 1, 1
			}
			if f[0] != wantMonitors || f[1] != 0 || f[2] != wantLinks {
				t.Fatalf("footprint = %v, want %d monitor(s), no edge (the parent is gone), %d link(s)", f, wantMonitors, wantLinks)
			}
		})
	}
}
