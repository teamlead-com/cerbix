package api_test

// FR-046 I8 (docs/specs/func-field-bounds.md §5, §6): every value that is within its limit and was
// accepted before FR-046 is stored, returned and shown byte for byte as it was. The answers below —
// status and raw body, ids, instants and secrets replaced by placeholders and nothing else — were
// captured on the base (4f1324c9) BEFORE the first production change of FR-046, by this same test
// run with CERBIX_FR046_WRITE_GOLDEN=1, and are never edited by hand. Every door of §4.1 is here,
// the machine doors included, and the settings reads around each settings write.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// captureSink is the agent results' result sink: it keeps what the API hands the pipeline.
type captureSink struct {
	mu  sync.Mutex
	hbs []domain.Heartbeat
}

func (c *captureSink) PublishResult(_ context.Context, hb domain.Heartbeat) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hbs = append(c.hbs, hb)
	return nil
}

func (c *captureSink) last() domain.Heartbeat {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.hbs) == 0 {
		return domain.Heartbeat{}
	}
	return c.hbs[len(c.hbs)-1]
}

// fieldEnv is boundsDB with every router of the API and the services the FR-046 doors reach: the
// instance settings, an OIDC controller, the push recorder over the real store, the agent routes
// authorised by database agent tokens.
type fieldEnv struct {
	*boundsDB
	pub   http.Handler
	agent http.Handler
	sink  *captureSink
	set   *settings.Service
}

func newFieldEnv(t *testing.T) *fieldEnv {
	t.Helper()
	return newFieldEnvBoot(t, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600})
}

func newFieldEnvBoot(t *testing.T, boot settings.Bootstrap) *fieldEnv {
	t.Helper()
	return newFieldEnvWith(t, boot, func(*boundsDB) api.OIDCController { return &fakeOIDC{} })
}

// newFieldEnvWith is newFieldEnvBoot with the OIDC controller built over the env's store — a real
// auth.Authenticator holding the configuration file's SSO block, where a test needs one.
func newFieldEnvWith(t *testing.T, boot settings.Bootstrap, oidc func(*boundsDB) api.OIDCController) *fieldEnv {
	t.Helper()
	d := newBoundsDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sink := &captureSink{}
	set := settings.New(d.st, boot, logger)
	if err := set.Load(d.ctx); err != nil {
		t.Fatalf("load settings: %v", err)
	}
	h := api.New(d.st, logger, 8).
		WithSettings(set).
		WithOIDC(oidc(d)).
		WithPushRecorder(ingest.NewPushRecorder(d.st, ingest.NewReconciler(d.st, nil, nil, logger), nil, logger)).
		WithResultSink(sink).
		WithAgentDBTokens()
	d.h = h.Router()
	return &fieldEnv{boundsDB: d, pub: h.PublicRouter(), agent: h.AgentRouter(), sink: sink, set: set}
}

// agentDo sends an agent request with its bearer token.
func (e *fieldEnv) agentDo(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.agent.ServeHTTP(rec, req)
	return rec
}

// publicDo sends an anonymous request to the public router.
func (e *fieldEnv) publicDo(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.pub.ServeHTTP(rec, req)
	return rec
}

// storedOne reads one value by SQL as text.
func (e *fieldEnv) storedOne(q string, args ...any) string {
	e.t.Helper()
	var v string
	if err := e.conn.QueryRow(e.ctx, q, args...).Scan(&v); err != nil {
		e.t.Fatalf("read %q: %v", q, err)
	}
	return v
}

// --- the golden record ---

type goldenEntry struct {
	Name   string `json:"name"`
	Status int    `json:"status,omitempty"`
	Body   string `json:"body"`
}

type goldenRun struct {
	t       *testing.T
	ids     map[string]string
	entries []goldenEntry
}

var (
	goldenUUID    = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	goldenInstant = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	goldenDate    = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}"`)
	goldenSecret  = regexp.MustCompile(`"(token|unlisted_token|push_token|secret)":"[^"]+"`)
	goldenRoute   = regexp.MustCompile(`/api/v1/telephony/[A-Za-z0-9_-]+/`)
	goldenPushURL = regexp.MustCompile(`/api/v1/public/push/[A-Za-z0-9_-]+`)
	// An epoch's snapshot hash covers its members' ids, which differ from run to run.
	goldenSnapshot = regexp.MustCompile(`"snapshot_hash":"[0-9a-f]+"`)
)

// norm replaces what differs from run to run — ids (numbered by first appearance, so a reference
// to an id stays visibly the same id), instants, calendar days, secrets, a route key, a hash over
// ids — and nothing
// else: the rest of the body is kept byte for byte.
func (g *goldenRun) norm(s string) string {
	s = goldenSecret.ReplaceAllString(s, `"$1":"<secret>"`)
	s = goldenRoute.ReplaceAllString(s, "/api/v1/telephony/<route>/")
	s = goldenPushURL.ReplaceAllString(s, "/api/v1/public/push/<secret>")
	s = goldenSnapshot.ReplaceAllString(s, `"snapshot_hash":"<hash>"`)
	s = goldenUUID.ReplaceAllStringFunc(s, func(id string) string {
		if p, ok := g.ids[id]; ok {
			return p
		}
		p := fmt.Sprintf("<id-%d>", len(g.ids)+1)
		g.ids[id] = p
		return p
	})
	s = goldenInstant.ReplaceAllString(s, "<ts>")
	return goldenDate.ReplaceAllString(s, `"<date>"`)
}

// answer records an API answer.
func (g *goldenRun) answer(name string, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	g.entries = append(g.entries, goldenEntry{Name: name, Status: rec.Code, Body: g.norm(rec.Body.String())})
	return rec
}

// stored records a value read from the database (or handed to the pipeline).
func (g *goldenRun) stored(name, v string) {
	g.entries = append(g.entries, goldenEntry{Name: name, Body: g.norm(v)})
}

func idOf(t *testing.T, label string, rec *httptest.ResponseRecorder, path ...string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s = %d %s: %v", label, rec.Code, truncate(rec.Body.String()), err)
	}
	for _, p := range path[:len(path)-1] {
		m, _ = m[p].(map[string]any)
	}
	v, _ := m[path[len(path)-1]].(string)
	if v == "" {
		t.Fatalf("%s: no %v in %d %s", label, path, rec.Code, truncate(rec.Body.String()))
	}
	return v
}

const goldenFile = "testdata/fr046_i8/answers.json"

// TestFR046I8AnswersUnchanged replays the doors of §4.1 with values within their limits and
// accepted before FR-046, and compares every answer and stored value with the goldens captured on
// the base. Four differences are intended (I8) and none of them is exercised here: no value below
// is over a limit, none is a product name or bundle description that fits in characters and not
// in bytes, no Alertmanager key begins with `sha256:`, no agent token region is malformed.
func TestFR046I8AnswersUnchanged(t *testing.T) {
	e := newFieldEnv(t)
	g := &goldenRun{t: t, ids: map[string]string{}}
	g.ids[e.orgID] = "<org>"
	g.ids[e.projID] = "<project>"
	g.ids[e.admin.UserID] = "<admin>"

	// Slugs (an organisation, a project, a status page), four-byte characters included.
	g.answer("POST organization", e.do(http.MethodPost, "/api/v1/organizations", `{"slug":"umbrella-𝄞","name":"Umbrella"}`))
	g.answer("POST project", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/projects", `{"slug":"edge-Ж","name":"Edge"}`))
	pageRec := g.answer("POST status page", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/status-pages",
		`{"slug":"public-page","title":"Public","visibility":"public","project_id":"`+e.projID+`"}`))
	pageID := idOf(t, "status page", pageRec, "id")

	// A component: description and group on create, changed, then left out of a PATCH.
	compRec := g.answer("POST component", e.do(http.MethodPost, "/api/v1/status-pages/"+pageID+"/components",
		`{"name":"API","description":"Public API 𝄞 — ünïcode","group":"Core Ж"}`))
	compID := idOf(t, "component", compRec, "id")
	g.answer("PATCH component description and group", e.do(http.MethodPatch, "/api/v1/components/"+compID,
		`{"name":"API","description":"  Edited description  ","group":"Edge 𝄞"}`))
	g.answer("PATCH component without description and group", e.do(http.MethodPatch, "/api/v1/components/"+compID,
		`{"name":"API v2"}`))
	g.stored("stored component", e.storedOne(`SELECT description || '|' || group_name FROM components WHERE id = $1`, compID))

	// A postmortem: created, replaced, read.
	incRec := g.answer("POST incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents", `{"title":"Checkout down","body":"Investigating"}`))
	incID := idOf(t, "incident", incRec, "id")
	g.answer("POST incident resolve", e.do(http.MethodPost, "/api/v1/incidents/"+incID+"/updates", `{"body":"Fixed","status":"resolved"}`))
	g.answer("PUT postmortem create", e.do(http.MethodPut, "/api/v1/incidents/"+incID+"/postmortem",
		`{"body":"## Summary\nRoot cause 𝄞: a full disk.\n\n## Impact\nCheckout was down."}`))
	g.answer("PUT postmortem update", e.do(http.MethodPut, "/api/v1/incidents/"+incID+"/postmortem",
		`{"body":"  ## Summary\nRoot cause: a full disk, Ж.  "}`))
	g.answer("GET postmortem", e.do(http.MethodGet, "/api/v1/incidents/"+incID+"/postmortem", ""))

	// A maintenance window ahead of now: no preview needed.
	g.answer("POST maintenance", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/maintenance",
		`{"starts_at":"2031-01-01T00:00:00Z","ends_at":"2031-01-01T02:00:00Z","reason":"Database upgrade 𝄞 — planned"}`))

	// A service's description through the API: 500 bytes, 250 characters.
	g.answer("POST service", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services",
		`{"slug":"checkout","name":"Checkout","description":"`+strings.Repeat("Ж", 250)+`"}`))

	// An API token and an agent token, and that agent's heartbeat.
	g.answer("POST API token", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/tokens", `{"name":"ci deploy 𝄞","role":"viewer"}`))
	agentRec := g.answer("POST agent token", e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge agents 𝄞","region":"eu-west-1"}`))
	agentToken := idOf(t, "agent token", agentRec, "token")
	g.answer("POST agent heartbeat", e.agentDo(http.MethodPost, "/api/v1/agent/heartbeat?region=eu-west-1&agent_id=probe-1.example.net/eu-west-1", agentToken, ""))
	g.stored("stored agent heartbeat", e.storedOne(`SELECT region || '|' || agent_id FROM agent_heartbeats`))

	// A webhook.
	g.answer("POST webhook", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/webhooks", `{"url":"https://hooks.example.com/cerbix?team=Ж"}`))

	// Branding: read, written with every field, read, read publicly; then a data: logo.
	g.answer("GET branding (default)", e.do(http.MethodGet, "/api/v1/settings/branding", ""))
	g.answer("PUT branding", e.do(http.MethodPut, "/api/v1/settings/branding",
		`{"product_name":"Acme Status 𝄞","accent_color":"#3b5bdb","logo_url":"https://cdn.example.com/logo.svg","footer_text":"© Acme Ж","support_url":"  https://support.example.com/help  ","announcement":{"enabled":true,"text":"Planned maintenance 𝄞","level":"warning"}}`))
	g.answer("GET branding", e.do(http.MethodGet, "/api/v1/settings/branding", ""))
	g.answer("GET public branding", e.publicDo(http.MethodGet, "/api/v1/public/branding", ""))
	dataLogo := "data:image/png;base64," + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 125) // 3,022 characters
	g.answer("PUT branding with a data: logo", e.do(http.MethodPut, "/api/v1/settings/branding",
		`{"product_name":"Acme","logo_url":"`+dataLogo+`","announcement":{"level":"info"}}`))

	// SSO: read before any save, written with padded values, read.
	g.answer("GET oidc (unsaved)", e.do(http.MethodGet, "/api/v1/settings/oidc", ""))
	g.answer("PUT oidc", e.do(http.MethodPut, "/api/v1/settings/oidc",
		`{"enabled":true,"issuer":"  https://id.example.com/realms/acme  ","client_id":"cerbix","client_secret":"s3cret","redirect_url":"https://cerbix.example.com/auth/callback","button_label":"  Sign in with Acme 𝄞  "}`))
	g.answer("GET oidc", e.do(http.MethodGet, "/api/v1/settings/oidc", ""))

	// Mail.
	g.answer("GET mail (default)", e.do(http.MethodGet, "/api/v1/settings/mail", ""))
	g.answer("PUT mail", e.do(http.MethodPut, "/api/v1/settings/mail",
		`{"enabled":true,"smtp_host":"smtp.example.com","smtp_port":587,"from":"status@example.com","public_base_url":"  https://status.example.com/Ж  "}`))
	g.answer("GET mail", e.do(http.MethodGet, "/api/v1/settings/mail", ""))

	// Telephony (the instance's group).
	g.answer("GET telephony", e.do(http.MethodGet, "/api/v1/settings/telephony", ""))
	g.answer("PUT telephony", e.do(http.MethodPut, "/api/v1/settings/telephony",
		`{"enabled":true,"provider":"generic_http","generic_http":{"method":"POST","url":"https://sms.example/send","content_type":"application/x-www-form-urlencoded","body_template":"To={{to}}&Body={{text}}"},"public_base_url":"  https://cerbix.example.com  ","confirm_unroutable":true}`))
	g.answer("GET telephony after save", e.do(http.MethodGet, "/api/v1/settings/telephony", ""))

	// Alertmanager: a fingerprint and an alertname key, opened, sent again, resolved.
	am := "/api/v1/projects/" + e.projID + "/alerts/alertmanager"
	firing := `{"alerts":[{"status":"firing","fingerprint":"3f2a9c1d0b7e","labels":{"alertname":"DiskFull"},"annotations":{"description":"disk 91%"}},{"status":"firing","labels":{"alertname":"HighLatency 𝄞"},"annotations":{"summary":"p99 over 2s"}}]}`
	g.answer("POST alertmanager firing", e.do(http.MethodPost, am, firing))
	g.answer("POST alertmanager firing again", e.do(http.MethodPost, am, firing))
	g.stored("stored alertmanager keys", e.storedOne(`SELECT string_agg(external_key || '=' || status, ',' ORDER BY external_key) FROM incidents WHERE external_key IS NOT NULL`))
	g.answer("POST alertmanager resolved", e.do(http.MethodPost, am, strings.ReplaceAll(firing, `"firing"`, `"resolved"`)))
	g.stored("stored alertmanager keys after resolve", e.storedOne(`SELECT string_agg(external_key || '=' || status, ',' ORDER BY external_key) FROM incidents WHERE external_key IS NOT NULL`))

	// A push monitor's heartbeat with a short message, which opens its automatic incident.
	pushRec := e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors", `{"name":"cron","type":"push","interval_seconds":60}`)
	pushID := idOf(t, "push monitor", pushRec, "id")
	pushToken := idOf(t, "push monitor", pushRec, "push_token")
	g.answer("POST push down", e.publicDo(http.MethodPost, "/api/v1/public/push/"+pushToken+"?status=down&msg=backup%20failed%3A%20disk%20full", ""))
	g.stored("stored push message", e.storedOne(`SELECT msg FROM heartbeats WHERE monitor_id = $1 ORDER BY ts DESC LIMIT 1`, pushID))
	g.stored("stored automatic incident opening body", e.storedOne(`
		SELECT u.body FROM incidents i JOIN incident_updates u ON u.incident_id = i.id
		 WHERE i.monitor_id = $1 ORDER BY u.created_at LIMIT 1`, pushID))

	// The agent's results and backfill with a short message, for a monitor of its region.
	monRec := e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors", `{"name":"edge api","type":"http","target":"https://edge.example.com/health","region":"eu-west-1"}`)
	monID := idOf(t, "regional monitor", monRec, "id")
	ts := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	g.answer("POST agent results", e.agentDo(http.MethodPost, "/api/v1/agent/results?region=eu-west-1", agentToken,
		`{"results":[{"monitor_id":"`+monID+`","ts":"`+ts+`","up":false,"latency_ms":12,"code":503,"msg":"HTTP 503 — Ж"}]}`))
	g.stored("agent result handed to the pipeline", e.sink.last().Msg)
	g.answer("POST agent backfill", e.agentDo(http.MethodPost, "/api/v1/agent/backfill?region=eu-west-1", agentToken,
		`{"results":[{"monitor_id":"`+monID+`","ts":"`+ts+`","up":false,"latency_ms":12,"code":503,"msg":"HTTP 503 — 𝄞"}]}`))
	g.stored("stored backfill message", e.storedOne(`SELECT msg FROM heartbeats WHERE monitor_id = $1 ORDER BY ts DESC LIMIT 1`, monID))

	// A Monitoring-as-Code bundle with a short service description, and its service as the API
	// answers it; the stored hash shows the bundle is judged the same way.
	bundle := "format: 2\norganization: acme\nproject: prod\nmonitors:\n  site:\n    name: Site\n    type: http\n    target: https://site.example.com/\n    interval: 60s\n" +
		"services:\n  storefront:\n    name: Storefront\n    description: \"" + strings.Repeat("Ж", 250) + "\"\n    monitors: [site]\n    sli: [site]\n"
	dp, err := fileprovider.Decode([]byte(bundle), config.ProviderScopeConfig{Type: config.ProviderScopeInstance})
	if err != nil {
		t.Fatalf("decode bundle: %v", err)
	}
	// The product applies a bundle only as a file provider's leader (iter-0232 round 5 item 11).
	provider, elected, err := e.st.TryBecomeLongLivedLeader(e.ctx, testdb.LockKey(), store.LeaderHolderFileProvider)
	if err != nil || !elected {
		t.Fatalf("elect a file provider's leader: elected %v, %v", elected, err)
	}
	defer provider.Release()
	res, err := provider.ApplyFileManagedBundle(e.ctx, "platform", dp, "acme-prod.yaml", time.Hour, 0, true)
	if err != nil {
		t.Fatalf("apply bundle: %v", err)
	}
	g.stored("bundle apply services", fmt.Sprintf("%+v", res.Services))
	svcID := e.storedOne(`SELECT id::text FROM services WHERE slug = 'storefront'`)
	g.answer("GET bundle service", e.do(http.MethodGet, "/api/v1/projects/"+e.projID+"/services/"+svcID, ""))
	g.stored("stored bundle service hash", e.storedOne(`SELECT spec_hash FROM managed_services WHERE service_id = $1`, svcID))
	res, err = provider.ApplyFileManagedBundle(e.ctx, "platform", dp, "acme-prod.yaml", time.Hour, 0, true)
	if err != nil {
		t.Fatalf("apply bundle again: %v", err)
	}
	g.stored("bundle apply again services", fmt.Sprintf("%+v", res.Services))

	// The public status page with its component, the resolved incident's postmortem and the window.
	g.answer("GET public status page", e.publicDo(http.MethodGet, "/api/v1/public/status-pages/public-page", ""))

	compareGolden(t, g.entries)
}

func compareGolden(t *testing.T, got []goldenEntry) {
	t.Helper()
	compareGoldenFile(t, got, goldenFile, "CERBIX_FR046_WRITE_GOLDEN")
}

// compareGoldenFile compares got with the goldens in file, or writes them there when the environment
// variable writeEnv is 1.
func compareGoldenFile(t *testing.T, got []goldenEntry, file, writeEnv string) {
	t.Helper()
	path := filepath.FromSlash(file)
	if os.Getenv(writeEnv) == "1" {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d golden answers to %s", len(got), path)
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read goldens: %v", err)
	}
	var want []goldenEntry
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("decode goldens: %v", err)
	}
	if len(got) != len(want) {
		t.Errorf("%d answers, the goldens hold %d", len(got), len(want))
	}
	for i := 0; i < len(got) && i < len(want); i++ {
		if got[i] != want[i] {
			t.Errorf("answer %d (%s) differs from the golden:\n got  %d %s\n want %d %s (%s)",
				i, got[i].Name, got[i].Status, got[i].Body, want[i].Status, want[i].Body, want[i].Name)
		}
	}
}
