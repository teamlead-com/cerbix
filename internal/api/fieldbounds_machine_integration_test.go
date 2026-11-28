package api_test

// FR-046 / NFR-039 (func-field-bounds.md §3 D2, D4; §5 I2, I4, I6): the doors a MACHINE writes a
// bounded field through, over the REAL store in a database of its own — the Alertmanager key (open
// and resolve) and the check message (the push endpoint, the agent's results and backfill, and the
// worker's results queue). The OIDC subject is tested where it lives (internal/auth).

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/store"
)

// fbmAgentToken is the catch-all agent token of the harness.
const fbmAgentToken = "fbm-agent-token"

type fbmDB struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	conn     *pgx.Conn
	h        http.Handler // the authenticated API
	public   http.Handler // the public router (push)
	agent    http.Handler // the agent router (results, backfill)
	results  *dispatch.InProc
	admin    authz.Principal
	projID   string
	logs     *fbmLogSink
	consumer *ingest.Consumer
	seq      int
}

// fbmLogSink is a goroutine-safe log sink: the results consumer logs from its own goroutine.
type fbmLogSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *fbmLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *fbmLogSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newFBMDB(t *testing.T) *fbmDB {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the FR-046 machine-door tests")
	}
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	adminConn, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered before the stops below (D-0294), and before the drop's Cleanup, which runs first.
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_api_fbmachine_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database %s (requires CREATEDB): %v", name, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := adminConn.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	dsn := u.String()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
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

	d := &fbmDB{t: t, ctx: ctx, st: st, conn: conn, logs: &fbmLogSink{}, results: dispatch.NewInProc(64)}
	logger := slog.New(slog.NewTextHandler(d.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	d.consumer = ingest.New(st, d.results, nil, logger)
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.consumer.Run(runCtx) }()
	t.Cleanup(func() { stop(); <-done })
	reconciler := ingest.NewReconciler(st, nil, nil, logger)
	hd := api.New(st, logger, 8).
		WithResultSink(d.results).
		WithPushRecorder(ingest.NewPushRecorder(st, reconciler, nil, logger)).
		WithAgentToken(fbmAgentToken)
	d.h, d.public, d.agent = hd.Router(), hd.PublicRouter(), hd.AgentRouter()

	ga, err := st.CreateLocalUser(ctx, "ga-fbm@example.com", "Global Admin", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	d.admin = authz.Principal{UserID: ga.ID, IsGlobalAdmin: true}
	org, err := st.CreateOrganization(ctx, "fbm", "FBM")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "prod", "Prod")
	if err != nil {
		t.Fatal(err)
	}
	d.projID = proj.ID
	return d
}

// --- random text that does not compress ---

// fbmAlphabet mixes one-, two-, three- and four-byte characters, so a random string of it neither
// compresses under PostgreSQL's limit nor stays in one byte class.
var fbmAlphabet = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789" +
	"абвгдеёжзийклмнопрстуфхцчшщъыьэюя" + "αβγδεζηθικλμνξοπρστυφχψω" +
	"日本語文字列漢字仮名東京大阪京都" + "😀😃😄😁😆😅🤣😂🙂🙃😉😊😇🥰😍🤩")

// fbmASCII is printable ASCII without white space, so nothing is trimmed off the ends.
const fbmASCII = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&()*+,-./:;<=>?@[]^_{|}~"

func fbmRandom(t *testing.T, n int, alphabet []rune) string {
	t.Helper()
	var b strings.Builder
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < n; i++ {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteRune(alphabet[k.Int64()])
	}
	return b.String()
}

func fbmRandomText(t *testing.T, n int) string { return fbmRandom(t, n, fbmAlphabet) }

func fbmRandomASCII(t *testing.T, n int) string { return fbmRandom(t, n, []rune(fbmASCII)) }

func fbmHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// --- Alertmanager ---

type fbmIncident struct {
	ID, Status, Key string
}

func (d *fbmDB) alertmanager(alerts ...map[string]any) (*httptest.ResponseRecorder, map[string]int) {
	d.t.Helper()
	body, err := json.Marshal(map[string]any{"alerts": alerts})
	if err != nil {
		d.t.Fatal(err)
	}
	rec := do(d.h, d.admin, http.MethodPost, "/api/v1/projects/"+d.projID+"/alerts/alertmanager", string(body))
	var out map[string]int
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func fbmAlert(status, alertname string) map[string]any {
	return map[string]any{"status": status, "labels": map[string]string{"alertname": alertname}}
}

func fbmFingerprintAlert(status, fingerprint string) map[string]any {
	return map[string]any{"status": status, "fingerprint": fingerprint, "labels": map[string]string{"alertname": "x"}}
}

// mustAM sends the alerts and asserts a 200 with exactly these counts.
func (d *fbmDB) mustAM(label string, opened, resolved, ignored int, alerts ...map[string]any) {
	d.t.Helper()
	rec, got := d.alertmanager(alerts...)
	if rec.Code != http.StatusOK {
		d.t.Fatalf("%s = %d %s, want 200", label, rec.Code, truncate(rec.Body.String()))
	}
	if got["opened"] != opened || got["resolved"] != resolved || got["ignored"] != ignored {
		d.t.Fatalf("%s = %v, want opened %d resolved %d ignored %d", label, got, opened, resolved, ignored)
	}
}

func (d *fbmDB) incidents() []fbmIncident {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx, `SELECT id::text, status, COALESCE(external_key, '') FROM incidents
		WHERE project_id = $1 ORDER BY created_at, id`, d.projID)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []fbmIncident
	for rows.Next() {
		var i fbmIncident
		if err := rows.Scan(&i.ID, &i.Status, &i.Key); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *fbmDB) incidentByKey(key string) fbmIncident {
	d.t.Helper()
	var found []fbmIncident
	for _, i := range d.incidents() {
		if i.Key == key {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		d.t.Fatalf("incidents stored under key %s: %d, want 1 (all: %d)", truncate(key), len(found), len(d.incidents()))
	}
	return found[0]
}

// TestFR046AlertmanagerLongKeysStayDistinct pins I4's first cases: two alertnames that share their
// first 5,000 characters open two incidents under two hashed keys; each sent again opens nothing;
// each resolved closes its own; a key of exactly 200 characters is stored as it is.
func TestFR046AlertmanagerLongKeysStayDistinct(t *testing.T) {
	d := newFBMDB(t)
	prefix := fbmRandomText(t, 5000)
	a, b := prefix+"-a", prefix+"-b"

	d.mustAM("open a", 1, 0, 0, fbmAlert("firing", a))
	d.mustAM("open b", 1, 0, 0, fbmAlert("firing", b))
	ia, ib := d.incidentByKey(fbmHash(a)), d.incidentByKey(fbmHash(b))
	if ia.ID == ib.ID {
		t.Fatal("two alerts that differ after 5,000 characters share one incident")
	}
	if n := len(d.incidents()); n != 2 {
		t.Fatalf("incidents = %d, want 2", n)
	}
	d.mustAM("resend a", 0, 0, 1, fbmAlert("firing", a))
	d.mustAM("resend b", 0, 0, 1, fbmAlert("firing", b))
	if n := len(d.incidents()); n != 2 {
		t.Fatalf("incidents after resend = %d, want 2", n)
	}
	d.mustAM("resolve a", 0, 1, 0, fbmAlert("resolved", a))
	if got := d.incidentByKey(fbmHash(a)); got.Status != "resolved" {
		t.Fatalf("a after its resolve = %s, want resolved", got.Status)
	}
	if got := d.incidentByKey(fbmHash(b)); got.Status == "resolved" {
		t.Fatal("resolving a closed b")
	}
	d.mustAM("resolve b", 0, 1, 0, fbmAlert("resolved", b))
	if got := d.incidentByKey(fbmHash(b)); got.Status != "resolved" {
		t.Fatalf("b after its resolve = %s, want resolved", got.Status)
	}

	// The same through the fingerprint, which is the key when it is sent.
	fp := fbmRandomText(t, 3000)
	d.mustAM("open by fingerprint", 1, 0, 0, fbmFingerprintAlert("firing", fp))
	d.mustAM("resend by fingerprint", 0, 0, 1, fbmFingerprintAlert("firing", fp))
	d.mustAM("resolve by fingerprint", 0, 1, 0, fbmFingerprintAlert("resolved", fp))
	if got := d.incidentByKey(fbmHash(fp)); got.Status != "resolved" {
		t.Fatalf("fingerprint incident = %s, want resolved", got.Status)
	}

	// Exactly 200 characters: stored as it is (four-byte characters included).
	k200 := fbmRandomText(t, 200)
	if utf8.RuneCountInString(k200) != 200 {
		t.Fatal("fixture is not 200 characters")
	}
	d.mustAM("open 200", 1, 0, 0, fbmAlert("firing", k200))
	d.mustAM("resend 200", 0, 0, 1, fbmAlert("firing", k200))
	d.mustAM("resolve 200", 0, 1, 0, fbmAlert("resolved", k200))
	if got := d.incidentByKey(k200); got.Status != "resolved" {
		t.Fatalf("200-character key incident = %s, want resolved", got.Status)
	}
	// 201 characters: hashed.
	k201 := k200 + "z"
	d.mustAM("open 201", 1, 0, 0, fbmAlert("firing", k201))
	d.incidentByKey(fbmHash(k201))
}

// TestFR046AlertmanagerShortHashKeyIsNotALongKey pins I4: a short key `sha256:<64 hex>` equal to the
// hash of a long key neither finds nor resolves the long key's incident and opens its own — in both
// orders.
func TestFR046AlertmanagerShortHashKeyIsNotALongKey(t *testing.T) {
	t.Run("long first", func(t *testing.T) {
		d := newFBMDB(t)
		long := fbmRandomText(t, 1000)
		short := fbmHash(long)
		d.mustAM("open long", 1, 0, 0, fbmAlert("firing", long))
		longInc := d.incidentByKey(fbmHash(long))
		d.mustAM("resolve short", 0, 0, 1, fbmAlert("resolved", short))
		if got := d.incidentByKey(fbmHash(long)); got.Status == "resolved" {
			t.Fatal("a short key spelling the long key's hash resolved its incident")
		}
		d.mustAM("open short", 1, 0, 0, fbmAlert("firing", short))
		shortInc := d.incidentByKey(fbmHash(short))
		if shortInc.ID == longInc.ID {
			t.Fatal("the short key found the long key's incident")
		}
		d.mustAM("resolve short", 0, 1, 0, fbmAlert("resolved", short))
		if got := d.incidentByKey(fbmHash(long)); got.Status == "resolved" {
			t.Fatal("resolving the short key closed the long key's incident")
		}
		d.mustAM("resolve long", 0, 1, 0, fbmAlert("resolved", long))
	})
	t.Run("short first", func(t *testing.T) {
		d := newFBMDB(t)
		long := fbmRandomText(t, 1000)
		short := fbmHash(long)
		d.mustAM("open short", 1, 0, 0, fbmAlert("firing", short))
		shortInc := d.incidentByKey(fbmHash(short))
		d.mustAM("open long", 1, 0, 0, fbmAlert("firing", long))
		longInc := d.incidentByKey(fbmHash(long))
		if shortInc.ID == longInc.ID {
			t.Fatal("the long key found the short key's incident")
		}
		d.mustAM("resolve long", 0, 1, 0, fbmAlert("resolved", long))
		if got := d.incidentByKey(fbmHash(short)); got.Status == "resolved" {
			t.Fatal("resolving the long key closed the short key's incident")
		}
		d.mustAM("resolve short", 0, 1, 0, fbmAlert("resolved", short))
	})
}

// legacyIncident stores an open incident as one opened before FR-046: under the raw key, written by
// SQL past the receiver.
func (d *fbmDB) legacyIncident(rawKey string) string {
	d.t.Helper()
	d.seq++
	inc, err := d.st.CreateIncidentByPrincipal(d.ctx, domain.Incident{
		ProjectID: d.projID, Title: "legacy", Status: domain.IncidentInvestigating, Source: domain.SourceAPI,
		Impact: domain.ImpactMinor, ExternalKey: fmt.Sprintf("legacy-placeholder-%d", d.seq),
	}, domain.ImpactBasisAlertmanager, "opened before FR-046", d.admin.UserID,
		store.AuditActor{ActorUserID: d.admin.UserID, Label: "fbm"})
	if err != nil {
		d.t.Fatalf("create legacy incident: %v", err)
	}
	if _, err := d.conn.Exec(d.ctx, `UPDATE incidents SET external_key = $2 WHERE id = $1`, inc.ID, rawKey); err != nil {
		d.t.Fatalf("store the raw key: %v", err)
	}
	return inc.ID
}

// TestFR046AlertmanagerLegacyRawKeyIsFound pins I4's last case: an open incident stored before the
// change under a raw key of 1,000 characters is found by the same alert — sequentially and by two
// sent at once — and resolved by it, and no second incident is opened.
func TestFR046AlertmanagerLegacyRawKeyIsFound(t *testing.T) {
	d := newFBMDB(t)
	raw := fbmRandomASCII(t, 1000) // ASCII: an old row's key had to fit the index uncompressed
	id := d.legacyIncident(raw)

	d.mustAM("resend over the legacy incident", 0, 0, 1, fbmAlert("firing", raw))
	// Two at once, many times: neither may open a second incident beside the legacy one.
	for round := 0; round < 10; round++ {
		var wg sync.WaitGroup
		codes := make([]int, 2)
		counts := make([]map[string]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rec, got := d.alertmanager(fbmAlert("firing", raw))
				codes[i], counts[i] = rec.Code, got
			}(i)
		}
		wg.Wait()
		for i := 0; i < 2; i++ {
			if codes[i] != http.StatusOK || counts[i]["opened"] != 0 || counts[i]["ignored"] != 1 {
				t.Fatalf("round %d request %d = %d %v, want 200 ignored 1", round, i, codes[i], counts[i])
			}
		}
		if n := len(d.incidents()); n != 1 {
			t.Fatalf("round %d: incidents = %d, want 1 (the legacy one)", round, n)
		}
	}

	// Resolved by two at once: exactly one resolves it, nothing else is opened.
	var wg sync.WaitGroup
	counts := make([]map[string]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec, got := d.alertmanager(fbmAlert("resolved", raw))
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent resolve = %d %s", rec.Code, truncate(rec.Body.String()))
			}
			counts[i] = got
		}(i)
	}
	wg.Wait()
	if counts[0]["resolved"]+counts[1]["resolved"] != 1 {
		t.Fatalf("concurrent resolves = %v %v, want exactly one resolved", counts[0], counts[1])
	}
	all := d.incidents()
	if len(all) != 1 || all[0].ID != id || all[0].Status != "resolved" || all[0].Key != raw {
		t.Fatalf("after resolve: %+v, want the legacy incident resolved under its raw key", all)
	}

	// Once it is resolved, the same alert opens a new incident under the hashed key.
	d.mustAM("fire again", 1, 0, 0, fbmAlert("firing", raw))
	if got := d.incidentByKey(fbmHash(raw)); got.Status == "resolved" {
		t.Fatal("the new incident is resolved")
	}
}

// TestFR046AlertmanagerLegacyRawKeyConcurrentFirstSight pins the race of I4 on its own: an open
// legacy incident, and the very first alerts that see it after the upgrade arrive together.
func TestFR046AlertmanagerLegacyRawKeyConcurrentFirstSight(t *testing.T) {
	d := newFBMDB(t)
	for round := 0; round < 5; round++ {
		raw := fbmRandomASCII(t, 1000)
		d.legacyIncident(raw)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec, got := d.alertmanager(fbmAlert("firing", raw))
				if rec.Code != http.StatusOK || got["opened"] != 0 {
					t.Errorf("first-sight alert = %d %v, want 200 opened 0", rec.Code, got)
				}
			}()
		}
		close(start)
		wg.Wait()
		for _, i := range d.incidents() {
			if i.Key == fbmHash(raw) {
				t.Fatalf("round %d: a hashed incident was opened beside the legacy one", round)
			}
		}
	}
}

// TestFR046AlertmanagerHugeKeyNever500 pins I2 at the receiver: 100,000 characters of random text as
// the alertname (no fingerprint) and as the fingerprint, open and resolve.
func TestFR046AlertmanagerHugeKeyNever500(t *testing.T) {
	d := newFBMDB(t)
	name := fbmRandomText(t, 100000)
	fp := fbmRandomText(t, 100000)
	d.mustAM("huge alertname", 1, 0, 0, fbmAlert("firing", name))
	d.mustAM("huge fingerprint", 1, 0, 0, fbmFingerprintAlert("firing", fp))
	d.mustAM("huge alertname resent", 0, 0, 1, fbmAlert("firing", name))
	d.mustAM("huge alertname resolved", 0, 1, 0, fbmAlert("resolved", name))
	d.mustAM("huge fingerprint resolved", 0, 1, 0, fbmFingerprintAlert("resolved", fp))
	// The key is in no log line.
	if strings.Contains(d.logs.String(), name[:64]) || strings.Contains(d.logs.String(), fp[:64]) {
		t.Fatal("a log line holds the key")
	}
}

// --- check message ---

type fbmMonitor struct {
	ID, PushToken string
	Revision      int64
}

func (d *fbmDB) monitor(body string) fbmMonitor {
	d.t.Helper()
	rec := do(d.h, d.admin, http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", body)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		d.t.Fatalf("create monitor = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	var m domain.Monitor
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		d.t.Fatal(err)
	}
	full, err := d.st.GetMonitor(d.ctx, m.ID)
	if err != nil {
		d.t.Fatal(err)
	}
	if !full.AutoIncident {
		d.t.Fatalf("monitor %s has no auto-incident", m.ID)
	}
	return fbmMonitor{ID: full.ID, PushToken: full.PushToken, Revision: full.ExecutionRevision}
}

func (d *fbmDB) pushMonitor() fbmMonitor {
	return d.monitor(`{"name":"cron","type":"push","interval_seconds":600,"auto_incident":true}`)
}

func (d *fbmDB) httpMonitor() fbmMonitor {
	return d.monitor(`{"name":"web","type":"http","target":"https://example.com/health","auto_incident":true}`)
}

type fbmOutcome struct {
	Status   string
	Msgs     []string
	Openings []string // the opening body of each incident of the monitor
}

func (d *fbmDB) outcome(monitorID string) fbmOutcome {
	d.t.Helper()
	var o fbmOutcome
	if err := d.conn.QueryRow(d.ctx, `SELECT status FROM monitors WHERE id = $1`, monitorID).Scan(&o.Status); err != nil {
		d.t.Fatal(err)
	}
	rows, err := d.conn.Query(d.ctx, `SELECT COALESCE(msg, '') FROM heartbeats WHERE monitor_id = $1 ORDER BY ts`, monitorID)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			d.t.Fatal(err)
		}
		o.Msgs = append(o.Msgs, m)
	}
	rows.Close()
	rows, err = d.conn.Query(d.ctx, `SELECT u.body FROM incidents i
		JOIN LATERAL (SELECT body FROM incident_updates WHERE incident_id = i.id ORDER BY created_at, id LIMIT 1) u ON true
		WHERE i.monitor_id = $1 ORDER BY i.created_at`, monitorID)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			d.t.Fatal(err)
		}
		o.Openings = append(o.Openings, b)
	}
	rows.Close()
	return o
}

// waitHeartbeats waits until the monitor has n heartbeats and its state is settled (the consumer
// reconciles after the commit).
func (d *fbmDB) waitOutcome(monitorID string, done func(fbmOutcome) bool) fbmOutcome {
	d.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		o := d.outcome(monitorID)
		if done(o) {
			return o
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("monitor %s did not settle: %+v (logs: %s)", monitorID, summarize(o), truncate(d.logs.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func summarize(o fbmOutcome) string {
	ls := make([]int, len(o.Msgs))
	for i, m := range o.Msgs {
		ls[i] = utf8.RuneCountInString(m)
	}
	return fmt.Sprintf("status=%s msgLens=%v openings=%d", o.Status, ls, len(o.Openings))
}

// assertCut asserts the stored message is the message cut to 1,999 characters and "…".
func assertCut(t *testing.T, label, sent, stored string) {
	t.Helper()
	want := string([]rune(sent)[:1999]) + "…"
	if stored != want {
		t.Fatalf("%s: stored message has %d characters (ends %q), want 1,999 + \"…\"", label,
			utf8.RuneCountInString(stored), lastRunes(stored, 3))
	}
}

func lastRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// compareWithShort asserts the long-message monitor ended exactly as the short-message one: the same
// status, one heartbeat each, one automatic incident each, whose opening quotes the cut message.
func compareWithShort(t *testing.T, label, longMsg string, long, short fbmOutcome, shortMsg string) {
	t.Helper()
	if long.Status != short.Status || long.Status != "down" {
		t.Fatalf("%s: status long=%s short=%s, want both down", label, long.Status, short.Status)
	}
	if len(long.Msgs) != 1 || len(short.Msgs) != 1 {
		t.Fatalf("%s: heartbeats long=%d short=%d, want 1 each", label, len(long.Msgs), len(short.Msgs))
	}
	assertCut(t, label, longMsg, long.Msgs[0])
	if short.Msgs[0] != shortMsg {
		t.Fatalf("%s: short message stored as %q, want %q", label, short.Msgs[0], shortMsg)
	}
	if len(long.Openings) != 1 || len(short.Openings) != 1 {
		t.Fatalf("%s: automatic incidents long=%d short=%d, want 1 each", label, len(long.Openings), len(short.Openings))
	}
	if want := "Automatically opened: " + long.Msgs[0]; long.Openings[0] != want {
		t.Fatalf("%s: opening body has %d characters, want \"Automatically opened: \" + the cut message (%d)", label,
			utf8.RuneCountInString(long.Openings[0]), utf8.RuneCountInString(want))
	}
	if want := "Automatically opened: " + shortMsg; short.Openings[0] != want {
		t.Fatalf("%s: short opening body = %q, want %q", label, short.Openings[0], want)
	}
}

// TestFR046PushMessageIsCut pins I6 (and I2) through the public push endpoint: the message is in the
// query string, so it is ASCII.
func TestFR046PushMessageIsCut(t *testing.T) {
	d := newFBMDB(t)
	long, short := d.pushMonitor(), d.pushMonitor()
	msg := fbmRandomASCII(t, 100000)
	push := func(m fbmMonitor, text string) {
		t.Helper()
		rec := do(d.public, authz.Principal{}, http.MethodPost,
			"/api/v1/public/push/"+m.PushToken+"?status=down&msg="+url.QueryEscape(text), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("push = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
		}
	}
	push(long, msg)
	push(short, "disk full")
	settled := func(o fbmOutcome) bool { return len(o.Msgs) == 1 && len(o.Openings) == 1 }
	compareWithShort(t, "push", msg, d.waitOutcome(long.ID, settled), d.waitOutcome(short.ID, settled), "disk full")
	if strings.Contains(d.logs.String(), msg[:64]) {
		t.Fatal("a log line holds the message")
	}
}

func (d *fbmDB) agentPost(path string, hbs []domain.Heartbeat) *httptest.ResponseRecorder {
	d.t.Helper()
	body, err := json.Marshal(map[string]any{"results": hbs})
	if err != nil {
		d.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path+"?region=core", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+fbmAgentToken)
	rec := httptest.NewRecorder()
	d.agent.ServeHTTP(rec, req)
	return rec
}

func scheduled(m fbmMonitor, msg string) domain.Heartbeat {
	return domain.Heartbeat{MonitorID: m.ID, Ts: time.Now().UTC(), Up: false, Code: 503, Msg: msg,
		ExecutionRevision: m.Revision}
}

// TestFR046AgentResultMessageIsCut pins I6 (and I2) through POST /api/v1/agent/results: the agent's
// live results reach the store through the results pipeline.
func TestFR046AgentResultMessageIsCut(t *testing.T) {
	d := newFBMDB(t)
	long, short := d.httpMonitor(), d.httpMonitor()
	msg := fbmRandomText(t, 100000)
	if rec := d.agentPost("/api/v1/agent/results", []domain.Heartbeat{scheduled(long, msg), scheduled(short, "timeout")}); rec.Code != http.StatusOK {
		t.Fatalf("agent results = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	settled := func(o fbmOutcome) bool { return len(o.Msgs) == 1 && len(o.Openings) == 1 }
	compareWithShort(t, "agent results", msg, d.waitOutcome(long.ID, settled), d.waitOutcome(short.ID, settled), "timeout")
	if strings.Contains(d.logs.String(), msg[:64]) {
		t.Fatal("a log line holds the message")
	}
}

// TestFR046AgentBackfillMessageIsCut pins I6 (and I2) through POST /api/v1/agent/backfill: a
// historical result is recorded, cut, and changes no state — exactly as a short one.
func TestFR046AgentBackfillMessageIsCut(t *testing.T) {
	d := newFBMDB(t)
	long, short := d.httpMonitor(), d.httpMonitor()
	msg := fbmRandomText(t, 100000)
	ts := time.Now().UTC().Add(-time.Minute)
	hbs := []domain.Heartbeat{
		{MonitorID: long.ID, Ts: ts, Up: false, Code: 503, Msg: msg},
		{MonitorID: short.ID, Ts: ts, Up: false, Code: 503, Msg: "timeout"},
	}
	rec := d.agentPost("/api/v1/agent/backfill", hbs)
	if rec.Code != http.StatusOK {
		t.Fatalf("agent backfill = %d %s, want 200", rec.Code, truncate(rec.Body.String()))
	}
	var out map[string]int
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["inserted"] != 2 || out["skipped"] != 0 {
		t.Fatalf("backfill = %v, want inserted 2 skipped 0", out)
	}
	lo, so := d.outcome(long.ID), d.outcome(short.ID)
	if lo.Status != so.Status || len(lo.Openings) != 0 || len(so.Openings) != 0 {
		t.Fatalf("backfill changed state: long %s short %s", summarize(lo), summarize(so))
	}
	if len(lo.Msgs) != 1 || len(so.Msgs) != 1 || so.Msgs[0] != "timeout" {
		t.Fatalf("backfill rows: long %s short %s", summarize(lo), summarize(so))
	}
	assertCut(t, "backfill", msg, lo.Msgs[0])
}

// TestFR046WorkerQueueMessageIsCut pins I6 through the worker's results queue: the body a worker
// publishes (json of domain.Heartbeat — dispatch.AMQP.PublishResult) decoded exactly as the AMQP
// results consumer decodes it, then handed to the same results consumer the binary runs. The broker
// itself is not in the path: it carries the body unchanged.
func TestFR046WorkerQueueMessageIsCut(t *testing.T) {
	d := newFBMDB(t)
	long, short := d.httpMonitor(), d.httpMonitor()
	msg := fbmRandomText(t, 100000)
	for _, hb := range []domain.Heartbeat{scheduled(long, msg), scheduled(short, "connection refused")} {
		body, err := json.Marshal(hb)
		if err != nil {
			t.Fatal(err)
		}
		var got domain.Heartbeat
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if err := d.results.PublishResult(d.ctx, got); err != nil {
			t.Fatal(err)
		}
	}
	settled := func(o fbmOutcome) bool { return len(o.Msgs) == 1 && len(o.Openings) == 1 }
	compareWithShort(t, "worker queue", msg, d.waitOutcome(long.ID, settled), d.waitOutcome(short.ID, settled), "connection refused")
	if strings.Contains(d.logs.String(), msg[:64]) {
		t.Fatal("a log line holds the message")
	}
}

// TestFR046AlertmanagerLongKeyConcurrentOpen: a long key sent by several requests at once, with no
// incident open, opens exactly one incident under its hash — the partial unique index holds the
// hashed key, which always fits it.
func TestFR046AlertmanagerLongKeyConcurrentOpen(t *testing.T) {
	d := newFBMDB(t)
	for round := 0; round < 5; round++ {
		key := fbmRandomText(t, 3000)
		var (
			wg     sync.WaitGroup
			mu     sync.Mutex
			opened int
		)
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec, got := d.alertmanager(fbmAlert("firing", key))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent open = %d %s", rec.Code, truncate(rec.Body.String()))
				}
				mu.Lock()
				opened += got["opened"]
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		if opened != 1 {
			t.Fatalf("round %d: opened %d, want 1", round, opened)
		}
		d.incidentByKey(fbmHash(key))
	}
}
