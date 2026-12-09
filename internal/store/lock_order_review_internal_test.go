package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// iter-0220, code review of the lock order: the rare paths the first pass left out, the uuid check
// every helper of lock_order.go makes before a query, and the one-statement tenant lock.

// isLockNotAvailableErr reports 55P03, the answer of a NOWAIT lock somebody holds.
func isLockNotAvailableErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

// rowHeld reports whether another transaction holds the row FOR KEY SHARE or stronger: a FOR UPDATE
// NOWAIT from a fresh transaction is refused (55P03) exactly then. It never waits.
func rowHeld(t *testing.T, st *Store, ctx context.Context, table, id string) bool {
	t.Helper()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM `+table+` WHERE id = $1 FOR UPDATE NOWAIT`, id).Scan(&one)
	if isLockNotAvailableErr(err) {
		return true
	}
	if err != nil {
		t.Fatalf("probe %s %s: %v", table, id, err)
	}
	return false
}

// TestPGUUIDTextAgreesWithPostgres: pgUUIDText answers, for every input of the table, what
// PostgreSQL's own uuid input answers — both ways. The table covers the forms the documentation
// names (upper case, braces, no hyphens, a hyphen after any group of four digits) and the near
// misses around each of them.
func TestPGUUIDTextAgreesWithPostgres(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	inputs := []string{
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
		"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11",
		"A0eeBC99-9c0B-4Ef8-bB6d-6Bb9bD380a11",
		"{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}",
		"a0eebc999c0b4ef8bb6d6bb9bd380a11",
		"{a0eebc999c0b4ef8bb6d6bb9bd380a11}",
		"a0ee-bc99-9c0b-4ef8-bb6d-6bb9-bd38-0a11",
		"{a0ee-bc99-9c0b-4ef8-bb6d-6bb9-bd38-0a11}",
		"a0eebc99-9c0b4ef8-bb6d6bb9-bd380a11",
		"a0eebc99-9c0b-4ef8bb6d6bb9bd380a11",
		"a0eebc999c0b4ef8bb6d6bb9bd38-0a11",
		"a0e-ebc99-9c0b-4ef8-bb6d-6bb9bd380a11",    // hyphen after 3 digits
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11-",    // trailing hyphen
		"-a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",    // leading hyphen
		"a0eebc99--9c0b-4ef8-bb6d-6bb9bd380a11",    // two hyphens
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1",      // 31 digits
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a111",    // 33 digits
		"a0eebc999c0b4ef8bb6d6bb9bd380a1",          // 31 digits, no hyphens
		"a0eebc999c0b4ef8bb6d6bb9bd380a111",        // 33 digits, no hyphens
		"{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",    // open brace only
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}",    // close brace only
		"{{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}}", // double braces
		"{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11-}",  // hyphen before the brace
		" a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",    // leading space
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11 ",    // trailing space
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11\n",   // trailing newline
		"urn:uuid:a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
		"g0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", // not a hex digit
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1g",
		"a0eebc99_9c0b_4ef8_bb6d_6bb9bd380a11",
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a١١", // Arabic-Indic digits
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1\x00",
		"00000000-0000-0000-0000-000000000000",
		"ffffffff-ffff-ffff-ffff-ffffffffffff",
		"{}",
		"",
		"not-a-uuid",
		"-",
	}
	for _, in := range inputs {
		pgAccepts := func(sql string) bool {
			var out string
			err := st.pool.QueryRow(ctx, sql, in).Scan(&out)
			if err != nil {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) {
					t.Fatalf("%q: not a database refusal: %v", in, err)
				}
				return false
			}
			return true
		}
		viaParam := pgAccepts(`SELECT $1::uuid::text`)
		viaText := pgAccepts(`SELECT $1::text::uuid::text`)
		if viaParam != viaText {
			t.Fatalf("%q: a uuid parameter (%v) and a text cast (%v) disagree", in, viaParam, viaText)
		}
		if got := pgUUIDText(in); got != viaParam {
			t.Errorf("pgUUIDText(%q) = %v, PostgreSQL accepts: %v", in, got, viaParam)
		}
		t.Logf("%-46q postgres=%v pgUUIDText=%v", in, viaParam, pgUUIDText(in))
	}
}

// Every spelling PostgreSQL accepts for a project's id takes the tenant lock: the helpers decide by
// pgUUIDText, so none of them is skipped as "not a uuid" while the writer's own statements take it.
func TestTenantKeyShareTakesEverySpellingOfTheProjectID(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	hex := lt.project[0:8] + lt.project[9:13] + lt.project[14:18] + lt.project[19:23] + lt.project[24:]
	upper := []byte(lt.project)
	for i, c := range upper {
		if c >= 'a' && c <= 'f' {
			upper[i] = c - 'a' + 'A'
		}
	}
	for _, spelling := range []string{lt.project, string(upper), "{" + lt.project + "}", hex, "{" + hex + "}"} {
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // a no-op once the test ended it
		if err := keyShareTenantTx(ctx, tx, spelling); err != nil {
			t.Fatalf("%q: %v", spelling, err)
		}
		org, project := rowHeld(t, st, ctx, "organizations", lt.org), rowHeld(t, st, ctx, "projects", lt.project)
		_ = tx.Rollback(ctx)
		if !org || !project {
			t.Errorf("%q: organization held %v, project held %v — want both", spelling, org, project)
		}
	}
}

// A malformed id never reaches a lock query, so the writer's transaction stays usable and its own
// answer is the one it gives: before, CreatePhoneChannel with a project id that is not a uuid
// answered 25P02 (its organization lock's 22P02 had aborted the transaction) instead of ErrNotFound.
func TestMalformedTenantIDsDoNotAbortTheTransaction(t *testing.T) {
	t.Run("CreatePhoneChannel", func(t *testing.T) {
		w := newPhoneChannelWorld(t)
		w.telephony(t, true, domain.TelephonyProviderTwilio)
		_, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: "not-a-uuid", Type: domain.ChannelSMS,
			Name: "duty", Recipient: domain.PhoneRecipientNumber, Enabled: true}, "+15550100777", w.actor)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("a phone channel in a project whose id is not a uuid: %v, want ErrNotFound", err)
		}
	})
	t.Run("helpers", func(t *testing.T) {
		st, ctx := serviceSchemaStore(t)
		for name, step := range map[string]func(ctx context.Context, tx pgx.Tx) error{
			"keyShareProjectOrgTx": func(ctx context.Context, tx pgx.Tx) error { return keyShareProjectOrgTx(ctx, tx, "nope") },
			"keyShareProjectTx": func(ctx context.Context, tx pgx.Tx) error {
				if err := keyShareProjectTx(ctx, tx, "nope"); !errors.Is(err, ErrNotFound) {
					return errors.New("keyShareProjectTx did not answer ErrNotFound")
				}
				return nil
			},
			"keyShareTenantTx":         func(ctx context.Context, tx pgx.Tx) error { return keyShareTenantTx(ctx, tx, "nope") },
			"keyShareIncidentTenantTx": func(ctx context.Context, tx pgx.Tx) error { return keyShareIncidentTenantTx(ctx, tx, "nope") },
			"keyShareMonitorTenantTx":  func(ctx context.Context, tx pgx.Tx) error { return keyShareMonitorTenantTx(ctx, tx, "nope") },
			"keyShareComponentTenantTx": func(ctx context.Context, tx pgx.Tx) error {
				return keyShareComponentTenantTx(ctx, tx, "nope", "nope", "nope", "nope")
			},
			"lockPhoneQuotaLimitsTx": func(ctx context.Context, tx pgx.Tx) error {
				_, err := lockPhoneQuotaLimitsTx(ctx, tx, "nope")
				return err
			},
		} {
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := step(ctx, tx); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			var one int
			if err := tx.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Errorf("%s left the transaction unusable: %v", name, err)
			}
			_ = tx.Rollback(ctx)
		}
	})
}

// The one-statement tenant lock takes the organization before the project. A holder of the project
// makes the helper wait at the project: it must already hold the organization (a NOWAIT probe of the
// organization is refused). A holder of the organization makes it wait there: it must not hold the
// project yet (a NOWAIT probe of the project succeeds).
func TestTenantKeyShareTakesTheOrganizationBeforeTheProject(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
	inc := newLockOrderIncident(t, st, ctx, lt)
	helpers := map[string]func(ctx context.Context, tx pgx.Tx) error{
		"keyShareTenantTx":         func(ctx context.Context, tx pgx.Tx) error { return keyShareTenantTx(ctx, tx, lt.project) },
		"keyShareMonitorTenantTx":  func(ctx context.Context, tx pgx.Tx) error { return keyShareMonitorTenantTx(ctx, tx, m.ID) },
		"keyShareIncidentTenantTx": func(ctx context.Context, tx pgx.Tx) error { return keyShareIncidentTenantTx(ctx, tx, inc.ID) },
	}
	for name, helper := range helpers {
		for _, held := range []string{"projects", "organizations"} {
			t.Run(name+"/"+held+" held", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				holder, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = holder.Rollback(ctx) }()
				var pid, one int
				if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					t.Fatal(err)
				}
				heldID, otherTable, otherID := lt.project, "organizations", lt.org
				if held == "organizations" {
					heldID, otherTable, otherID = lt.org, "projects", lt.project
				}
				if err := holder.QueryRow(ctx, `SELECT 1 FROM `+held+` WHERE id = $1 FOR UPDATE`, heldID).Scan(&one); err != nil {
					t.Fatal(err)
				}
				tx, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				done := make(chan error, 1)
				go func() { done <- helper(ctx, tx) }()
				if ok, err := waitForBlockedBy(st, ctx, pid, 1, done); err != nil || !ok {
					t.Fatalf("the helper never waited for the holder of the %s row (%v)", held, err)
				}
				otherHeld := rowHeld(t, st, ctx, otherTable, otherID)
				if err := holder.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if held == "projects" && !otherHeld {
					t.Fatal("waiting at the project, the helper did not hold the organization: the project came first")
				}
				if held == "organizations" && otherHeld {
					t.Fatal("waiting at the organization, the helper already held the project: the project came first")
				}
			})
		}
	}
}

// forceChainRace is forceDeletionRace for a chain of any length: the holder takes its row, then each
// step starts and queues (directly or through the steps before it) behind the holder, in order; then
// the holder lets go. It returns every step's answer.
func forceChainRace(t *testing.T, st *Store, ctx context.Context, hold lockOrderHold, steps ...func(ctx context.Context) error) []error {
	t.Helper()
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
	answers := make([]chan error, len(steps))
	for i, step := range steps {
		answers[i] = make(chan error, 1)
		go func(i int, step func(ctx context.Context) error) { answers[i] <- step(ctx) }(i, step)
		ok, err := waitForBlockedBy(st, ctx, pid, i+1, answers[i])
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			_ = holder.Rollback(ctx)
			for j := 0; j <= i; j++ {
				t.Logf("step %d answered %v", j, <-answers[j])
			}
			t.Fatalf("step %d never queued: the interleaving was not forced", i)
		}
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	out := make([]error, len(steps))
	for i := range steps {
		out[i] = <-answers[i]
	}
	return out
}

// newLockOrderOrgPageComponent is an organization's status page with one component bound to a
// service of the tenant's project: the component's source_project is that project, which the page
// itself does not name.
func newLockOrderOrgPageComponent(t *testing.T, st *Store, ctx context.Context, lt lockOrderTenant, slug string) (domain.StatusPage, domain.Component, domain.Service) {
	t.Helper()
	svc := newLockOrderService(t, st, ctx, lt.project, "svc-"+slug)
	page, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: lt.org, Slug: "lo-" + slug, Title: slug, Visibility: domain.VisibilityPublic}, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: page.ID, Name: "API", ServiceID: svc.ID}, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	return page, c, svc
}

// DeleteProject and DeleteOrganization over an organization's status page that shows a component of
// the project. DeleteProject deletes the component in the first wave of its cascade and bumps the page
// at the end of its statement. On a database whose cascade from the organization reaches its status
// pages before its projects, DeleteOrganization holds the page and then waits for the project. Here
// the organization's triggers are recreated into that order; the holder takes the page.
func TestDeleteProjectDoesNotDeadlockWithDeleteOrganizationOverAnOrganizationPage(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		forceFKTriggerOrder(t, st, ctx, "organizations", false,
			lockOrderFK{"status_pages", "status_pages_org_id_fkey"},
			lockOrderFK{"projects", "projects_org_id_fkey"})
	})
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		{"DeleteProject/org page", []string{byOrgDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			page, _, _ := newLockOrderOrgPageComponent(t, st, ctx, lt, "org")
			r := lt.rig(func(ctx context.Context) error { return st.deleteProjectOnce(ctx, lt.org, lt.project, fixtureActor) })
			r.holds = map[string]lockOrderHold{byOrgDeletion: holdRow("status_pages", page.ID)}
			return r
		}},
	})
}

// Two project deletions over the same two organization pages, each showing a component of each
// project, inserted so that the first project's cascade bumps page A before page B and the second's
// B before A. DeleteProject locks the pages of its components in id order before its cascade.
func TestProjectDeletionsDoNotDeadlockOverSharedOrganizationPages(t *testing.T) {
	runLockOrderCases(t, []lockOrderCase{
		{"DeleteProject/two projects, two pages", []string{byProjectDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			second, err := st.CreateProject(ctx, lt.org, "lo-p2", "Second project")
			if err != nil {
				t.Fatal(err)
			}
			s1 := newLockOrderService(t, st, ctx, lt.project, "one")
			s2 := newLockOrderService(t, st, ctx, second.ID, "two")
			a, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: lt.org, Slug: "lo-a", Title: "A", Visibility: domain.VisibilityPublic}, fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			b, err := st.CreateStatusPage(ctx, domain.StatusPage{OrgID: lt.org, Slug: "lo-b", Title: "B", Visibility: domain.VisibilityPublic}, fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []domain.Component{
				{StatusPageID: a.ID, Name: "one on A", ServiceID: s1.ID},
				{StatusPageID: b.ID, Name: "one on B", ServiceID: s1.ID},
				{StatusPageID: b.ID, Name: "two on B", ServiceID: s2.ID},
				{StatusPageID: a.ID, Name: "two on A", ServiceID: s2.ID},
			} {
				if _, err := st.CreateComponent(ctx, c, fixtureActor); err != nil {
					t.Fatal(err)
				}
			}
			r := lt.rig(func(ctx context.Context) error { return st.deleteProjectOnce(ctx, lt.org, second.ID, fixtureActor) })
			r.holds = map[string]lockOrderHold{byProjectDeletion: holdRow("status_pages", a.ID)}
			return r
		}},
	})
}

// The component writers on an organization's page, against the deletion of the project a component
// is sourced from: the deletion deletes the component, then bumps the page; each writer held the page
// and then reached the component. The holder takes the component.
func TestComponentWritersDoNotDeadlockWithTheirSourceProjectsDeletion(t *testing.T) {
	proj := []string{byProjectDeletion}
	onComponent := func(r lockOrderRig, componentID string) lockOrderRig {
		r.holds = map[string]lockOrderHold{byProjectDeletion: holdRow("components", componentID)}
		return r
	}
	runLockOrderCases(t, []lockOrderCase{
		{"UpdateComponent", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			_, c, _ := newLockOrderOrgPageComponent(t, st, ctx, lt, "upd")
			c.Name = "API (renamed)"
			return onComponent(lt.rig(func(ctx context.Context) error {
				_, err := st.UpdateComponent(ctx, lt.org, c, fixtureActor)
				return err
			}), c.ID)
		}},
		{"DeleteComponent", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			_, c, _ := newLockOrderOrgPageComponent(t, st, ctx, lt, "del")
			return onComponent(lt.rig(func(ctx context.Context) error { return st.DeleteComponent(ctx, c.ID, fixtureActor) }), c.ID)
		}},
		{"ConfirmComponentConversion/to manual", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			_, c, _ := newLockOrderOrgPageComponent(t, st, ctx, lt, "conv")
			target := ComponentConversionTarget{Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational}
			plan, err := st.PreviewComponentConversion(ctx, lt.org, c.ID, target)
			if err != nil {
				t.Fatal(err)
			}
			return onComponent(lt.rig(func(ctx context.Context) error {
				_, err := st.ConfirmComponentConversion(ctx, lt.org, c.ID, target, plan.Revision, plan.PageGeneration, lt.graph)
				return err
			}), c.ID)
		}},
		{"DeleteStatusPage/org page", proj, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			page, c, _ := newLockOrderOrgPageComponent(t, st, ctx, lt, "page")
			return onComponent(lt.rig(func(ctx context.Context) error { return st.DeleteStatusPage(ctx, page.ID, fixtureActor) }), c.ID)
		}},
	})
}

// A resolve by the system's door closes the incident's ACK codes — phone_deliveries rows, children of
// the project — while it holds the incident. Fresh, a deletion reaches the incidents before the
// deliveries; here (an upgraded database's order) the deliveries first. The holder takes the delivery.
func TestSystemResolveDoesNotDeadlockUnderAnotherCascadeOrder(t *testing.T) {
	storeFor := privateLockOrderStore(t, func(st *Store, ctx context.Context) {
		forceFKTriggerOrder(t, st, ctx, "projects", false,
			lockOrderFK{"phone_deliveries", "phone_deliveries_project_id_fkey"},
			lockOrderFK{"incidents", "incidents_project_id_fkey"})
	})
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCasesOn(t, storeFor, []lockOrderCase{
		// The reconciler's door (iter-0232 round 3): the tenant, the monitor's row, then the incident
		// and its ACK codes.
		{"ResolveAutoIncidentOfTransition", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			c, err := secret.New(randKey(t))
			if err != nil {
				t.Fatal(err)
			}
			st.WithCipher(c)
			lt := newLockOrderTenant(t, st, ctx, "")
			w := phoneChannelWorld{st: st, ctx: ctx, c: c, org: lt.org, project: lt.project, admin: lt.user, actor: lt.actor}
			w.telephony(t, true, domain.TelephonyProviderTwilio)
			ch := w.numberChannel(t, domain.ChannelSMS, "+15550100778")
			m := newLockOrderMonitor(t, st, ctx, lt.project, "web")
			owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusDown)
			inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: lt.project, MonitorID: m.ID,
				Title: "web is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "auto")
			if err != nil {
				t.Fatal(err)
			}
			up := owedTransition(t, st, ctx, st.pool, m.ID, domain.StatusUp)
			var delivery string
			if err := st.pool.QueryRow(ctx, `INSERT INTO phone_deliveries (project_id, channel_id, incident_id, number_hash,
				    number_masked, kind, alert_kind, reason, segments, attempts, ack_code, ack_open)
				VALUES ($1, $2, $3, 'h', '+1•••••0778', 'sms', 'down', 'sent', 1, 1, '482194', true) RETURNING id::text`,
				lt.project, ch.ID, inc.ID).Scan(&delivery); err != nil {
				t.Fatalf("seed delivery: %v", err)
			}
			r := lt.rig(func(ctx context.Context) error {
				_, err := st.ResolveAutoIncidentOfTransition(ctx, m.ID, up, "recovered", "system")
				return err
			})
			hold := holdRow("phone_deliveries", delivery)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
	})
}

// EnqueueRepairRange deletes the pending ranges it absorbs, then inserts the union, whose foreign key
// key-shares the service; a deletion reaches the service before its ranges (the service's
// children). The holder takes the service.
func TestRepairEnqueueDoesNotDeadlockWithDeletions(t *testing.T) {
	both := []string{byOrgDeletion, byProjectDeletion}
	runLockOrderCases(t, []lockOrderCase{
		{"EnqueueRepairRange", both, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			lt := newLockOrderTenant(t, st, ctx, "")
			svc := newLockOrderService(t, st, ctx, lt.project, "api")
			from := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)
			if err := st.EnqueueRepairRange(ctx, lt.project, svc.ID, from, from.Add(2*time.Minute), ReasonAdmin); err != nil {
				t.Fatal(err)
			}
			r := lt.rig(func(ctx context.Context) error {
				return st.EnqueueRepairRange(ctx, lt.project, svc.ID, from.Add(time.Minute), from.Add(4*time.Minute), ReasonAdmin)
			})
			hold := holdRow("services", svc.ID)
			r.holds = map[string]lockOrderHold{byOrgDeletion: hold, byProjectDeletion: hold}
			return r
		}},
	})
}

// LinkPrecedingChanges takes its tenant before the incident. A deletion cannot close a cycle with it in
// any trigger order (a change row is the project's grandchild, the incident its child), so this case
// checks that the tenant comes first: with the project's or the organization's row held, the writer
// waits there instead of going on to the incident and finishing (the forced interleaving then
// reports that the writer never queued).
//
// Its links key-share their change rows in the note's order, nearest the open first; the change rows
// are pre-locked in id order. Against a writer that locks those rows in id order (here, a
// transaction that locks two change rows FOR UPDATE in id order and deletes them), the note's order
// was the other half of a cycle. The holder takes the older change row, which sorts first by id and
// is linked second.
func TestChangeCorrelationTakesItsTenantAndChangeRowsInOrder(t *testing.T) {
	type world struct {
		lt               lockOrderTenant
		incident         string
		older, newer     string
		correlate        func(ctx context.Context) error
		lockAndDeleteAll func(ctx context.Context) error
	}
	build := func(t *testing.T, st *Store, ctx context.Context) world {
		f := changeService(t, st, ctx)
		lt := newLockOrderTenant(t, st, ctx, f.projectID)
		opened := gateDBNow(t, st, ctx)
		older := plantChangeRow(t, st, ctx, f.projectID, f.serviceID, "ci", "run-a", domain.ChangeKindDeploy, domain.ChangePhaseSucceeded, opened.Add(-30*time.Minute))
		newer := plantChangeRow(t, st, ctx, f.projectID, f.serviceID, "ci", "run-b", domain.ChangeKindDeploy, domain.ChangePhaseSucceeded, opened.Add(-5*time.Minute))
		if !(older < newer) {
			t.Fatalf("fixture: the older change's id %s does not sort before the newer's %s", older, newer)
		}
		inc := openServiceIncidentAt(t, st, ctx, f, opened)
		w := world{lt: lt, incident: inc, older: older, newer: newer}
		w.correlate = func(ctx context.Context) error {
			_, err := st.LinkPrecedingChanges(ctx, inc, time.Hour, 5)
			return err
		}
		w.lockAndDeleteAll = func(ctx context.Context) error {
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM service_changes WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`,
				[]string{older, newer}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM service_changes WHERE id = ANY($1::uuid[])`, []string{older, newer}); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		return w
	}
	runLockOrderCases(t, []lockOrderCase{
		{"LinkPrecedingChanges/tenant first", []string{byOrgDeletion, byProjectDeletion}, func(t *testing.T, st *Store, ctx context.Context) lockOrderRig {
			w := build(t, st, ctx)
			return w.lt.rig(w.correlate)
		}},
	})
	t.Run("LinkPrecedingChanges/change rows in id order", func(t *testing.T) {
		st, _ := serviceSchemaStore(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		w := build(t, st, ctx)
		answers := forceChainRace(t, st, ctx, holdRow("service_changes", w.older), w.lockAndDeleteAll, w.correlate)
		for i, err := range answers {
			if isDeadlock(err) {
				t.Fatalf("40P01: the id-order writer %v; LinkPrecedingChanges %v (step %d)", answers[0], answers[1], i)
			}
		}
		if answers[0] != nil {
			t.Fatalf("the id-order writer: %v", answers[0])
		}
		t.Logf("LinkPrecedingChanges after the change rows were deleted: %v", answers[1])
	})
}

// A machine identity becoming human on sign-in takes the tenants of its grants FOR KEY SHARE before
// its user row, in DeleteUser's order (keyShareUserTenantsTx). The holder takes the project of the
// machine's project grant: the sign-in must wait there, and while it waits it must not hold the
// user's row yet. (Before, it locked the user's row, then only the organizations, and never waited
// here.)
//
// No forced interleaving made the old order deadlock. The cycle the code review described — the
// sign-in holding the user's row and waiting for the organization behind a DeleteOrganization that
// waits for DeleteUser's FOR KEY SHARE on it, while DeleteUser waits for the user's row — does not
// close: a FOR KEY SHARE request is granted at once when every current holder's lock is compatible
// with it, even with a conflicting waiter queued (PostgreSQL does not queue a row lock behind a
// waiter it does not conflict with a holder of), so the sign-in passes the waiting deletion. The
// change keeps the writer inside the store-wide order rather than relying on that.
func TestMachineFlipTakesItsTenantsBeforeItsUserRow(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	lt := newLockOrderTenant(t, st, ctx, "")
	machine, err := st.UpsertMachineUserByOIDCIdentity(ctx, kindIssuer, "sub-m", "svc@clients", "svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: machine.ID, OrgID: lt.org, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: machine.ID, OrgID: lt.org, ProjectID: lt.project,
		Role: domain.RoleProjectAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var pid, one int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, lt.project).Scan(&one); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, kindIssuer, "sub-m", "m@x.com", "M")
		done <- err
	}()
	ok, err := waitForBlockedBy(st, ctx, pid, 1, done)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		_ = holder.Rollback(ctx)
		t.Fatalf("the sign-in never waited for the project of the machine's grant (it answered %v): it took no tenant lock first", <-done)
	}
	userHeld := rowHeld(t, st, ctx, "users", machine.ID)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if userHeld {
		t.Fatal("waiting at the project, the sign-in already held the user's row: the user came first")
	}
	var kind string
	if err := st.pool.QueryRow(ctx, `SELECT kind FROM users WHERE id = $1`, machine.ID).Scan(&kind); err != nil || kind != domain.UserKindHuman {
		t.Fatalf("after the sign-in the row is %q (%v), want human", kind, err)
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM memberships WHERE user_id = $1`, machine.ID); n != 0 {
		t.Fatalf("%d of the machine's grants survived its flip", n)
	}
}

// Recording a result holds its monitor FOR UPDATE and then key-shares every service whose SLI, in the
// declaration governing the heartbeat's minute, names it (the ingest mark's foreign key). A writer
// that holds such a service FOR UPDATE (or deletes it) and only then asks for that monitor closes a
// cycle with it, on any database and with no deletion of a tenant involved.
//
// Each case below forces it: a holder takes the monitor; the result (its one-pass body, so no retry
// can hide the cycle) queues behind the holder; the writer starts and queues there too. When the
// holder lets go, the result takes the monitor first and asks for the service. Fixed, the writer
// queued at the monitor holding no service, and both commit; unfixed, one of them answers 40P01.

// recordResultStep is one run of recording a scheduled result, with no retry around it.
func recordResultStep(st *Store, hb domain.Heartbeat) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		out, err := st.recordScheduledResultOnce(ctx, hb)
		if err == nil && !out.Inserted {
			return errors.New("the result was not inserted: " + out.Reason)
		}
		return err
	}
}

// assertNoResultCycle fails on a 40P01 from either side, then on any other error.
func assertNoResultCycle(t *testing.T, answers []error, writer string) {
	t.Helper()
	if isDeadlock(answers[0]) || isDeadlock(answers[1]) {
		t.Fatalf("40P01: the result %v; %s %v", answers[0], writer, answers[1])
	}
	if answers[0] != nil || answers[1] != nil {
		t.Fatalf("the result %v; %s %v", answers[0], writer, answers[1])
	}
}

// The bundle's services: it locked a service by slug FOR UPDATE and then, in putServiceDeclarationTx,
// the monitors the declaration names FOR KEY SHARE.
func TestBundleServicesTakeTheirMonitorsBeforeTheServiceRows(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	_, projID := seedTenant(t, st, ctx)
	applyServiceBundle(t, st, ctx, svcBundle)
	var svcID, httpID string
	if err := st.pool.QueryRow(ctx, `SELECT id::text FROM services WHERE project_id = $1 AND slug = 'checkout'`, projID).Scan(&svcID); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `SELECT id::text FROM monitors WHERE project_id = $1 AND slug = 'checkout-http'`, projID).Scan(&httpID); err != nil {
		t.Fatal(err)
	}
	ts := governingFrom(t, st, ctx, svcID).Add(10 * time.Second)
	hb := domain.Heartbeat{MonitorID: httpID, Ts: ts, Up: true, ExecutionRevision: resultRevision(t, st, ctx, httpID)}
	// Only the service's declaration changes: the monitors are no-ops, so the bundle's first row
	// lock on a monitor is the one its services take.
	apply := applyServiceBundleStep(t, st, `format: 2
organization: acme
project: payments
monitors:
  checkout-http:
    name: Checkout HTTP
    type: http
    target: https://checkout.example.com/healthz
    interval: 30s
  checkout-db:
    name: Checkout DB
    type: tcp
    target: db.internal:5432
    interval: 60s
services:
  checkout:
    name: Checkout
    monitors: [checkout-http, checkout-db]
    sli: [checkout-http, checkout-db]
`)
	answers := forceChainRace(t, st, ctx, holdMonitor(httpID), recordResultStep(st, hb), apply)
	assertNoResultCycle(t, answers, "the bundle")
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM service_bucket_ingest WHERE service_id = $1`, svcID); n != 1 {
		t.Fatalf("%d ingest marks, want 1: the result did not reach the service", n)
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM service_definition_revisions WHERE service_id = $1`, svcID); n != 2 {
		t.Fatalf("%d revisions, want 2: the bundle's declaration did not land", n)
	}
}

// The early lock takes monitors the same transaction created or rewrote in its first phase: its own
// row locks, which never conflict with each other. A self-conflict would wait for the apply's
// lock_timeout (10 s) and fail it with 55P03; the apply must instead go through, at once.
func TestBundleServicesLockMonitorsTheApplyItselfWrote(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	_, projID := seedTenant(t, st, ctx)
	applyServiceBundle(t, st, ctx, svcBundle)
	started := time.Now()
	res := applyServiceBundle(t, st, ctx, `format: 2
organization: acme
project: payments
monitors:
  checkout-http:
    name: Checkout HTTP
    type: http
    target: https://checkout.example.com/healthz
    interval: 45s
  checkout-db:
    name: Checkout DB
    type: tcp
    target: db.internal:5432
    interval: 60s
  checkout-cache:
    name: Checkout cache
    type: tcp
    target: cache.internal:6379
    interval: 60s
services:
  checkout:
    name: Checkout
    monitors: [checkout-http, checkout-db, checkout-cache]
    sli: [checkout-http, checkout-cache]
`)
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the apply took %s: it waited on a lock of its own", took)
	}
	if res.Services.Updated != 1 {
		t.Fatalf("service counts %+v, want one updated", res.Services)
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM service_member_refs r JOIN monitors m ON m.id = r.monitor_id
		 WHERE m.project_id = $1 AND m.slug = 'checkout-cache' AND r.role = 'sli'`, projID); n != 1 {
		t.Fatalf("the monitor the apply created is in %d SLI refs, want 1", n)
	}
}

// A monitor deletion retires the monitor from every service that declares it, one service at a time:
// it held the first service FOR UPDATE and then asked for the second service's members. The first
// service's current declaration no longer names the second's member, but the declaration governing
// the heartbeat's minute still does (here it was backfilled; after any edit it is so for up to a
// minute), so the result asks for the first service.
func TestMonitorRetirementTakesEveryRemainingMemberBeforeAService(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	retired := newLockOrderMonitor(t, st, ctx, lt.project, "retired")
	kept := newLockOrderMonitor(t, st, ctx, lt.project, "kept")
	early := newLockOrderService(t, st, ctx, lt.project, "svc-one")
	late := newLockOrderService(t, st, ctx, lt.project, "svc-two")
	if late.ID < early.ID {
		early, late = late, early
	}
	declare := func(svc string, monitors, sli []string, expected int64, from time.Time) {
		t.Helper()
		if _, _, err := st.PutServiceDeclaration(ctx, lt.project, svc, domain.ServiceDeclaration{Monitors: monitors, SLI: sli},
			expected, DeclarationOptions{CreatedBy: "op", BackfillFrom: from}, fixtureActor); err != nil {
			t.Fatal(err)
		}
	}
	declare(early.ID, []string{retired.ID, kept.ID}, []string{kept.ID}, 0, time.Now().Add(-10*time.Minute))
	declare(early.ID, []string{retired.ID}, []string{retired.ID}, 1, time.Time{})
	declare(late.ID, []string{retired.ID, kept.ID}, []string{kept.ID}, 0, time.Time{})
	ts := governingFrom(t, st, ctx, early.ID).Add(30 * time.Second)
	hb := domain.Heartbeat{MonitorID: kept.ID, Ts: ts, Up: true, ExecutionRevision: resultRevision(t, st, ctx, kept.ID)}
	answers := forceChainRace(t, st, ctx, holdMonitor(kept.ID), recordResultStep(st, hb),
		func(ctx context.Context) error { return st.deleteMonitorByPrincipalOnce(ctx, retired.ID, lt.actor) })
	assertNoResultCycle(t, answers, "the monitor deletion")
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM service_bucket_ingest WHERE service_id = $1`, early.ID); n != 1 {
		t.Fatalf("%d ingest marks on the first service, want 1: the result did not reach it", n)
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1`, retired.ID); n != 0 {
		t.Fatal("the monitor is still there")
	}
}

// A service deletion clears superseded_by_service_id on the monitors a composite conversion pointed
// at it, through its foreign key's SET NULL: an UPDATE of the monitor's row while the service is
// held. Here that monitor is also in the service's SLI.
func TestServiceDeletionTakesItsSupersededMonitorsBeforeTheService(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	m := newLockOrderMonitor(t, st, ctx, lt.project, "superseded")
	svc := newLockOrderService(t, st, ctx, lt.project, "svc-sup")
	if _, _, err := st.PutServiceDeclaration(ctx, lt.project, svc.ID, domain.ServiceDeclaration{
		Monitors: []string{m.ID}, SLI: []string{m.ID}}, 0,
		DeclarationOptions{CreatedBy: "op", BackfillFrom: time.Now().Add(-10 * time.Minute)}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE monitors SET superseded_by_service_id = $2 WHERE id = $1`, m.ID, svc.ID); err != nil {
		t.Fatal(err)
	}
	ts := governingFrom(t, st, ctx, svc.ID).Add(30 * time.Second)
	hb := domain.Heartbeat{MonitorID: m.ID, Ts: ts, Up: true, ExecutionRevision: resultRevision(t, st, ctx, m.ID)}
	answers := forceChainRace(t, st, ctx, holdMonitor(m.ID), recordResultStep(st, hb),
		func(ctx context.Context) error { return st.deleteServiceOnce(ctx, lt.project, svc.ID, lt.actor) })
	assertNoResultCycle(t, answers, "the service deletion")
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM services WHERE id = $1`, svc.ID); n != 0 {
		t.Fatal("the service is still there")
	}
	if n := countSQL(t, st, ctx, `SELECT count(*) FROM monitors WHERE id = $1 AND superseded_by_service_id IS NULL`, m.ID); n != 1 {
		t.Fatal("the monitor still points at the deleted service")
	}
}
