package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 7, step 9 (review finding P1-3): three creating doors whose handler checks the
// project or the monitor with a read of its own, each racing that row's deletion — forced as in
// TestDoorsRacingTheirReferencesDeletionAnswerTheirRefusal (a holder, the deletion queued behind it,
// the writer queued behind the deletion). Before: a maintenance window was written over a monitor
// deleted meanwhile (its monitor has no foreign key), and a window, an API token or a webhook in a
// project deleted meanwhile met the project's foreign key (23503, answered 500). Each now answers its
// handler's own refusal and writes nothing.
func TestCreationDoorsRacingTheirProjectOrMonitorsDeletionAnswerTheirRefusal(t *testing.T) {
	window := func(projectID, monitorID string) domain.MaintenanceWindow {
		start := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
		return domain.MaintenanceWindow{ProjectID: projectID, MonitorID: monitorID, StartsAt: start,
			EndsAt: start.Add(time.Hour), Reason: "upgrade"}
	}
	type rig struct {
		hold     lockOrderHold
		deletion func(ctx context.Context) error
		writer   func(ctx context.Context) error
		want     error
		written  string // counts what the writer would have written; must be 0
		arg      string
	}
	projectRig := func(t *testing.T, st *Store, ctx context.Context, f projFixture) (string, lockOrderHold, func(ctx context.Context) error) {
		proj, err := st.CreateProject(ctx, f.orgID, "doomed", "Doomed")
		if err != nil {
			t.Fatal(err)
		}
		return proj.ID, holdProject(proj.ID), func(ctx context.Context) error { return st.DeleteProject(ctx, f.orgID, proj.ID, fixtureActor) }
	}
	cases := []struct {
		name string
		run  func(t *testing.T, st *Store, ctx context.Context, f projFixture) rig
	}{
		{"CreateMaintenanceWindowChecked/monitor", func(t *testing.T, st *Store, ctx context.Context, f projFixture) rig {
			actor := bindingRaceActor(t, st, ctx, f.orgID)
			// The organization's page shows the monitor, so its deletion locks that page — held.
			if _, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageOrg, Name: "Shown", MonitorID: f.monitorID}, fixtureActor); err != nil {
				t.Fatal(err)
			}
			return rig{hold: holdRow("status_pages", f.pageOrg),
				deletion: func(ctx context.Context) error { return st.DeleteMonitorByPrincipal(ctx, f.monitorID, actor) },
				writer: func(ctx context.Context) error {
					_, err := st.CreateMaintenanceWindowChecked(ctx, window(f.projectID, f.monitorID), "", 0, fixtureActor)
					return err
				},
				want:    ErrMaintenanceMonitorNotInProject,
				written: `SELECT count(*) FROM maintenance_windows WHERE monitor_id = $1`, arg: f.monitorID}
		}},
		{"CreateMaintenanceWindowChecked/project", func(t *testing.T, st *Store, ctx context.Context, f projFixture) rig {
			proj, hold, del := projectRig(t, st, ctx, f)
			return rig{hold: hold, deletion: del,
				writer: func(ctx context.Context) error {
					_, err := st.CreateMaintenanceWindowChecked(ctx, window(proj, ""), "", 0, fixtureActor)
					return err
				},
				want:    ErrNotFound,
				written: `SELECT count(*) FROM maintenance_windows WHERE project_id = $1`, arg: proj}
		}},
		{"CreateApiToken/project", func(t *testing.T, st *Store, ctx context.Context, f projFixture) rig {
			proj, hold, del := projectRig(t, st, ctx, f)
			return rig{hold: hold, deletion: del,
				writer: func(ctx context.Context) error {
					_, err := st.CreateApiToken(ctx, domain.ApiToken{OrgID: f.orgID, ProjectID: proj, Name: "ci",
						Role: domain.RoleViewer, CreatedBy: "ops"}, "hash-of-a-doomed-token", fixtureActor)
					return err
				},
				want:    ErrProjectNotInOrganization,
				written: `SELECT count(*) FROM api_tokens WHERE org_id = $1`, arg: f.orgID}
		}},
		{"CreateWebhook/project", func(t *testing.T, st *Store, ctx context.Context, f projFixture) rig {
			proj, hold, del := projectRig(t, st, ctx, f)
			return rig{hold: hold, deletion: del,
				writer: func(ctx context.Context) error {
					_, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: f.orgID, ProjectID: proj,
						URL: "https://hooks.example.com/in", Secret: "s", Enabled: true, CreatedBy: "ops"}, fixtureActor)
					return err
				},
				want:    ErrProjectNotInOrganization,
				written: `SELECT count(*) FROM webhooks WHERE org_id = $1`, arg: f.orgID}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _ := serviceSchemaStore(t)
			ctx := raceCtx(t)
			f := seedProjection(t, st, ctx)
			r := c.run(t, st, ctx, f)
			werr := raceAgainst(t, st, ctx, r.hold, r.deletion, r.writer)
			if !errors.Is(werr, r.want) {
				t.Fatalf("%s racing its row's deletion: %v, want %v", c.name, werr, r.want)
			}
			var n int
			if err := st.pool.QueryRow(ctx, r.written, r.arg).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("%s racing its row's deletion wrote %d rows, want none", c.name, n)
			}
		})
	}
}
