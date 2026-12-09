package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 6, follow-up 1: the leader's passes over the whole database — the renotify pass
// (monitors), the escalation pass (incidents) — take their rows in id order across tenants, and a
// deletion of a project or an organization takes the same tables' rows through its cascade, in the
// cascade's own order (the heap's). A pass that held a lower row of the deleted project and waited
// for a row of another tenant met a deletion that held a higher row of the project and waited for the
// lower: 40P01. Both passes now take their rows' tenants FOR KEY SHARE first (lock_order.go, step 2),
// so a deletion and a pass meet at the tenant's row, holding nothing below it.
//
// The world: organization A's project holds two due monitors and two escalating monitors with an
// open incident each; organization B's project holds one of each. Each pair of A's rows lies in the
// order of the cascade's scan with its HIGHER id first (re-created until it does: the monitors in the
// heap and by slug, the incidents by started_at descending), and B's row's id lies between the two:
// rA_low < rB < rA_high, iA_low < iB < iA_high, each drawn into a band of first hex digits.

type passWorld struct {
	st                 *Store
	orgA, orgB         string
	projectA, projectB string
	rB, iB             string // B's due monitor and B's escalating incident: the passes' pause rows
}

type passPath struct {
	name     string
	run      func(ctx context.Context, w *passWorld) (string, error)
	pause    func(w *passWorld) lockOrderHold
	refusals []error
}

var passPaths = []passPath{
	// The renotify pass: rA_low, rB, rA_high; paused at rB.
	{"renotify", func(ctx context.Context, w *passWorld) (string, error) {
		n, err := w.st.EnqueueRenotifyReminders(ctx)
		return fmt.Sprintf("%d reminders", n), err
	}, func(w *passWorld) lockOrderHold { return holdMonitor(w.rB) }, nil},
	// The escalation pass: iA_low, iB, iA_high; paused at iB.
	{"escalate", func(ctx context.Context, w *passWorld) (string, error) {
		pass, err := w.st.AdvanceEscalations(ctx)
		return fmt.Sprintf("%d monitor steps, %d service steps", pass.MonitorSteps, pass.ServiceSteps), err
	}, func(w *passWorld) lockOrderHold { return holdIncident(w.iB) }, nil},
	// Project A's deletion and organization A's, paused at the tenant's row (a holder's FOR KEY SHARE
	// of the project, of the organization), before any row below it.
	{"project delete", func(ctx context.Context, w *passWorld) (string, error) {
		return noNote(w.st.deleteProjectOnce(ctx, w.orgA, w.projectA, fixtureActor))
	}, func(w *passWorld) lockOrderHold {
		return lockOrderHold{`SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, w.projectA}
	}, []error{ErrNotFound}},
	{"org delete", func(ctx context.Context, w *passWorld) (string, error) {
		return noNote(w.st.deleteOrganizationOnce(ctx, w.orgA, fixtureActor))
	}, func(w *passWorld) lockOrderHold {
		return lockOrderHold{`SELECT 1 FROM organizations WHERE id = $1 FOR KEY SHARE`, w.orgA}
	}, []error{ErrNotFound}},
}

func newPassWorld(t *testing.T, st *Store, ctx context.Context, n int) *passWorld {
	t.Helper()
	w := &passWorld{st: st}
	t.Cleanup(func() { w.done(t, context.Background()) })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	policies := map[string]string{}
	for _, tag := range []string{"a", "b"} {
		org, err := st.CreateOrganization(ctx, fmt.Sprintf("lp-%d-%s", n, tag), "Pass lock order")
		if err != nil {
			t.Fatal(err)
		}
		proj, err := st.CreateProject(ctx, org.ID, "lp-p", "Pass lock order project")
		if err != nil {
			t.Fatal(err)
		}
		ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelWebhook,
			Name: "ops", Config: map[string]string{"url": "https://hook.example/ops"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		policy, err := st.CreateEscalationPolicy(ctx, domain.EscalationPolicy{ProjectID: proj.ID, Name: "ladder",
			Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: ch.ID}}}}})
		if err != nil {
			t.Fatal(err)
		}
		policies[proj.ID] = policy.ID
		if tag == "a" {
			w.orgA, w.projectA = org.ID, proj.ID
		} else {
			w.orgB, w.projectB = org.ID, proj.ID
		}
	}
	seq := 0
	// A monitor's name is its slug, and the cascade may walk a project's monitors by (project_id, slug):
	// tag a is created first and sorts first, so the heap and the slug index agree.
	due := func(project, tag string) string {
		seq++
		m := newLockOrderMonitor(t, st, ctx, project, fmt.Sprintf("due-%s-%d", tag, seq))
		exec(`UPDATE monitors SET status = 'down', renotify_seconds = 60, last_notified_at = now() - interval '1 hour',
		        consecutive_successes = 0 WHERE id = $1`, m.ID)
		return m.ID
	}
	escalating := func(project, tag string) string {
		seq++
		m := newLockOrderMonitor(t, st, ctx, project, fmt.Sprintf("esc-%s-%d", tag, seq))
		exec(`UPDATE monitors SET escalation_policy_id = $2, status = 'down', consecutive_successes = 0 WHERE id = $1`,
			m.ID, policies[project])
		return m.ID
	}
	open := func(project, monitor string) string {
		inc, err := st.OpenAutoIncidentForTest(ctx, domain.Incident{ProjectID: project, MonitorID: monitor,
			Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "failed", "auto")
		if err != nil {
			t.Fatal(err)
		}
		return inc.ID
	}
	// inHeapOrder returns ids as the heap holds them: the order of a cascade's scan.
	inHeapOrder := func(table string, ids ...string) []string {
		t.Helper()
		rows, err := st.pool.Query(ctx, `SELECT id::text FROM `+table+` WHERE id = ANY($1::uuid[]) ORDER BY ctid`, ids)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}
	// Each id is drawn into a band — A's low rows 0–4, B's rows 5–9, A's high rows b–f — so B's row
	// always lies between A's two, each band reached in a few tries.
	low := func(id string) bool { return id[0] <= '4' }
	mid := func(id string) bool { return id[0] >= '5' && id[0] <= '9' }
	high := func(id string) bool { return id[0] >= 'b' }
	// pinned says whether the world met the cascade's order: on a heap whose freed slots a new version
	// can take, it may not, within a few tries. The world then still guards the order — no order of
	// the cascade can close a cycle with the fixed passes — but forces no cycle on the old ones.
	pinned := true
	// A's two due monitors: the first created in the high band, the second in the low one, the first
	// first in the heap (its slug, tag a, sorts first by construction). Up to ten second monitors.
	rA := reroll2(t, func() string { return due(w.projectA, "a") }, high, func(id string) { exec(`DELETE FROM monitors WHERE id = $1`, id) })
	for try := 1; ; try++ {
		b := reroll2(t, func() string { return due(w.projectA, "b") }, low, func(id string) { exec(`DELETE FROM monitors WHERE id = $1`, id) })
		if h := inHeapOrder("monitors", rA, b); h[0] == rA {
			break
		}
		if try == 10 {
			pinned = false
			break
		}
		exec(`DELETE FROM monitors WHERE id = $1`, b)
	}
	// A's two escalating incidents, each of its own monitor. A deletion's cascade reaches them through
	// the project (incidents_project_idx, started_at DESC — or the heap, as the plan goes) and through
	// each monitor (ON DELETE SET NULL, monitor by monitor in the heap's or the slug's order): all three
	// must meet the higher one first. So the higher is opened first (heap), on the monitor of tag a
	// (slug), and the lower is then moved an hour back (started_at), an update of an indexed column
	// that writes a new version — after the higher one in the heap, unless it takes a freed slot.
	resolve := func(id string) {
		exec(`UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, id)
	}
	reroll := func(open func() string, ok func(string) bool) string { return reroll2(t, open, ok, resolve) }
	eA, eB := escalating(w.projectA, "a"), escalating(w.projectA, "b")
	for try := 1; ; try++ {
		iHigh := reroll(func() string { return open(w.projectA, eA) }, high)
		iLow := reroll(func() string { return open(w.projectA, eB) }, low)
		exec(`UPDATE incidents SET started_at = started_at - interval '1 hour' WHERE id = $1`, iLow)
		hi, hm := inHeapOrder("incidents", iHigh, iLow), inHeapOrder("monitors", eA, eB)
		if hi[0] == iHigh && hm[0] == eA {
			break
		}
		if try == 10 {
			pinned = false
			break
		}
		resolve(iHigh)
		resolve(iLow)
	}
	if !pinned {
		t.Log("the cascade's order was not pinned in ten tries: this world guards the order, it forces no cycle")
	}
	// B's rows, in the middle band.
	w.rB = reroll2(t, func() string { return due(w.projectB, "x") }, mid, func(id string) { exec(`DELETE FROM monitors WHERE id = $1`, id) })
	eX := escalating(w.projectB, "x")
	w.iB = reroll(func() string { return open(w.projectB, eX) }, mid)
	return w
}

// reroll2 makes a row with open until its id lies in its band (ok), dropping each miss.
func reroll2(t *testing.T, open func() string, ok func(string) bool, drop func(string)) string {
	t.Helper()
	for i := 0; i < 400; i++ {
		id := open()
		if ok(id) {
			return id
		}
		drop(id)
	}
	t.Fatal("no row in its band in 400 tries")
	return ""
}

// done ends the world's due monitors and open incidents, so no pass of a later pair reaches them.
func (w *passWorld) done(t *testing.T, ctx context.Context) {
	t.Helper()
	projects := []string{w.projectA, w.projectB}
	if _, err := w.st.pool.Exec(ctx, `UPDATE monitors SET renotify_seconds = 0, escalation_policy_id = NULL
		 WHERE project_id = ANY($1::uuid[])`, projects); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(ctx, `UPDATE incidents SET status = 'resolved', resolved_at = now()
		 WHERE project_id = ANY($1::uuid[]) AND status <> 'resolved'`, projects); err != nil {
		t.Fatal(err)
	}
}

// The pairs run one at a time: both passes take rows of every tenant of the database.
func TestLeaderPassesAndTenantDeletionsDoNotDeadlock(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	attempts := countAttempts(t, st)
	grid := newPairGrid()
	n := 0
	for _, first := range passPaths {
		for _, second := range passPaths {
			first, second := first, second
			n++
			n := n
			t.Run(first.name+" first, "+second.name+" second", func(t *testing.T) {
				ctx := raceCtx(t)
				w := newPassWorld(t, st, ctx, n)
				var fnote, snote string
				ferr, serr := forcePairRace(t, st, ctx, first.pause(w),
					func(ctx context.Context) (err error) { fnote, err = first.run(ctx, w); return err },
					func(ctx context.Context) (err error) { snote, err = second.run(ctx, w); return err })
				grid.put(first.name, second.name, pairAnswer(ferr, fnote), pairAnswer(serr, snote))
				assertPathAnswer(t, first.name, first.refusals, ferr)
				assertPathAnswer(t, second.name, second.refusals, serr)
			})
		}
	}
	names := make([]string, 0, len(passPaths))
	for _, p := range passPaths {
		names = append(names, p.name)
	}
	grid.log(t, names, fmt.Sprintf("highest attempt of a retrying door: %d", attempts.Load()))
	assertNoDeadlockRetry(t, attempts)
}
