package scheduler

// iter-0232 item 25: a leader that is stopping — the process's shutdown, or lead cancelling the loops
// it started — does not report the store calls its own stop interrupted as failures. Every step the
// leader runs is driven here through Run with its store call held in flight until the leader's
// context is cancelled, the way pgx answers a query whose context ends: the stop must write no
// *_failed line (nor any other WARN or ERROR) and count no error. The same step answering a real
// error while the leader lives still logs its line, and still counts where it counted.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/store"
)

// errStepBoom is the real error a step answers in the live case.
var errStepBoom = errors.New("store: the database answered an error")

// stepGate holds one named operation in flight until its context ends (block), or makes it answer
// errStepBoom (fail). Every other gated operation answers its context's error once that context has
// ended, as a pgx call does, and otherwise proceeds.
type stepGate struct {
	block, fail string
	entered     chan struct{}
	once        sync.Once
}

func newStepGate(block, fail string) *stepGate {
	return &stepGate{block: block, fail: fail, entered: make(chan struct{})}
}

func (g *stepGate) pass(ctx context.Context, op string) error {
	switch op {
	case g.fail:
		g.once.Do(func() { close(g.entered) })
		return errStepBoom
	case g.block:
		g.once.Do(func() { close(g.entered) })
		<-ctx.Done()
		return ctx.Err()
	}
	return ctx.Err()
}

// gatedStore puts every store call the leader makes behind the gate.
type gatedStore struct {
	*fakeStore
	g *stepGate
}

func (s *gatedStore) TryBecomeLongLivedLeader(ctx context.Context, key int64, holder store.LeaderHolder) (LeaderSession, bool, error) {
	if err := s.g.pass(ctx, "TryBecomeLongLivedLeader"); err != nil {
		return nil, false, err
	}
	ls, ok, err := s.fakeStore.TryBecomeLongLivedLeader(ctx, key, holder)
	if ls == nil {
		return nil, ok, err
	}
	return &gatedSession{fakeLeaderSession: ls.(*fakeLeaderSession), g: s.g}, ok, err
}

func (s *gatedStore) ListEnabledMonitorSnapshots(ctx context.Context) ([]domain.Monitor, error) {
	if err := s.g.pass(ctx, "ListEnabledMonitorSnapshots"); err != nil {
		return nil, err
	}
	return s.fakeStore.ListEnabledMonitorSnapshots(ctx)
}

func (s *gatedStore) MaterializeExecutionConfigs(ctx context.Context, ids []string, carrier map[string]int) ([]store.MaterializedExecution, error) {
	if err := s.g.pass(ctx, "MaterializeExecutionConfigs"); err != nil {
		return nil, err
	}
	return s.fakeStore.MaterializeExecutionConfigs(ctx, ids, carrier)
}

// ClaimDueIncidentReconciles hands out two owed reconciles for the leader's repair to work (iter-0232
// round 2, defect 14): the push monitor's DOWN, which it opens, and an earlier transition of another
// monitor that a later one superseded, which it only settles (round 3: an opening settles its debt in
// its own transaction, so only a debt without work reaches SettleIncidentDue).
func (s *gatedStore) ClaimDueIncidentReconciles(ctx context.Context, _ time.Time, _ int) ([]store.IncidentDue, error) {
	if err := s.g.pass(ctx, "ClaimDueIncidentReconciles"); err != nil {
		return nil, err
	}
	return []store.IncidentDue{{MonitorID: "m-push", Seq: 2, Status: domain.StatusDown, Current: true},
		{MonitorID: "m-plain", Seq: 1, Status: domain.StatusDown, Current: false}}, nil
}

// gatedReconcileStore is the reconciler's store, behind the same gate: the dead-man's DOWN and the
// leader's repair open the push monitor's automatic incident through it.
type gatedReconcileStore struct{ g *stepGate }

func (s gatedReconcileStore) GetMonitor(ctx context.Context, id string) (domain.Monitor, error) {
	if err := s.g.pass(ctx, "GetMonitor"); err != nil {
		return domain.Monitor{}, err
	}
	return domain.Monitor{ID: id, ProjectID: "p-1", Name: "push", Type: domain.MonitorPush, AutoIncident: true}, nil
}

func (s gatedReconcileStore) OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, _, _ string, _ int64) (domain.Incident, error) {
	if err := s.g.pass(ctx, "OpenAutoIncidentOfTransition"); err != nil {
		return domain.Incident{}, err
	}
	inc.ID = "i-1"
	return inc, nil
}

func (s gatedReconcileStore) ResolveAutoIncidentOfTransition(ctx context.Context, _ string, _ int64, _, _ string) (string, error) {
	if err := s.g.pass(ctx, "ResolveAutoIncidentOfTransition"); err != nil {
		return "", err
	}
	return "", nil
}

func (s gatedReconcileStore) SettleIncidentDue(ctx context.Context, _ string, _ int64) (bool, error) {
	if err := s.g.pass(ctx, "SettleIncidentDue"); err != nil {
		return false, err
	}
	return true, nil
}

func (s *gatedStore) StalePushMonitors(ctx context.Context) ([]domain.Monitor, error) {
	if err := s.g.pass(ctx, "StalePushMonitors"); err != nil {
		return nil, err
	}
	return s.fakeStore.StalePushMonitors(ctx)
}

func (s *gatedStore) RecordDeadmanResult(ctx context.Context, id string, rev int64, cutoff time.Time) (store.ResultOutcome, error) {
	if err := s.g.pass(ctx, "RecordDeadmanResult"); err != nil {
		return store.ResultOutcome{}, err
	}
	return s.fakeStore.RecordDeadmanResult(ctx, id, rev, cutoff)
}

func (s *gatedStore) RollupDailyAvailability(ctx context.Context, from, to time.Time) error {
	if err := s.g.pass(ctx, "RollupDailyAvailability"); err != nil {
		return err
	}
	return s.fakeStore.RollupDailyAvailability(ctx, from, to)
}

func (s *gatedStore) EnsureHeartbeatPartitions(ctx context.Context, ahead int) error {
	if err := s.g.pass(ctx, "EnsureHeartbeatPartitions"); err != nil {
		return err
	}
	return s.fakeStore.EnsureHeartbeatPartitions(ctx, ahead)
}

func (s *gatedStore) LoadDueExpectations(ctx context.Context, ids []string) (map[string]store.DueExpectation, error) {
	if err := s.g.pass(ctx, "LoadDueExpectations"); err != nil {
		return nil, err
	}
	return s.fakeStore.LoadDueExpectations(ctx, ids)
}

func (s *gatedStore) ReserveExpectations(ctx context.Context, now time.Time, items []store.ExpectationAdvance) ([]store.ExpectationReservation, []store.ExpectationRejection, error) {
	if err := s.g.pass(ctx, "ReserveExpectations"); err != nil {
		return nil, nil, err
	}
	return s.fakeStore.ReserveExpectations(ctx, now, items)
}

func (s *gatedStore) ConfirmExpectations(ctx context.Context, now time.Time, items []store.ExpectationConfirm) (int, error) {
	if err := s.g.pass(ctx, "ConfirmExpectations"); err != nil {
		return 0, err
	}
	return s.fakeStore.ConfirmExpectations(ctx, now, items)
}

func (s *gatedStore) EnsureExpectedRunPartitions(ctx context.Context, ahead int) error {
	if err := s.g.pass(ctx, "EnsureExpectedRunPartitions"); err != nil {
		return err
	}
	return s.fakeStore.EnsureExpectedRunPartitions(ctx, ahead)
}

func (s *gatedStore) PurgeOldExpectedRuns(ctx context.Context, cutoff time.Time) (int, error) {
	if err := s.g.pass(ctx, "PurgeOldExpectedRuns"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeOldExpectedRuns(ctx, cutoff)
}

func (s *gatedStore) ExpectedRunHOTRatio(ctx context.Context) (metrics.ExpectedRunHOTStat, error) {
	if err := s.g.pass(ctx, "ExpectedRunHOTRatio"); err != nil {
		return metrics.ExpectedRunHOTStat{}, err
	}
	return s.fakeStore.ExpectedRunHOTRatio(ctx)
}

func (s *gatedStore) ClaimCanaryInflight(ctx context.Context, id, region, runKey string, ttl time.Duration) error {
	if err := s.g.pass(ctx, "ClaimCanaryInflight"); err != nil {
		return err
	}
	return s.fakeStore.ClaimCanaryInflight(ctx, id, region, runKey, ttl)
}

func (s *gatedStore) EnsureServiceFactPartitions(ctx context.Context, ahead int) error {
	if err := s.g.pass(ctx, "EnsureServiceFactPartitions"); err != nil {
		return err
	}
	return s.fakeStore.EnsureServiceFactPartitions(ctx, ahead)
}

func (s *gatedStore) PurgeOldHeartbeats(ctx context.Context, cutoff time.Time) (int, error) {
	if err := s.g.pass(ctx, "PurgeOldHeartbeats"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeOldHeartbeats(ctx, cutoff)
}

func (s *gatedStore) EnqueueRenotifyReminders(ctx context.Context) (int, error) {
	if err := s.g.pass(ctx, "EnqueueRenotifyReminders"); err != nil {
		return 0, err
	}
	return s.fakeStore.EnqueueRenotifyReminders(ctx)
}

func (s *gatedStore) EvaluateBurnAlerts(ctx context.Context) (int, int, error) {
	if err := s.g.pass(ctx, "EvaluateBurnAlerts"); err != nil {
		return 0, 0, err
	}
	return s.fakeStore.EvaluateBurnAlerts(ctx)
}

func (s *gatedStore) EnqueueDueSLAReports(ctx context.Context) (int, error) {
	if err := s.g.pass(ctx, "EnqueueDueSLAReports"); err != nil {
		return 0, err
	}
	return s.fakeStore.EnqueueDueSLAReports(ctx)
}

func (s *gatedStore) EvaluateRegionWorkerAlerts(ctx context.Context, live map[string]bool, grace int) (int, int, error) {
	if err := s.g.pass(ctx, "EvaluateRegionWorkerAlerts"); err != nil {
		return 0, 0, err
	}
	return s.fakeStore.EvaluateRegionWorkerAlerts(ctx, live, grace)
}

func (s *gatedStore) AdvanceEscalations(ctx context.Context) (store.EscalationPass, error) {
	if err := s.g.pass(ctx, "AdvanceEscalations"); err != nil {
		return store.EscalationPass{}, err
	}
	return s.fakeStore.AdvanceEscalations(ctx)
}

func (s *gatedStore) LiveCredentialReadyAgentRegions(ctx context.Context, within time.Duration, min int) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveCredentialReadyAgentRegions"); err != nil {
		return nil, err
	}
	return s.fakeStore.LiveCredentialReadyAgentRegions(ctx, within, min)
}

func (s *gatedStore) LiveLedgerReadyAgentRegions(ctx context.Context, within time.Duration) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveLedgerReadyAgentRegions"); err != nil {
		return nil, err
	}
	return s.fakeStore.LiveLedgerReadyAgentRegions(ctx, within)
}

func (s *gatedStore) LiveCanaryAgentCapabilities(ctx context.Context, within time.Duration) (map[string][]string, error) {
	if err := s.g.pass(ctx, "LiveCanaryAgentCapabilities"); err != nil {
		return nil, err
	}
	return s.fakeStore.LiveCanaryAgentCapabilities(ctx, within)
}

func (s *gatedStore) PurgeExpiredPullJobs(ctx context.Context) (int, error) {
	if err := s.g.pass(ctx, "PurgeExpiredPullJobs"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeExpiredPullJobs(ctx)
}

func (s *gatedStore) PurgeExpiredPullTests(ctx context.Context) (int, error) {
	if err := s.g.pass(ctx, "PurgeExpiredPullTests"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeExpiredPullTests(ctx)
}

func (s *gatedStore) CloseStalePhoneDeliveries(ctx context.Context) ([]store.ClosedPhoneDelivery, error) {
	if err := s.g.pass(ctx, "CloseStalePhoneDeliveries"); err != nil {
		return nil, err
	}
	return s.fakeStore.CloseStalePhoneDeliveries(ctx)
}

func (s *gatedStore) PurgePhoneVerifications(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := s.g.pass(ctx, "PurgePhoneVerifications"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgePhoneVerifications(ctx, olderThan)
}

func (s *gatedStore) PurgePhoneDeliveries(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := s.g.pass(ctx, "PurgePhoneDeliveries"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgePhoneDeliveries(ctx, olderThan)
}

func (s *gatedStore) ClosePhoneAckCodes(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := s.g.pass(ctx, "ClosePhoneAckCodes"); err != nil {
		return 0, err
	}
	return s.fakeStore.ClosePhoneAckCodes(ctx, olderThan)
}

func (s *gatedStore) ClaimPhoneQuotaWarning(ctx context.Context) (domain.PhoneQuotaWarning, bool, error) {
	if err := s.g.pass(ctx, "ClaimPhoneQuotaWarning"); err != nil {
		return domain.PhoneQuotaWarning{}, false, err
	}
	return s.fakeStore.ClaimPhoneQuotaWarning(ctx)
}

func (s *gatedStore) PurgeOrphanPhoneQuotaUsage(ctx context.Context) (int, error) {
	if err := s.g.pass(ctx, "PurgeOrphanPhoneQuotaUsage"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeOrphanPhoneQuotaUsage(ctx)
}

func (s *gatedStore) PhoneInstanceQuotaUsed(ctx context.Context) (int64, int64, error) {
	if err := s.g.pass(ctx, "PhoneInstanceQuotaUsed"); err != nil {
		return 0, 0, err
	}
	return s.fakeStore.PhoneInstanceQuotaUsed(ctx)
}

func (s *gatedStore) PurgeStaleAgentHeartbeats(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := s.g.pass(ctx, "PurgeStaleAgentHeartbeats"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeStaleAgentHeartbeats(ctx, olderThan)
}

func (s *gatedStore) PurgeDeliveredOutbox(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := s.g.pass(ctx, "PurgeDeliveredOutbox"); err != nil {
		return 0, err
	}
	return s.fakeStore.PurgeDeliveredOutbox(ctx, olderThan)
}

func (s *gatedStore) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	if err := s.g.pass(ctx, "DeleteExpiredSessions"); err != nil {
		return 0, err
	}
	return s.fakeStore.DeleteExpiredSessions(ctx)
}

func (s *gatedStore) DeleteExpiredAuthFlows(ctx context.Context) (int64, error) {
	if err := s.g.pass(ctx, "DeleteExpiredAuthFlows"); err != nil {
		return 0, err
	}
	return s.fakeStore.DeleteExpiredAuthFlows(ctx)
}

func (s *gatedStore) PullQueueStats(ctx context.Context) ([]metrics.PullStat, error) {
	if err := s.g.pass(ctx, "PullQueueStats"); err != nil {
		return nil, err
	}
	return s.fakeStore.PullQueueStats(ctx)
}

func (s *gatedStore) ServiceReliabilityStats(ctx context.Context) (metrics.ServiceReliabilityStat, error) {
	if err := s.g.pass(ctx, "ServiceReliabilityStats"); err != nil {
		return metrics.ServiceReliabilityStat{}, err
	}
	return s.fakeStore.ServiceReliabilityStats(ctx)
}

func (s *gatedStore) ServiceAlertStats(ctx context.Context) (metrics.ServiceAlertStat, error) {
	if err := s.g.pass(ctx, "ServiceAlertStats"); err != nil {
		return metrics.ServiceAlertStat{}, err
	}
	return s.fakeStore.ServiceAlertStats(ctx)
}

func (s *gatedStore) RunGateLedgerMaintenancePass(ctx context.Context, passStart time.Time, cfg store.GateMaintenanceConfig,
	clock func() time.Time, m store.GateMaintenanceMetrics) (store.GateMaintenanceReport, bool, error) {
	if err := s.g.pass(ctx, "RunGateLedgerMaintenancePass"); err != nil {
		return store.GateMaintenanceReport{}, true, err
	}
	return s.fakeStore.RunGateLedgerMaintenancePass(ctx, passStart, cfg, clock, m)
}

func (s *gatedStore) PurgeChangeGroups(ctx context.Context, cutoff time.Time, perBatch int) (int, int, error) {
	if err := s.g.pass(ctx, "PurgeChangeGroups"); err != nil {
		return 0, 0, err
	}
	return s.fakeStore.PurgeChangeGroups(ctx, cutoff, perBatch)
}

func (s *gatedStore) CountServiceChanges(ctx context.Context) (int64, error) {
	if err := s.g.pass(ctx, "CountServiceChanges"); err != nil {
		return 0, err
	}
	return s.fakeStore.CountServiceChanges(ctx)
}

// RunAuditRetentionPass makes the gated store an auditRetentionRunner, as StoreAdapter is. Its
// answers are the real pass's: "budget" when the context ends between batches, "error" for a failed
// statement — both with the error.
func (s *gatedStore) RunAuditRetentionPass(ctx context.Context, _ store.AuditRetentionConfig) (store.AuditRetentionReport, bool, string, error) {
	if err := s.g.pass(ctx, "RunAuditRetentionPass"); err != nil {
		if ctx.Err() != nil {
			return store.AuditRetentionReport{Deleted: 3}, true, "budget", err
		}
		return store.AuditRetentionReport{}, true, "error", err
	}
	return store.AuditRetentionReport{}, true, "empty", nil
}

// gatedSession puts the session's fenced calls and its Check behind the gate.
type gatedSession struct {
	*fakeLeaderSession
	g *stepGate
}

func (s *gatedSession) Check(ctx context.Context) (bool, error) {
	if err := s.g.pass(ctx, "Check"); err != nil {
		// The real session: a Check that answers an error loses the session.
		s.markLost(store.LeadershipLostCheckFailed)
		return false, err
	}
	return s.fakeLeaderSession.Check(ctx)
}

func (s *gatedSession) RunServiceSlice(ctx context.Context, deadline time.Time) (bool, error) {
	if err := s.g.pass(ctx, "RunServiceSlice"); err != nil {
		return false, err
	}
	return s.fakeLeaderSession.RunServiceSlice(ctx, deadline)
}

func (s *gatedSession) EvaluateServiceAlerts(ctx context.Context, cadence time.Duration) (store.ServiceAlertEvaluation, error) {
	if err := s.g.pass(ctx, "EvaluateServiceAlerts"); err != nil {
		return store.ServiceAlertEvaluation{}, err
	}
	return s.fakeLeaderSession.EvaluateServiceAlerts(ctx, cadence)
}

func (s *gatedSession) EvaluateServiceBurnAlerts(ctx context.Context, cadence time.Duration) (store.ServiceBurnEvaluation, error) {
	if err := s.g.pass(ctx, "EvaluateServiceBurnAlerts"); err != nil {
		return store.ServiceBurnEvaluation{}, err
	}
	return s.fakeLeaderSession.EvaluateServiceBurnAlerts(ctx, cadence)
}

// gatedSources is the leader's other inputs: the management API's region sources, the phone retry
// and fallback, the quota mailer and the dispatcher.
type gatedSources struct {
	g    *stepGate
	disp dispatch.Dispatcher
}

func (s *gatedSources) LiveJobRegions(ctx context.Context) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveJobRegions"); err != nil {
		return nil, err
	}
	return map[string]bool{"core": true, "secure": true}, nil
}

func (s *gatedSources) LiveCredentialJobRegions(ctx context.Context) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveCredentialJobRegions"); err != nil {
		return nil, err
	}
	return map[string]bool{"secure": true}, nil
}

func (s *gatedSources) LiveCredentialV3JobRegions(ctx context.Context) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveCredentialV3JobRegions"); err != nil {
		return nil, err
	}
	return map[string]bool{}, nil
}

func (s *gatedSources) LiveLedgerJobRegions(ctx context.Context) (map[string]bool, error) {
	if err := s.g.pass(ctx, "LiveLedgerJobRegions"); err != nil {
		return nil, err
	}
	return map[string]bool{}, nil
}

func (s *gatedSources) LiveCanaryJobRegions(ctx context.Context) (map[string][]string, error) {
	if err := s.g.pass(ctx, "LiveCanaryJobRegions"); err != nil {
		return nil, err
	}
	return map[string][]string{}, nil
}

func (s *gatedSources) RetryDuePhoneCalls(ctx context.Context) (int, error) {
	return 0, s.g.pass(ctx, "RetryDuePhoneCalls")
}

func (s *gatedSources) SweepPhoneFallbacks(ctx context.Context) (int, error) {
	return 0, s.g.pass(ctx, "SweepPhoneFallbacks")
}

func (s *gatedSources) Enabled() bool   { return true }
func (s *gatedSources) BaseURL() string { return "https://cerbix.example.com" }

// SendContext is a mail server that took nothing: a refusal or a cut-off send is marked
// mailer.ErrNotAccepted, as internal/mailer marks every failure before the message's end was written.
func (s *gatedSources) SendContext(ctx context.Context, _, _, _ string) error {
	if err := s.g.pass(ctx, "SendContext"); err != nil {
		return fmt.Errorf("%w: %w", mailer.ErrNotAccepted, err)
	}
	return nil
}

func (s *gatedSources) PublishJob(ctx context.Context, job dispatch.CheckJob) error {
	if err := s.g.pass(ctx, "PublishJob"); err != nil {
		return err
	}
	return s.disp.PublishJob(ctx, job)
}
func (s *gatedSources) Jobs() <-chan dispatch.DeliveredJob                           { return s.disp.Jobs() }
func (s *gatedSources) PublishResult(ctx context.Context, hb domain.Heartbeat) error { return nil }
func (s *gatedSources) Results() <-chan domain.Heartbeat                             { return nil }
func (s *gatedSources) Close() error                                                 { return nil }

// errorSinks records every error the leader counts: a slice, an alert arm's pass, a stats sample
// that marks the subsystem unavailable, a fact-maintenance failure, a secret or transport failure, a
// canary refusal and an audit-retention pass's result.
type errorSinks struct {
	mu     sync.Mutex
	counts []string
}

func (e *errorSinks) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.counts = append(e.counts, s)
}

func (e *errorSinks) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.counts...)
}

func (e *errorSinks) SetServiceReliabilityStats(metrics.ServiceReliabilityStat) {}
func (e *errorSinks) SetServiceWedged(wedged bool, reason string) {
	if wedged && strings.Contains(reason, "unavailable") {
		e.add("service_wedged: " + reason)
	}
}
func (e *errorSinks) SetServiceFactMaintenance(ok bool, _ int64) {
	if !ok {
		e.add("service_fact_maintenance: failed")
	}
}
func (e *errorSinks) ClearServiceReliabilityStats() {}
func (e *errorSinks) RecordServiceSlice(outcome string) {
	if outcome == "error" || outcome == "budget" {
		e.add("service_slice: " + outcome)
	}
}
func (e *errorSinks) RecordServiceAlertEvaluations(signal, outcome string, n int) {
	if outcome == "error" && n > 0 {
		e.add("service_alert_evaluations: " + signal + " error")
	}
}
func (e *errorSinks) RecordServiceAlertWithheld(string, string, int) {}
func (e *errorSinks) RecordServiceAlertEmitted(string, string, int)  {}
func (e *errorSinks) RecordServiceIncidents(string, int)             {}
func (e *errorSinks) RecordEscalationSteps(string, int)              {}
func (e *errorSinks) SetServiceAlertPass(string, int64, float64)     {}
func (e *errorSinks) SetServiceAlertStats(metrics.ServiceAlertStat)  {}
func (e *errorSinks) SetServiceAlertStalled(string, bool, string)    {}
func (e *errorSinks) RecordSecretResolutionFailure(reason string) {
	e.add("secret_resolution: " + reason)
}
func (e *errorSinks) RecordDispatchTransportFailure(reason string) {
	e.add("dispatch_transport: " + reason)
}
func (e *errorSinks) RecordCanaryDispatchRefused(reason string)     { e.add("canary_refused: " + reason) }
func (e *errorSinks) SetExpectedRunHOT(*metrics.ExpectedRunHOTStat) {}
func (e *errorSinks) SetPullStats([]metrics.PullStat)               {}
func (e *errorSinks) SetChangesRetained(int64)                      {}
func (e *errorSinks) ClearChangesRetained()                         {}
func (e *errorSinks) SetPhoneInstanceQuotaUsed(int64, int64)        {}
func (e *errorSinks) ClearPhoneInstanceQuotaUsed()                  {}
func (e *errorSinks) RecordPhoneQuotaEvent(string, string, string)  {}
func (e *errorSinks) SetAuditRetentionConfigured(float64, int64)    {}
func (e *errorSinks) SetAuditRetentionGauges(float64, int64)        {}
func (e *errorSinks) RecordGateMaintenanceError(kind string) error {
	e.add("gate: " + kind)
	return nil
}
func (e *errorSinks) SetGateLedgerGauges(int, float64, float64, int64) {}
func (e *errorSinks) ClearGateLedgerGauges()                           {}
func (e *errorSinks) RecordAuditRetentionPass(result string, deleted int) error {
	if result == "error" || result == "budget" {
		e.add("audit_retention: " + result)
	}
	return nil
}

// stopRig is one leader with every step it can take enabled and due on its first tick.
type stopRig struct {
	s     *Scheduler
	fs    *fakeStore
	g     *stepGate
	sinks *errorSinks
	logs  *bytes.Buffer
	mu    *sync.Mutex
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func newStopRig(block, fail string) *stopRig {
	plain := domain.Monitor{ID: "m-plain", Type: domain.MonitorHTTP, Target: "https://x.example.com",
		Region: "core", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, ExecutionRevision: 1}
	credentialed := domain.Monitor{ID: "m-secure", Type: domain.MonitorPostgres, Target: "db:5432",
		Region: "secure", IntervalSeconds: 60, TimeoutSeconds: 5, Enabled: true, ExecutionRevision: 1}
	push := domain.Monitor{ID: "m-push", Type: domain.MonitorPush, IntervalSeconds: 60, Enabled: true,
		Status: domain.StatusUp, ExecutionRevision: 1}
	due := time.Now().UTC().Add(-time.Second)
	fs := &fakeStore{
		leader:    true,
		monitors:  []domain.Monitor{plain, credentialed, canaryScheduleMonitor()},
		stalePush: []domain.Monitor{push},
		expectations: map[string]store.DueExpectation{
			"m-plain": {MonitorID: "m-plain", DueAt: due, IntervalInForce: 60, Revision: 1,
				JobID: "11111111-1111-4111-8111-111111111111", IssuedAt: due},
		},
		quotaWarnings: [][]domain.PhoneQuotaWarning{{{Scope: domain.PhoneQuotaScopeInstance,
			Kind: domain.PhoneQuotaSMSSegments, Level: 80, Used: 80, Limit: 100,
			Month: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Recipients: []string{"admin@cerbix.example.com"}}}},
	}
	g := newStepGate(block, fail)
	src := &gatedSources{g: g, disp: dispatch.NewInProc(64)}
	sinks := &errorSinks{}
	r := &stopRig{fs: fs, g: g, sinks: sinks, logs: &bytes.Buffer{}, mu: &sync.Mutex{}}
	logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: r.mu, buf: r.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := New(&gatedStore{fakeStore: fs, g: g}, src, logger).
		WithRetentionDays(30).
		WithCredentialEnvelopes(true).
		WithCredentialLiveRegions(src).
		WithLiveRegions(src).
		WithLedgerCarrier(true).
		WithLocalCanaryAnyRegion().
		WithServiceMetrics(sinks).
		WithSecretResolutionMetrics(sinks).
		WithLedgerMetrics(sinks).
		WithPullMetrics(sinks).
		WithChangeRetention(30, 100).
		WithChangeRetentionMetrics(sinks).
		WithReconciler(ingest.NewReconciler(gatedReconcileStore{g: g}, nil, nil, logger)).
		WithPhoneQuota(src, sinks).
		WithPhoneRetry(src).
		WithPhoneFallbackSweep(src).
		WithGateMaintenance(store.GateMaintenanceConfig{PurgeEvery: time.Hour}, sinks).
		WithAuditRetention(store.AuditRetentionConfig{RetentionDays: 30, PurgeEvery: time.Hour, PurgeBatchRows: 10}, sinks)
	s.tick = 20 * time.Millisecond
	r.s = s
	return r
}

type logRecord struct {
	Level, Msg, Error string
}

func (r *stopRig) records(t *testing.T) []logRecord {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []logRecord
	for _, line := range strings.Split(strings.TrimSpace(r.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		// No line carries a second "level" (internal/logging TestNoLoggingCallPassesAReservedSlogKey),
		// so the decoded one is the record's own.
		level, _ := rec["level"].(string)
		msg, _ := rec["msg"].(string)
		e, _ := rec["error"].(string)
		out = append(out, logRecord{Level: level, Msg: msg, Error: e})
	}
	return out
}

// run starts the leader, waits until the gated operation is reached, lets until() decide when to
// stop, cancels, and waits for Run to return.
func (r *stopRig) run(t *testing.T, op string, until func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); r.s.Run(ctx) }()
	select {
	case <-r.g.entered:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatalf("the leader never reached %s", op)
	}
	deadline := time.Now().Add(5 * time.Second)
	for until != nil && !until() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("Run did not return after the stop (%s in flight)", op)
	}
}

// leaderSteps is every store or source call the leader makes, by the line it logs when the call
// fails while the leader lives. counted names the error counter that failure also moves, if any.
var leaderSteps = []struct {
	op, line, counted string
}{
	{"TryBecomeLongLivedLeader", "leader_election_failed", ""},
	{"Check", "scheduler_leadership_lost", ""},
	{"RunServiceSlice", "service_slice_failed", "service_slice: error"},
	{"RollupDailyAvailability", "rollup_daily_failed", ""},
	{"EnsureHeartbeatPartitions", "ensure_heartbeat_partitions_failed", ""},
	{"EnsureExpectedRunPartitions", "ensure_expected_run_partitions_failed", ""},
	{"PurgeOldExpectedRuns", "purge_expected_runs_failed", ""},
	{"ExpectedRunHOTRatio", "expected_run_hot_sample_failed", ""},
	{"PurgeOldHeartbeats", "purge_old_heartbeats_failed", ""},
	{"PurgeExpiredPullJobs", "purge_pull_jobs_failed", ""},
	{"PurgeExpiredPullTests", "purge_pull_tests_failed", ""},
	{"PurgeDeliveredOutbox", "purge_delivered_outbox_failed", ""},
	{"PurgeStaleAgentHeartbeats", "purge_agent_heartbeats_failed", ""},
	{"DeleteExpiredSessions", "purge_sessions_failed", ""},
	{"DeleteExpiredAuthFlows", "purge_auth_flows_failed", ""},
	{"PurgeChangeGroups", "purge_change_groups_failed", ""},
	{"CountServiceChanges", "count_service_changes_failed", ""},
	{"ListEnabledMonitorSnapshots", "list_enabled_monitors_failed", ""},
	{"StalePushMonitors", "stale_push_monitors_failed", ""},
	{"RecordDeadmanResult", "deadman_result_failed", ""},
	{"GetMonitor", "transition_get_monitor_failed", ""},
	{"OpenAutoIncidentOfTransition", "auto_incident_open_failed", ""},
	{"SettleIncidentDue", "incident_due_settle_failed", ""},
	{"ClaimDueIncidentReconciles", "incident_reconcile_repair_failed", ""},
	{"EnqueueRenotifyReminders", "renotify_failed", ""},
	{"EvaluateBurnAlerts", "burn_eval_failed", ""},
	{"EvaluateServiceAlerts", "service_alert_eval_failed", "service_alert_evaluations: health error"},
	{"EvaluateServiceBurnAlerts", "service_burn_eval_failed", "service_alert_evaluations: burn error"},
	{"EnqueueDueSLAReports", "sla_report_enqueue_failed", ""},
	{"LiveJobRegions", "region_worker_live_lookup_failed", ""},
	{"EvaluateRegionWorkerAlerts", "region_worker_eval_failed", ""},
	{"PullQueueStats", "pull_queue_stats_failed", ""},
	{"AdvanceEscalations", "advance_escalations_failed", ""},
	{"ClosePhoneAckCodes", "close_phone_ack_codes_failed", ""},
	{"CloseStalePhoneDeliveries", "close_stale_phone_deliveries_failed", ""},
	{"PurgePhoneVerifications", "purge_phone_verifications_failed", ""},
	{"PhoneInstanceQuotaUsed", "phone_quota_gauge_failed", ""},
	{"ClaimPhoneQuotaWarning", "phone_quota_warnings_failed", ""},
	{"SendContext", "phone_quota_warning_not_sent", ""},
	{"PurgeOrphanPhoneQuotaUsage", "purge_phone_quota_failed", ""},
	{"PurgePhoneDeliveries", "purge_phone_deliveries_failed", ""},
	{"LoadDueExpectations", "load_due_expectations_failed", ""},
	{"LiveLedgerJobRegions", "ledger_carrier_capability_lookup_failed", ""},
	{"LiveLedgerReadyAgentRegions", "ledger_agent_capability_lookup_failed", ""},
	{"LiveCanaryAgentCapabilities", "canary_agent_capability_lookup_failed", ""},
	{"LiveCanaryJobRegions", "canary_worker_capability_lookup_failed", ""},
	{"ClaimCanaryInflight", "canary_dispatch_refused", "canary_refused: in_flight_claim_failed"},
	{"LiveCredentialReadyAgentRegions", "credential_agent_capability_lookup_failed", ""},
	{"LiveCredentialJobRegions", "credential_worker_capability_lookup_failed", ""},
	{"LiveCredentialV3JobRegions", "credential_worker_capability_lookup_failed", ""},
	{"MaterializeExecutionConfigs", "credential_materialization_batch_failed", "secret_resolution: batch_error"},
	{"ReserveExpectations", "reserve_expectations_failed", ""},
	{"PublishJob", "jobs_publish_failed", ""},
	{"ConfirmExpectations", "confirm_expectations_failed", ""},
	{"ServiceReliabilityStats", "service_reliability_stats_failed", "service_wedged: service reliability stats unavailable"},
	{"ServiceAlertStats", "service_alert_stats_failed", ""},
	{"EnsureServiceFactPartitions", "ensure_service_fact_partitions_failed", "service_fact_maintenance: failed"},
	{"RunGateLedgerMaintenancePass", "gate_ledger_maintenance_failed", ""},
	{"RunAuditRetentionPass", "audit_retention_pass_failed", "audit_retention: error"},
	{"RetryDuePhoneCalls", "retry_phone_calls_failed", ""},
	{"SweepPhoneFallbacks", "sweep_phone_fallbacks_failed", ""},
}

// A stop with a step's call in flight writes no WARN or ERROR line and counts no error.
func TestALeaderStoppingWritesNoStepFailure(t *testing.T) {
	for _, step := range leaderSteps {
		t.Run(step.op, func(t *testing.T) {
			r := newStopRig(step.op, "")
			r.run(t, step.op, nil)
			for _, rec := range r.records(t) {
				if rec.Level == "WARN" || rec.Level == "ERROR" {
					t.Errorf("a stop with %s in flight logged %s %s (error %q)", step.op, rec.Level, rec.Msg, rec.Error)
				}
			}
			// A quota warning whose mail the stop cut off, nobody having received it, is given back
			// for the next leader to send (iter-0232 round 2, defect 13).
			if step.op == "SendContext" {
				r.fs.mu.Lock()
				released := len(r.fs.quotaReleased)
				r.fs.mu.Unlock()
				if released != 1 {
					t.Errorf("a stop with the quota warning's mail in flight gave back %d claims; want 1", released)
				}
			}
			if counts := r.sinks.all(); len(counts) > 0 {
				t.Errorf("a stop with %s in flight counted %q", step.op, counts)
			}
		})
	}
}

// The same step answering a real error while the leader lives logs its line, and counts where it
// counts.
func TestALiveLeaderStillLogsAStepFailure(t *testing.T) {
	for _, step := range leaderSteps {
		t.Run(step.op, func(t *testing.T) {
			r := newStopRig("", step.op)
			logged := func() bool {
				for _, rec := range r.records(t) {
					if rec.Msg == step.line {
						return true
					}
				}
				return false
			}
			r.run(t, step.op, logged)
			if !logged() {
				t.Fatalf("%s answered an error with the leader live and %s was not logged", step.op, step.line)
			}
			if step.counted != "" {
				found := false
				for _, c := range r.sinks.all() {
					found = found || c == step.counted
				}
				if !found {
					t.Errorf("%s answered an error with the leader live and %q was not counted; counted %q",
						step.op, step.counted, r.sinks.all())
				}
			}
		})
	}
}

// A stop that interrupts the canary capability lookups leaves the announcement empty; on a role that
// runs no canary itself that read as "no capable runner", and the stop was reported as a DOWN and
// counted as a refused canary dispatch. It is neither: the run is simply not dispatched.
func TestAStopDuringTheCanaryLookupIsNoShortage(t *testing.T) {
	fs := &fakeStore{leader: true}
	sink := &countingSecretSink{}
	s := New(fs, dispatch.NewInProc(1), testLogger()).WithSecretResolutionMetrics(sink)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	announced := func() map[string][]string { return s.canaryAnnouncements(ctx, newRegionCapabilities(nil)) }
	if s.canaryRunnerAvailable(ctx, canaryScheduleMonitor(), announced, newRegionCapabilities(nil)) {
		t.Fatal("a canary was let through with no announcement")
	}
	sink.mu.Lock()
	refused := append([]string(nil), sink.canary...)
	sink.mu.Unlock()
	if len(refused) != 0 {
		t.Fatalf("a stop during the lookup was counted as a refused canary dispatch: %q", refused)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.canaryHeartbeats) != 0 {
		t.Fatalf("a stop during the lookup was reported as a DOWN: %+v", fs.canaryHeartbeats)
	}
}

// A step that ran out of its OWN time bound has failed, and is logged; only the leader's stop is
// not a failure.
func TestAStepOutOfItsOwnBudgetIsAFailureAndAStopIsNot(t *testing.T) {
	withTimeout(context.Background(), time.Millisecond, func(c context.Context) {
		<-c.Done()
		if stopping(c) {
			t.Error("a step whose own bound ran out reads as the leader stopping")
		}
	})
	parent, cancel := context.WithCancel(context.Background())
	withTimeout(parent, time.Hour, func(c context.Context) {
		cancel()
		<-c.Done()
		if !stopping(c) {
			t.Error("a step whose leader stopped does not read as stopping")
		}
	})
	var buf bytes.Buffer
	s := New(&fakeStore{}, dispatch.NewInProc(1), slog.New(slog.NewTextHandler(&buf, nil)))
	withTimeout(context.Background(), time.Millisecond, func(c context.Context) {
		<-c.Done()
		if !s.stepFailed(c, slog.LevelError, "rollup_daily_failed", "error", c.Err().Error()) ||
			!strings.Contains(buf.String(), "rollup_daily_failed") {
			t.Errorf("a step out of its own budget was not logged: %q", buf.String())
		}
	})
}
