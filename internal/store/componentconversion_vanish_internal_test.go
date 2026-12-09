package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0230 A (iter-0229 review P3-1, D-0295) and its review (round 2, P2-1 and P3-1): a row a
// conversion reads can be removed by another transaction between two of its statements — both run
// at READ COMMITTED, each statement on a new snapshot. A page deleted meanwhile, or the component
// itself, is a component that no longer exists: ErrNotFound, which the API answers 404 — never a raw
// error answered 500, nor a stale page answered 409, nor a target refusal answered 400. A TARGET
// removed meanwhile is the conversion's own target refusal, ErrComponentConversionTarget, exactly as
// when it was gone before the call.
//
// The interleaving is forced with PostgreSQL's own locks, taken by a SECOND connection: the
// conversion runs on a store of its own whose backends carry an application name of their own, the
// test waits until one of them waits for the second connection's lock AT the intended statement
// (pg_locks, pg_blocking_pids, pg_stat_activity), the second connection removes the row and commits,
// and the conversion goes on. No hook in the product code.

// Statements of componentconversion.go and lock_order.go a conversion is made to wait at, as
// pg_stat_activity shows them.
const (
	stmtPreviewPageRead = `SELECT project_id, component_generation FROM status_pages WHERE id = $1`
	stmtTenantPageRead  = `SELECT org_id::text FROM status_pages WHERE id = $1`
	stmtPageLock        = `SELECT component_generation FROM status_pages WHERE id = $1 FOR UPDATE`
	stmtApplyUpdate     = `UPDATE components`
)

// convObserved is a second Store on the test database whose connections carry an application name
// of their own: the backends of the conversion under test, told apart in pg_stat_activity from every
// other backend — this package's and those of the other packages that share the database.
func convObserved(t *testing.T) (*Store, string) {
	t.Helper()
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	app := fmt.Sprintf("cerbix-conv-%d-%d", os.Getpid(), time.Now().UnixNano())
	var withApp string
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("application_name", app)
		u.RawQuery = q.Encode()
		withApp = u.String()
	} else {
		withApp = dsn + " application_name=" + app
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	op, err := Open(ctx, withApp)
	if err != nil {
		t.Fatalf("open the observed store: %v", err)
	}
	t.Cleanup(op.Close)
	return op, app
}

// convLockHolder is a transaction on a connection of its own that holds the lock a conversion is
// made to wait for. Created AFTER convObserved, so its Cleanup (rollback, close) runs before the
// observed store's Close, which would otherwise wait for a conversion still blocked on it.
type convLockHolder struct {
	t   *testing.T
	tx  pgx.Tx
	pid int
}

func holdConvLock(t *testing.T, ctx context.Context, lockSQL string, args ...any) *convLockHolder {
	t.Helper()
	conn, err := pgx.Connect(ctx, os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("connect the lock holder: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	var pid int
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("lock holder pid: %v", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("lock holder begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, lockSQL, args...); err != nil {
		t.Fatalf("lock holder %q: %v", lockSQL, err)
	}
	return &convLockHolder{t: t, tx: tx, pid: pid}
}

// exec runs one statement in the holder's transaction.
func (h *convLockHolder) exec(ctx context.Context, sql string, args ...any) {
	h.t.Helper()
	if _, err := h.tx.Exec(ctx, sql, args...); err != nil {
		h.t.Fatalf("lock holder %q: %v", sql, err)
	}
}

func (h *convLockHolder) commit(ctx context.Context) {
	h.t.Helper()
	if err := h.tx.Commit(ctx); err != nil {
		h.t.Fatalf("lock holder commit: %v", err)
	}
}

// startConversion runs op on its own goroutine; its result arrives on the returned channel.
func startConversion(op func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	return done
}

// awaitBlockedAt returns once a backend of the observed store (app) waits, ungranted, for a lock
// this holder holds, while running statement. A conversion that finishes first, or never waits
// there, fails the test.
func (h *convLockHolder) awaitBlockedAt(ctx context.Context, probe *Store, app, statement string, done <-chan error) {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var n int
		if err := probe.pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			 WHERE NOT l.granted AND a.application_name = $1
			   AND $2::int = ANY (pg_blocking_pids(l.pid)) AND strpos(a.query, $3) > 0`,
			app, h.pid, statement).Scan(&n); err != nil {
			h.t.Fatalf("poll pg_locks: %v", err)
		}
		if n > 0 {
			return
		}
		select {
		case err := <-done:
			h.t.Fatalf("the conversion finished (%v) without waiting at %q", err, statement)
		default:
		}
		if time.Now().After(deadline) {
			var seen string
			if err := probe.pool.QueryRow(ctx, `
				SELECT COALESCE(string_agg(state || ' / ' || COALESCE(wait_event_type, '-') || ' / ' || query, E'\n'), '')
				  FROM pg_stat_activity WHERE application_name = $1`, app).Scan(&seen); err != nil {
				h.t.Fatalf("read pg_stat_activity: %v", err)
			}
			h.t.Fatalf("the conversion never waited for the holder's lock at %q; its backends:\n%s", statement, seen)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// conversionResult waits for the conversion started by startConversion.
func conversionResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the conversion did not finish after the holder committed")
		return nil
	}
}

// vanishFixture: a monitor-backed component on the project page, and a conversion of it to the
// project's service.
func vanishFixture(t *testing.T) (*Store, context.Context, projFixture, domain.Component, ComponentConversionTarget) {
	t.Helper()
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	c, err := st.CreateComponent(ctx, domain.Component{
		StatusPageID: f.pageProj, Name: "Payments API", MonitorID: f.monitorID,
	}, fixtureActor)
	if err != nil {
		t.Fatalf("component: %v", err)
	}
	return st, ctx, f, c, ComponentConversionTarget{Source: domain.ComponentSourceService, ServiceID: f.serviceID}
}

// orgPageCascadeFixture: a service-backed component on the ORGANIZATION's page, sourced from the
// project — the page a deletion of the project leaves alive while its cascade deletes the component
// (components_source_project_fkey) — and a conversion of it to a manual statement.
func orgPageCascadeFixture(t *testing.T) (*Store, context.Context, projFixture, domain.Component, ComponentConversionTarget) {
	t.Helper()
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	c, err := st.CreateComponent(ctx, domain.Component{
		StatusPageID: f.pageOrg, Name: "Checkout", ServiceID: f.serviceID,
	}, fixtureActor)
	if err != nil {
		t.Fatalf("component: %v", err)
	}
	return st, ctx, f, c, ComponentConversionTarget{
		Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational,
	}
}

// deleteProjectSQL is DeleteProject's DELETE, run in the holder's transaction: its cascade, not the
// product function, which would wait for the holder's own lock.
const deleteProjectSQL = `DELETE FROM projects WHERE id = $1 AND org_id = $2`

// assertPageSurvived checks that the deletion took the component and left its page.
func assertPageSurvived(t *testing.T, st *Store, ctx context.Context, pageID, componentID string) {
	t.Helper()
	var pages, components int
	if err := st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM status_pages WHERE id = $1),
		       (SELECT count(*) FROM components WHERE id = $2)`, pageID, componentID).Scan(&pages, &components); err != nil {
		t.Fatalf("read page and component: %v", err)
	}
	if pages != 1 || components != 0 {
		t.Fatalf("after the deletion: %d page(s), %d component(s); want the page alive and the component gone", pages, components)
	}
}

func TestPreviewOfAComponentWhosePageIsDeletedMeanwhileIsNotFound(t *testing.T) {
	st, ctx, f, c, target := vanishFixture(t)
	op, app := convObserved(t)
	// The table, before the preview starts: the preview reads the component, then waits at its
	// first statement on status_pages.
	h := holdConvLock(t, ctx, `LOCK TABLE status_pages IN ACCESS EXCLUSIVE MODE`)
	done := startConversion(func() error {
		_, err := op.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtPreviewPageRead, done)
	h.exec(ctx, `DELETE FROM status_pages WHERE id = $1`, f.pageProj)
	h.commit(ctx)
	if err := conversionResult(t, done); !errors.Is(err, ErrNotFound) {
		t.Fatalf("preview of a component whose page was deleted between its statements: %v, want ErrNotFound", err)
	}
}

// A preview reads without locks, so the component can go between its reads while its page stays:
// deleted itself, or by its project's cascade — which also takes the bindings the plan then looks
// up. Either way the preview answers for a component that no longer exists: ErrNotFound, not a plan
// for it and not a target refusal naming a binding the cascade took with it.
func TestPreviewOfAComponentDeletedMeanwhileFromALivePageIsNotFound(t *testing.T) {
	cases := []struct {
		name    string
		fixture func(*testing.T) (*Store, context.Context, projFixture, domain.Component, ComponentConversionTarget)
		page    func(projFixture) string
		remove  func(ctx context.Context, h *convLockHolder, f projFixture, c domain.Component)
	}{
		{"the component deleted", vanishFixture,
			func(f projFixture) string { return f.pageProj },
			func(ctx context.Context, h *convLockHolder, _ projFixture, c domain.Component) {
				h.exec(ctx, `DELETE FROM components WHERE id = $1`, c.ID)
			}},
		{"its project deleted", orgPageCascadeFixture,
			func(f projFixture) string { return f.pageOrg },
			func(ctx context.Context, h *convLockHolder, f projFixture, _ domain.Component) {
				h.exec(ctx, deleteProjectSQL, f.projectID, f.orgID)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx, f, c, target := tc.fixture(t)
			op, app := convObserved(t)
			h := holdConvLock(t, ctx, `LOCK TABLE status_pages IN ACCESS EXCLUSIVE MODE`)
			done := startConversion(func() error {
				_, err := op.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
				return err
			})
			h.awaitBlockedAt(ctx, st, app, stmtPreviewPageRead, done)
			tc.remove(ctx, h, f, c)
			h.commit(ctx)
			err := conversionResult(t, done)
			assertPageSurvived(t, st, ctx, tc.page(f), c.ID)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("preview of a component deleted (%s) between its statements: %v, want ErrNotFound", tc.name, err)
			}
		})
	}
}

// Confirm, the page deleted before the tenant key-share (which reads the page and, finding none,
// shares nothing) and after it (when the tenant is shared and the page lock comes next). The
// subtest names are the phases the earlier hook named.
func TestConfirmOfAComponentWhosePageIsDeletedMeanwhileIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		phase, lock, statement string
	}{
		{"page_located", `LOCK TABLE status_pages IN ACCESS EXCLUSIVE MODE`, stmtTenantPageRead},
		{"tenant_shared", `SELECT 1 FROM status_pages WHERE id = $1 FOR UPDATE`, stmtPageLock},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			st, ctx, f, c, target := vanishFixture(t)
			plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			op, app := convObserved(t)
			var args []any
			if strings.Contains(tc.lock, "$1") {
				args = append(args, f.pageProj)
			}
			h := holdConvLock(t, ctx, tc.lock, args...)
			done := startConversion(func() error {
				_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
					plan.Revision, plan.PageGeneration, convActor)
				return err
			})
			h.awaitBlockedAt(ctx, st, app, tc.statement, done)
			h.exec(ctx, `DELETE FROM status_pages WHERE id = $1`, f.pageProj)
			h.commit(ctx)
			if err := conversionResult(t, done); !errors.Is(err, ErrNotFound) {
				t.Fatalf("confirm of a component whose page was deleted after %s: %v, want ErrNotFound", tc.phase, err)
			}
		})
	}
}

// iter-0230 round 2 P2-1: the component deleted while its page stays — DeleteComponent's own way,
// the page locked first and then the row deleted, which bumps the page's generation. The
// confirmation used to compare that generation first and answer "stale" (409) for a component that
// no longer exists. Before the tenant read (the table held) and before the page lock (the page row
// held, as DeleteComponent holds it).
func TestConfirmOfAComponentDeletedMeanwhileFromALivePageIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		phase, lock, statement string
	}{
		{"page_located", `LOCK TABLE status_pages IN ACCESS EXCLUSIVE MODE`, stmtTenantPageRead},
		{"tenant_shared", `SELECT 1 FROM status_pages WHERE id = $1 FOR UPDATE`, stmtPageLock},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			st, ctx, f, c, target := vanishFixture(t)
			plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			op, app := convObserved(t)
			var args []any
			if strings.Contains(tc.lock, "$1") {
				args = append(args, f.pageProj)
			}
			h := holdConvLock(t, ctx, tc.lock, args...)
			done := startConversion(func() error {
				_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
					plan.Revision, plan.PageGeneration, convActor)
				return err
			})
			h.awaitBlockedAt(ctx, st, app, tc.statement, done)
			h.exec(ctx, `DELETE FROM components WHERE id = $1`, c.ID)
			h.commit(ctx)
			err = conversionResult(t, done)
			assertPageSurvived(t, st, ctx, f.pageProj, c.ID)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("confirm of a component deleted from its live page after %s: %v, want ErrNotFound", tc.phase, err)
			}
		})
	}
}

// The same by a project's cascade: the component sits on the organization's page, which outlives
// the project, and is deleted with it (components_source_project_fkey), bumping that page. Only
// before the tenant key-share: once the confirmation holds the component's project FOR KEY SHARE, a
// deletion of the project waits for it.
func TestConfirmOfAComponentDeletedByItsProjectMeanwhileIsNotFound(t *testing.T) {
	st, ctx, f, c, target := orgPageCascadeFixture(t)
	plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `LOCK TABLE status_pages IN ACCESS EXCLUSIVE MODE`)
	done := startConversion(func() error {
		_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
			plan.Revision, plan.PageGeneration, convActor)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtTenantPageRead, done)
	h.exec(ctx, deleteProjectSQL, f.projectID, f.orgID)
	h.commit(ctx)
	err = conversionResult(t, done)
	assertPageSurvived(t, st, ctx, f.pageOrg, c.ID)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("confirm of a component its project's deletion took from a live page: %v, want ErrNotFound", err)
	}
}

// Under the page lock no product path removes the component: DeleteComponent and a page or project
// cascade all take the page first. A deletion that bypasses the triggers (and so never asks for the
// page) is the only way to remove it there; the UPDATE that finds no row is the same "gone meanwhile"
// and answers ErrNotFound rather than a raw "no rows". The holder key-shares nothing the confirmation
// needs before its UPDATE: it holds the component row FOR SHARE, which the UPDATE waits for.
func TestConfirmOfAComponentRemovedUnderThePageLockIsNotFound(t *testing.T) {
	st, ctx, f, c, target := vanishFixture(t)
	plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `SELECT 1 FROM components WHERE id = $1 FOR SHARE`, c.ID)
	done := startConversion(func() error {
		_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
			plan.Revision, plan.PageGeneration, convActor)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtApplyUpdate, done)
	// replica: no trigger and no foreign-key action fires, so the delete never asks for the page the
	// conversion holds. SET LOCAL: it ends with the holder's transaction.
	h.exec(ctx, `SET LOCAL session_replication_role = replica`)
	h.exec(ctx, `DELETE FROM components WHERE id = $1`, c.ID)
	h.commit(ctx)
	if err := conversionResult(t, done); !errors.Is(err, ErrNotFound) {
		t.Fatalf("confirm of a component removed under the page lock: %v, want ErrNotFound", err)
	}
}

// A target monitor deleted after the plan validated it and before the UPDATE binds it: the
// composite foreign key refuses the UPDATE. That is the target refusal the plan gives a monitor
// already gone, not a server error.
func TestConfirmWhoseTargetMonitorIsDeletedMeanwhileIsATargetRefusal(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Status line"}, fixtureActor)
	if err != nil {
		t.Fatalf("component: %v", err)
	}
	spare, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         f.projectID, Name: "payments-spare", Type: domain.MonitorHTTP,
		Target: "https://spare.example.com/", IntervalSeconds: 30, Region: "core", Enabled: true,
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	target := ComponentConversionTarget{Source: domain.ComponentSourceMonitor, MonitorID: spare.ID}
	plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `SELECT 1 FROM components WHERE id = $1 FOR SHARE`, c.ID)
	done := startConversion(func() error {
		_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
			plan.Revision, plan.PageGeneration, convActor)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtApplyUpdate, done)
	h.exec(ctx, `DELETE FROM monitors WHERE id = $1`, spare.ID)
	h.commit(ctx)
	if err := conversionResult(t, done); !errors.Is(err, ErrComponentConversionTarget) {
		t.Fatalf("confirm whose target monitor was deleted meanwhile: %v, want ErrComponentConversionTarget", err)
	}
}

// The same for a target service: its foreign key is RESTRICT on the service's side, but a service
// no component binds yet can be deleted at any moment.
func TestConfirmWhoseTargetServiceIsDeletedMeanwhileIsATargetRefusal(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Status line"}, fixtureActor)
	if err != nil {
		t.Fatalf("component: %v", err)
	}
	target := ComponentConversionTarget{Source: domain.ComponentSourceService, ServiceID: f.serviceID}
	plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `SELECT 1 FROM components WHERE id = $1 FOR SHARE`, c.ID)
	done := startConversion(func() error {
		_, err := op.ConfirmComponentConversion(ctx, f.orgID, c.ID, target,
			plan.Revision, plan.PageGeneration, convActor)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtApplyUpdate, done)
	h.exec(ctx, `DELETE FROM services WHERE id = $1`, f.serviceID)
	h.commit(ctx)
	if err := conversionResult(t, done); !errors.Is(err, ErrComponentConversionTarget) {
		t.Fatalf("confirm whose target service was deleted meanwhile: %v, want ErrComponentConversionTarget", err)
	}
}
