package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/events"
	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 round 2 (defect 14): ReconcileOutcome settles a transition's owed reconcile only when its
// work is done; a stop leaves the debt and logs no failure; RepairDue does the owed work from the
// monitor's state and settles.

func reconcileRig() (*fakeStore, *Reconciler, *bytes.Buffer) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
	var logs bytes.Buffer
	return fs, NewReconciler(fs, nil, nil, slog.New(slog.NewTextHandler(&logs, nil))), &logs
}

func TestReconcileOutcomeSettlesOnlyWorkDone(t *testing.T) {
	down := store.ResultOutcome{Applied: true, Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 7}

	fs, rc, _ := reconcileRig()
	rc.ReconcileOutcome(context.Background(), domain.Heartbeat{MonitorID: "m1"}, down)
	if o, _ := fs.openAutoIncidentCount("m1"); o != 1 || len(fs.settled) != 1 || fs.settled[0] != "m1@7" {
		t.Fatalf("a DOWN reconciled: open %d, settled %v; want one incident and m1@7 settled", o, fs.settled)
	}

	// The opening fails every attempt: the debt stands.
	fs, rc, _ = reconcileRig()
	boom := errors.New("db down")
	fs.createErrs = []error{boom, boom, boom}
	rc.ReconcileOutcome(context.Background(), domain.Heartbeat{MonitorID: "m1"}, down)
	if len(fs.settled) != 0 {
		t.Fatalf("a DOWN whose incident could not be opened was settled: %v", fs.settled)
	}

	// A suppressed DOWN, or a monitor without auto-incidents, owes nothing more: settled.
	fs, rc, _ = reconcileRig()
	sup := down
	sup.Suppressed = true
	rc.ReconcileOutcome(context.Background(), domain.Heartbeat{MonitorID: "m1"}, sup)
	if o, _ := fs.openAutoIncidentCount("m1"); o != 0 || len(fs.settled) != 1 {
		t.Fatalf("a suppressed DOWN: open %d, settled %v", o, fs.settled)
	}

	// A stop cuts the reconcile off: nothing settled, no ERROR line.
	fs, rc, logs := reconcileRig()
	stopped, stop := context.WithCancel(context.Background())
	stop()
	fs.createErrs = []error{context.Canceled}
	rc.ReconcileOutcome(stopped, domain.Heartbeat{MonitorID: "m1"}, down)
	if len(fs.settled) != 0 {
		t.Fatalf("a stopped reconcile was settled: %v", fs.settled)
	}
	if strings.Contains(logs.String(), "level=ERROR") || strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("a stopped reconcile logged a failure:\n%s", logs.String())
	}

	// A reconcile out of its own time is a failure and is logged.
	fs, rc, logs = reconcileRig()
	late, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	fs.createErrs = []error{context.DeadlineExceeded}
	rc.ReconcileOutcome(late, domain.Heartbeat{MonitorID: "m1"}, down)
	if !strings.Contains(logs.String(), "auto_incident_open_failed") {
		t.Fatalf("a reconcile out of its own time logged no failure:\n%s", logs.String())
	}
}

// statusEvents records the live status events a reconciler published, as "<monitor>:<status>".
type statusEvents struct{ got []string }

func (e *statusEvents) Publish(ev events.Event) { e.got = append(e.got, ev.MonitorID+":"+ev.Status) }

type fakeRepairStore struct{ due []store.IncidentDue }

func (f fakeRepairStore) ClaimDueIncidentReconciles(context.Context, time.Time, int) ([]store.IncidentDue, error) {
	return f.due, nil
}

func TestRepairDueWorksFromTheMonitorsState(t *testing.T) {
	fs, rc, _ := reconcileRig()
	fs.monitors["m2"] = domain.Monitor{ID: "m2", ProjectID: "p1", Name: "web", AutoIncident: true}
	fs.monitors["m3"] = domain.Monitor{ID: "m3", ProjectID: "p1", Name: "db", AutoIncident: true}
	fs.monitors["m4"] = domain.Monitor{ID: "m4", ProjectID: "p1", Name: "dns", AutoIncident: true}
	fs.monitors["m5"] = domain.Monitor{ID: "m5", ProjectID: "p1", Name: "mq", AutoIncident: true}
	ctx := context.Background()
	if _, err := fs.openAutoIncident(ctx, domain.Incident{ProjectID: "p1", MonitorID: "m2", Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "opened", "auto"); err != nil {
		t.Fatal(err)
	}
	due := []store.IncidentDue{
		{MonitorID: "m1", Seq: 1, Status: domain.StatusDown, Current: true},                // owed: opened
		{MonitorID: "m2", Seq: 2, Status: domain.StatusUp, Current: true},                  // owed: resolved
		{MonitorID: "m3", Seq: 3, Status: domain.StatusDown, Current: false},               // superseded
		{MonitorID: "m4", Seq: 4, Status: domain.StatusDown, Current: true, Covered: true}, // covered
		{MonitorID: "m5", Seq: 5, Status: domain.StatusPending, Current: true},             // nothing to do
	}
	pub := &statusEvents{}
	rc.WithEvents(pub)
	n, err := rc.RepairDue(ctx, fakeRepairStore{due: due}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("repaired %d; want 2 (m1 opened, m2 resolved)", n)
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 1 {
		t.Fatalf("m1's owed incident: open %d; want 1", o)
	}
	if o, r := fs.openAutoIncidentCount("m2"); o != 0 || r != 1 {
		t.Fatalf("m2's incident: open %d resolved %d; want it resolved", o, r)
	}
	for _, id := range []string{"m3", "m4", "m5"} {
		if o, r := fs.openAutoIncidentCount(id); o != 0 || r != 0 {
			t.Fatalf("%s: open %d resolved %d; want nothing done", id, o, r)
		}
	}
	if want := "m1@1 m2@2 m3@3 m4@4 m5@5"; strings.Join(fs.settled, " ") != want {
		t.Fatalf("settled %v; want %s", fs.settled, want)
	}
	// The repair publishes a live event for an incident it opened or resolved, and for nothing else
	// (iter-0232 round 3).
	if want := "m1:down m2:up"; strings.Join(pub.got, " ") != want {
		t.Fatalf("published %v; want %s", pub.got, want)
	}
}

// iter-0232 round 3 (D-0297, P2-4): an automatic incident a person resolved between the reconciler's
// look and its resolve is work done — the recovery wanted it closed, and closed it is: no ERROR line,
// and the UP's debt is settled.
func TestAResolveOfAnIncidentAlreadyClosedIsWorkDone(t *testing.T) {
	fs, rc, logs := reconcileRig()
	ctx := context.Background()
	if _, err := fs.openAutoIncident(ctx, domain.Incident{ProjectID: "p1", MonitorID: "m1", Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "opened", "auto"); err != nil {
		t.Fatal(err)
	}
	fs.updateErr = store.ErrIncidentTerminal
	rc.ReconcileOutcome(ctx, domain.Heartbeat{MonitorID: "m1", Up: true},
		store.ResultOutcome{Applied: true, Prev: domain.StatusDown, Cur: domain.StatusUp, Seq: 8})
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a resolve that found the incident already closed logged a failure:\n%s", logs.String())
	}
	if strings.Join(fs.settled, " ") != "m1@8" {
		t.Fatalf("settled %v; want the UP's debt m1@8", fs.settled)
	}
}

// iter-0232 round 4 (P2-3, D-0297 decision 27, invariant 9): the repair publishes a live status event
// and counts a debt repaired only for an incident it opened or resolved itself. A repair of an UP that
// finds nothing open to resolve, or finds the incident already closed, and a repair of a DOWN whose
// opening finds an automatic incident already open (ErrAlreadyOpen) settle the debt and publish
// nothing: no incident changed.
func TestARepairThatOpensOrResolvesNothingPublishesNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		due   store.IncidentDue
		setup func(t *testing.T, fs *fakeStore)
	}{
		{"an UP with nothing open to resolve", store.IncidentDue{MonitorID: "m1", Seq: 3, Status: domain.StatusUp, Current: true},
			func(*testing.T, *fakeStore) {}},
		{"an UP whose incident is already closed", store.IncidentDue{MonitorID: "m1", Seq: 3, Status: domain.StatusUp, Current: true},
			func(t *testing.T, fs *fakeStore) {
				if _, err := fs.openAutoIncident(context.Background(), domain.Incident{ProjectID: "p1", MonitorID: "m1",
					Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "opened", "auto"); err != nil {
					t.Fatal(err)
				}
				fs.updateErr = store.ErrIncidentTerminal
			}},
		{"a DOWN whose opening finds one open", store.IncidentDue{MonitorID: "m1", Seq: 3, Status: domain.StatusDown, Current: true},
			func(t *testing.T, fs *fakeStore) {
				if _, err := fs.openAutoIncident(context.Background(), domain.Incident{ProjectID: "p1", MonitorID: "m1",
					Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "opened", "auto"); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, rc, logs := reconcileRig()
			tc.setup(t, fs)
			pub := &statusEvents{}
			rc.WithEvents(pub)
			n, err := rc.RepairDue(context.Background(), fakeRepairStore{due: []store.IncidentDue{tc.due}}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if n != 0 || len(pub.got) != 0 {
				t.Fatalf("a repair that changed no incident: repaired %d, published %v; want 0 and nothing", n, pub.got)
			}
			if strings.Join(fs.settled, " ") != "m1@3" {
				t.Fatalf("settled %v; want the debt m1@3", fs.settled)
			}
			if strings.Contains(logs.String(), "level=ERROR") {
				t.Fatalf("a repair that changed no incident logged a failure:\n%s", logs.String())
			}
		})
	}
}

// A monitor deleted between its transition and its reconcile is gone, not a failure: its debt went
// with its row, and neither the repair nor the live reconciler logs an ERROR, publishes or counts it.
func TestAReconcileOfADeletedMonitorIsNoFailure(t *testing.T) {
	fs, rc, logs := reconcileRig()
	pub := &statusEvents{}
	rc.WithEvents(pub)
	n, err := rc.RepairDue(context.Background(), fakeRepairStore{due: []store.IncidentDue{
		{MonitorID: "gone", Seq: 4, Status: domain.StatusDown, Current: true}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rc.ReconcileOutcome(context.Background(), domain.Heartbeat{MonitorID: "gone"},
		store.ResultOutcome{Applied: true, Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 5})
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a reconcile of a deleted monitor logged a failure:\n%s", logs.String())
	}
	if n != 0 || len(pub.got) != 0 || len(fs.settled) != 0 {
		t.Fatalf("a deleted monitor: repaired %d, published %v, settled %v; want nothing", n, pub.got, fs.settled)
	}
}
