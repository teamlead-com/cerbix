package store

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// iter-0232 round 5, item 7 (P1-1): every path that locks more than one row of `monitors` takes them
// in the one order lock_order.go describes ("Rows of monitors"). Each PAIR of those paths — and each
// path against itself — runs here in both orders over one world, forced into the interleaving that
// closes a cycle under a different order: a HOLDER transaction takes the first path's PAUSE row, a
// monitor row that path locks in the middle of its row locks; the first path queues behind it
// (holding what it took before); the second path starts and either queues (directly, or behind the
// first) or finishes; then the holder lets go. Before the order was one, the edit and the secret
// rotation, the edit and the secret rename, and the edit and the conversion each closed a cycle here:
// 40P01, which the API answered 500.
//
// A pair passes when neither path answers 40P01 — or any error but the typed refusals its row names,
// each a 4xx of the API — and no retrying door ran twice. A new path is one row of lockOrderPaths.
//
// Round 8 (step 3, P2-3) adds an escalation policy and an on-call rotation to the world: refs[0],
// refs[1] and the composite name the policy, and the UI service and the bundle's service name both;
// the bundle's second version changes its service's paging, so the apply writes that service twice
// and checks its owner's keys again. Their deletions are two more paths.

// lockOrderWorld is one project every path acts on. refs are four monitors that reference the secret,
// in ascending id order; the roles below are chosen by that order, so the cycles the old orders
// closed are forced on every run whatever ids the database hands out.
type lockOrderWorld struct {
	st     *Store
	lt     lockOrderTenant
	refs   [4]domain.Monitor // reference the secret "app-db"; refs[0] < refs[1] < refs[2] < refs[3]
	spacer domain.Monitor    // an HTTP monitor, a parent of the edit
	// composite's children are refs[1] and refs[3].
	composite domain.Monitor
	// service is a UI service declaring refs[0] and refs[2].
	service string
	channel string
	// fileB is the monitor of the bundle's uid "f-b"; bundle2 the bundle the file path applies, as
	// provider.
	fileB    string
	bundle2  *fileprovider.DesiredProject
	provider string
	// policy names refs[0], refs[1] and the composite (policyMonitors) and both services; rotation names
	// both services. fileService is the bundle's service.
	policy, rotation, fileService string
	policyMonitors                []string
}

// lockOrderPath is one row: what the path does in the world, the row it is paused at, and the typed
// refusals it may answer when the other path won the race.
type lockOrderPath struct {
	name string
	// run's note says what the path did when it answered nil, where that is not evident (how many
	// reminders a renotify pass sent); "" for the others.
	run      func(ctx context.Context, w *lockOrderWorld) (string, error)
	pause    func(w *lockOrderWorld) lockOrderHold
	refusals []error
	// renotify: the path is a pass over every due monitor of the database, not of its world. Its
	// pairs run one at a time, in worlds whose monitors only they make due (lockOrderWorld.due).
	renotify bool
}

// noNote is a path's answer with no note.
func noNote(err error) (string, error) { return "", err }

var lockOrderPaths = []lockOrderPath{
	// The edit: a PATCH of refs[3] with depends_on — the spacer, refs[0] and the composite.
	{"edit", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		parents := []string{w.spacer.ID, w.refs[0].ID, w.composite.ID}
		_, err := w.st.UpdateMonitorByPrincipal(ctx, w.refs[3], w.lt.actor, false, &parents)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold {
		return holdMonitor(minID(w.spacer.ID, w.refs[0].ID, w.composite.ID))
	}, []error{ErrDependencyForeign, ErrNotFound}, false},
	// The create: a monitor with two parents and a channel.
	{"create", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		_, err := w.st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: w.lt.project,
			Name: "created", Type: domain.MonitorHTTP, Target: "https://created.example.com/", IntervalSeconds: 60,
			Region: domain.DefaultRegion, Enabled: true},
			MonitorLinks{DependsOn: []string{w.refs[0].ID, w.refs[2].ID}, NotificationChannelIDs: []string{w.channel}}, w.lt.actor)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[2].ID) }, []error{ErrDependencyForeign}, false},
	// The set create (CreateMonitorSetByPrincipal): three HTTP members — the first depends on refs[2],
	// the second on refs[0] — and the quorum composite over them, which depends on refs[3] and links the
	// channel. Monitor after monitor, its parents came in the members' order, not in id order.
	{"set create", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		members := make([]MonitorDraft, 0, 3)
		for i, region := range []string{"eu", "us", "ap"} {
			m := domain.Monitor{RecoveryThreshold: 1, ProjectID: w.lt.project, Name: "set @ " + region, Type: domain.MonitorHTTP,
				Target: "https://set.example.com/", IntervalSeconds: 60, Region: region, Enabled: true}
			d := MonitorDraft{Monitor: m}
			switch i {
			case 0:
				d.Links.DependsOn = []string{w.refs[2].ID}
			case 1:
				d.Links.DependsOn = []string{w.refs[0].ID}
			}
			members = append(members, d)
		}
		composite := MonitorDraft{
			Monitor: domain.Monitor{RecoveryThreshold: 1, ProjectID: w.lt.project, Name: "set", Type: domain.MonitorComposite,
				IntervalSeconds: 60, Region: domain.DefaultRegion, Enabled: true, Config: map[string]string{"mode": "quorum", "quorum": "2"}},
			Links: MonitorLinks{DependsOn: []string{w.refs[3].ID}, NotificationChannelIDs: []string{w.channel}},
		}
		_, _, err := w.st.CreateMonitorSetByPrincipal(ctx, members, composite, w.lt.actor)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[3].ID) }, []error{ErrDependencyForeign}, false},
	// The delete: refs[2], which the UI service declares beside refs[0]. One attempt, not the retrying
	// door: a retry would hide a 40P01 (assertNoDeadlockRetry catches a door that retried anyway).
	{"delete", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		return noNote(w.st.deleteMonitorByPrincipalOnce(ctx, w.refs[2].ID, w.lt.actor))
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[0].ID) }, []error{ErrNotFound}, false},
	// The secret's rotation and its rename: every monitor that references it, FOR UPDATE.
	{"secret rotation", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		value := "rotated"
		_, _, _, err := w.st.UpdateProjectSecret(ctx, w.lt.secret, w.lt.project, "app-db", nil, &value)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[1].ID) }, []error{ErrNotFound}, false},
	{"secret rename", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		name := "app-db-renamed"
		_, _, _, err := w.st.UpdateProjectSecret(ctx, w.lt.secret, w.lt.project, "app-db", &name, nil)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[1].ID) }, []error{ErrNotFound}, false},
	// The conversion of the composite into a service.
	{"convert", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		_, err := w.st.ConvertCompositeToService(ctx, w.lt.project, w.composite.ID, []string{w.refs[1].ID, w.refs[3].ID}, w.lt.graph)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[1].ID) }, nil, false},
	// A declaration of the UI service: refs[0], refs[2] and refs[3].
	{"declaration", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		members := []string{w.refs[0].ID, w.refs[2].ID, w.refs[3].ID}
		_, _, err := w.st.PutServiceDeclaration(ctx, w.lt.project, w.service, domain.ServiceDeclaration{
			Monitors: members, SLI: members}, 1, DeclarationOptions{CreatedBy: "lock order"}, fixtureActor)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[2].ID) }, []error{ErrRevisionConflict}, false},
	// The file provider's apply of a changed bundle: both its monitors change, one comes to depend on
	// the other, and its service declares refs[0] and refs[3] beside them.
	{"file apply", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		_, err := w.st.ApplyFileManagedBundleForTest(ctx, w.provider, w.bundle2, "/bundles/lo.yaml", time.Hour, 100, true)
		return noNote(err)
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.fileB) }, []error{ErrServiceOwnerUnknown}, false},
	// The renotify pass (EnqueueRenotifyReminders): every due monitor of the database FOR UPDATE —
	// here refs[1] and refs[3], made due in the order refs[3], refs[1] (lockOrderWorld.due). It is
	// paused at refs[3], the higher of the two.
	{"renotify", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		n, err := w.st.EnqueueRenotifyReminders(ctx)
		return fmt.Sprintf("%d reminders", n), err
	}, func(w *lockOrderWorld) lockOrderHold { return holdMonitor(w.refs[3].ID) }, nil, true},
	// The deletion of the policy (round 8): refs[0], refs[1] and the composite, then both services, FOR
	// NO KEY UPDATE, then the policy. It is paused at the highest of its monitors.
	{"policy delete", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		return noNote(w.st.DeleteEscalationPolicy(ctx, w.policy))
	}, func(w *lockOrderWorld) lockOrderHold {
		return holdMonitor(maxID(w.policyMonitors...))
	}, []error{ErrNotFound}, false},
	// The deletion of the rotation (round 8): both services FOR NO KEY UPDATE, then the rotation. It is
	// paused at the higher of the two.
	{"rotation delete", func(ctx context.Context, w *lockOrderWorld) (string, error) {
		return noNote(w.st.DeleteOnCallSchedule(ctx, w.rotation))
	}, func(w *lockOrderWorld) lockOrderHold {
		return holdService(maxID(w.service, w.fileService))
	}, []error{ErrNotFound}, false},
}

// lockOrderBundle is the world's bundle: two monitors and a service that declares them and the UI
// monitors named by declared (slugs), whose owner names the world's policy ("ladder") and rotation
// ("rota"); the dependent (second) version also declares the service's paging.
func lockOrderBundle(t *testing.T, org, version string, dependent bool, declared ...string) *fileprovider.DesiredProject {
	t.Helper()
	dep, alerting := "", ""
	if dependent {
		dep = "\n    depends_on: [f-a]"
		alerting = "\n    alerting:\n      confirm_evaluations: 3"
	}
	members := append([]string{"f-a", "f-b"}, declared...)
	y := fmt.Sprintf(`format: 2
organization: %[4]s
project: lo-p
monitors:
  f-a:
    name: File A
    type: http
    target: https://fa.example.com/%[1]s
    interval: 60s
  f-b:
    name: File B
    type: http
    target: https://fb.example.com/%[1]s
    interval: 60s%[2]s
services:
  file-svc:
    name: File service
    owner:
      escalation_policy: ladder
      oncall_schedule: rota
    monitors: [%[3]s]
    sli: [%[3]s]%[5]s
`, version, dep, strings.Join(members, ", "), org, alerting)
	dp, err := fileprovider.Decode([]byte(y), config.ProviderScopeConfig{Type: "instance"})
	if err != nil {
		t.Fatalf("decode the bundle: %v", err)
	}
	return dp
}

// newLockOrderWorld builds world n in a project of its own: the subtests share one store (a store
// per subtest spent most of the matrix's time on migrating and truncating), so every name that is
// unique in the database carries n.
func newLockOrderWorld(t *testing.T, st *Store, ctx context.Context, n int, due bool) *lockOrderWorld {
	t.Helper()
	org, err := st.CreateOrganization(ctx, fmt.Sprintf("lo-%d", n), "Lock order")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "lo-p", "Lock order project")
	if err != nil {
		t.Fatal(err)
	}
	email := fmt.Sprintf("lock-order-%d@example.com", n)
	user := phoneUser(t, st, ctx, email)
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: user, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w := &lockOrderWorld{st: st, provider: fmt.Sprintf("lock-order-%d", n), lt: lockOrderTenant{org: org.ID, project: proj.ID, user: user,
		actor: AuditActor{ActorUserID: user, Label: email}, gate: GateActor{ActorUserID: user, Label: email},
		alert: AlertActor{ActorUserID: user}, graph: GraphActor{UserID: user, Label: email}, secret: SecretActor{ActorUserID: user}}}
	if _, err := st.CreateProjectSecret(ctx, w.lt.secret, w.lt.project, "app-db", "s3cret"); err != nil {
		t.Fatal(err)
	}
	refs := make([]domain.Monitor, 0, 4)
	for i := 0; i < 4; i++ {
		refs = append(refs, createRefMonitor(t, st, ctx, w.lt.project, fmt.Sprintf("ref-%d", i), "app-db", true))
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	copy(w.refs[:], refs)
	w.spacer = newLockOrderMonitor(t, st, ctx, w.lt.project, "spacer")
	w.composite = newComposite(t, st, ctx, w.lt.project, "Edge", "all", "", []string{w.refs[1].ID, w.refs[3].ID})
	svc := newLockOrderService(t, st, ctx, w.lt.project, "checkout")
	w.service = svc.ID
	if _, _, err := st.PutServiceDeclaration(ctx, w.lt.project, svc.ID, domain.ServiceDeclaration{
		Monitors: []string{w.refs[0].ID, w.refs[2].ID}, SLI: []string{w.refs[0].ID, w.refs[2].ID},
	}, 0, DeclarationOptions{CreatedBy: "lock order"}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: w.lt.project, Type: domain.ChannelSlack,
		Name: "ops", Config: map[string]string{"url": "https://hooks.example/ops"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	w.channel = ch.ID
	policy, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: w.lt.project, Name: "ladder",
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
	if err != nil {
		t.Fatal(err)
	}
	rotation, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{ProjectID: w.lt.project, Name: "rota", ShiftSeconds: 3600,
		AnchorAt: time.Now().UTC().Truncate(time.Hour), Participants: []string{ch.ID}})
	if err != nil {
		t.Fatal(err)
	}
	w.policy, w.rotation = policy.ID, rotation.ID
	w.policyMonitors = []string{w.refs[0].ID, w.refs[1].ID, w.composite.ID}
	if _, err := st.pool.Exec(ctx, `UPDATE monitors SET escalation_policy_id = $2 WHERE id = ANY($1::uuid[])`,
		w.policyMonitors, w.policy); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*domain.Monitor{&w.refs[0], &w.refs[1], &w.composite} {
		m.EscalationPolicyID = w.policy
	}
	if _, err := st.pool.Exec(ctx, `UPDATE services SET escalation_policy_id = $2, oncall_schedule_id = $3 WHERE id = $1`,
		w.service, w.policy, w.rotation); err != nil {
		t.Fatal(err)
	}
	// The fixture's apply writes a service and its epoch, so it bumps the metric counter
	// service_metric_events (epoch_fanout): ONE row for the whole database, which every other world's
	// declarations and applies bump too. On a loaded host its 10 s lock bound can run out behind them —
	// the bounded refusal a file provider retries on its next reconcile, and so does the fixture.
	for try := 1; ; try++ {
		_, err := st.ApplyFileManagedBundleForTest(ctx, w.provider, lockOrderBundle(t, org.Slug, "v1", false, w.refs[0].Slug),
			"/bundles/lo.yaml", time.Hour, 100, true)
		if err == nil {
			break
		}
		if pgErrCode(err) != "55P03" || try == 5 {
			t.Fatalf("the first apply (try %d): %v", try, err)
		}
	}
	if err := st.pool.QueryRow(ctx, `SELECT monitor_id::text FROM managed_monitors WHERE provider_id = $1 AND source_uid = 'f-b'`,
		w.provider).Scan(&w.fileB); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `SELECT service_id::text FROM managed_services WHERE provider_id = $1`,
		w.provider).Scan(&w.fileService); err != nil {
		t.Fatal(err)
	}
	w.bundle2 = lockOrderBundle(t, org.Slug, "v2", true, w.refs[0].Slug, w.refs[3].Slug)
	if due {
		// refs[3], then refs[1]: down past their renotify interval, one statement each, so the newer
		// row versions lie in the heap in that order — the order a pass without ORDER BY met them in.
		for _, m := range []domain.Monitor{w.refs[3], w.refs[1]} {
			if _, err := st.pool.Exec(ctx, `UPDATE monitors SET status = 'down', renotify_seconds = 60,
				       last_notified_at = now() - interval '1 hour', consecutive_successes = 0
				 WHERE id = $1`, m.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	return w
}

// undue ends a world's renotify state, so no later pass reaches its monitors.
func (w *lockOrderWorld) undue(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := w.st.pool.Exec(ctx, `UPDATE monitors SET renotify_seconds = 0 WHERE project_id = $1`, w.lt.project); err != nil {
		t.Fatal(err)
	}
}

func minID(ids ...string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return sorted[0]
}

func maxID(ids ...string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return sorted[len(sorted)-1]
}

// The pairs run four at a time, each in a project of its own: a world takes about two seconds to
// build under -race. Nothing a pair locks is another pair's, except rows of step 5 every path takes
// last (the metric counters), which only make a pair wait. A pair holds up to four connections at once
// (the holder, both paths, the probe), so the store's pool is sized for all of them: with the pool's
// floor of 12, a path of one pair waited for a connection of another pair's, not for a lock, while the
// paused path's own lock_timeout ran (the file apply's 10 s).
const lockOrderParallelPairs = 4

func TestMonitorRowWritersDoNotDeadlockWithEachOther(t *testing.T) {
	serviceSchemaStore(t) // migrated and emptied
	ctx := raceCtx(t)
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	st, err := Open(ctx, dsn+sep+fmt.Sprintf("pool_max_conns=%d", 4*lockOrderParallelPairs+poolMaxConnsFloor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	withSecrets(t, st)
	// A bounded refusal (lockBoundedPaths) can hide no deadlock only while the server breaks a cycle
	// before the bound ends.
	var deadlockMS float64
	if err := st.pool.QueryRow(ctx, `SELECT extract(epoch FROM current_setting('deadlock_timeout')::interval) * 1000`).
		Scan(&deadlockMS); err != nil {
		t.Fatal(err)
	}
	for name, bound := range lockBoundedPaths {
		if time.Duration(deadlockMS)*time.Millisecond >= bound {
			t.Fatalf("deadlock_timeout %vms is not below %s's lock bound %v: a 55P03 could stand for a cycle", deadlockMS, name, bound)
		}
	}
	// The store's retry seam is one for all pairs: installed once, read once all of them ended.
	attempts := countAttempts(t, st)
	slots := make(chan struct{}, lockOrderParallelPairs)
	grid := newPairGrid()
	t.Run("pairs", func(t *testing.T) {
		n := 0
		for i, first := range lockOrderPaths {
			for j, second := range lockOrderPaths {
				if j < i {
					continue
				}
				orders := [][2]lockOrderPath{{first, second}}
				if i != j {
					orders = append(orders, [2]lockOrderPath{second, first})
				}
				for _, o := range orders {
					first, second := o[0], o[1]
					n++
					n := n
					// A pair with the renotify pass runs alone, before the others start (they are
					// parallel, and a parallel subtest waits for this function to return).
					serial := first.renotify || second.renotify
					t.Run(first.name+" first, "+second.name+" second", func(t *testing.T) {
						if !serial {
							t.Parallel()
							slots <- struct{}{}
							defer func() { <-slots }()
						}
						ctx := raceCtx(t)
						w := newLockOrderWorld(t, st, ctx, n, serial)
						if serial {
							defer w.undue(t, ctx)
						}
						var fnote, snote string
						ferr, serr := forcePairRace(t, st, ctx, first.pause(w),
							func(ctx context.Context) (err error) { fnote, err = first.run(ctx, w); return err },
							func(ctx context.Context) (err error) { snote, err = second.run(ctx, w); return err })
						fans := boundedAnswer(t, ctx, w, first, ferr, fnote)
						sans := boundedAnswer(t, ctx, w, second, serr, snote)
						grid.put(first.name, second.name, fans, sans)
						assertLockOrderAnswer(t, first, ferr)
						assertLockOrderAnswer(t, second, serr)
						t.Logf("%s: %s; %s: %s", first.name, fans, second.name, sans)
					})
				}
			}
		}
	})
	names := make([]string, 0, len(lockOrderPaths))
	for _, p := range lockOrderPaths {
		names = append(names, p.name)
	}
	grid.log(t, names, fmt.Sprintf("highest attempt of a retrying door: %d", attempts.Load()))
	assertNoDeadlockRetry(t, attempts)
}

// lockBoundedPaths are the paths that run under a product lock bound — the file apply's lock_timeout,
// applyLockBound (the test door ApplyFileManagedBundleForTest sets the same 10 s). Every other path of
// the matrix waits without a bound.
var lockBoundedPaths = map[string]time.Duration{"file apply": applyLockBound}

// A lock-bounded path may answer 55P03: on a loaded host its bound can run out while it waits behind a
// transaction that is slow but running — the other path of its pair, itself released by the holder
// moments before, or another world's transaction on a row every world shares (the metric counter
// service_metric_events). That is the bounded refusal the product gives: the file provider records
// the attempt, keeps the last-known-good and applies again on its next reconcile
// (fileprovider/runtime/provider.go). It hides no deadlock: the test asserts deadlock_timeout is
// below the bound, so a cycle the path is part of is broken with 40P01 before the bound ends — and
// 40P01 still fails the pair. The rule, precisely: 55P03 is accepted from a path of lockBoundedPaths
// only, and only when that path, run again with the pair over — as its next reconcile would, at most
// three times — answers nil or one of its typed refusals; the cell records each retry after the
// refusal. 55P03 from any other path, or a retry that answers anything else, fails.
func boundedAnswer(t *testing.T, ctx context.Context, w *lockOrderWorld, p lockOrderPath, err error, note string) string {
	t.Helper()
	answer := pairAnswer(err, note)
	if _, bounded := lockBoundedPaths[p.name]; !bounded || pgErrCode(err) != "55P03" {
		return answer
	}
	for try := 1; ; try++ {
		rnote, rerr := p.run(ctx, w)
		answer += fmt.Sprintf(" → its retry %d: %s", try, pairAnswer(rerr, rnote))
		if pgErrCode(rerr) != "55P03" || try == 3 {
			assertPathAnswer(t, p.name+"'s retry", p.refusals, rerr)
			return answer
		}
	}
}

func assertLockOrderAnswer(t *testing.T, p lockOrderPath, err error) {
	t.Helper()
	if _, bounded := lockBoundedPaths[p.name]; bounded && pgErrCode(err) == "55P03" {
		return // a bounded refusal whose retry boundedAnswer has judged
	}
	assertPathAnswer(t, p.name, p.refusals, err)
}

// forcePairRace: the holder takes hold; first starts and must queue behind it; second starts and
// either queues (behind the holder or behind first) or finishes on its own; then the holder lets go.
// It returns both answers.
func forcePairRace(t *testing.T, st *Store, ctx context.Context, hold lockOrderHold, first, second func(ctx context.Context) error) (error, error) {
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
	firstDone := make(chan error, 1)
	go func() { firstDone <- first(ctx) }()
	if ok, err := waitForBlockedBy(st, ctx, pid, 1, firstDone); err != nil || !ok {
		_ = holder.Rollback(ctx)
		t.Fatalf("the first path never queued behind the holder (%v; it answered %v): the interleaving was not forced", err, <-firstDone)
	}
	secondDone := make(chan error, 1)
	go func() { secondDone <- second(ctx) }()
	if _, err := waitForBlockedBy(st, ctx, pid, 2, secondDone); err != nil {
		t.Fatal(err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	return <-firstDone, <-secondDone
}

// The conversion reads the composite's children before its lock pass and again under it (iter-0232
// round 5). Here an edit adds a child between the two: run 1 queues at a child held by h1 holding no
// monitor, the edit commits the new child set, h1 lets go — and the conversion must run again with the
// new children in its pass. The new child is held by h3 and is below the composite: the second run
// waits there BEFORE the composite, which stays free; a run that went on with the old pass would hold
// the composite and wait for the new child out of order (liveChildrenTx). Once h3 lets go, the service
// declares all three children.
func TestAConversionRunsAgainWhenTheChildrenChangeBeforeItsLocks(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := raceCtx(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	// The children are the three lowest of ten monitors, and the composite is above all three: created
	// again until its id is.
	var pool []domain.Monitor
	for i := 0; i < 10; i++ {
		pool = append(pool, newChild(t, st, ctx, lt.project, fmt.Sprintf("kid-%d", i), domain.DefaultRegion))
	}
	sort.Slice(pool, func(i, j int) bool { return pool[i].ID < pool[j].ID })
	kids := pool[:3]
	var comp domain.Monitor
	for i := 0; ; i++ {
		comp = newComposite(t, st, ctx, lt.project, fmt.Sprintf("Edge %d", i), "all", "", []string{kids[0].ID, kids[1].ID})
		if comp.ID > kids[2].ID {
			break
		}
		if i == 50 {
			t.Fatal("no composite above its children in 50 tries")
		}
	}
	hold := func(id string) (pgxTxHolder, int) {
		h, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Rollback(context.Background()) })
		var pid, one int
		if err := h.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if err := h.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, id).Scan(&one); err != nil {
			t.Fatal(err)
		}
		return h, pid
	}
	low := kids[0]
	h1, pid1 := hold(low.ID)
	h3, pid3 := hold(kids[2].ID)

	converted := make(chan error, 1)
	var got CompositeConversion
	go func() {
		var err error
		got, err = st.ConvertCompositeToService(ctx, lt.project, comp.ID, []string{kids[0].ID}, lt.graph)
		converted <- err
	}()
	if ok, err := waitForBlockedBy(st, ctx, pid1, 1, converted); err != nil || !ok {
		t.Fatalf("the conversion never queued at the first child (%v)", err)
	}
	// The edit commits a third child while the conversion waits holding no monitor.
	edited := comp
	edited.Config = map[string]string{"children": kids[0].ID + "," + kids[1].ID + "," + kids[2].ID, "mode": "all"}
	if _, err := st.UpdateMonitorByPrincipal(ctx, edited, lt.actor, true, nil); err != nil {
		t.Fatalf("the edit of the composite: %v", err)
	}
	if err := h1.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := waitForBlockedBy(st, ctx, pid3, 1, converted); err != nil || !ok {
		t.Fatalf("the conversion never queued at the new child (%v)", err)
	}
	probe, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, probeErr := probe.Exec(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE NOWAIT`, comp.ID)
	_ = probe.Rollback(ctx)
	if probeErr != nil {
		_ = h3.Rollback(ctx)
		<-converted
		t.Fatalf("waiting for the new child, the conversion holds the composite — it locked a child after its pass: %v", probeErr)
	}
	if err := h3.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-converted; err != nil {
		t.Fatalf("the conversion answered %v", err)
	}
	detail, err := st.ServiceDetail(ctx, lt.project, got.Service.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Declaration.Monitors) != 3 {
		t.Fatalf("the service declares %v, want the three children", detail.Declaration.Monitors)
	}
}

type pgxTxHolder interface {
	Rollback(ctx context.Context) error
}
