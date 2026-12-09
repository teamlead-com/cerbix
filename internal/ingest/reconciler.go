package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/events"
	"github.com/teamlead-com/cerbix/internal/store"
)

// ReconcileStore is the subset a post-commit reconciler needs.
type ReconcileStore interface {
	GetMonitor(ctx context.Context, id string) (domain.Monitor, error)
	// The SYSTEM doors: the reconciler is a machine writer, so they take no actor and write no audit
	// row (FR-026 D3). Each does the work of one transition, named by its sequence, only while the
	// transition still owes it — judged in the writing transaction under the monitor's row lock — and
	// settles the transition's debt in that transaction; store.ErrTransitionNotOwed when it owes
	// nothing any more (iter-0232 round 3, D-0297).
	OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, openingBody, author string, seq int64) (domain.Incident, error)
	ResolveAutoIncidentOfTransition(ctx context.Context, monitorID string, seq int64, body, author string) (string, error)
	// SettleIncidentDue clears the owed reconcile the transition seq recorded (migration 00127) and
	// reports whether seq is still the monitor's current transition.
	SettleIncidentDue(ctx context.Context, monitorID string, seq int64) (bool, error)
}

// RepairStore is what RepairDue reads besides ReconcileStore: the transitions whose reconcile is
// still owed, claimed for one pass. *store.Store implements it.
type RepairStore interface {
	ClaimDueIncidentReconciles(ctx context.Context, before time.Time, limit int) ([]store.IncidentDue, error)
}

// Reconciler runs the shared post-commit flow for an APPLIED status transition, from ANY
// live-state origin (scheduled ingest, push, dead-man, a canary shortage): open/resolve the
// auto-incident and publish an SSE event. Extracted so every origin runs identical post-commit logic
// instead of each re-implementing it. Best-effort: failures are logged, never fatal.
type Reconciler struct {
	store    ReconcileStore
	events   Publisher
	recorder Recorder
	logger   *slog.Logger
}

// NewReconciler builds a reconciler. events may be nil (no SSE); recorder may be nil.
func NewReconciler(store ReconcileStore, events Publisher, recorder Recorder, logger *slog.Logger) *Reconciler {
	return &Reconciler{store: store, events: events, recorder: recorder, logger: logger}
}

// WithEvents attaches the realtime publisher; nil-safe.
func (rc *Reconciler) WithEvents(p Publisher) *Reconciler {
	rc.events = p
	return rc
}

// transition is one applied status flip a reconcile does the work of.
type transition struct {
	hb         domain.Heartbeat
	prev, cur  domain.MonitorStatus
	suppressed bool
	// recovery is the snapshot of a confirmed down→up (FR-043 §4.6), nil for every other change; the
	// resolving update renders its sentence from it, never from the row.
	recovery *domain.RecoverySnapshot
	// seq is the transition's state_sequence: what its debt and the store's fence name.
	seq int64
}

// reconcileResult is how a reconcile of a transition ended.
type reconcileResult int

const (
	// reconcileFailed: the work was not done; the transition's debt stands for the leader's repair.
	reconcileFailed reconcileResult = iota
	// reconcileNotOwed: the transition owes nothing any more — superseded by a later one, settled, or
	// a DOWN an automatic incident already covers. Nothing was opened, resolved or published.
	reconcileNotOwed
	// reconcileDone: the work was done (or there was none) and the debt settled with it.
	reconcileDone
)

// ReconcileOutcome reconciles an applied flip the store reported (o.Prev != o.Cur): it opens or
// resolves the monitor's automatic incident and settles the debt the flip recorded with it, in one
// transaction, and publishes the live status event — only while the flip is still the monitor's
// latest and still owes that work (iter-0232 round 3, D-0297): a reconcile that comes after a later
// flip, or after the leader's repair did the work, does nothing. A reconcile that did not finish — a
// stop, a failing database — leaves the debt standing, and the leader's RepairDue does the work later,
// from the monitor's state.
//
// o.Recovery is the snapshot of a confirmed down→up (FR-043 §4.6) — the resolving update renders its
// sentence from it, never from the row.
func (rc *Reconciler) ReconcileOutcome(ctx context.Context, hb domain.Heartbeat, o store.ResultOutcome) {
	rc.reconcile(ctx, transition{hb: hb, prev: o.Prev, cur: o.Cur, suppressed: o.Suppressed, recovery: o.Recovery, seq: o.Seq},
		autoIncidentOpenAttempts, true)
}

// failed logs a reconcile's failure at ERROR — unless its context was cancelled: the process or
// the leader that ran it is stopping, the transition's owed reconcile still stands, and the next
// leader's RepairDue does the work (iter-0232 round 2). A context that ran out of its own time is a
// failure and is logged.
func (rc *Reconciler) failed(ctx context.Context, msg string, args ...any) {
	if errors.Is(context.Cause(ctx), context.Canceled) {
		return
	}
	rc.logger.Error(msg, args...)
}

// repairBatch bounds the owed reconciles one RepairDue claims.
const repairBatch = 100

// RepairDue reconciles the transitions whose reconcile is still owed and was due before before — a
// stop, a crash or a failure came between the transition's commit and its reconciler (iter-0232
// round 2, defect 14). It claims up to repairBatch of them, oldest first; each claimed one is due
// again only a grace period later, so one the pass cannot repair goes behind every other and does not
// hold the queue (round 3, D-0297). It works from the monitor's state NOW, as the claim read it, and
// every write is fenced again in its own transaction against what committed since:
//   - the transition is superseded (the monitor flipped since, or was retired or re-armed): settled
//     only, the later flip carries its own debt;
//   - the monitor is down and an automatic incident already covers this outage (opened, perhaps
//     resolved by a person since): settled only;
//   - the monitor is down: its automatic incident is opened as the live reconciler would (the
//     monitor's auto_incident is read now), in one attempt; the opening says the monitor is failing
//     its checks;
//   - the monitor is up: its open automatic incident, if any, is resolved;
//   - any other status: settled only.
//
// It publishes a live status event, and counts the debt repaired, only for an incident it opened or
// resolved itself (iter-0232 round 4, D-0297 decision 27, invariant 9): a resolve that finds nothing
// open or the incident already closed, and an opening that finds one already open (ErrAlreadyOpen),
// settle the debt and neither publish nor count. A monitor deleted meanwhile is gone, not a failure.
// It returns that count and the claim's error; a stop ends it, and what it did not reach is due again
// a grace period later.
func (rc *Reconciler) RepairDue(ctx context.Context, rs RepairStore, before time.Time) (int, error) {
	due, err := rs.ClaimDueIncidentReconciles(ctx, before, repairBatch)
	if err != nil {
		return 0, err
	}
	repaired := 0
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		work := d.Current && !(d.Status == domain.StatusDown && d.Covered) &&
			(d.Status == domain.StatusDown || d.Status == domain.StatusUp)
		if !work {
			rc.settle(ctx, d.MonitorID, d.Seq)
			continue
		}
		prev := domain.StatusUp
		if d.Status == domain.StatusUp {
			prev = domain.StatusDown
		}
		t := transition{hb: domain.Heartbeat{MonitorID: d.MonitorID, Up: d.Status == domain.StatusUp, Ts: time.Now().UTC()},
			prev: prev, cur: d.Status, seq: d.Seq}
		if res, changed := rc.reconcile(ctx, t, 1, false); res == reconcileDone && changed {
			repaired++
		}
	}
	return repaired, nil
}

// reconcile does the work the transition owes and settles its debt; it reports how it ended and
// whether it changed an incident — opened one, or resolved one that was open. attempts bounds the
// opening's tries. The live status event is published once the work is done and the transition
// current: by a live reconcile for every flip, by the repair (live false) only for an incident it
// opened or resolved. A monitor that no longer exists owes nothing: its debt was on its row.
func (rc *Reconciler) reconcile(ctx context.Context, t transition, attempts int, live bool) (reconcileResult, bool) {
	mon, err := rc.store.GetMonitor(ctx, t.hb.MonitorID)
	if errors.Is(err, store.ErrNotFound) {
		return reconcileNotOwed, false // deleted since the transition, with its debt
	}
	if err != nil {
		rc.failed(ctx, "transition_get_monitor_failed", "monitor_id", t.hb.MonitorID, "error", err.Error())
		return reconcileFailed, false
	}
	var res reconcileResult
	changed := false
	switch {
	case t.cur == domain.StatusDown && t.prev != domain.StatusDown && mon.AutoIncident && !t.suppressed:
		// Opening is opt-out per monitor and suppressed during maintenance; resolving stays
		// unconditional so an already-open auto-incident still closes on recovery even if
		// auto-incidents were turned off meanwhile.
		res, changed = rc.openAutoIncident(ctx, mon, t, attempts)
	case t.cur == domain.StatusUp && t.prev != domain.StatusUp:
		// Any transition INTO up resolves an open auto-incident — not just down→up.
		// A monitor re-enabled while a pre-disable auto-incident is still open recovers
		// as pending→up (re-arm sets pending, D-0144); that must close the stale incident
		// too. A resolve with nothing open does nothing, so a normal first pending→up (no
		// incident) costs one transaction and changes nothing but the debt.
		res, changed = rc.resolveAutoIncident(ctx, t)
	default:
		res = rc.settle(ctx, t.hb.MonitorID, t.seq)
	}
	if res == reconcileDone && (live || changed) && rc.events != nil {
		rc.events.Publish(events.Event{
			Type: "status", MonitorID: mon.ID, ProjectID: mon.ProjectID,
			Status: string(t.cur), LatencyMS: t.hb.LatencyMS, TS: t.hb.Ts,
		})
	}
	return res, changed
}

// settle clears the owed reconcile of a transition that owes no incident work. A failure leaves it
// for RepairDue, which settles it then.
func (rc *Reconciler) settle(ctx context.Context, monitorID string, seq int64) reconcileResult {
	current, err := rc.store.SettleIncidentDue(ctx, monitorID, seq)
	if err != nil {
		rc.failed(ctx, "incident_due_settle_failed", "monitor_id", monitorID, "error", err.Error())
		return reconcileFailed
	}
	if !current {
		return reconcileNotOwed
	}
	return reconcileDone
}

// openAutoIncident reports how the opening ended and whether it opened an incident: an automatic
// incident already open covers the outage — the work is done, and no incident changed.
func (rc *Reconciler) openAutoIncident(ctx context.Context, mon domain.Monitor, t transition, attempts int) (reconcileResult, bool) {
	hb := t.hb
	// No lookup of an open incident first: the store's opener makes that check itself, under the
	// monitor's phone lock (FR-041b §3 D32 revision 14), and answers ErrAlreadyOpen without a second
	// incident — after letting the open one cover this outage (its monitor_seq raised, this outage's
	// phone rows attached). A lookup here would return before the opener ran, and the rows of a monitor
	// that fell again while its incident stayed open would never find it.
	// FR-046 D2: the message is the caller's copy, not the stored one, so it is cut here exactly as
	// the store cut it — the opening quotes what the heartbeat holds. The blank test is made on the
	// CUT value: a message of only spaces over the limit is cut to "" and reads the standard body.
	body := "Automatically opened: the monitor is failing its checks."
	if msg := domain.CutCheckMessage(hb.Msg); msg != "" {
		body = "Automatically opened: " + msg
	}
	inc := domain.Incident{
		ProjectID: mon.ProjectID,
		MonitorID: mon.ID,
		Title:     mon.Name + " is down",
		Status:    domain.IncidentInvestigating,
		Source:    domain.SourceAuto,
	}
	// Retry a transient failure: for an escalation-policy monitor the on-call ladder pages
	// OVER this incident and the flat down-notify is suppressed, so a lost incident-create
	// means the outage goes entirely unalerted. A bounded retry rides out a brief DB blip.
	// (An open incident, or a concurrent create → ErrAlreadyOpen, is success, not retried; a
	// transition that owes the opening no more is neither.) The repair makes one attempt: its next
	// pass is the retry.
	var created domain.Incident
	var err error
	for attempt := 1; ; attempt++ {
		created, err = rc.store.OpenAutoIncidentOfTransition(ctx, inc, body, autoIncidentAuthor, t.seq)
		if errors.Is(err, store.ErrAlreadyOpen) {
			return reconcileDone, false // already open, or a concurrent down transition opened it first — benign
		}
		if errors.Is(err, store.ErrTransitionNotOwed) {
			return reconcileNotOwed, false
		}
		if err == nil || attempt >= attempts || ctx.Err() != nil {
			break
		}
		rc.logger.Warn("auto_incident_open_retry", "monitor_id", hb.MonitorID, "attempt", attempt, "error", err.Error())
		if !sleepCtx(ctx, autoIncidentOpenBackoff) {
			return reconcileFailed, false // shutting down: the transition's owed reconcile stands
		}
	}
	if err != nil {
		rc.failed(ctx, "auto_incident_open_failed", "monitor_id", hb.MonitorID, "escalation", mon.EscalationPolicyID != "", "error", err.Error())
		return reconcileFailed, false
	}
	if rc.recorder != nil {
		rc.recorder.RecordIncidentOpened()
	}
	rc.logger.Info("auto_incident_opened", "monitor_id", hb.MonitorID, "incident_id", created.ID)
	return reconcileDone, true
}

// resolveAutoIncident closes the monitor's open auto-incident. The resolving update is dated by the
// store with its own transaction's clock — the instant the recovery was CONFIRMED (FR-043 D5) — and,
// for a confirmed run of more than one success, carries the snapshot's sentence after one space
// (§4.6). The snapshot is the confirming transaction's, never the monitor row, which that commit has
// already reset. Nothing open — none was, or a person resolved it first — is the work done: the
// recovery wanted the incident closed, and closed it is (iter-0232 round 3, D-0297) — but no incident
// changed, which the second result says: true only when this resolve closed an open incident.
func (rc *Reconciler) resolveAutoIncident(ctx context.Context, t transition) (reconcileResult, bool) {
	body := "Monitor recovered — automatically resolved."
	if s := t.recovery.Sentence(); s != "" {
		body += " " + s
	}
	id, err := rc.store.ResolveAutoIncidentOfTransition(ctx, t.hb.MonitorID, t.seq, body, autoIncidentAuthor)
	switch {
	case errors.Is(err, store.ErrTransitionNotOwed):
		return reconcileNotOwed, false
	case errors.Is(err, store.ErrIncidentTerminal):
		// Closed already, by a person: the work is done, not failed. The store's door answers that
		// itself (""); this keeps a door that refuses it from turning a done recovery into an ERROR.
		return rc.settle(ctx, t.hb.MonitorID, t.seq), false
	case err != nil:
		rc.failed(ctx, "auto_incident_resolve_failed", "monitor_id", t.hb.MonitorID, "error", err.Error())
		return reconcileFailed, false
	}
	if id == "" {
		return reconcileDone, false
	}
	rc.logger.Info("auto_incident_resolved", "monitor_id", t.hb.MonitorID, "incident_id", id)
	return reconcileDone, true
}
