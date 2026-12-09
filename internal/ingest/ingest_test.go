package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

type fakeStore struct {
	mu          sync.Mutex
	hbs         []domain.Heartbeat
	statuses    map[string]domain.MonitorStatus
	monitors    map[string]domain.Monitor
	incidents   map[string]domain.Incident
	updates     map[string][]domain.IncidentUpdate
	consecutive map[string]int       // live failure counter (confirmations)
	maint       map[string]bool      // monitor id → currently in a maintenance window
	lastTs      map[string]time.Time // freshness watermark (last applied result ts)
	seq         int64                // monotonic synthetic clock for zero-Ts heartbeats
	forceReason string               // if set, RecordScheduledResult returns this non-applied outcome
	claims      []domain.Heartbeat   // FR-032 phase C: every claim the consumer routed to the store
	claimErr    error                // if set, RecordRunClaim fails
	// claimUnmatched counts how many further calls report "no window took it" — the state a
	// claim that overtook §7.1's advance is in. It counts DOWN, so a test can say "the window
	// appears on the third offer" and assert the retry actually got there.
	claimUnmatched int
	nextInc        int
	// createErrs is a queue of errors CreateIncident returns on successive calls
	// (nil = success); createCalls counts how many times it was invoked.
	createErrs  []error
	createCalls int
	// covered lists the open incidents openAutoIncident found instead of opening one.
	covered []string
	// settled lists the owed reconciles cleared, as "<monitor>@<seq>".
	settled []string
	// updateErr, if set, is what the resolve of an open automatic incident answers.
	updateErr error
}

// SettleIncidentDue records the settled debt; every transition of the fake is its monitor's current.
func (f *fakeStore) SettleIncidentDue(_ context.Context, monitorID string, seq int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled = append(f.settled, fmt.Sprintf("%s@%d", monitorID, seq))
	return true, nil
}

// OpenAutoIncidentOfTransition opens as openAutoIncident does and, as the store's door, settles
// the transition's debt with the opening (or with the open incident that covers it).
func (f *fakeStore) OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, body, author string, seq int64) (domain.Incident, error) {
	created, err := f.openAutoIncident(ctx, inc, body, author)
	if err == nil || errors.Is(err, store.ErrAlreadyOpen) {
		_, _ = f.SettleIncidentDue(ctx, inc.MonitorID, seq)
	}
	return created, err
}

// ResolveAutoIncidentOfTransition resolves the monitor's open automatic incident, if any, through
// addSystemUpdate and, as the store's door, settles the debt with it.
func (f *fakeStore) ResolveAutoIncidentOfTransition(ctx context.Context, monitorID string, seq int64, body, author string) (string, error) {
	inc, err := f.FindOpenAutoIncidentByMonitor(ctx, monitorID)
	if errors.Is(err, store.ErrNotFound) {
		_, _ = f.SettleIncidentDue(ctx, monitorID, seq)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := f.addSystemUpdate(ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: body, Author: author}); err != nil {
		return "", err
	}
	_, _ = f.SettleIncidentDue(ctx, monitorID, seq)
	return inc.ID, nil
}

// reconcileFlip reconciles a flip as ReconcileOutcome does the store's outcome of one.
func reconcileFlip(rc *Reconciler, ctx context.Context, hb domain.Heartbeat, prev, cur domain.MonitorStatus,
	suppressed bool, recovery *domain.RecoverySnapshot) {
	rc.ReconcileOutcome(ctx, hb, store.ResultOutcome{Applied: true, Prev: prev, Cur: cur, Suppressed: suppressed,
		Recovery: recovery, Seq: 1})
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		statuses:    map[string]domain.MonitorStatus{},
		monitors:    map[string]domain.Monitor{},
		incidents:   map[string]domain.Incident{},
		updates:     map[string][]domain.IncidentUpdate{},
		consecutive: map[string]int{},
		maint:       map[string]bool{},
		lastTs:      map[string]time.Time{},
	}
}

// RecordScheduledResult mirrors store.RecordScheduledResult enough for the handle-level
// orchestration tests: dedup + freshness before applying the status change. Zero-Ts
// heartbeats (the common test shape) get a monotonic synthetic timestamp so distinct
// probes stay distinct and forward-moving — these tests simulate valid scheduled results.
// forceReason lets a test drive a non-applied outcome (quarantine/reject/…) to verify the
// handle() metric mapping. The full timestamp/missing/bounds pipeline is contract-tested
// against the real DB in store.TestRecordScheduledResultPipeline.
func (f *fakeStore) RecordScheduledResult(_ context.Context, hb domain.Heartbeat) (store.ResultOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceReason != "" {
		return store.ResultOutcome{Reason: f.forceReason}, nil // not applied, not inserted
	}
	// What PostgreSQL's text refuses, the real store's insert refuses (SQLSTATE 22021); a run key
	// is read first, by the canary release.
	if domain.UnstorableText(hb.CanaryRunKey) {
		return store.ResultOutcome{}, errors.New("store: release canary in-flight: invalid byte sequence for encoding \"UTF8\" (SQLSTATE 22021)")
	}
	if domain.UnstorableText(hb.Msg) {
		return store.ResultOutcome{}, errors.New("store: record result insert: invalid byte sequence for encoding \"UTF8\" (SQLSTATE 22021)")
	}
	ts := hb.Ts
	if ts.IsZero() {
		f.seq++
		ts = time.Unix(0, f.seq)
	}
	for _, e := range f.hbs {
		if e.MonitorID == hb.MonitorID && e.Ts.Equal(ts) {
			return store.ResultOutcome{Reason: store.ReasonDuplicate}, nil // already recorded
		}
	}
	stored := hb
	stored.Ts = ts
	f.hbs = append(f.hbs, stored)
	if last, ok := f.lastTs[hb.MonitorID]; ok && !ts.After(last) {
		return store.ResultOutcome{Inserted: true, Reason: store.ReasonOutOfOrder}, nil // SLA-only
	}

	prev, ok := f.statuses[hb.MonitorID]
	if !ok {
		prev = domain.StatusPending
	}
	threshold := f.monitors[hb.MonitorID].FailureThreshold
	if threshold < 1 {
		threshold = 1
	}
	var cur domain.MonitorStatus
	if hb.Up {
		f.consecutive[hb.MonitorID] = 0
		cur = domain.StatusUp
	} else {
		f.consecutive[hb.MonitorID]++
		if f.consecutive[hb.MonitorID] >= threshold {
			cur = domain.StatusDown
		} else {
			cur = prev // not yet confirmed — hold the current status
		}
	}
	f.statuses[hb.MonitorID] = cur
	f.lastTs[hb.MonitorID] = ts
	suppressed := f.maint[hb.MonitorID]
	if prev == cur {
		suppressed = false // no transition
	}
	return store.ResultOutcome{Applied: true, Inserted: true, Prev: prev, Cur: cur, Suppressed: suppressed}, nil
}

func (f *fakeStore) RecordProbeError(_ context.Context, hb domain.Heartbeat) (store.ProbeErrorOutcome, error) {
	monitorID, revision, probeErr := hb.MonitorID, hb.ExecutionRevision, *hb.ProbeError
	// The real store refuses a reason outside the closed vocabulary.
	if !domain.ValidProbeErrorReason(probeErr.Reason) {
		return store.ProbeErrorOutcome{}, errors.New("store: invalid probe_error result")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.monitors[monitorID]
	if !ok {
		return store.ProbeErrorOutcome{}, store.ErrNotFound
	}
	if revision != m.ExecutionRevision {
		return store.ProbeErrorOutcome{Reason: store.ReasonStaleRevision}, nil
	}
	m.LastProbeErrorReason = probeErr.Reason
	m.LastProbeErrorJobID = probeErr.JobID
	f.monitors[monitorID] = m
	return store.ProbeErrorOutcome{Recorded: true}, nil
}

// FR-032 phase C. The fake RECORDS rather than executes, which is what lets an ingest test assert
// that a claim reached the store and that it reached it INSTEAD of the result pipeline.
func (f *fakeStore) RecordRunClaim(_ context.Context, hb domain.Heartbeat) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, hb)
	if f.claimErr != nil {
		return false, f.claimErr
	}
	if f.claimUnmatched > 0 {
		f.claimUnmatched--
		return false, nil
	}
	return true, nil
}

func (f *fakeStore) GetMonitor(_ context.Context, id string) (domain.Monitor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.monitors[id]
	if !ok {
		return domain.Monitor{}, store.ErrNotFound
	}
	return m, nil
}

func (f *fakeStore) FindOpenAutoIncidentByMonitor(_ context.Context, monitorID string) (domain.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, inc := range f.incidents {
		if inc.MonitorID == monitorID && inc.Source == domain.SourceAuto && inc.Status != domain.IncidentResolved {
			return inc, nil
		}
	}
	return domain.Incident{}, store.ErrNotFound
}

func (f *fakeStore) openAutoIncident(_ context.Context, inc domain.Incident, openingBody, author string) (domain.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]
		if err != nil {
			return domain.Incident{}, err
		}
	}
	// As the store: an open auto-incident of the monitor is covered, not doubled (D32 revision 14).
	for _, open := range f.incidents {
		if open.MonitorID == inc.MonitorID && open.Source == domain.SourceAuto && open.Status != domain.IncidentResolved {
			f.covered = append(f.covered, open.ID)
			return domain.Incident{}, store.ErrAlreadyOpen
		}
	}
	f.nextInc++
	inc.ID = "inc-" + string(rune('0'+f.nextInc))
	f.incidents[inc.ID] = inc
	f.updates[inc.ID] = []domain.IncidentUpdate{{IncidentID: inc.ID, Status: inc.Status, Body: openingBody, Author: author}}
	return inc, nil
}

func (f *fakeStore) addSystemUpdate(_ context.Context, upd domain.IncidentUpdate) (domain.IncidentUpdate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updateErr != nil {
		return domain.IncidentUpdate{}, f.updateErr
	}
	f.updates[upd.IncidentID] = append(f.updates[upd.IncidentID], upd)
	if inc, ok := f.incidents[upd.IncidentID]; ok {
		inc.Status = upd.Status
		f.incidents[upd.IncidentID] = inc
	}
	return upd, nil
}

func (f *fakeStore) statusOf(monitorID string) domain.MonitorStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statuses[monitorID]
}

func (f *fakeStore) hbCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hbs)
}

func (f *fakeStore) openAutoIncidentCount(monitorID string) (open, resolved int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, inc := range f.incidents {
		if inc.MonitorID != monitorID || inc.Source != domain.SourceAuto {
			continue
		}
		if inc.Status == domain.IncidentResolved {
			resolved++
		} else {
			open++
		}
	}
	return
}

type fakeRecorder struct {
	mu            sync.Mutex
	up, down      int
	incidentsOpen int
	missingRev    int
	outcomes      map[string]int // reason → count
	probeErrors   map[string]int
}

func (r *fakeRecorder) RecordCheck(up bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if up {
		r.up++
	} else {
		r.down++
	}
}

func (r *fakeRecorder) RecordResultOutcome(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcomes == nil {
		r.outcomes = map[string]int{}
	}
	r.outcomes[reason]++
}

func (r *fakeRecorder) outcomeCount(reason string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outcomes[reason]
}

func (r *fakeRecorder) RecordResultMissingRevision() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.missingRev++
}

func (r *fakeRecorder) RecordExecutorProbeError(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.probeErrors == nil {
		r.probeErrors = map[string]int{}
	}
	r.probeErrors[reason]++
}

func (r *fakeRecorder) RecordIncidentOpened() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.incidentsOpen++
}

// TestHandleMapsNonAppliedOutcome proves handle() routes a non-applied store outcome to
// the outcome metric and does NOT count it as a check (RecordCheck only on an inserted
// heartbeat) or drive a transition.
func TestHandleMapsNonAppliedOutcome(t *testing.T) {
	fs := newFakeStore()
	fs.forceReason = store.ReasonFutureTimestamp
	fs.monitors["m1"] = domain.Monitor{ID: "m1"}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Ts: time.Now()})

	deadline := time.Now().Add(2 * time.Second)
	for {
		if rec.outcomeCount(store.ReasonFutureTimestamp) == 1 {
			rec.mu.Lock()
			up, down := rec.up, rec.down
			rec.mu.Unlock()
			if up != 0 || down != 0 {
				t.Fatalf("non-applied outcome must not count a check: up=%d down=%d", up, down)
			}
			fs.mu.Lock()
			n := len(fs.hbs)
			fs.mu.Unlock()
			if n != 0 {
				t.Fatalf("quarantined result must not insert: hbs=%d", n)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("handle did not record the outcome metric")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHandleProbeErrorNeverRecordsHeartbeatOrStatus(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m-secret"] = domain.Monitor{ID: "m-secret", ExecutionRevision: 4, Status: domain.StatusUp}
	fs.statuses["m-secret"] = domain.StatusUp
	recorder := &fakeRecorder{}
	consumer := New(fs, dispatch.NewInProc(1), recorder, slog.New(slog.NewTextHandler(io.Discard, nil)))
	consumer.handle(context.Background(), domain.Heartbeat{
		MonitorID: "m-secret", ExecutionRevision: 4,
		ProbeError: &domain.ProbeError{Reason: domain.ProbeErrorDecryptAuthFailed, JobID: "job-4"},
	})
	if len(fs.hbs) != 0 || fs.statuses["m-secret"] != domain.StatusUp {
		t.Fatalf("probe_error mutated liveness: hbs=%d status=%s", len(fs.hbs), fs.statuses["m-secret"])
	}
	if got := fs.monitors["m-secret"].LastProbeErrorReason; got != domain.ProbeErrorDecryptAuthFailed {
		t.Fatalf("diagnostic reason=%q", got)
	}
	recorder.mu.Lock()
	count := recorder.probeErrors[domain.ProbeErrorDecryptAuthFailed]
	recorder.mu.Unlock()
	if count != 1 {
		t.Fatalf("probe error metric=%d, want 1", count)
	}
}

func TestConsumerPersistsResults(t *testing.T) {
	fs := newFakeStore()
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Code: 200})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500})

	deadline := time.Now().Add(2 * time.Second)
	for {
		fs.mu.Lock()
		n := len(fs.hbs)
		status := fs.statuses["m1"]
		fs.mu.Unlock()
		if n == 2 {
			if status != domain.StatusDown {
				t.Fatalf("last status = %q, want down", status)
			}
			rec.mu.Lock()
			up, down := rec.up, rec.down
			rec.mu.Unlock()
			if up != 1 || down != 1 {
				t.Fatalf("recorder up=%d down=%d, want 1/1", up, down)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("consumer recorded %d heartbeats, want 2", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAutoIncidentOpenAndResolve(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api-health", AutoIncident: true}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	// First a healthy check (pending→up, no incident), then two failures
	// (up→down opens one; down→down must NOT open a second), then recovery.
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Code: 200})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})

	if !waitFor(func() bool { o, _ := fs.openAutoIncidentCount("m1"); return o == 1 }) {
		o, _ := fs.openAutoIncidentCount("m1")
		t.Fatalf("expected exactly 1 open auto-incident, got %d", o)
	}
	rec.mu.Lock()
	opened := rec.incidentsOpen
	rec.mu.Unlock()
	if opened != 1 {
		t.Fatalf("recorder incidentsOpen = %d, want 1", opened)
	}

	// Recovery resolves the open incident. (The webhook/notification events are now
	// enqueued transactionally by the store — see the store integration test — not
	// emitted from the ingest pipeline.)
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Code: 200})
	if !waitFor(func() bool { o, r := fs.openAutoIncidentCount("m1"); return o == 0 && r == 1 }) {
		o, r := fs.openAutoIncidentCount("m1")
		t.Fatalf("after recovery: open=%d resolved=%d, want 0/1", o, r)
	}
}

// TestAutoIncidentOpenRetries proves a transient CreateIncident failure is retried
// rather than losing the incident — critical for escalation-policy monitors, whose
// only alert is the ladder paging over that incident.
func TestAutoIncidentOpenRetries(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true, EscalationPolicyID: "ep1"}
	fs.createErrs = []error{errors.New("db blip"), errors.New("db blip")} // fail twice, then succeed
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})
	if !waitFor(func() bool { o, _ := fs.openAutoIncidentCount("m1"); return o == 1 }) {
		o, _ := fs.openAutoIncidentCount("m1")
		t.Fatalf("expected the incident to open after retries, got %d open", o)
	}
	fs.mu.Lock()
	calls := fs.createCalls
	fs.mu.Unlock()
	if calls != 3 {
		t.Fatalf("CreateIncident called %d times, want 3 (2 failures + success)", calls)
	}
}

// TestAutoIncidentAlreadyOpenIsBenign proves ErrAlreadyOpen (the unique-index race)
// is treated as success: no retry, no error, no second incident.
func TestAutoIncidentAlreadyOpenIsBenign(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
	fs.createErrs = []error{store.ErrAlreadyOpen}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})
	// Give the pipeline time to process; ErrAlreadyOpen must NOT retry.
	if !waitFor(func() bool { fs.mu.Lock(); n := fs.createCalls; fs.mu.Unlock(); return n >= 1 }) {
		t.Fatal("CreateIncident was never called")
	}
	time.Sleep(300 * time.Millisecond) // longer than one backoff — a retry would show here
	fs.mu.Lock()
	calls := fs.createCalls
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("CreateIncident called %d times, want 1 (ErrAlreadyOpen must not retry)", calls)
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 0 {
		t.Fatalf("no incident should be recorded on ErrAlreadyOpen, got %d open", o)
	}
}

// FR-041b §3 D32 revision 14: a monitor that falls again while its auto-incident is still open — its
// resolve late or lost, or the monitor disabled and enabled again while failing — reaches the store's
// opener anyway, which under the monitor's lock lets the open incident cover the new outage and opens no
// second one. Before revision 14 the reconciler's own lookup returned first, so the opener never ran.
func TestAutoIncidentAlreadyOpenReachesTheOpener(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
	fs.incidents["pre"] = domain.Incident{ID: "pre", MonitorID: "m1", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})
	if !waitFor(func() bool { fs.mu.Lock(); n := len(fs.covered); fs.mu.Unlock(); return n == 1 }) {
		t.Fatal("the opener never ran for the already-open incident")
	}
	time.Sleep(300 * time.Millisecond) // longer than one backoff — a retry would show here
	fs.mu.Lock()
	calls, covered := fs.createCalls, append([]string(nil), fs.covered...)
	fs.mu.Unlock()
	if calls != 1 || len(covered) != 1 || covered[0] != "pre" {
		t.Fatalf("opener calls %d, covered %v; want one call covering pre", calls, covered)
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 1 {
		t.Fatalf("%d open auto-incidents; want the one", o)
	}
}

// TestAutoIncidentDisabledSkipsOpen verifies the per-monitor opt-out: a monitor
// with AutoIncident=false does not open an incident on going down, yet an
// already-open incident still resolves on recovery (resolve is unconditional).
func TestAutoIncidentDisabledSkipsOpen(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "quiet", AutoIncident: false}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	// up → down: with auto-incidents off, no incident should open.
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Code: 200})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Code: 500, Msg: "500"})
	// Wait for the down transition to be processed, then assert nothing opened.
	if !waitFor(func() bool { return fs.statusOf("m1") == domain.StatusDown }) {
		t.Fatal("monitor never reached down")
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 0 {
		t.Fatalf("auto-incident should be suppressed, got %d open", o)
	}

	// A pre-existing open auto-incident must still resolve on recovery even with
	// the flag off (e.g. it was opened before the operator disabled the feature).
	fs.mu.Lock()
	fs.incidents["pre"] = domain.Incident{ID: "pre", MonitorID: "m1", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}
	fs.mu.Unlock()
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true, Code: 200})
	if !waitFor(func() bool { o, r := fs.openAutoIncidentCount("m1"); return o == 0 && r == 1 }) {
		o, r := fs.openAutoIncidentCount("m1")
		t.Fatalf("pre-existing incident should resolve on recovery: open=%d resolved=%d", o, r)
	}
}

// TestConfirmationsBeforeDown verifies failure_threshold: the monitor stays up
// (and opens no incident) until N consecutive failures, then flips down and pages.
func TestConfirmationsBeforeDown(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true, FailureThreshold: 3}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false})
	if !waitFor(func() bool { return fs.hbCount() == 3 }) {
		t.Fatal("first three checks not processed")
	}
	// Two failures < threshold(3): still up, no incident.
	if fs.statusOf("m1") != domain.StatusUp {
		t.Fatalf("after 2 failures status = %q, want up (unconfirmed)", fs.statusOf("m1"))
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 0 {
		t.Fatalf("no incident before the threshold, got %d", o)
	}
	// Third consecutive failure confirms down and opens the incident.
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Msg: "down"})
	if !waitFor(func() bool {
		o, _ := fs.openAutoIncidentCount("m1")
		return fs.statusOf("m1") == domain.StatusDown && o == 1
	}) {
		o, _ := fs.openAutoIncidentCount("m1")
		t.Fatalf("3rd failure should confirm down + open incident: status=%q open=%d", fs.statusOf("m1"), o)
	}
}

// TestMaintenanceSuppressesIncident verifies that a down flip inside a maintenance
// window still updates status but opens no auto-incident.
func TestMaintenanceSuppressesIncident(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true, FailureThreshold: 1}
	fs.maint["m1"] = true // active maintenance window
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: true})
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", Up: false, Msg: "down"})
	if !waitFor(func() bool { return fs.statusOf("m1") == domain.StatusDown }) {
		t.Fatal("monitor should still reach down in maintenance")
	}
	// Give the pipeline a moment; no incident should be opened.
	if !waitFor(func() bool { return fs.hbCount() == 2 }) {
		t.Fatal("checks not processed")
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 0 {
		t.Fatalf("maintenance should suppress the incident, got %d", o)
	}
}

func waitFor(cond func() bool) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return false
}

// TestReconcilerClosesIncidentOnPendingToUp covers the D-0144 lifecycle fix: a transition
// INTO up resolves an open auto-incident even when it comes from `pending` (a monitor
// re-enabled while a pre-disable auto-incident is still open recovers as pending→up, not
// down→up). A plain pending→up with nothing open is a safe no-op.
func TestReconcilerClosesIncidentOnPendingToUp(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
	rc := NewReconciler(fs, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()

	// No open incident: pending→up must not create or resolve anything.
	reconcileFlip(rc, ctx, domain.Heartbeat{MonitorID: "m1", Up: true}, domain.StatusPending, domain.StatusUp, false, nil)
	if o, r := fs.openAutoIncidentCount("m1"); o != 0 || r != 0 {
		t.Fatalf("pending→up with nothing open: open=%d resolved=%d, want 0/0", o, r)
	}

	// Seed an open auto-incident (as if opened before a disable), then recover as pending→up.
	if _, err := fs.openAutoIncident(ctx, domain.Incident{
		ProjectID: "p1", MonitorID: "m1", Title: "down", Status: domain.IncidentInvestigating,
		Source: domain.SourceAuto,
	}, "auto opened", "system"); err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	if o, _ := fs.openAutoIncidentCount("m1"); o != 1 {
		t.Fatalf("precondition: want 1 open incident, got %d", o)
	}
	reconcileFlip(rc, ctx, domain.Heartbeat{MonitorID: "m1", Up: true}, domain.StatusPending, domain.StatusUp, false, nil)
	if o, r := fs.openAutoIncidentCount("m1"); o != 0 || r != 1 {
		t.Fatalf("pending→up must resolve the stale incident: open=%d resolved=%d, want 0/1", o, r)
	}
}

// FR-032 phase C — a claim is routed to the ledger and NOT into the result pipeline.
//
// The branch sits beside the probe-error one and before anything a result does: no heartbeat row,
// no status transition, no SLA sample, no incident. The assertions below are written as an ABSENCE
// on each of those, because "the claim was recorded" alone would pass against a consumer that
// recorded it AND ran the whole result pipeline over a heartbeat with no timestamp.
func TestAClaimIsRecordedAndNeverEntersTheResultPipeline(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ExecutionRevision: 3}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	at := time.Now().UTC()
	_ = disp.PublishResult(ctx, domain.Heartbeat{
		MonitorID: "m1", ExecutionRevision: 3,
		JobID: "11111111-1111-4111-8111-111111111111", JobIssuedAt: at, DueAt: at.Add(-time.Minute),
		Claim: &domain.RunClaim{At: at},
	})

	deadline := time.Now().Add(2 * time.Second)
	for {
		fs.mu.Lock()
		claims, hbs := len(fs.claims), len(fs.hbs)
		fs.mu.Unlock()
		if claims == 1 {
			if hbs != 0 {
				t.Fatalf("the claim inserted %d heartbeat(s): a heartbeat carrying a claim is not a "+
					"result, and the ingest branch exists before any of the result pipeline", hbs)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the claim was not routed to the store (claims=%d, heartbeats=%d)", claims, hbs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec.mu.Lock()
	checks, opened := rec.up+rec.down, rec.incidentsOpen
	rec.mu.Unlock()
	if checks != 0 {
		t.Errorf("the claim was counted as %d check(s); RecordCheck marks an observation, and a "+
			"claim is the statement that one has not happened yet", checks)
	}
	if opened != 0 {
		t.Errorf("the claim opened %d incident(s)", opened)
	}
}

// FR-032 §8.4 — a claim that OVERTOOK its own window is held and re-offered.
//
// This is the ordinary case and not an edge one: §7.1 flushes the advance once per tick, after the
// publishes in it, so on a fast transport the executor's claim reaches the core before the row
// exists. A running `role=all` instance recorded ONE claim across sixty-two generation-4 windows;
// the other sixty-one were dropped, which left `issued_never_claimed` describing "the claim raced
// the advance" far more often than the executor loss §8.5 says the state is for.
//
// Driven through the two methods rather than through `Run`, with an injected clock, so the schedule
// is asserted rather than waited out — a test that slept for the real interval would be either
// flaky or slow, and would prove nothing about WHEN the retry happens.
func TestAClaimThatOvertookItsWindowIsRetriedUntilTheWindowExists(t *testing.T) {
	fs := newFakeStore()
	fs.claimUnmatched = 2 // unmatched twice, then the advance has committed the window
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ExecutionRevision: 3}
	c := New(fs, dispatch.NewInProc(1), &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	base := time.Now().UTC()
	clock := base
	c.now = func() time.Time { return clock }
	ctx := context.Background()

	at := base.Add(-time.Second)
	c.handleClaim(ctx, domain.Heartbeat{
		MonitorID: "m1", ExecutionRevision: 3, JobID: "11111111-1111-4111-8111-111111111111",
		JobIssuedAt: at, DueAt: at.Add(-time.Minute), Claim: &domain.RunClaim{At: at},
	})
	if len(fs.claims) != 1 || len(c.claimRetry) != 1 {
		t.Fatalf("an unmatched claim was not parked: offers=%d parked=%d", len(fs.claims), len(c.claimRetry))
	}

	// Before the interval elapses nothing is re-offered: the retry waits for the leader's tick,
	// and a sweep that ignored its own schedule would hammer the store.
	c.retryRunClaims(ctx)
	if len(fs.claims) != 1 {
		t.Fatalf("the claim was re-offered %d times before its wait elapsed", len(fs.claims)-1)
	}

	clock = base.Add(runClaimRetryEvery)
	c.retryRunClaims(ctx)
	if len(fs.claims) != 2 || len(c.claimRetry) != 1 {
		t.Fatalf("after one interval: offers=%d parked=%d, want 2 and 1", len(fs.claims), len(c.claimRetry))
	}

	clock = base.Add(2 * runClaimRetryEvery)
	c.retryRunClaims(ctx)
	if len(fs.claims) != 3 {
		t.Fatalf("the claim was offered %d times, want 3", len(fs.claims))
	}
	if len(c.claimRetry) != 0 {
		t.Errorf("a claim a window TOOK is still parked (%d): a matched claim is done", len(c.claimRetry))
	}
	// The instant is the executor's, not the retry's. `claimed_at` records when the run STARTED,
	// and the merge rule is earliest-wins, so a claim landing two intervals late must still write
	// the instant it was taken at — otherwise the retry would trade a missing diagnostic for a
	// wrong one.
	for i, c := range fs.claims {
		if c.Claim == nil || !c.Claim.At.Equal(at) {
			t.Fatalf("offer %d carries %v, want the executor's own instant %v", i, c.Claim, at)
		}
	}
}

// The retry is BOUNDED. A claim that correlates to no window at all — invariant 25's shapes — is
// unmatched forever, and it must stop being offered rather than accumulate.
func TestAClaimThatNoWindowEverTakesStopsBeingRetried(t *testing.T) {
	fs := newFakeStore()
	fs.claimUnmatched = 1 << 30 // never matches
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ExecutionRevision: 3}
	c := New(fs, dispatch.NewInProc(1), &fakeRecorder{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	base := time.Now().UTC()
	clock := base
	c.now = func() time.Time { return clock }
	ctx := context.Background()

	c.handleClaim(ctx, domain.Heartbeat{
		MonitorID: "m1", ExecutionRevision: 3, JobID: "11111111-1111-4111-8111-111111111111",
		JobIssuedAt: base, DueAt: base.Add(-time.Minute), Claim: &domain.RunClaim{At: base},
	})
	for i := 1; i <= runClaimRetryLimit+3; i++ {
		clock = base.Add(time.Duration(i) * runClaimRetryEvery)
		c.retryRunClaims(ctx)
	}
	if len(c.claimRetry) != 0 {
		t.Errorf("%d claim(s) still parked past the attempt bound", len(c.claimRetry))
	}
	if want := 1 + runClaimRetryLimit; len(fs.claims) != want {
		t.Errorf("the claim was offered %d times, want %d — one first offer plus its re-offers",
			len(fs.claims), want)
	}
}

// A store failure on the claim path is logged and DROPPED, never retried and never fatal.
//
// The direction is the one this design accepts everywhere: a missing claim reads
// `issued_never_claimed`, which is WITHHOLDING — the ledger cannot witness that the run started,
// which is a different statement from the run not happening. A terminal always outranks a missing
// claim, so the loss costs a diagnostic and never a coverage verdict. The proof is that the
// consumer keeps working afterwards.
func TestAFailedClaimNeitherRetriesNorStopsTheConsumer(t *testing.T) {
	fs := newFakeStore()
	fs.claimErr = errors.New("ledger unavailable")
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ExecutionRevision: 3}
	rec := &fakeRecorder{}
	disp := dispatch.NewInProc(8)
	c := New(fs, disp, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	at := time.Now().UTC()
	_ = disp.PublishResult(ctx, domain.Heartbeat{
		MonitorID: "m1", ExecutionRevision: 3, JobID: "11111111-1111-4111-8111-111111111111",
		JobIssuedAt: at, DueAt: at.Add(-time.Minute), Claim: &domain.RunClaim{At: at},
	})
	// An ordinary result behind it: if the failed claim had been retried in place or had stopped
	// the loop, this would never land.
	_ = disp.PublishResult(ctx, domain.Heartbeat{MonitorID: "m1", ExecutionRevision: 3, Up: true, Ts: at})

	deadline := time.Now().Add(2 * time.Second)
	for {
		fs.mu.Lock()
		claims, hbs := len(fs.claims), len(fs.hbs)
		fs.mu.Unlock()
		if hbs == 1 {
			if claims != 1 {
				t.Errorf("the failed claim was attempted %d times; it is dropped, not retried", claims)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the consumer stopped after a failed claim (claims=%d, heartbeats=%d)", claims, hbs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestReconcilerResolvingUpdateCarriesTheRecoverySentence (FR-043 §4.6, I14): the resolving update of
// a confirmed run of N > 1 is today's body, ONE space, and the snapshot's sentence — rendered from
// the snapshot handed in, never from the monitor row (which the confirming commit already reset and
// whose threshold may have been edited since). A nil snapshot, and a run of one, keep today's body
// byte for byte (I1).
func TestReconcilerResolvingUpdateCarriesTheRecoverySentence(t *testing.T) {
	const today = "Monitor recovered — automatically resolved."
	firstOK := time.Date(2026, 11, 16, 14, 4, 5, 250_000_000, time.FixedZone("UTC+4", 4*3600))
	cases := []struct {
		name     string
		recovery *domain.RecoverySnapshot
		want     string
	}{
		{"no snapshot", nil, today},
		{"run of one", &domain.RecoverySnapshot{Run: 1, Threshold: 1, FirstOK: firstOK}, today},
		{"run of three", &domain.RecoverySnapshot{Run: 3, Threshold: 3, FirstOK: firstOK},
			today + " Recovered: 3/3 consecutive checks passed; first OK at 2026-11-16T10:04:05Z"},
		{"threshold lowered mid-run", &domain.RecoverySnapshot{Run: 4, Threshold: 2, FirstOK: firstOK},
			today + " Recovered: 4/2 consecutive checks passed; first OK at 2026-11-16T10:04:05Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fs := newFakeStore()
			// The row says threshold 7 and no run: what a monitor looks like after the confirming
			// commit reset it and an edit raised the threshold. The sentence must ignore both.
			fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true, RecoveryThreshold: 7}
			ctx := context.Background()
			inc, err := fs.openAutoIncident(ctx, domain.Incident{
				ProjectID: "p1", MonitorID: "m1", Title: "api is down", Status: domain.IncidentInvestigating,
				Source: domain.SourceAuto,
			}, "Automatically opened: the monitor is failing its checks.", autoIncidentAuthor)
			if err != nil {
				t.Fatal(err)
			}
			rc := NewReconciler(fs, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			reconcileFlip(rc, ctx, domain.Heartbeat{MonitorID: "m1", Up: true}, domain.StatusDown, domain.StatusUp, false, c.recovery)
			ups := fs.updates[inc.ID]
			if len(ups) != 2 || ups[1].Status != domain.IncidentResolved {
				t.Fatalf("updates = %+v, want the opening and one resolving update", ups)
			}
			if ups[1].Body != c.want {
				t.Fatalf("resolving body = %q, want %q", ups[1].Body, c.want)
			}
		})
	}
}

// FR-042 §4.2 — the reconciler states no impact: the project's default is read in the inserting
// statement, so the number a monitor incident opens at is not decided here.
func TestTheReconcilerLeavesTheImpactToTheProjectDefault(t *testing.T) {
	fs := newFakeStore()
	fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
	rc := NewReconciler(fs, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	reconcileFlip(rc, context.Background(), domain.Heartbeat{MonitorID: "m1"}, domain.StatusUp, domain.StatusDown, false, nil)
	if len(fs.incidents) != 1 {
		t.Fatalf("incidents = %d, want 1", len(fs.incidents))
	}
	for _, inc := range fs.incidents {
		if inc.Impact != "" || inc.Source != domain.SourceAuto || inc.MonitorID != "m1" {
			t.Errorf("recorded create = %+v, want empty impact, source auto, monitor m1", inc)
		}
	}
}

// TestFR046AutoIncidentBlankAfterTheCutReadsTheStandardBody (FR-046 D2, I6): the opening quotes the
// message as the store cut it, and the blank test is made on that cut value. A message of only spaces
// longer than 2,000 characters is cut to "" (its ends are trimmed), so the opening is the standard
// body, never "Automatically opened: " with nothing after it. A short message is quoted as before.
func TestFR046AutoIncidentBlankAfterTheCutReadsTheStandardBody(t *testing.T) {
	const standard = "Automatically opened: the monitor is failing its checks."
	cases := []struct {
		name, msg, want string
	}{
		{"no message", "", standard},
		{"spaces over the limit", strings.Repeat(" ", domain.CheckMessageMax+500), standard},
		{"short message", "timeout", "Automatically opened: timeout"},
		{"padded message that fits once trimmed", "  " + strings.Repeat("x", domain.CheckMessageMax) + "  ",
			"Automatically opened: " + strings.Repeat("x", domain.CheckMessageMax)},
		{"long message", strings.Repeat("x", domain.CheckMessageMax+1),
			"Automatically opened: " + strings.Repeat("x", domain.CheckMessageMax-1) + "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fs := newFakeStore()
			fs.monitors["m1"] = domain.Monitor{ID: "m1", ProjectID: "p1", Name: "api", AutoIncident: true}
			rc := NewReconciler(fs, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			reconcileFlip(rc, context.Background(), domain.Heartbeat{MonitorID: "m1", Msg: c.msg}, domain.StatusUp, domain.StatusDown, false, nil)
			if len(fs.incidents) != 1 {
				t.Fatalf("incidents = %d, want 1", len(fs.incidents))
			}
			for id := range fs.incidents {
				ups := fs.updates[id]
				if len(ups) != 1 {
					t.Fatalf("updates = %+v, want the opening only", ups)
				}
				if ups[0].Body != c.want {
					t.Fatalf("opening body = %q (%d bytes), want %q", trimForLog(ups[0].Body), len(ups[0].Body), trimForLog(c.want))
				}
			}
		})
	}
}

func trimForLog(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

// iter-0232 round 5 (open defect 2): a result's text is cleaned in one place for every transport,
// the results consumer, so an AMQP worker's or an in-process result whose message holds a NUL or
// bytes that are not UTF-8 is stored with U+FFFD in their place. Before, only the agent door cleaned,
// and such a worker result failed the insert (ERROR record_result_failed) and was lost.
func TestTheConsumerCleansAResultsTextWhateverItsTransport(t *testing.T) {
	fs := newFakeStore()
	var logs strings.Builder
	c := New(fs, dispatch.NewInProc(1), &fakeRecorder{}, slog.New(slog.NewTextHandler(&logs, nil)))
	c.handle(context.Background(), domain.Heartbeat{MonitorID: "m1", Up: false, Msg: "rpc error: reset\x00 by peer"})
	c.handle(context.Background(), domain.Heartbeat{MonitorID: "m2", Up: false, Msg: "bad \xff\xfe bytes"})
	if strings.Contains(logs.String(), "record_result_failed") {
		t.Errorf("a result was lost:\n%s", logs.String())
	}
	got := map[string]string{}
	fs.mu.Lock()
	for _, hb := range fs.hbs {
		got[hb.MonitorID] = hb.Msg
	}
	fs.mu.Unlock()
	if got["m1"] != "rpc error: reset\uFFFD by peer" || got["m2"] != "bad \uFFFD bytes" {
		t.Errorf("stored messages %q, want each NUL and each run of bytes that are not UTF-8 replaced by U+FFFD", got)
	}
}

// iter-0232 round 5 (open defect 3): a probe error whose reason is outside the closed vocabulary is
// recorded with the vocabulary's reason for an unknown one, and one WARN names the reason sent,
// cleaned and cut to 64 bytes. Before, the store refused it (ERROR record_probe_error_failed) and the
// diagnostic was lost.
func TestAProbeErrorOutsideTheVocabularyIsRecordedAsUnknown(t *testing.T) {
	for _, c := range []struct {
		name, sent, logged string
	}{
		{"a reason the core does not know", "foo", "sent_reason=foo"},
		{"a long reason with a NUL", "x\x00" + strings.Repeat("y", 200), "sent_reason=\"x\uFFFD" + strings.Repeat("y", 60) + "\""},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := newFakeStore()
			fs.monitors["m1"] = domain.Monitor{ID: "m1", ExecutionRevision: 3}
			rec := &fakeRecorder{}
			var logs strings.Builder
			consumer := New(fs, dispatch.NewInProc(1), rec, slog.New(slog.NewTextHandler(&logs, nil)))
			consumer.handle(context.Background(), domain.Heartbeat{MonitorID: "m1", ExecutionRevision: 3,
				ProbeError: &domain.ProbeError{Reason: c.sent}})
			if got := fs.monitors["m1"].LastProbeErrorReason; got != domain.ProbeErrorUnknown {
				t.Errorf("recorded reason %q, want %q", got, domain.ProbeErrorUnknown)
			}
			rec.mu.Lock()
			n := rec.probeErrors[domain.ProbeErrorUnknown]
			rec.mu.Unlock()
			if n != 1 {
				t.Errorf("cerbix_executor_probe_error_total{reason=\"unknown\"} counted %d, want 1", n)
			}
			out := logs.String()
			if strings.Contains(out, "level=ERROR") {
				t.Errorf("an ERROR was logged:\n%s", out)
			}
			if k := strings.Count(out, "probe_error_reason_unknown"); k != 1 ||
				!strings.Contains(out, "level=WARN msg=probe_error_reason_unknown monitor_id=m1 "+c.logged+"\n") {
				t.Errorf("want one WARN probe_error_reason_unknown with %s, got:\n%s", c.logged, out)
			}
		})
	}
}

// iter-0232 round 5 (the coordinator's addition to open defect 2): a result whose canary_run_key holds
// a NUL or bytes that are not UTF-8 is dropped alone by the consumer, whatever its transport — one
// WARN result_dropped and one count of cerbix_result_rejected_total{reason="unstorable_canary_run_key"}
// — and the results around it are stored. Before, only the agent door dropped one; a worker's reached
// the store's canary release and failed (ERROR record_result_failed).
func TestTheConsumerDropsAResultWhoseRunKeyCannotBeHeldAlone(t *testing.T) {
	fs := newFakeStore()
	rec := &fakeRecorder{}
	var logs strings.Builder
	c := New(fs, dispatch.NewInProc(1), rec, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx := context.Background()
	c.handle(ctx, domain.Heartbeat{MonitorID: "before", Up: true, Msg: "ok"})
	c.handle(ctx, domain.Heartbeat{MonitorID: "bad", Up: true, Msg: "ok", CanaryRunKey: "run\x00key"})
	c.handle(ctx, domain.Heartbeat{MonitorID: "bad-utf8", Up: true, Msg: "ok", CanaryRunKey: "run\xffkey"})
	c.handle(ctx, domain.Heartbeat{MonitorID: "after", Up: true, Msg: "ok", CanaryRunKey: "1700000000"})
	stored := map[string]bool{}
	fs.mu.Lock()
	for _, hb := range fs.hbs {
		stored[hb.MonitorID] = true
	}
	fs.mu.Unlock()
	if !stored["before"] || !stored["after"] || stored["bad"] || stored["bad-utf8"] || len(stored) != 2 {
		t.Errorf("stored %v, want before and after only: the two results whose run key cannot be held dropped alone", stored)
	}
	out := logs.String()
	if strings.Contains(out, "level=ERROR") {
		t.Errorf("an ERROR was logged:\n%s", out)
	}
	for _, m := range []string{"bad", "bad-utf8"} {
		if !strings.Contains(out, "level=WARN msg=result_dropped reason=unstorable_canary_run_key monitor_id="+m+"\n") {
			t.Errorf("no WARN result_dropped for %s in:\n%s", m, out)
		}
	}
	if n := strings.Count(out, "result_dropped"); n != 2 {
		t.Errorf("%d result_dropped line(s), want 2:\n%s", n, out)
	}
	if n := rec.outcomeCount(domain.ResultDropUnstorableRunKey); n != 2 {
		t.Errorf("counted %d unstorable_canary_run_key outcome(s), want 2", n)
	}
}
