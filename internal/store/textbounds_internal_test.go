package store

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// FR-044 / NFR-037 (func-alert-text-bounds.md §4.1, §6 I1, I2, I9): the doors that live in the store —
// a bundle's monitor names (checked at apply, against the stored name), the system's incident door
// (cut), the sign-in upserts (cut) — and that no migration is added.

// boundsBundle is a format-1 bundle with monitor `api` named name and checked every interval, plus a
// second monitor `other` so dropping `api` never empties the bundle.
func boundsBundle(name, interval string, withAPI bool, extra string) string {
	b := "format: 1\norganization: acme\nproject: payments\nmonitors:\n"
	if withAPI {
		b += "  api:\n    name: " + yamlQuote(name) + "\n    type: http\n    target: https://payments.internal/health\n    interval: " + interval + "\n"
	}
	b += "  other:\n    name: Other\n    type: http\n    target: https://other.internal/health\n    interval: 60s\n"
	return b + extra
}

func yamlQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

func decodeBounds(t *testing.T, y string) *fileprovider.DesiredProject {
	t.Helper()
	dp, err := fileprovider.Decode([]byte(y), config.ProviderScopeConfig{Type: config.ProviderScopeInstance})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return dp
}

func applyBounds(st *Store, ctx context.Context, dp *fileprovider.DesiredProject) (ApplyResult, error) {
	return st.ApplyFileManagedBundleForTest(ctx, "platform", dp, "acme-payments.yaml", time.Hour, 0, true)
}

// wantBundleRefusal asserts the existing bundle error shape, `domain_invalid [<uid>]: …`, naming D2's
// sentence.
func wantBundleRefusal(t *testing.T, label string, err error, uid string) {
	t.Helper()
	var be *fileprovider.BundleError
	want := "domain_invalid [" + uid + "]: name must be at most 120 characters"
	if !errors.As(err, &be) || be.Reason != fileprovider.ReasonDomainInvalid || err.Error() != want {
		t.Fatalf("%s: err = %v, want %q", label, err, want)
	}
}

type boundsMonitorState struct {
	name     string
	interval int
	enabled  bool
	orphaned bool
	gen      int64
}

func boundsState(t *testing.T, st *Store, ctx context.Context, uid string) boundsMonitorState {
	t.Helper()
	var s boundsMonitorState
	if err := st.pool.QueryRow(ctx, `
		SELECT m.name, m.interval_seconds, m.enabled, mm.orphaned_at IS NOT NULL,
		       (SELECT generation FROM file_provider_bundles WHERE provider_id = 'platform')
		  FROM managed_monitors mm JOIN monitors m ON m.id = mm.monitor_id WHERE mm.source_uid = $1`, uid).
		Scan(&s.name, &s.interval, &s.enabled, &s.orphaned, &s.gen); err != nil {
		t.Fatalf("read %s: %v", uid, err)
	}
	return s
}

// I1 for a bundle's new monitor: exactly the limit applies, in four-byte characters too; one more
// refuses the bundle with the existing error shape and writes nothing; every declared monitor is
// checked in uid order before anything is written.
func TestFR044BundleNewMonitorName(t *testing.T) {
	st, ctx := outboxTestStore(t)
	_, _ = seedTenant(t, st, ctx)

	over := strings.Repeat("a", alerttext.NameMax+1)
	_, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle(over, "30s", true, "")))
	wantBundleRefusal(t, "a new monitor one over the limit", err, "api")
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM monitors`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused bundle wrote %d monitors (%v)", n, err)
	}

	// Two over-long names: the first in uid order is the one named, and nothing is written.
	two := boundsBundle(over, "30s", true, "  aaa:\n    name: "+yamlQuote(over)+"\n    type: http\n    target: https://a.internal/\n    interval: 60s\n")
	_, err = applyBounds(st, ctx, decodeBounds(t, two))
	wantBundleRefusal(t, "two over-long names", err, "aaa")

	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle(strings.Repeat("a", alerttext.NameMax), "30s", true, ""))); err != nil {
		t.Fatalf("exactly the limit refused: %v", err)
	}
	four := strings.Repeat("𝄞", alerttext.NameMax)
	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle(four, "30s", true, ""))); err != nil {
		t.Fatalf("the limit in four-byte characters refused: %v", err)
	}
	if got := boundsState(t, st, ctx, "api").name; got != four {
		t.Fatalf("stored %q", got)
	}
}

// I2 for a bundle (D3): a managed monitor whose old name is over the limit applies while the file
// leaves the name alone — updated, unchanged, restored; a changed long name and a restored monitor
// with another long name refuse the bundle, which keeps its last applied state.
func TestFR044BundleOldLongMonitorName(t *testing.T) {
	st, ctx := outboxTestStore(t)
	_, _ = seedTenant(t, st, ctx)
	long := strings.Repeat("Ł", alerttext.NameMax+30)
	other := strings.Repeat("Ж", alerttext.NameMax+30)

	// An old row: applied with a short name, then given the long one by SQL with the hash of a file that
	// declares it — what a bundle applied before the limit left behind.
	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle("Short", "30s", true, ""))); err != nil {
		t.Fatalf("seed apply: %v", err)
	}
	longFile := decodeBounds(t, boundsBundle(long, "30s", true, ""))
	if _, err := st.pool.Exec(ctx, `
		UPDATE monitors SET name = $1 WHERE id = (SELECT monitor_id FROM managed_monitors WHERE source_uid = 'api')`, long); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE managed_monitors SET spec_hash = $1 WHERE source_uid = 'api'`,
		longFile.Monitors["api"].Hash); err != nil {
		t.Fatal(err)
	}

	// Nothing changes.
	res, err := applyBounds(st, ctx, longFile)
	if err != nil {
		t.Fatalf("unchanged: %v", err)
	}
	if res.Counts[fileprovider.ActionNoop] != 2 {
		t.Fatalf("unchanged counts = %v, want two no-ops", res.Counts)
	}
	if got := boundsState(t, st, ctx, "api"); got.name != long {
		t.Fatalf("unchanged: name became %q", got.name)
	}

	// Another field changes.
	res, err = applyBounds(st, ctx, decodeBounds(t, boundsBundle(long, "45s", true, "")))
	if err != nil {
		t.Fatalf("updated: %v", err)
	}
	if res.Counts[fileprovider.ActionUpdate] != 1 {
		t.Fatalf("updated counts = %v", res.Counts)
	}
	if got := boundsState(t, st, ctx, "api"); got.name != long || got.interval != 45 {
		t.Fatalf("updated: %+v", got)
	}

	// A changed long name refuses the bundle; the last applied state stays.
	before := boundsState(t, st, ctx, "api")
	_, err = applyBounds(st, ctx, decodeBounds(t, boundsBundle(other, "90s", true, "")))
	wantBundleRefusal(t, "a changed long name", err, "api")
	if got := boundsState(t, st, ctx, "api"); got != before {
		t.Fatalf("a refused bundle changed the state: %+v → %+v", before, got)
	}

	// Dropped, then restored with the same long name (and another interval).
	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle("", "", false, ""))); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if got := boundsState(t, st, ctx, "api"); !got.orphaned {
		t.Fatalf("drop did not orphan: %+v", got)
	}
	res, err = applyBounds(st, ctx, decodeBounds(t, boundsBundle(long, "45s", true, "")))
	if err != nil {
		t.Fatalf("restored: %v", err)
	}
	if res.Counts[fileprovider.ActionRestore] != 1 {
		t.Fatalf("restore counts = %v", res.Counts)
	}
	if got := boundsState(t, st, ctx, "api"); got.name != long || got.orphaned {
		t.Fatalf("restored: %+v", got)
	}

	// Dropped again, then restored with another long name: refused, still orphaned.
	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle("", "", false, ""))); err != nil {
		t.Fatalf("drop again: %v", err)
	}
	before = boundsState(t, st, ctx, "api")
	_, err = applyBounds(st, ctx, decodeBounds(t, boundsBundle(other, "45s", true, "")))
	wantBundleRefusal(t, "restored with another long name", err, "api")
	if got := boundsState(t, st, ctx, "api"); got != before {
		t.Fatalf("a refused restore changed the state: %+v → %+v", before, got)
	}
	// Restored within the limit: the first change of the name brings it in.
	if _, err := applyBounds(st, ctx, decodeBounds(t, boundsBundle("Payments API", "45s", true, ""))); err != nil {
		t.Fatalf("restored within the limit: %v", err)
	}
	if got := boundsState(t, st, ctx, "api"); got.name != "Payments API" {
		t.Fatalf("restored within the limit: %+v", got)
	}
}

// I2: a service may refer to a policy and a schedule whose old names are over the limit — those are
// references, not names being set.
func TestFR044BundleServiceRefersToOldLongOwners(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	_, projID := seedTenant(t, st, ctx)
	longPolicy := strings.Repeat("p", alerttext.NameMax+30)
	longSchedule := strings.Repeat("s", alerttext.NameMax+30)
	policyID := seedPolicy(t, st, ctx, projID, longPolicy)
	var scheduleID string
	if err := st.pool.QueryRow(ctx, `
		INSERT INTO oncall_schedules (project_id, name, shift_seconds, anchor_at, participants)
		VALUES ($1, $2, 86400, now(), '[]'::jsonb) RETURNING id::text`, projID, longSchedule).Scan(&scheduleID); err != nil {
		t.Fatalf("seed schedule: %v", err)
	}
	owned := strings.Replace(svcBundle, "  checkout:\n    name: Checkout",
		"  checkout:\n    name: Checkout\n    owner:\n      escalation_policy: "+longPolicy+"\n      oncall_schedule: "+longSchedule, 1)
	applyServiceBundle(t, st, ctx, owned)
	var gotPolicy, gotSchedule *string
	if err := st.pool.QueryRow(ctx,
		`SELECT escalation_policy_id::text, oncall_schedule_id::text FROM services WHERE project_id=$1 AND slug='checkout'`,
		projID).Scan(&gotPolicy, &gotSchedule); err != nil {
		t.Fatalf("read service: %v", err)
	}
	if gotPolicy == nil || *gotPolicy != policyID || gotSchedule == nil || *gotSchedule != scheduleID {
		t.Fatalf("owner = %v / %v, want %s / %s", gotPolicy, gotSchedule, policyID, scheduleID)
	}
}

// D2: the titles and bodies the system composes are cut, never refused — an outage keeps its incident.
// A short one is stored as it is.
func TestFR044SystemIncidentDoorCuts(t *testing.T) {
	st, ctx := outboxTestStore(t)
	_, projID := seedTenant(t, st, ctx)
	mon, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: projID,
		Name: strings.Repeat("M", 5000), Type: domain.MonitorHTTP, Target: "https://x.example/", IntervalSeconds: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	inc, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: projID, MonitorID: mon.ID,
		Title: "  " + mon.Name + " is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto},
		"Automatically opened: "+strings.Repeat("x", 30000), "system", owedTransition(t, st, ctx, st.pool, mon.ID, domain.StatusDown))
	if err != nil {
		t.Fatalf("a system incident with a long title was not opened: %v", err)
	}
	if n := utf8.RuneCountInString(inc.Title); n != alerttext.TitleMax || !strings.HasPrefix(inc.Title, "MMM") || !strings.HasSuffix(inc.Title, "…") {
		t.Fatalf("title = %d characters (%q…), want %d, trimmed, ending in …", n, inc.Title[:10], alerttext.TitleMax)
	}
	var opening string
	if err := st.pool.QueryRow(ctx, `SELECT body FROM incident_updates WHERE incident_id = $1`, inc.ID).Scan(&opening); err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(opening); n != alerttext.BodyMax || !strings.HasPrefix(opening, "Automatically opened: ") {
		t.Fatalf("opening body = %d characters, want %d", n, alerttext.BodyMax)
	}
	resolved, err := st.ResolveAutoIncidentOfTransition(ctx, mon.ID, owedTransition(t, st, ctx, st.pool, mon.ID, domain.StatusUp),
		"Monitor recovered — "+strings.Repeat("r", 20000), "system")
	if err != nil || resolved != inc.ID {
		t.Fatalf("a long system update was not written: resolved %q, err %v", resolved, err)
	}
	var closing string
	if err := st.pool.QueryRow(ctx, `SELECT body FROM incident_updates WHERE incident_id = $1 AND status = 'resolved'`,
		inc.ID).Scan(&closing); err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(closing); n != alerttext.BodyMax {
		t.Fatalf("system update body = %d characters, want %d", n, alerttext.BodyMax)
	}

	// Short values are the same bytes.
	mon2, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: projID,
		Name: " api ", Type: domain.MonitorHTTP, Target: "https://y.example/", IntervalSeconds: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	inc2, err := st.OpenAutoIncidentOfTransition(ctx, domain.Incident{ProjectID: projID, MonitorID: mon2.ID,
		Title: " api  is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto},
		"Automatically opened: timeout", "system", owedTransition(t, st, ctx, st.pool, mon2.ID, domain.StatusDown))
	if err != nil {
		t.Fatal(err)
	}
	if inc2.Title != " api  is down" {
		t.Fatalf("a short title was changed to %q", inc2.Title)
	}
}

// D2: a service's auto-incident title (`<service> — service <state>`) is cut to 200.
func TestFR044ServiceIncidentTitleCut(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := reportService(t, st, ctx)
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	inc, created, err := st.OpenServiceIncidentTx(ctx, tx, f.serviceID, f.projectID,
		strings.Repeat("S", 3000)+" — service down", domain.ServiceAlertDown, domain.DefaultImpactMapping(), 2, &f.revisionID)
	if err != nil || !created {
		t.Fatalf("open: created=%v err=%v", created, err)
	}
	if n := utf8.RuneCountInString(inc.Title); n != alerttext.TitleMax || !strings.HasSuffix(inc.Title, "…") {
		t.Fatalf("service incident title = %d characters, want %d ending in …", n, alerttext.TitleMax)
	}
}

// D2: the sign-in upserts store a display name cut to DisplayNameMax, whatever their caller passed.
func TestFR044OIDCUpsertsCutTheDisplayName(t *testing.T) {
	st, ctx := outboxTestStore(t)
	long := strings.Repeat("д", 500)
	want := alerttext.Cut(long, alerttext.DisplayNameMax)
	u, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, "https://idp.example", "human-1", "h@example.com", long)
	if err != nil {
		t.Fatal(err)
	}
	if u.DisplayName != want {
		t.Fatalf("human display name = %d characters, want %d", utf8.RuneCountInString(u.DisplayName), alerttext.DisplayNameMax)
	}
	u, _, err = st.UpsertHumanUserByOIDCIdentity(ctx, "https://idp.example", "human-1", "h@example.com", long+"x")
	if err != nil || u.DisplayName != want {
		t.Fatalf("human refresh = %d characters (%v)", utf8.RuneCountInString(u.DisplayName), err)
	}
	m, err := st.UpsertMachineUserByOIDCIdentity(ctx, "https://idp.example", "machine-1", "m@clients", long)
	if err != nil {
		t.Fatal(err)
	}
	if m.DisplayName != want {
		t.Fatalf("machine display name = %d characters", utf8.RuneCountInString(m.DisplayName))
	}
	short, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, "https://idp.example", "human-2", "s@example.com", "Ann")
	if err != nil || short.DisplayName != "Ann" {
		t.Fatalf("short display name = %q (%v)", short.DisplayName, err)
	}
}

// fr044LastMigration is the newest migration when FR-044 was built: the feature adds none (§5, I9).
const fr044LastMigration = 122

// fr044LaterMigrations are the migrations later features added after FR-044, each with the one table
// it owns: the only schema lines that may differ from 00122's are lines of those tables, added.
var fr044LaterMigrations = map[int64]string{
	123: "outbox_deliveries", // FR-045 (iter-0224)
	124: "status_pages",      // iter-0229 (D-0294): one constraint, status_pages_project_org_fkey
	125: "leader_epochs",     // FR-049 (iter-0231, D-0296): the epoch fence of the long-lived leaders
	126: "audit_logs",        // iter-0232 (D-0297): rewrites old webhook.toggle rows, adds no schema line
	127: "monitors",          // iter-0232 round 2 (D-0297): incident_due_seq, incident_due_at and their index
	128: "monitors",          // iter-0232 round 5: rewrites composites' config.children, adds no schema line
}

// fr044LineOfTable reports whether a schemaFingerprint line is one of table's own: its column
// ("column <table>.<col> ..."), its constraint ("constraint <table> <name> ...") or an index on it
// ("index CREATE ... INDEX <name> ON public.<table> USING ..."). A substring match would also let a
// line of another table that merely names this one — a foreign key to it, an index whose name
// contains it, a column of a table whose name extends it — pass as owned.
func fr044LineOfTable(line, table string) bool {
	switch {
	case strings.HasPrefix(line, "column "+table+"."):
		return true
	case strings.HasPrefix(line, "constraint "+table+" "):
		return true
	case strings.HasPrefix(line, "index "):
		return strings.Contains(line, " ON public."+table+" ")
	}
	return false
}

// I9: FR-044 adds no migration, and a database migrated to the newest migration has exactly the schema
// fingerprint of one migrated to 00122 — FR-044 changes no column, constraint, index or function —
// except for the tables later features' migrations (fr044LaterMigrations) added, which only add lines.
func TestFR044NoMigrationAndSchemaUnchanged(t *testing.T) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		v, err := goose.NumericComponent(path.Base(e.Name()))
		if err != nil {
			continue
		}
		if _, later := fr044LaterMigrations[v]; v > fr044LastMigration && !later {
			t.Fatalf("migration %05d is newer than 00122 and is not a later feature's; FR-044 adds none", v)
		}
	}

	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "fr044schema", fr044LastMigration)
	defer cleanup()
	at122 := schemaFingerprint(t, ctx, db)
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("migrate to the newest: %v", err)
	}
	after := schemaFingerprint(t, ctx, db)
	if gone := linesMissingFrom(at122, after); gone != "" {
		t.Fatalf("the schema lost or changed lines after 00122:\n%s", gone)
	}
	for _, l := range strings.Split(linesMissingFrom(after, at122), "\n") {
		if l == "" {
			continue
		}
		owned := false
		for _, table := range fr044LaterMigrations {
			owned = owned || fr044LineOfTable(l, table)
		}
		if !owned {
			t.Fatalf("the schema gained a line after 00122 that no later feature's table owns: %s", l)
		}
	}
}
