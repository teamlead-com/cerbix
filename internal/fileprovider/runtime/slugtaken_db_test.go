package runtime

// iter-0232 round 3 (D-0297), API 8: a file bundle whose EXPLICIT slug a monitor created in the
// interface already holds failed its apply with the unique index's 23505 — an unnamed apply_error.
// It is a named bundle refusal now, slug_taken, naming the slug in the log line and in last_error,
// like the other bundle refusals; the provider's other projects still apply. Like any other refusal of
// the scan it holds the provider's last_success back (spec §16; iter-0232 round 4, review P2-6 — round
// 3 had made it an exception).

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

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

func TestABundleWhoseSlugAnInterfaceMonitorHoldsIsANamedRefusal(t *testing.T) {
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the provider's slug-taken test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dsn := fenceProbeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	payments, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProject(ctx, org.ID, "billing", "Billing"); err != nil {
		t.Fatal(err)
	}
	// The interface's monitor "Web" holds the derived slug "web" in payments.
	ui, err := st.CreateMonitorWithLinksByPrincipal(ctx, domain.Monitor{ProjectID: payments.ID, Name: "Web",
		Type: domain.MonitorHTTP, Target: "https://example.com/health", IntervalSeconds: 60, TimeoutSeconds: 10,
		Enabled: true, FailureThreshold: 1, RecoveryThreshold: 1}, store.MonitorLinks{},
		store.AuditActor{ViaToken: true, Label: "token:fixture"})
	if err != nil || ui.Slug != "web" {
		t.Fatalf("the interface's monitor: slug %q, %v", ui.Slug, err)
	}

	dir := t.TempDir()
	// payments declares uid "web" — its explicit slug "web"; billing declares "api".
	write(t, dir, "payments.yaml", "format: 1\norganization: acme\nproject: payments\n"+
		"monitors:\n  web:\n    name: Web from a file\n    type: http\n    target: https://x\n")
	write(t, dir, "billing.yaml", bundle("acme", "billing"))

	logs := &lockedBuffer{}
	resync, grace := config.Duration(30*time.Second), config.Duration(0)
	reg := NewStatusRegistry()
	p := New("platform", config.FileProviderConfig{
		Directory: dir, Debounce: config.Duration(100 * time.Millisecond), ResyncInterval: &resync,
		OrphanGracePeriod: &grace, Scope: config.ProviderScopeConfig{Type: config.ProviderScopeInstance},
		Limits: config.ProviderLimits{MaxFiles: 1000, MaxFileBytes: 1 << 20, MaxTotalBytes: 16 << 20,
			MaxMonitorsPerBundle: 1000, MaxManagedMonitors: 5000},
	}, NewStoreApplier(st), slog.New(slog.NewJSONHandler(logs, nil))).WithStatus(reg)
	session, ok, err := NewStoreApplier(st).TryBecomeLongLivedLeader(ctx, testdb.LockKey(), store.LeaderHolderFileProvider)
	if err != nil || !ok {
		t.Fatalf("lead: ok=%v err=%v", ok, err)
	}
	defer session.Release()

	rep := p.reconcile(ctx, session)

	// billing applied.
	var billingMonitors int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM monitors m JOIN projects p ON p.id = m.project_id
		WHERE p.slug = 'billing' AND m.slug = 'api'`).Scan(&billingMonitors); err != nil {
		t.Fatal(err)
	}
	if billingMonitors != 1 || rep.Applied != 1 || rep.Rejected != 1 {
		t.Fatalf("billing's monitors %d, report %+v; want billing applied and payments refused", billingMonitors, rep)
	}
	// payments refused by name, the slug named in last_error, its bundle rejected.
	var status, lastErr string
	if err := db.QueryRow(ctx, `SELECT b.status, b.last_error FROM file_provider_bundles b
		JOIN projects p ON p.id = b.project_id WHERE p.slug = 'payments'`).Scan(&status, &lastErr); err != nil {
		t.Fatalf("payments' bundle row: %v", err)
	}
	if status != "rejected" || !strings.HasPrefix(lastErr, "slug_taken") || !strings.Contains(lastErr, `"web"`) {
		t.Errorf("payments' bundle: status %q, last_error %q; want rejected, slug_taken naming \"web\"", status, lastErr)
	}
	// The log line names the refusal and the slug.
	var named bool
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil || rec["msg"] != "file_provider_apply_failed" {
			continue
		}
		named = rec["reason"] == "slug_taken" && rec["slug"] == "web" && rec["project"] == "payments"
	}
	if !named {
		t.Errorf("no file_provider_apply_failed line with reason slug_taken and slug web:\n%s", logs.String())
	}
	// The provider: the refusal named in its last error, its last_success held back.
	snap := reg.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("status %+v", snap)
	}
	if !strings.Contains(snap[0].LastError, `"web"`) || snap[0].Rejected != 1 {
		t.Errorf("the provider's status %+v; want the refusal naming \"web\" and one bundle error", snap[0])
	}
	if snap[0].LastSuccessUnix != 0 {
		t.Errorf("a scan with a slug_taken refusal advanced the provider's last_success: %+v", snap[0])
	}
	// The interface's monitor is untouched.
	got, err := st.GetMonitor(ctx, ui.ID)
	if err != nil || got.Name != "Web" || got.Slug != "web" {
		t.Errorf("the interface's monitor after the apply: %+v, %v", got, err)
	}
}
