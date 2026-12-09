package scheduler

import (
	"context"
	"time"

	"github.com/teamlead-com/cerbix/internal/store"
)

type AuditRetentionSink interface {
	RecordAuditRetentionPass(result string, deleted int) error
	SetAuditRetentionConfigured(purgeIntervalSeconds float64, configuredAtUnix int64)
	SetAuditRetentionGauges(oldestSeconds float64, lastSuccessUnix int64)
}

type auditRetentionRunner interface {
	RunAuditRetentionPass(context.Context, store.AuditRetentionConfig) (store.AuditRetentionReport, bool, string, error)
}

func (s *Scheduler) WithAuditRetention(cfg store.AuditRetentionConfig, sink AuditRetentionSink) *Scheduler {
	s.auditRetentionCfg = cfg
	s.auditRetentionMetrics = sink
	if sink != nil && cfg.PurgeEvery > 0 {
		sink.SetAuditRetentionConfigured(cfg.PurgeEvery.Seconds(), time.Now().Unix())
	}
	return s
}

func (s *Scheduler) auditRetentionEnabled() bool { return s.auditRetentionCfg.PurgeEvery > 0 }

func (s *Scheduler) auditRetentionLoop(ctx context.Context) {
	runner, ok := s.store.(auditRetentionRunner)
	if !ok {
		s.logger.Error("audit_retention_unavailable")
		return
	}
	run := func() {
		report, acquired, result, err := runner.RunAuditRetentionPass(ctx, s.auditRetentionCfg)
		if err != nil && stopping(ctx) {
			// A pass the leader's stop interrupted has not failed and did not run out of its
			// budget: it is neither logged nor counted as either (iter-0232 item 25). The rows its
			// committed batches deleted are still counted, as a pass that deleted rows.
			if s.auditRetentionMetrics != nil && report.Deleted > 0 {
				_ = s.auditRetentionMetrics.RecordAuditRetentionPass("deleted", report.Deleted)
			}
			return
		}
		if s.auditRetentionMetrics != nil {
			_ = s.auditRetentionMetrics.RecordAuditRetentionPass(result, report.Deleted)
		}
		if err != nil {
			s.logger.Warn("audit_retention_pass_failed", "result", result, "error", err.Error())
			return
		}
		if !acquired {
			s.logger.Debug("audit_retention_skipped_not_acquired")
			return
		}
		if s.auditRetentionMetrics != nil {
			s.auditRetentionMetrics.SetAuditRetentionGauges(report.OldestExpiredSecond, report.LastSuccessUnix)
		}
		s.logger.Info("audit_retention_pass", "result", result, "deleted", report.Deleted, "oldest_expired_seconds", report.OldestExpiredSecond)
	}
	run()
	ticker := time.NewTicker(s.auditRetentionCfg.PurgeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
