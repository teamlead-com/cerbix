package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// PushStore is the store surface a PushRecorder needs.
type PushStore interface {
	RecordPushResult(ctx context.Context, monitorID string, up bool, msg string, receivedAt, observedAt time.Time) (store.ResultOutcome, error)
}

// PushRecorder applies a push heartbeat through its dedicated store entrypoint and runs
// the SAME post-commit reconciliation (SSE event, auto-incident open/resolve) as scheduled
// ingest — so a direct push does not bypass incidents/events. It does NOT go through the
// dispatcher/ResultSink: origin stays a trusted server-side call, and application is durable
// within the request.
type PushRecorder struct {
	store      PushStore
	reconciler *Reconciler
	recorder   Recorder
	logger     *slog.Logger
}

// NewPushRecorder builds a push recorder sharing the reconciler + recorder.
func NewPushRecorder(store PushStore, reconciler *Reconciler, recorder Recorder, logger *slog.Logger) *PushRecorder {
	return &PushRecorder{store: store, reconciler: reconciler, recorder: recorder, logger: logger}
}

// Record applies one push ping. receivedAt is the trusted ingress DB clock captured at the
// token lookup; observedAt is the optional raw client timestamp (zero = absent).
//
// It returns the store's error when the result could not be written — including a deadlock that
// took every run RecordPushResult makes — so the push endpoint does not acknowledge a result it
// lost; the endpoint logs it (iter-0232 round 8: a deadlock or a reference deleted meanwhile is the
// general rule's WARN, anything else the ERROR record_push_result_failed). A monitor deleted since
// the lookup, and a result dropped by the state re-check, are not write failures: nil, as an
// accepted result.
func (p *PushRecorder) Record(ctx context.Context, monitorID string, up bool, msg string, receivedAt, observedAt time.Time) error {
	o, err := p.store.RecordPushResult(ctx, monitorID, up, msg, receivedAt, observedAt)
	if errors.Is(err, store.ErrNotFound) {
		p.logger.Info("push_result_for_deleted_monitor", "monitor_id", monitorID)
		return nil
	}
	if err != nil {
		return err
	}
	if !o.Applied && !o.Inserted && o.Reason == "" {
		// Dropped by the current-state re-check: disabled/retyped between lookup and apply.
		p.logger.Info("push_result_dropped", "monitor_id", monitorID)
		return nil
	}
	if p.recorder != nil {
		if o.Reason != "" {
			p.recorder.RecordResultOutcome(o.Reason)
		}
		if o.Inserted {
			p.recorder.RecordCheck(up)
		}
	}
	if o.Applied && o.Prev != o.Cur {
		hb := domain.Heartbeat{MonitorID: monitorID, Up: up, Msg: msg, Ts: receivedAt}
		p.reconciler.ReconcileOutcome(ctx, hb, o)
	}
	return nil
}
