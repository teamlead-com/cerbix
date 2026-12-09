package store

import (
	"context"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 5 (round 4's open defect 1): recording a check result judges maintenance at a clock
// read AFTER the monitor's row lock is held, not at its transaction's start. Every result path takes
// the row lock in a statement of its own and may wait there for a concurrent writer; a window archived
// during that wait (cancel_effective_at = the archiver's statement clock) has ended before the flip
// commits, and one that starts during the wait has begun. Judged at the transaction's start, the first
// was still "in maintenance" — the DOWN suppressed and no reconcile owed — and the second not yet.
//
// Each case forces the wait with a HOLDER transaction that holds the monitor FOR UPDATE: the result
// path queues behind it (pg_blocking_pids), the window changes and commits, then the holder lets go.
func TestAResultJudgesMaintenanceAfterTheMonitorsRowLock(t *testing.T) {
	type path struct {
		name string
		push bool
		// record runs the path once with a DOWN result and answers whether the flip was suppressed
		// and the status it left.
		record func(ctx context.Context, st *Store, m domain.Monitor) (suppressed bool, cur domain.MonitorStatus, err error)
	}
	paths := []path{
		{"RecordCheckStatus", false, func(ctx context.Context, st *Store, m domain.Monitor) (bool, domain.MonitorStatus, error) {
			_, cur, suppressed, err := st.RecordCheckStatus(ctx, m.ID, false)
			return suppressed, cur, err
		}},
		{"RecordScheduledResult", false, func(ctx context.Context, st *Store, m domain.Monitor) (bool, domain.MonitorStatus, error) {
			o, err := st.RecordScheduledResult(ctx, domain.Heartbeat{MonitorID: m.ID, Ts: time.Now(), Up: false,
				Msg: "boom", ExecutionRevision: m.ExecutionRevision})
			return o.Suppressed, o.Cur, err
		}},
		{"RecordPushResult", true, func(ctx context.Context, st *Store, m domain.Monitor) (bool, domain.MonitorStatus, error) {
			o, err := st.RecordPushResult(ctx, m.ID, false, "boom", time.Now(), time.Time{})
			return o.Suppressed, o.Cur, err
		}},
		{"RecordDeadmanResult", true, func(ctx context.Context, st *Store, m domain.Monitor) (bool, domain.MonitorStatus, error) {
			o, err := st.RecordDeadmanResult(ctx, m.ID, m.ExecutionRevision, time.Now().Add(time.Hour))
			return o.Suppressed, o.Cur, err
		}},
	}
	changes := []struct {
		name string
		// before prepares the window that exists when the result starts; during changes it while the
		// result waits for the row lock.
		before, during func(t *testing.T, st *Store, ctx context.Context, projectID, monitorID, windowID string) string
		wantSuppressed bool
	}{
		{"a window archived during the wait has ended",
			func(t *testing.T, st *Store, ctx context.Context, projectID, monitorID, _ string) string {
				var id string
				if err := st.pool.QueryRow(ctx, `INSERT INTO maintenance_windows (project_id, monitor_id, starts_at, ends_at, reason)
					 VALUES ($1, $2, now() - interval '1 minute', now() + interval '1 hour', 'clock test') RETURNING id::text`,
					projectID, monitorID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			},
			func(t *testing.T, st *Store, ctx context.Context, projectID, _, windowID string) string {
				if err := st.ArchiveMaintenanceWindow(ctx, projectID, windowID, fixtureActor); err != nil {
					t.Fatal(err)
				}
				return windowID
			}, false},
		{"a window that starts during the wait has begun",
			func(*testing.T, *Store, context.Context, string, string, string) string { return "" },
			func(t *testing.T, st *Store, ctx context.Context, projectID, monitorID, _ string) string {
				var id string
				if err := st.pool.QueryRow(ctx, `INSERT INTO maintenance_windows (project_id, monitor_id, starts_at, ends_at, reason)
					 VALUES ($1, $2, statement_timestamp(), statement_timestamp() + interval '1 hour', 'clock test') RETURNING id::text`,
					projectID, monitorID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}, true},
	}
	for _, p := range paths {
		for _, c := range changes {
			t.Run(p.name+"/"+c.name, func(t *testing.T) {
				st, _ := serviceSchemaStore(t)
				ctx := raceCtx(t)
				lt := newLockOrderTenant(t, st, ctx, "")
				m := domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: "clock", IntervalSeconds: 60,
					FailureThreshold: 1, Region: domain.DefaultRegion, Enabled: true}
				if p.push {
					m.Type = domain.MonitorPush
				} else {
					m.Type, m.Target = domain.MonitorHTTP, "https://clock.example.com/"
				}
				m, err := st.CreateMonitor(ctx, m)
				if err != nil {
					t.Fatal(err)
				}
				windowID := c.before(t, st, ctx, lt.project, m.ID, "")

				holder, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = holder.Rollback(ctx) }()
				var pid, one int
				if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					t.Fatal(err)
				}
				if err := holder.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, m.ID).Scan(&one); err != nil {
					t.Fatal(err)
				}
				type answer struct {
					suppressed bool
					cur        domain.MonitorStatus
					err        error
				}
				done := make(chan answer, 1)
				errs := make(chan error, 1)
				go func() {
					s, cur, err := p.record(ctx, st, m)
					done <- answer{s, cur, err}
					errs <- err
				}()
				if ok, err := waitForBlockedBy(st, ctx, pid, 1, errs); err != nil || !ok {
					_ = holder.Rollback(ctx)
					t.Fatalf("the result never queued behind the holder (%v, answered %+v): the interleaving was not forced", err, <-done)
				}
				c.during(t, st, ctx, lt.project, m.ID, windowID)
				if err := holder.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				a := <-done
				if a.err != nil {
					t.Fatal(a.err)
				}
				if a.cur != domain.StatusDown {
					t.Fatalf("the result left the monitor %s, want down", a.cur)
				}
				if a.suppressed != c.wantSuppressed {
					t.Fatalf("the flip was judged suppressed=%v, want %v: maintenance was judged at the result's start, not after its row lock",
						a.suppressed, c.wantSuppressed)
				}
				// A DOWN outside maintenance owes the reconciler its incident; one inside owes nothing.
				if r := incidentDueOf(t, st, ctx, m.ID); (r.seq != nil) == c.wantSuppressed {
					t.Fatalf("after the flip the monitor owes %v, want a debt %v", r.seq, !c.wantSuppressed)
				}
			})
		}
	}
}
