package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// auditCtxStore is the store of the audit-write tests (P3-R2-1, iter-0228): the act's method commits
// and then cancels the request's context — the client closing the connection right after the act —
// and RecordAudit fails on a done context the way the database driver does, so a write still made on
// the request's context loses the row. Methods no test reaches panic through the nil Store.
type auditCtxStore struct {
	Store

	leave context.CancelFunc // cancels the request's context once the act has committed
	block bool               // RecordAudit waits for its context to end instead of writing

	mu    sync.Mutex
	calls []auditCall
}

// auditCall is what one RecordAudit saw.
type auditCall struct {
	entry       domain.AuditEntry
	err         error // the context's error at the call, before any write
	principal   authz.Principal
	hasDeadline bool
	deadlineIn  time.Duration
	written     bool
}

func (s *auditCtxStore) ReplayDeadOutbox(_ context.Context, _ string) (int, error) {
	s.leave()
	return 1, nil
}

func (s *auditCtxStore) ReplayAllDeadOutbox(_ context.Context) (int, error) {
	s.leave()
	return 3, nil
}

func (s *auditCtxStore) ListAgentTokens(_ context.Context) ([]domain.AgentToken, error) {
	return []domain.AgentToken{{ID: "tok-1", Name: "edge", Region: "eu-1"}}, nil
}

func (s *auditCtxStore) RevokeAgentToken(_ context.Context, _ string) error {
	s.leave()
	return nil
}

func (s *auditCtxStore) RecordAudit(ctx context.Context, e domain.AuditEntry) error {
	c := auditCall{entry: e, err: ctx.Err()}
	c.principal, _ = auth.PrincipalFrom(ctx)
	if dl, ok := ctx.Deadline(); ok {
		c.hasDeadline, c.deadlineIn = true, time.Until(dl)
	}
	var err error
	switch {
	case s.block:
		<-ctx.Done()
		err = fmt.Errorf("store: record audit: %w", ctx.Err())
	case c.err != nil:
		err = fmt.Errorf("store: record audit: %w", c.err)
	default:
		c.written = true
	}
	s.mu.Lock()
	s.calls = append(s.calls, c)
	s.mu.Unlock()
	return err
}

func (s *auditCtxStore) recorded() []auditCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]auditCall(nil), s.calls...)
}

// lockedBuffer is a log sink safe to read while the handler may still write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var auditDetachedAdmin = authz.Principal{UserID: "ga-detached", IsGlobalAdmin: true}

// auditDetachedRequest builds a global admin's request whose context the store can cancel, and the
// handler that logs to the returned buffer.
func auditDetachedRequest(t *testing.T, s *auditCtxStore, method, path string) (*Handler, *http.Request, *lockedBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), auditDetachedAdmin))
	t.Cleanup(cancel)
	s.leave = cancel
	logs := &lockedBuffer{}
	h := New(s, slog.New(slog.NewTextHandler(logs, nil)), 8)
	return h, httptest.NewRequest(method, path, nil).WithContext(ctx), logs
}

// assertAuditedAfterLeave checks that the act's one audit row was written although the request's
// context was cancelled before the write, on a bounded context that still carries the request's
// values, and that nothing was logged as a failed audit write.
func assertAuditedAfterLeave(t *testing.T, s *auditCtxStore, logs *lockedBuffer, r *http.Request, action, target string) {
	t.Helper()
	if r.Context().Err() == nil {
		t.Fatal("the test's store did not cancel the request's context after the act")
	}
	calls := s.recorded()
	if len(calls) != 1 {
		t.Fatalf("RecordAudit calls = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.err != nil || !c.written {
		t.Fatalf("%s: the audit row was not written after the client left: context at the write = %v", action, c.err)
	}
	if c.entry.Action != action || c.entry.Target != target || c.entry.ActorUserID != auditDetachedAdmin.UserID {
		t.Fatalf("audit entry = %+v, want action %q target %q actor %q", c.entry, action, target, auditDetachedAdmin.UserID)
	}
	if c.principal.UserID != auditDetachedAdmin.UserID {
		t.Fatalf("the request's principal did not reach the audit write's context: got %+v", c.principal)
	}
	if !c.hasDeadline || c.deadlineIn > auditWriteTimeout {
		t.Fatalf("the audit write's context is not bounded by auditWriteTimeout (%v): deadline set = %v, in %v", auditWriteTimeout, c.hasDeadline, c.deadlineIn)
	}
	if strings.Contains(logs.String(), "audit_record_failed") {
		t.Fatalf("a written audit row logged audit_record_failed:\n%s", logs.String())
	}
}

// TestAReplayCommittedBeforeTheClientLeftIsStillAudited is P3-R2-1 (a) for one event: the client
// closes the connection after the replay committed and before its audit row is written.
func TestAReplayCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	s := &auditCtxStore{}
	h, r, logs := auditDetachedRequest(t, s, http.MethodPost, "/api/v1/admin/outbox/dead/e1/replay")
	r.SetPathValue("eventID", "e1")
	rec := httptest.NewRecorder()
	h.replayDeadOutbox(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d, want 204", rec.Code)
	}
	assertAuditedAfterLeave(t, s, logs, r, "outbox.replay", "event e1")
}

// TestAReplayOfAllCommittedBeforeTheClientLeftIsStillAudited is P3-R2-1 (a) for "Replay all".
func TestAReplayOfAllCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	s := &auditCtxStore{}
	h, r, logs := auditDetachedRequest(t, s, http.MethodPost, "/api/v1/admin/outbox/dead/replay-all")
	rec := httptest.NewRecorder()
	h.replayAllDeadOutbox(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay-all = %d, want 200", rec.Code)
	}
	assertAuditedAfterLeave(t, s, logs, r, "outbox.replay_all", "3 events")
}

// TestAnActOutsideTheOutboxCommittedBeforeTheClientLeftIsStillAudited is P3-R2-1 (b): the property
// is the shared helper's, so an agent token's revoke keeps its row the same way.
func TestAnActOutsideTheOutboxCommittedBeforeTheClientLeftIsStillAudited(t *testing.T) {
	s := &auditCtxStore{}
	h, r, logs := auditDetachedRequest(t, s, http.MethodDelete, "/api/v1/agent-tokens/tok-1")
	r.SetPathValue("tokenID", "tok-1")
	rec := httptest.NewRecorder()
	h.revokeAgentToken(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d, want 204", rec.Code)
	}
	assertAuditedAfterLeave(t, s, logs, r, "agenttoken.revoke", agentTokenAuditTarget(domain.AgentToken{ID: "tok-1", Name: "edge", Region: "eu-1"}))
}

// TestAnAuditWriteThatReachesItsBoundDoesNotHoldTheResponse is P3-R2-1 (c): a write that cannot finish
// is abandoned at auditWriteTimeout, the response is not held longer, and the failure is logged as
// audit_record_failed with its fields.
func TestAnAuditWriteThatReachesItsBoundDoesNotHoldTheResponse(t *testing.T) {
	const bound = 200 * time.Millisecond
	old := auditWriteTimeout
	auditWriteTimeout = bound
	t.Cleanup(func() { auditWriteTimeout = old })

	s := &auditCtxStore{block: true}
	h, r, logs := auditDetachedRequest(t, s, http.MethodPost, "/api/v1/admin/outbox/dead/replay-all")
	s.leave = func() {} // the client stays: only the bound may end the write
	rec := httptest.NewRecorder()
	done := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		h.replayAllDeadOutbox(rec, r)
		done <- time.Since(start)
	}()
	const margin = 2 * time.Second
	select {
	case took := <-done:
		if took > bound+margin {
			t.Fatalf("the response was held %v, past the bound %v + %v", took, bound, margin)
		}
	case <-time.After(bound + margin):
		t.Fatalf("the response was still held %v after the act committed: the audit write is not bounded by auditWriteTimeout (%v)", bound+margin, bound)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("replay-all = %d, want 200", rec.Code)
	}
	got := logs.String()
	for _, want := range []string{"level=WARN", "msg=audit_record_failed", "action=outbox.replay_all", `org=""`, "error=\"store: record audit: context deadline exceeded\""} {
		if !strings.Contains(got, want) {
			t.Fatalf("log lacks %s:\n%s", want, got)
		}
	}
}
