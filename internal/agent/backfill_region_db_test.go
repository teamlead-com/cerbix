package agent

// iter-0232 round 6 (the owner's word on round 5's default 24, open defect 1), end to end: the
// agent's own flush against the real API over a real database. A monitor moved to another region
// while the agent held its results made the server answer the whole backfill 403, and the agent
// kept the batch and sent it again on every flush, so no later result of any monitor reached the
// store until the ring overflowed. The server now skips a result of a monitor outside the agent's
// region, alone, and the agent's next backfill passes.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// syncBuffer is a log sink the server's handler goroutines and the test read safely.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// publishedResults is the API's result sink: what /results took into the pipeline.
type publishedResults struct {
	mu  sync.Mutex
	hbs []domain.Heartbeat
}

func (p *publishedResults) PublishResult(_ context.Context, hb domain.Heartbeat) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hbs = append(p.hbs, hb)
	return nil
}

func (p *publishedResults) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.hbs)
}

// agentDatabase is a database of the test's own on the server CERBIX_TEST_DATABASE_DSN names,
// migrated, and dropped when the test ends. Its name follows testdb.RunInOwnDatabase's, so a later
// run's sweep drops it if this run is killed.
func agentDatabase(ctx context.Context, t *testing.T) string {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the agent's backfill against the real API")
	}
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	admin, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered before the drop's Cleanup, which runs first.
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_agent_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database %s (requires CREATEDB): %v", name, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := admin.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	dsn := u.String()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return dsn
}

func TestABackfillPassesWhenAMonitorMovedToAnotherRegionWhileTheAgentHeldItsResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dsn := agentDatabase(ctx, t)
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateLocalUser(ctx, "admin@example.com", "Admin", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin.ID, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	monitor := func(name string) string {
		t.Helper()
		m, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: proj.ID, Name: name,
			Type: domain.MonitorHTTP, Target: "https://" + name + ".example.com/", IntervalSeconds: 60, Region: "core",
			Enabled: true}, store.MonitorLinks{}, store.AuditActor{ActorUserID: admin.ID, Label: "admin@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	moved, stayed := monitor("moved"), monitor("stayed")
	stored := func(id string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM heartbeats WHERE monitor_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	const token = "agent-door-token"
	serverLogs := &syncBuffer{}
	sink := &publishedResults{}
	srv := httptest.NewServer(api.New(st, slog.New(slog.NewTextHandler(serverLogs, nil)), 8).
		WithAgentToken(token).WithResultSink(sink).AgentRouter())
	defer srv.Close()
	agentLogs := &syncBuffer{}
	a := New(srv.URL, token, "core", fixedRunner{}, slog.New(slog.NewTextHandler(agentLogs, nil)))

	// The agent holds results of both monitors: its results POSTs failed, so they were buffered.
	at := time.Now().UTC().Add(-2 * time.Minute)
	a.bufferResults([]domain.Heartbeat{
		{MonitorID: moved, Ts: at, Up: true, Msg: "ok"},
		{MonitorID: stayed, Ts: at, Up: true, Msg: "ok"},
		{MonitorID: moved, Ts: at.Add(time.Minute), Up: false, Msg: "down"},
		{MonitorID: stayed, Ts: at.Add(time.Minute), Up: true, Msg: "ok"},
	})
	// Meanwhile the monitor moved to another region.
	if _, err := conn.Exec(ctx, `UPDATE monitors SET region = 'geo2' WHERE id = $1`, moved); err != nil {
		t.Fatal(err)
	}

	a.flushBuffer(ctx)
	if len(a.buf) != 0 {
		t.Fatalf("buffer = %d after the backfill, want it flushed; the agent's log:\n%s", len(a.buf), agentLogs.String())
	}
	if !strings.Contains(agentLogs.String(), "level=INFO msg=agent_backfill_flushed count=4") {
		t.Errorf("want INFO agent_backfill_flushed count=4, got:\n%s", agentLogs.String())
	}
	if strings.Contains(agentLogs.String(), "level=ERROR") {
		t.Errorf("the agent logged an ERROR:\n%s", agentLogs.String())
	}
	if n := stored(stayed); n != 2 {
		t.Errorf("the monitor that stayed: %d results stored, want 2", n)
	}
	if n := stored(moved); n != 0 {
		t.Errorf("the monitor that moved to geo2: %d results stored from region core, want 0", n)
	}
	logs := serverLogs.String()
	want := "level=WARN msg=agent_result_dropped reason=foreign_region monitor_id=" + moved + " region=core monitor_region=geo2\n"
	if n := strings.Count(logs, "agent_result_dropped"); n != 2 || strings.Count(logs, want) != 2 {
		t.Errorf("want two WARN %q (one per skipped result), got %d in:\n%s", strings.TrimSpace(want), n, logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("the server logged an ERROR:\n%s", logs)
	}

	// A single result of the moved monitor on /results is still refused, 403, and nothing is published.
	err = a.postResults(ctx, []domain.Heartbeat{{MonitorID: moved, Ts: time.Now().UTC(), Up: true, Msg: "ok"}}, nil)
	var refused *postRefusedError
	if !errors.As(err, &refused) || refused.status != http.StatusForbidden ||
		refused.sentence() != "result for monitor "+moved+" is outside region core" {
		t.Errorf("/results with a monitor of another region = %v, want 403 naming the monitor and the region", err)
	}
	if n := sink.count(); n != 0 {
		t.Errorf("%d result(s) published for a monitor of another region", n)
	}
}
