package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// iter-0232 round 2 (D-0297): the store halves of the round-2 items 13, 14, 15 and 16 — the
// defects 10, 11, 22 and 23 that round 1 found outside its task.

// Item 13 (defect 10): a STORED schedule whose on-call value is not a channel id is a named store
// refusal, ErrStoredOnCallNotChannel, carried by a *StoredOnCallNotChannelError that names the
// schedule; the stored value is not repeated — it may be anything, and the error reaches the logs.
func TestAStoredOnCallValueThatIsNotAChannelIsANamedRefusal(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := armedService(t, st, ctx)
	const stored = "ops-team-on-call-secret"
	var schedule string
	if err := st.pool.QueryRow(ctx, `
		INSERT INTO oncall_schedules (project_id, name, shift_seconds, anchor_at, participants)
		VALUES ($1,'legacy',86400,now(),jsonb_build_array($2::text)) RETURNING id`, f.projectID, stored).Scan(&schedule); err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only probe
	_, err = resolveServiceRecipientsTx(ctx, tx, f.projectID, schedule, time.Now())
	if !errors.Is(err, ErrStoredOnCallNotChannel) {
		t.Fatalf("resolve with a stored participant that is not a channel id: %v, want ErrStoredOnCallNotChannel", err)
	}
	if strings.Contains(err.Error(), stored) {
		t.Fatalf("the refusal repeats the stored value: %v", err)
	}
	var named *StoredOnCallNotChannelError
	if !errors.As(err, &named) || named.ScheduleID != schedule {
		t.Fatalf("the refusal %v does not name schedule %s", err, schedule)
	}
	if !strings.Contains(err.Error(), schedule) {
		t.Fatalf("the refusal's text %q does not name the schedule %s", err, schedule)
	}
	// It is not the write path's refusal: that one is the request's, answered 400.
	if errors.Is(err, ErrOnCallParticipantNotChannel) {
		t.Fatalf("a stored value was reported as the request's participant: %v", err)
	}
}

// Item 15 (defect 22): a preview whose budget runs out before it can answer — the project's
// membership lock not taken in time, or no time left for the very first statement — ends with the
// named refusal ErrPreviewTimedOut, the budget's own error still in its chain; nothing is minted.
func TestAPreviewOutOfBudgetBeforeItsFirstServiceIsANamedRefusal(t *testing.T) {
	t.Run("the membership lock held", func(t *testing.T) {
		st, ctx := declStore(t)
		f, base := sealedService(t, st, ctx)
		st.previewBudget = 500 * time.Millisecond
		blocker, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer blocker.Rollback(ctx) //nolint:errcheck // released below
		if err := lockServiceMembership(ctx, blocker, f.projectID); err != nil {
			t.Fatalf("hold membership: %v", err)
		}
		_, err = st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate, base, base.Add(2*time.Minute), monthRetention, "op")
		_ = blocker.Rollback(ctx)
		if !errors.Is(err, ErrPreviewTimedOut) {
			t.Fatalf("preview blocked on the membership lock: %v, want ErrPreviewTimedOut", err)
		}
		if !(errors.Is(err, errSliceBudget) || isStatementBudgetError(err) || errors.Is(err, context.DeadlineExceeded)) {
			t.Fatalf("the refusal %v lost the budget's own error", err)
		}
		previewsMinted(t, st, ctx, f.projectID, 0)
	})
	t.Run("no time for the first statement", func(t *testing.T) {
		st, ctx := declStore(t)
		f, base := sealedService(t, st, ctx)
		// The whole budget is the persistence reserve: the work phase has no time at all, so the
		// envelope refuses the lock statement itself without sending it.
		st.previewBudget = previewPersistReserve
		_, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate, base, base.Add(2*time.Minute), monthRetention, "op")
		if !errors.Is(err, ErrPreviewTimedOut) || !errors.Is(err, errSliceBudget) {
			t.Fatalf("preview with no work budget: %v, want ErrPreviewTimedOut over errSliceBudget", err)
		}
		previewsMinted(t, st, ctx, f.projectID, 0)
	})
	t.Run("a refusal that is not the budget's is unchanged", func(t *testing.T) {
		st, ctx := declStore(t)
		f, base := sealedService(t, st, ctx)
		st.previewBudget = 30 * time.Second // the fence answers long before; no host makes this a timeout
		// A range whose raw evidence is gone: the retention fence, not the budget.
		_, err := st.PreviewMutation(ctx, f.projectID, f.http, MutationCreate, base, base.Add(2*time.Minute), time.Minute, "op")
		if !errors.Is(err, ErrUnrecomputableRange) || errors.Is(err, ErrPreviewTimedOut) {
			t.Fatalf("preview of a purged range: %v, want ErrUnrecomputableRange and not ErrPreviewTimedOut", err)
		}
	})
}

// previewsMinted asserts how many preview tokens the project holds.
func previewsMinted(t *testing.T, st *Store, ctx context.Context, projectID string, want int) {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM maintenance_previews WHERE project_id = $1`, projectID).Scan(&n); err != nil {
		t.Fatalf("count previews: %v", err)
	}
	if n != want {
		t.Fatalf("%d preview tokens minted, want %d", n, want)
	}
}

// ── item 14 (defect 11): creates racing for one derived slug ────────────────────────────────────

// awaitBlockedByHolder returns once n backends of the observed store (app) wait, ungranted, for a
// lock the holder holds, or for the transaction of a backend that does, while running statement.
// An operation that ends first fails the test with its answer.
func awaitBlockedByHolder(t *testing.T, ctx context.Context, probe *Store, app string, holderPID int, statement string, n int, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var got int
		if err := probe.pool.QueryRow(ctx, `
			SELECT count(DISTINCT a.pid) FROM pg_stat_activity a
			 WHERE a.application_name = $1 AND a.wait_event_type = 'Lock'
			   AND $2::int = ANY (pg_blocking_pids(a.pid)) AND strpos(a.query, $3) > 0`,
			app, holderPID, statement).Scan(&got); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if got >= n {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("an operation finished (%v) before %d of them waited at %q", err, n, statement)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d operations waited at %q", got, n, statement)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// raceProject is a fresh organization and project for the slug races.
func raceProject(t *testing.T) (*Store, context.Context, string) {
	t.Helper()
	st, ctx := declStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	return st, ctx, proj.ID
}

func webMonitor(projectID string) domain.Monitor {
	return domain.Monitor{ProjectID: projectID, Name: "Web", Type: domain.MonitorHTTP,
		Target: "https://example.com/health", IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: true,
		FailureThreshold: 1, RecoveryThreshold: 1}
}

// TestTwoCreatesRacingForOneDerivedSlugBothSucceed: two creates of one name, held at their INSERT
// until BOTH have resolved the same free slug — the free base, and with the base taken the same free
// counter slug. The second to insert met the first's row in the unique index and failed (23505); it
// takes the next free slug now, and both creates succeed.
func TestTwoCreatesRacingForOneDerivedSlugBothSucceed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		taken []string // slugs present before the race
		want  []string // the two racers' slugs, in either order
	}{
		{"the free base", nil, []string{"web", "web-1"}},
		{"a free counter slug", []string{"web"}, []string{"web-1", "web-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx, projectID := raceProject(t)
			for range tc.taken {
				if _, err := st.CreateMonitorWithLinksByPrincipal(ctx, webMonitor(projectID), MonitorLinks{}, fixtureActor); err != nil {
					t.Fatalf("the monitor before the race: %v", err)
				}
			}
			op, app := convObserved(t)
			h := holdConvLock(t, ctx, `LOCK TABLE monitors IN SHARE MODE`)
			type answer struct {
				m   domain.Monitor
				err error
			}
			answers := make(chan answer, 2)
			done := make(chan error, 2)
			for range 2 {
				go func() {
					m, err := op.CreateMonitorWithLinksByPrincipal(ctx, webMonitor(projectID), MonitorLinks{}, fixtureActor)
					answers <- answer{m, err}
					done <- err
				}()
			}
			// Both have resolved their slug — a read the holder's SHARE lock does not block — and
			// wait at the INSERT the lock does.
			awaitBlockedByHolder(t, ctx, st, app, h.pid, "INSERT INTO monitors", 2, done)
			h.commit(ctx)
			got := map[string]bool{}
			for range 2 {
				select {
				case a := <-answers:
					if a.err != nil {
						t.Fatalf("a create racing for the same derived slug: %v", a.err)
					}
					got[a.m.Slug] = true
				case <-time.After(30 * time.Second):
					t.Fatal("a create did not finish after the lock was released")
				}
			}
			for _, s := range tc.want {
				if !got[s] {
					t.Fatalf("the racers got the slugs %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestACreateRacingAFileApplyForOneSlugTakesTheNextFreeOne: a file apply inserts the monitor of uid
// "web" (its slug, explicitly) and is held before it commits; a create of the name "Web" resolves
// the same slug — the apply's row is not visible to it yet — and its INSERT waits on the apply's
// transaction. The apply commits; the create takes the next free slug instead of failing.
func TestACreateRacingAFileApplyForOneSlugTakesTheNextFreeOne(t *testing.T) {
	st, ctx, projectID := raceProject(t)
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `LOCK TABLE managed_monitors IN SHARE MODE`)
	dp, err := fileprovider.Decode([]byte(`
format: 1
organization: acme
project: payments
monitors:
  web:
    name: Web
    type: http
    target: https://example.com/health
    interval: 60s
`), config.ProviderScopeConfig{Type: config.ProviderScopeInstance})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	applied := make(chan error, 1)
	go func() {
		_, err := op.ApplyFileManagedBundleForTest(ctx, "platform", dp, "acme-payments.yaml", 0, 0, true)
		applied <- err
	}()
	// The apply has inserted its monitor and waits, uncommitted, at its provenance row.
	awaitBlockedByHolder(t, ctx, st, app, h.pid, "INSERT INTO managed_monitors", 1, applied)
	var applyPID int
	if err := st.pool.QueryRow(ctx, `
		SELECT pid FROM pg_stat_activity WHERE application_name = $1 AND strpos(query, 'INSERT INTO managed_monitors') > 0`,
		app).Scan(&applyPID); err != nil {
		t.Fatalf("the apply's backend: %v", err)
	}
	created := make(chan error, 1)
	var m domain.Monitor
	go func() {
		var err error
		m, err = op.CreateMonitorWithLinksByPrincipal(ctx, webMonitor(projectID), MonitorLinks{}, fixtureActor)
		created <- err
	}()
	// The create's INSERT waits on the apply's uncommitted row of the same slug.
	awaitBlockedByHolder(t, ctx, st, app, applyPID, "INSERT INTO monitors", 1, created)
	h.commit(ctx)
	for _, ch := range []chan error{applied, created} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("the apply or the create racing it: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the apply or the create did not finish after the lock was released")
		}
	}
	if m.Slug != "web-1" {
		t.Fatalf("the create racing the apply got the slug %q, want web-1", m.Slug)
	}
}
