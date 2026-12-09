package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0220, second part: the paths that are safe only in the trigger order of a freshly migrated
// database. PostgreSQL fires the foreign-key triggers of one event in the order of their NAMES,
// RI_ConstraintTrigger_<a|c>_<oid>, compared as bytes — so on a database upgraded across a change in
// the number of digits of its oids, a cascade (or two checks of one INSERT) runs in another order
// than on a fresh one. Each test here builds that other order on a PRIVATE migrated database (the
// shared schema is never altered: the packages running in parallel against it would see it),
// recreating the foreign keys named until their triggers fire in the order named — read back from
// pg_trigger, never assumed — and then forces the interleaving with forceDeletionRace.

// lockOrderFK names one foreign key: the table that carries it and its constraint name.
type lockOrderFK struct{ table, name string }

// riDeleteActions are the functions of the ON DELETE triggers a referenced table fires.
const riDeleteActions = `('pg_catalog."RI_FKey_cascade_del"'::regproc, 'pg_catalog."RI_FKey_setnull_del"'::regproc,
	'pg_catalog."RI_FKey_noaction_del"'::regproc, 'pg_catalog."RI_FKey_restrict_del"'::regproc,
	'pg_catalog."RI_FKey_setdefault_del"'::regproc)`

// fkTriggerOrder is the order in which the triggers of fks fire on table `on`: the ON DELETE triggers
// of the referenced table (check=false) or the INSERT checks of the referencing one (check=true).
func fkTriggerOrder(t *testing.T, st *Store, ctx context.Context, on string, check bool, fks []lockOrderFK) []string {
	t.Helper()
	funcs := riDeleteActions
	if check {
		funcs = `('pg_catalog."RI_FKey_check_ins"'::regproc)`
	}
	names := make([]string, 0, len(fks))
	for _, fk := range fks {
		names = append(names, fk.table+"."+fk.name)
	}
	rows, err := st.pool.Query(ctx, `SELECT c.conrelid::regclass::text || '.' || c.conname
		  FROM pg_trigger tg JOIN pg_constraint c ON c.oid = tg.tgconstraint
		 WHERE tg.tgrelid = $1::regclass AND tg.tgfoid IN `+funcs+`
		   AND c.conrelid::regclass::text || '.' || c.conname = ANY($2)
		 ORDER BY tg.tgname COLLATE "C"`, on, names)
	if err != nil {
		t.Fatalf("read the trigger order on %s: %v", on, err)
	}
	defer rows.Close()
	var order []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		order = append(order, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return order
}

// forceFKTriggerOrder recreates fks, in that order, until their triggers on `on` fire in that order: a
// recreated constraint's triggers are named after its new, higher oid, and one round can straddle a
// change in the number of digits, so the order is read back and the round repeated when it did not
// take.
func forceFKTriggerOrder(t *testing.T, st *Store, ctx context.Context, on string, check bool, fks ...lockOrderFK) {
	t.Helper()
	want := make([]string, 0, len(fks))
	for _, fk := range fks {
		want = append(want, fk.table+"."+fk.name)
	}
	for round := 0; ; round++ {
		got := fkTriggerOrder(t, st, ctx, on, check, fks)
		if strings.Join(got, ",") == strings.Join(want, ",") {
			return
		}
		if round == 4 {
			t.Fatalf("the triggers on %s still fire as %v, want %v", on, got, want)
		}
		for _, fk := range fks {
			var def string
			if err := st.pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
				 WHERE conrelid = $1::regclass AND conname = $2`, fk.table, fk.name).Scan(&def); err != nil {
				t.Fatalf("the foreign key %s.%s: %v", fk.table, fk.name, err)
			}
			exec(t, st, ctx, fmt.Sprintf(`ALTER TABLE %s DROP CONSTRAINT %s, ADD CONSTRAINT %s %s`, fk.table, fk.name, fk.name, def))
		}
	}
}

// privateLockOrderStore is a store on a private, migrated database of its own (with a cipher), with
// the trigger orders reorder builds; the returned function hands each subtest that store emptied.
func privateLockOrderStore(t *testing.T, reorder func(st *Store, ctx context.Context)) func(t *testing.T) *Store {
	t.Helper()
	shared, _ := serviceSchemaStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	name := fmt.Sprintf("cerbix_test_lockorder_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := shared.pool.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create private database (this gate requires CREATEDB): %v", err)
	}
	t.Cleanup(func() { dropProbeDatabase(t, shared.pool, name) })
	u.Path = "/" + name
	if err := Migrate(ctx, u.String()); err != nil {
		t.Fatalf("migrate private database: %v", err)
	}
	st, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open private database: %v", err)
	}
	t.Cleanup(st.Close) // runs before the drop: Cleanup is last-in first-out
	c, err := secret.New(randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
	reorder(st, ctx)
	return func(t *testing.T) *Store {
		t.Helper()
		if err := testdb.TruncateAll(context.Background(), st.pool); err != nil {
			t.Fatalf("truncate the private database: %v", err)
		}
		return st
	}
}

// RecordSuppression key-shares the monitor (and the service), then — its note — the monitor's open
// incident; LinkMonitorChannel key-shares the monitor, then the channel (row marks in FROM order).
// Fresh, DeleteProject deletes the project's monitors before its incidents and its channels — all
// direct children of the project, so all in the first wave of its cascade, in trigger-name order;
// here incidents and channels first (and services last, so the deletion does not stop at the
// suppression's service before it reaches the incident). Each holder takes the row the writer
// reaches second.
func TestSiblingWritersDoNotDeadlockUnderAnotherCascadeOrder(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		forceFKTriggerOrder(t, st, ctx, "projects", false,
			lockOrderFK{"incidents", "incidents_project_id_fkey"},
			lockOrderFK{"notification_channels", "notification_channels_project_id_fkey"},
			lockOrderFK{"monitors", "monitors_project_id_fkey"},
			lockOrderFK{"services", "services_project_id_fkey"})
	})
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		{"RecordSuppression", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			svc := newLockOrderService(t, st, ctx, lt.project, "checkout")
			inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
				Title: "web is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
			if err != nil {
				t.Fatal(err)
			}
			var eventID string
			if err := st.pool.QueryRow(ctx, `INSERT INTO outbox_events (topic, payload) VALUES ('monitor_transition','{}')
				 RETURNING id`).Scan(&eventID); err != nil {
				t.Fatal(err)
			}
			owners := []DelegationOwner{{ServiceID: svc.ID, Slug: "checkout", Name: "Checkout"}}
			r := lt.rig(func(ctx context.Context) error {
				return st.RecordSuppression(ctx, eventID, m.ID, lt.project, domain.TopicMonitorTransition, owners)
			})
			hold := holdRow("incidents", inc.ID)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
		{"LinkMonitorChannel", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: lt.project, Type: domain.ChannelSlack,
				Name: "duty", Config: map[string]string{"url": "https://hooks.example/duty"}, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error { return st.LinkMonitorChannel(ctx, m.ID, ch.ID) })
			hold := holdRow("notification_channels", ch.ID)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
	})
}

// CorrelateIncident locks the incidents it annotates, then key-shares the services it links. Fresh,
// DeleteProject deletes the project's incidents before its services — both direct children of the
// project, so both in the first wave of its cascade; here services first. The holder takes the
// service the link names.
//
// LinkPrecedingChanges, its neighbour (incident, then a change row of a service), cannot close the
// cycle in any trigger order: a change row is the project's GRANDCHILD, and a cascade fires the
// triggers of the rows it deletes after its own (RI actions run their statements with their AFTER
// triggers postponed to the end of the outer statement), so the deletion has always taken the
// incident, a direct child, before it reaches any change row.
func TestIncidentCorrelationDoesNotDeadlockUnderAnotherCascadeOrder(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		forceFKTriggerOrder(t, st, ctx, "projects", false,
			lockOrderFK{"services", "services_project_id_fkey"},
			lockOrderFK{"incidents", "incidents_project_id_fkey"})
	})
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		{"CorrelateIncident", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := seedImpact(t, st, ctx, "a-parent", "z-child")
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			f.edge(t, st, ctx, "z-child", "a-parent", 0)
			f.openService(t, st, ctx, "a-parent")
			child := f.openService(t, st, ctx, "z-child")
			r := lt.rig(func(ctx context.Context) error {
				_, _, err := st.CorrelateIncident(ctx, child.ID)
				return err
			})
			hold := holdRow("services", f.svc["a-parent"])
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
	})
}

// The single INSERTs whose row names an organization and a project check both foreign keys at the end
// of the one statement, in the order of their check triggers' names. Fresh, the organization's check
// fires first; here the project's does, so the insert holds the project while it waits for the
// organization that DeleteOrganization holds while its cascade waits for that project.
//
// A table may have more than one key to projects: since migration 00124 status_pages has both
// status_pages_project_id_fkey and the composite status_pages_project_org_fkey, and each key-shares the
// project. Every project key's check is forced ahead of the organization's, so the insert holds the
// project through whichever of them fires first.
func TestTenantInsertsDoNotDeadlockUnderAnotherCheckOrder(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		for _, table := range []string{"memberships", "api_tokens", "webhooks", "status_pages"} {
			var orgFK string
			var projectFKs []string
			if err := st.pool.QueryRow(ctx, `SELECT
				   (SELECT conname FROM pg_constraint WHERE contype = 'f' AND conrelid = $1::regclass AND confrelid = 'organizations'::regclass),
				   ARRAY(SELECT conname::text FROM pg_constraint WHERE contype = 'f' AND conrelid = $1::regclass AND confrelid = 'projects'::regclass
				          ORDER BY conname)`,
				table).Scan(&orgFK, &projectFKs); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			if len(projectFKs) == 0 {
				t.Fatalf("%s has no foreign key to projects", table)
			}
			fks := make([]lockOrderFK, 0, len(projectFKs)+1)
			for _, name := range projectFKs {
				fks = append(fks, lockOrderFK{table, name})
			}
			forceFKTriggerOrder(t, st, ctx, table, true, append(fks, lockOrderFK{table, orgFK})...)
		}
	})
	org := []string{byOrgDeletion}
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		{"CreateMembership/project grant", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			u := phoneUser(t, st, ctx, "member@example.com")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateMembership(ctx, domain.Membership{UserID: u, OrgID: lt.org, ProjectID: lt.project, Role: domain.RoleEditor}, fixtureActor)
				return err
			})
		}},
		{"CreateProjectMembership", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			u := phoneUser(t, st, ctx, "member@example.com")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateProjectMembership(ctx, lt.project, u, domain.RoleEditor, fixtureActor)
				return err
			})
		}},
		{"CreateApiToken/project token", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateApiToken(ctx, domain.ApiToken{OrgID: lt.org, ProjectID: lt.project, Name: "deploy",
					Role: domain.RoleProjectAdmin, CreatedBy: lt.user}, "hash-of-a-secret", fixtureActor)
				return err
			})
		}},
		{"CreateWebhook/project webhook", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: lt.org, ProjectID: lt.project,
					URL: "https://hooks.example.com/in", Secret: "s3cret-s3cret", Enabled: true, CreatedBy: lt.user}, fixtureActor)
				return err
			})
		}},
		{"CreateStatusPage/project page", org, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			return lt.rig(func(ctx context.Context) error {
				_, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: lt.org, ProjectID: lt.project, Slug: "lo-page",
					Title: "Page", Visibility: domain.VisibilityPublic}, fixtureActor)
				return err
			})
		}},
	})
}

// partitionsOf lists the partitions of a partitioned table.
func partitionsOf(t *testing.T, st *Store, ctx context.Context, parent string) []string {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT inhrelid::regclass::text FROM pg_inherits WHERE inhparent = $1::regclass ORDER BY 1`, parent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// The system door of createIncident inserts a monitor's auto-incident, whose row checks the project
// and the monitor in one statement. Fresh, the project's check fires first; here the monitor's, so
// the insert holds the monitor while it waits for the project the deletion holds — and the deletion
// cascades into that monitor. The decision row of a gate checks the project and the service the same
// way. The holder takes the project.
func TestSiblingInsertsDoNotDeadlockUnderAnotherCheckOrder(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		forceFKTriggerOrder(t, st, ctx, "incidents", true,
			lockOrderFK{"incidents", "incidents_monitor_project_fkey"},
			lockOrderFK{"incidents", "incidents_project_id_fkey"})
		// service_gate_decisions is partitioned: its foreign keys are recreated on the parent, which
		// clones them onto every partition, and the order is read back on each partition — the
		// insert's checks fire on the partition its row lands in.
		for round := 0; ; round++ {
			forceFKTriggerOrder(t, st, ctx, "service_gate_decisions", true,
				lockOrderFK{"service_gate_decisions", "service_gate_decisions_service_fkey"},
				lockOrderFK{"service_gate_decisions", "service_gate_decisions_project_id_fkey"})
			ok := true
			for _, p := range partitionsOf(t, st, ctx, "service_gate_decisions") {
				got := fkTriggerOrder(t, st, ctx, p, true, []lockOrderFK{
					{p, "service_gate_decisions_service_fkey"}, {p, "service_gate_decisions_project_id_fkey"}})
				if strings.Join(got, ",") != p+".service_gate_decisions_service_fkey,"+p+".service_gate_decisions_project_id_fkey" {
					ok = false
				}
			}
			if ok {
				break
			}
			if round == 4 {
				t.Fatal("the partitions of service_gate_decisions still check the project before the service")
			}
			exec(t, st, ctx, `ALTER TABLE service_gate_decisions DROP CONSTRAINT service_gate_decisions_project_id_fkey`)
			exec(t, st, ctx, `ALTER TABLE service_gate_decisions ADD CONSTRAINT service_gate_decisions_project_id_fkey
				FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE`)
		}
	})
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		// The reconciler's door (iter-0232 round 3) takes the monitor's row after the tenant and
		// before the insert.
		{"OpenAutoIncidentOfTransition", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			seq := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
					Title: "web is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "auto", seq)
				return err
			})
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdProject(lt.project), byProjectDeletion: holdProject(lt.project)}
			return r
		}},
		{"DecideGate", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			f := gateService(t, st, ctx, 2*time.Minute, minute, 0)
			lt := newLockOrderTenant(t, st, ctx, f.projectID)
			gatePut(t, st, ctx, f, nil, gateDoc(nil))
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.DecideGate(ctx, f.projectID, f.serviceID, gateBudget)
				return err
			})
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdProject(lt.project), byProjectDeletion: holdProject(lt.project)}
			return r
		}},
	})
}
