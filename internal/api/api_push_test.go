package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/store"
)

// fakeResultSink captures results published to the ingest pipeline — still used by the
// AGENT results endpoint (push migrated to fakePushRecorder below).
type fakeResultSink struct {
	mu  sync.Mutex
	hbs []domain.Heartbeat
}

func (s *fakeResultSink) PublishResult(_ context.Context, hb domain.Heartbeat) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hbs = append(s.hbs, hb)
	return nil
}

func (s *fakeResultSink) last() (domain.Heartbeat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.hbs) == 0 {
		return domain.Heartbeat{}, false
	}
	return s.hbs[len(s.hbs)-1], true
}

// fakePushRecorder captures the Record calls the push handler makes (it replaces the old
// ResultSink path: push now goes through the dedicated recorder, not the dispatcher).
type fakePushRecorder struct {
	mu    sync.Mutex
	calls []pushCall
}

type pushCall struct {
	monitorID  string
	up         bool
	msg        string
	receivedAt time.Time
}

func (r *fakePushRecorder) Record(_ context.Context, monitorID string, up bool, msg string, receivedAt, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, pushCall{monitorID, up, msg, receivedAt})
	return nil
}

func (r *fakePushRecorder) last() (pushCall, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return pushCall{}, false
	}
	return r.calls[len(r.calls)-1], true
}

func pushHandler(fs *fakeStore, rec *fakePushRecorder) http.Handler {
	return api.New(fs, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithPushRecorder(rec).PublicRouter()
}

func TestPushHeartbeat(t *testing.T) {
	pr := &fakePushRecorder{}
	h := pushHandler(seededStore(), pr)

	// A push records an up result for the token's monitor, carrying the ingress received_at.
	if rec := do(h, outsider, http.MethodPost, "/api/v1/public/push/tok-push", ""); rec.Code != http.StatusOK {
		t.Fatalf("push = %d, want 200", rec.Code)
	}
	c, ok := pr.last()
	if !ok || c.monitorID != "monp" || !c.up {
		t.Fatalf("expected an up push for monp, got %+v (ok=%v)", c, ok)
	}
	if c.receivedAt.IsZero() {
		t.Fatal("push must carry the ingress received_at from the token lookup")
	}

	// ?status=down records a down result.
	if rec := do(h, outsider, http.MethodPost, "/api/v1/public/push/tok-push?status=down", ""); rec.Code != http.StatusOK {
		t.Fatalf("push down = %d, want 200", rec.Code)
	}
	if c, _ := pr.last(); c.up {
		t.Fatal("status=down should record a down result")
	}

	// An unknown token is hidden.
	if rec := do(h, outsider, http.MethodPost, "/api/v1/public/push/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown token = %d, want 404", rec.Code)
	}
}

func TestCreatePushMonitorGetsToken(t *testing.T) {
	h := newHandler(seededStore())
	rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/monitors", `{"name":"cron","type":"push","interval_seconds":600}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create push monitor = %d, want 201", rec.Code)
	}
	var mon domain.Monitor
	_ = json.Unmarshal(rec.Body.Bytes(), &mon)
	if mon.PushToken == "" {
		t.Fatal("push monitor should be issued a push_token")
	}
}

// pushStore is the store surface of the real ingest.PushRecorder, answering every write with out
// and err.
type pushStore struct {
	out store.ResultOutcome
	err error
}

func (s pushStore) RecordPushResult(context.Context, string, bool, string, time.Time, time.Time) (store.ResultOutcome, error) {
	return s.out, s.err
}

// A push whose write fails answers 503 {"error":"could not record the result"} — a store error, and
// a deadlock that took all three runs of RecordPushResult — and still logs record_push_result_failed.
// A push for a monitor deleted since the token lookup, and one dropped by the store's state re-check
// (disabled or retyped meanwhile), answer 200 as before.
func TestPushHeartbeatWriteFailureIs503(t *testing.T) {
	for _, tc := range []struct {
		name     string
		st       pushStore
		wantCode int
		wantLog  string
	}{
		{"store error", pushStore{err: errors.New("store: begin push result: connection refused")}, http.StatusServiceUnavailable, "record_push_result_failed"},
		{"deadlock after every run", pushStore{err: fmt.Errorf("store: push result lock: %w", &pgconn.PgError{Code: "40P01"})}, http.StatusServiceUnavailable, "record_push_result_failed"},
		{"deleted monitor", pushStore{err: store.ErrNotFound}, http.StatusOK, "push_result_for_deleted_monitor"},
		{"dropped by the re-check", pushStore{}, http.StatusOK, "push_result_dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			h := api.New(seededStore(), logger, 8).WithPushRecorder(ingest.NewPushRecorder(tc.st, nil, nil, logger)).PublicRouter()
			rec := do(h, outsider, http.MethodPost, "/api/v1/public/push/tok-push", "")
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != tc.wantCode {
				t.Fatalf("push = %d %s, want %d", rec.Code, strings.TrimSpace(rec.Body.String()), tc.wantCode)
			}
			if tc.wantCode == http.StatusServiceUnavailable && (body["error"] != "could not record the result" || len(body) != 1) {
				t.Fatalf("push body = %s, want {\"error\":\"could not record the result\"}", strings.TrimSpace(rec.Body.String()))
			}
			if tc.wantCode == http.StatusOK && (body["ok"] != true || body["monitor_id"] != "monp" || body["up"] != true) {
				t.Fatalf("push body = %s, want today's {\"ok\":true,\"monitor_id\":\"monp\",\"up\":true}", strings.TrimSpace(rec.Body.String()))
			}
			if !strings.Contains(logs.String(), "msg="+tc.wantLog) {
				t.Fatalf("log lacks %s:\n%s", tc.wantLog, logs.String())
			}
		})
	}
}
