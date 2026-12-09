package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 5, item 5 (D-0297's amendment of func-multi-region-quorum.md): a multi-region set —
// N members and the quorum composite over them — is created in ONE transaction by
// CreateMonitorSetByPrincipal, each monitor exactly as the single create writes it, and a refusal of
// any of them leaves nothing.

var setRegions = []string{"eu", "us", "ap"}

// setDrafts are three members and a quorum composite in w's project: the middle member names the
// parent and the first channel, the composite both channels and the parent.
func setDrafts(w createLinksWorld) ([]MonitorDraft, MonitorDraft) {
	members := make([]MonitorDraft, len(setRegions))
	for i, r := range setRegions {
		m := createLinksMonitor(w.lt.project, "web @ "+r)
		m.Region = r
		members[i] = MonitorDraft{Monitor: m}
	}
	members[1].Links = MonitorLinks{DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{w.ch1}}
	composite := MonitorDraft{
		Monitor: domain.Monitor{RecoveryThreshold: 1, ProjectID: w.lt.project, Name: "web", Type: domain.MonitorComposite,
			IntervalSeconds: 60, Region: domain.DefaultRegion, Enabled: true, Config: map[string]string{"mode": "quorum", "quorum": "2"}},
		Links: MonitorLinks{DependsOn: []string{w.parent.ID}, NotificationChannelIDs: []string{w.ch1, w.ch2}},
	}
	return members, composite
}

// setFootprint counts what a set left in w's project: monitors named "web" or "web @ …", their edges
// and links, and every monitor.create audit record.
func setFootprint(t *testing.T, st *Store, ctx context.Context, projectID string) [4]int {
	t.Helper()
	var f [4]int
	const ofTheSet = `m.project_id = $1 AND (m.name = 'web' OR m.name LIKE 'web @ %')`
	for i, q := range []string{
		`SELECT count(*) FROM monitors m WHERE ` + ofTheSet,
		`SELECT count(*) FROM monitor_dependencies d JOIN monitors m ON m.id = d.monitor_id WHERE ` + ofTheSet,
		`SELECT count(*) FROM monitor_notifications n JOIN monitors m ON m.id = n.monitor_id WHERE ` + ofTheSet,
	} {
		if err := st.pool.QueryRow(ctx, q, projectID).Scan(&f[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1`, string(MonitorAuditCreate)).Scan(&f[3]); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCreateMonitorSetIsOneTransaction(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	w := newCreateLinksWorld(t, st, ctx)

	t.Run("the whole set", func(t *testing.T) {
		before := setFootprint(t, st, ctx, w.lt.project)
		members, composite := setDrafts(w)
		comp, created, err := st.CreateMonitorSetByPrincipal(ctx, members, composite, w.lt.actor)
		if err != nil {
			t.Fatal(err)
		}
		if len(created) != len(setRegions) {
			t.Fatalf("created %d members, want %d", len(created), len(setRegions))
		}
		ids := make([]string, len(created))
		for i, m := range created {
			if m.Region != setRegions[i] || m.Name != "web @ "+setRegions[i] {
				t.Fatalf("member %d = %s in %s, want the request's order", i, m.Name, m.Region)
			}
			ids[i] = m.ID
		}
		stored, err := st.GetMonitor(ctx, comp.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := stored.Config["children"], strings.Join(ids, ","); got != want {
			t.Fatalf("the composite's children = %q, want the members' ids in order %q", got, want)
		}
		if stored.Config["mode"] != "quorum" || stored.Config["quorum"] != "2" {
			t.Fatalf("the composite's config = %v, want mode quorum, quorum 2", stored.Config)
		}
		// Four monitors, two edges (the middle member's and the composite's), three links (one and
		// two), one monitor.create for each monitor.
		if after := setFootprint(t, st, ctx, w.lt.project); after != [4]int{4, 2, 3, before[3] + 4} {
			t.Fatalf("footprint = %v (before %v), want 4 monitors, 2 edges, 3 links, 4 more monitor.create", after, before)
		}
		if _, err := st.pool.Exec(ctx, `DELETE FROM monitors WHERE project_id = $1 AND (name = 'web' OR name LIKE 'web @ %')`, w.lt.project); err != nil {
			t.Fatal(err)
		}
	})

	for _, at := range []int{0, 1, 2, MonitorSetComposite} {
		for _, tc := range []struct {
			name  string
			links MonitorLinks
			want  error
		}{
			{"a channel of another project", MonitorLinks{NotificationChannelIDs: []string{w.ch1, w.foreignCh}}, ErrRoutingReferenceNotInProject},
			{"a parent of another project", MonitorLinks{DependsOn: []string{w.foreignMonitor.ID}}, ErrDependencyForeign},
		} {
			where := "the composite"
			if at != MonitorSetComposite {
				where = "member " + setRegions[at]
			}
			t.Run(tc.name+" at "+where, func(t *testing.T) {
				before := setFootprint(t, st, ctx, w.lt.project)
				members, composite := setDrafts(w)
				if at == MonitorSetComposite {
					composite.Links = tc.links
				} else {
					members[at].Links = tc.links
				}
				_, _, err := st.CreateMonitorSetByPrincipal(ctx, members, composite, w.lt.actor)
				var refused MonitorSetMemberError
				if !errors.As(err, &refused) || refused.Member != at || !errors.Is(err, tc.want) {
					t.Fatalf("create the set = %v, want %v at member %d", err, tc.want, at)
				}
				if after := setFootprint(t, st, ctx, w.lt.project); after != [4]int{0, 0, 0, before[3]} {
					t.Fatalf("a refused set left %v (before %v): want no monitor, edge, link or audit record", after, before)
				}
			})
		}
	}
}

// The set against the deletions of its tenant, each queued first (runLockOrderCases): the set waits
// for the deletion holding nothing, and no 40P01.
func TestCreateMonitorSetDoesNotDeadlockWithTenantDeletions(t *testing.T) {
	runLockOrderCases(t, []lockOrderCase{
		{"CreateMonitorSetByPrincipal", []string{byOrgDeletion, byProjectDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			w := newCreateLinksWorld(t, st, ctx)
			return w.lt.rig(func(ctx context.Context) error {
				members, composite := setDrafts(w)
				_, _, err := st.CreateMonitorSetByPrincipal(ctx, members, composite, w.lt.actor)
				return err
			})
		}},
	})
}

// The set against a concurrent deletion of a channel, a parent, the project and the organization, in
// both orders, each interleaving forced by a holder (forceChainRace): no 40P01, no retry, and the set
// is whole or absent.
func TestCreateMonitorSetDoesNotDeadlockWithDeletions(t *testing.T) {
	for _, tc := range []struct {
		name string
		// hold is the row the holder takes; the first step queues behind it, the second behind the
		// first.
		hold        func(w createLinksWorld) lockOrderHold
		deletion    func(st *Store, w createLinksWorld) func(ctx context.Context) error
		deleteFirst bool
		// refused is what the set answers when the deletion committed first: a channel or a parent
		// gone is that monitor's refusal; a tenant gone is ErrMonitorTenantGone at the first member
		// (before iter-0232 round 5 it was the INSERT's 23503).
		refused error
		// at is the monitor of the set the refusal names.
		at int
	}{
		{name: "a channel, the deletion first", deleteFirst: true, refused: ErrRoutingReferenceNotInProject, at: 1,
			hold: func(w createLinksWorld) lockOrderHold {
				return lockOrderHold{`SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, w.ch1}
			},
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.DeleteNotificationChannel(ctx, w.ch1) }
			}},
		{name: "a channel, the set first",
			hold: func(w createLinksWorld) lockOrderHold {
				return lockOrderHold{`SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, w.ch1}
			},
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.DeleteNotificationChannel(ctx, w.ch1) }
			}},
		{name: "a parent, the deletion first", deleteFirst: true, refused: ErrDependencyForeign, at: 1,
			hold: func(w createLinksWorld) lockOrderHold { return holdMonitor(w.parent.ID) },
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.deleteMonitorByPrincipalOnce(ctx, w.parent.ID, w.lt.actor) }
			}},
		{name: "a parent, the set first",
			hold: func(w createLinksWorld) lockOrderHold { return holdMonitor(w.parent.ID) },
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.deleteMonitorByPrincipalOnce(ctx, w.parent.ID, w.lt.actor) }
			}},
		{name: "the project, the deletion first", deleteFirst: true, refused: ErrMonitorTenantGone, at: 0,
			hold: func(w createLinksWorld) lockOrderHold { return holdProject(w.lt.project) },
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error {
					return st.deleteProjectOnce(ctx, w.lt.org, w.lt.project, fixtureActor)
				}
			}},
		{name: "the project, the set first",
			hold: func(w createLinksWorld) lockOrderHold {
				return lockOrderHold{`SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, w.ch1}
			},
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error {
					return st.deleteProjectOnce(ctx, w.lt.org, w.lt.project, fixtureActor)
				}
			}},
		{name: "the organization, the deletion first", deleteFirst: true, refused: ErrMonitorTenantGone, at: 0,
			hold: func(w createLinksWorld) lockOrderHold { return holdOrg(w.lt.org) },
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.deleteOrganizationOnce(ctx, w.lt.org, fixtureActor) }
			}},
		{name: "the organization, the set first",
			hold: func(w createLinksWorld) lockOrderHold {
				return lockOrderHold{`SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, w.ch1}
			},
			deletion: func(st *Store, w createLinksWorld) func(ctx context.Context) error {
				return func(ctx context.Context) error { return st.deleteOrganizationOnce(ctx, w.lt.org, fixtureActor) }
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx := serviceSchemaStore(t)
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			w := newCreateLinksWorld(t, st, ctx)
			var comp domain.Monitor
			set := func(ctx context.Context) error {
				members, composite := setDrafts(w)
				var err error
				comp, _, err = st.CreateMonitorSetByPrincipal(ctx, members, composite, w.lt.actor)
				return err
			}
			deletion := tc.deletion(st, w)
			attempts := countAttempts(t, st)
			var serr, derr error
			if tc.deleteFirst {
				errs := forceChainRace(t, st, ctx, tc.hold(w), deletion, set)
				derr, serr = errs[0], errs[1]
			} else {
				errs := forceChainRace(t, st, ctx, tc.hold(w), set, deletion)
				serr, derr = errs[0], errs[1]
			}
			assertNoDeadlockRetry(t, attempts)
			if isDeadlock(serr) || isDeadlock(derr) {
				t.Fatalf("40P01: the set %v; the deletion %v", serr, derr)
			}
			if derr != nil {
				t.Fatalf("the deletion answered %v (the set %v)", derr, serr)
			}
			var left int
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM monitors WHERE project_id = $1 AND (name = 'web' OR name LIKE 'web @ %')`,
				w.lt.project).Scan(&left); err != nil {
				t.Fatal(err)
			}
			switch {
			case !tc.deleteFirst:
				// The set committed first; a tenant's deletion then took it with the tenant.
				if serr != nil {
					t.Fatalf("the set before the deletion answered %v, want nil", serr)
				}
				want := 4
				if strings.HasPrefix(tc.name, "the project") || strings.HasPrefix(tc.name, "the organization") {
					want = 0
				}
				if left != want {
					t.Fatalf("%d monitors of the set left, want %d", left, want)
				}
				if want == 4 {
					if _, err := st.GetMonitor(ctx, comp.ID); err != nil {
						t.Fatalf("the composite: %v", err)
					}
				}
			case tc.refused != nil:
				var refused MonitorSetMemberError
				if !errors.As(serr, &refused) || refused.Member != tc.at || !errors.Is(serr, tc.refused) {
					t.Fatalf("the set after the deletion answered %v, want %v at member %d", serr, tc.refused, tc.at)
				}
				if left != 0 {
					t.Fatalf("a refused set left %d monitors, want none", left)
				}
			default:
				t.Fatalf("case %q names no outcome", tc.name)
			}
		})
	}
}
