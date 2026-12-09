package store

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// iter-0232 round 7, step 5 (review finding P1-1; the owner's decision on round 6's defaults 12 and
// 13). Migration 00128 changes what some composites MEAN — a quorum brought down to the distinct
// children, a duplicate child that was a second vote of a quorum, a composite paused for having no
// child — and round 6 did it with no new execution revision and no evaluation epoch. A result produced
// under the old configuration was then accepted as current, and a service's epoch went on describing
// a composite that no longer existed in that form. Such a composite now gets what a PATCH of it gets:
// a new execution revision, its timeline row, its schedule row at that revision (or none, when it is
// paused), and an epoch for every service whose SLI names it. A change of spelling alone (letter case,
// white space, a duplicate that is no extra vote) gets none of them.

// m128 is a project of a database at version 127 holding monitors as a release before iter-0232
// round 4 stored them, written with explicit column lists (newV127).
type m128 struct {
	*v127
	cipher     *secret.Cipher // the key the push token is encrypted with; the migration has none
	projID     string
	c1, c2, c3 string // http monitors, the composites' children
	push       string // a push monitor, its token encrypted at rest
	n          int
}

func newM128(t *testing.T) *m128 {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	f := &m128{v127: newV127(t), cipher: c}
	_, f.projID = f.seedTenant("m128")
	f.c1, f.c2, f.c3 = f.monitor("http", true, nil), f.monitor("http", true, nil), f.monitor("http", true, nil)
	f.push = f.monitor("push", true, nil)
	var token string
	if err := f.pool.QueryRow(f.ctx, `SELECT push_token_enc FROM monitors WHERE id = $1`, f.push).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "enc:") {
		t.Fatalf("the push token is stored as %.8q…, want it encrypted: the fixture must hold a value the migration cannot decrypt", token)
	}
	return f
}

// monitor writes a monitor as version 127 stores one: its row, its first generation's timeline row,
// and, when it expects runs, its schedule row.
func (f *m128) monitor(typ string, enabled bool, config map[string]string) string {
	f.t.Helper()
	f.n++
	name := "m128-" + strconv.Itoa(f.n)
	if config == nil {
		config = map[string]string{}
	}
	var target string
	var token *string
	switch typ {
	case "http":
		target = "https://example.com/health"
	case "push":
		enc, err := f.cipher.Encrypt("m128-push-" + strconv.Itoa(f.n))
		if err != nil {
			f.t.Fatal(err)
		}
		token = &enc
	}
	var id string
	if err := f.pool.QueryRow(f.ctx,
		`INSERT INTO monitors (project_id, name, slug, type, target, interval_seconds, timeout_seconds, enabled, config, push_token_enc)
		 VALUES ($1, $2, $2, $3, $4, 60, 10, $5, $6, $7) RETURNING id::text`,
		f.projID, name, typ, target, enabled, config, token).Scan(&id); err != nil {
		f.t.Fatalf("insert %s monitor: %v", typ, err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO monitor_execution_revisions
		     (project_id, monitor_id, execution_revision, interval_seconds, confirm_interval_seconds, timeout_seconds, retries, effective_from)
		 SELECT project_id, id, execution_revision, interval_seconds, confirm_interval_seconds, timeout_seconds, retries, created_at
		   FROM monitors WHERE id = $1`, id); err != nil {
		f.t.Fatalf("timeline: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO monitor_schedule (project_id, monitor_id, next_due_at, interval_in_force, execution_revision)
		 SELECT project_id, id, now(), interval_seconds, execution_revision
		   FROM monitors WHERE id = $1 AND enabled AND type <> 'push'`, id); err != nil {
		f.t.Fatalf("schedule: %v", err)
	}
	return id
}

// composite writes a composite with the config (and the enabled flag) a release before round 4 could
// have stored.
func (f *m128) composite(enabled bool, config map[string]string) string {
	f.t.Helper()
	return f.monitor("composite", enabled, config)
}

// service writes a service whose declaration names sli as its reliability inputs, as version 127
// stores one — its revision 1, its members and member references in both roles, and its revision-1
// epoch — the revision and the epoch an hour back, so an epoch opened now does not take their
// boundary. The seeded epoch's snapshot stands for the one the declaration wrote: no snapshot the
// migration computes has its hash.
func (f *m128) service(sli ...string) string {
	f.t.Helper()
	f.n++
	var svc, rev string
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO services (project_id, slug, name) VALUES ($1, $2, $3) RETURNING id::text`,
		f.projID, "s"+strconv.Itoa(f.n), "S"+strconv.Itoa(f.n)).Scan(&svc); err != nil {
		f.t.Fatalf("service: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`INSERT INTO service_definition_revisions (service_id, project_id, revision, created_at, effective_at, state, policies, created_by)
		 VALUES ($1, $2, 1, now() - interval '1 hour', now() - interval '1 hour', 'effective', '{}', 'test') RETURNING id::text`,
		svc, f.projID).Scan(&rev); err != nil {
		f.t.Fatalf("declaration: %v", err)
	}
	for _, id := range sli {
		for _, role := range []string{"context", "sli"} {
			if _, err := f.pool.Exec(f.ctx,
				`INSERT INTO service_definition_members (revision_id, project_id, monitor_id, monitor_name, role)
				 VALUES ($1, $2, $3, (SELECT name FROM monitors WHERE id = $3), $4)`, rev, f.projID, id, role); err != nil {
				f.t.Fatalf("member: %v", err)
			}
			if _, err := f.pool.Exec(f.ctx,
				`INSERT INTO service_member_refs (service_id, project_id, monitor_id, role) VALUES ($1, $2, $3, $4)`,
				svc, f.projID, id, role); err != nil {
				f.t.Fatalf("member ref: %v", err)
			}
		}
	}
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO service_evaluation_epochs (service_id, project_id, epoch_seq, revision_id, created_at, effective_at, snapshot, snapshot_hash)
		 VALUES ($1, $2, 1, $3, now() - interval '1 hour', now() - interval '1 hour', '[]', 'seeded at version 127')`,
		svc, f.projID, rev); err != nil {
		f.t.Fatalf("epoch: %v", err)
	}
	return svc
}

// m128Monitor is what a revision writes for one monitor.
type m128Monitor struct {
	revision     int64
	enabled      bool
	config       map[string]string
	updatedAt    time.Time
	lastResultTS *time.Time
	timeline     []int64 // monitor_execution_revisions' generations, ascending
	schedule     *int64  // monitor_schedule's execution_revision; nil: no row
	xmin         string
}

type m128Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (f *m128) read(db m128Querier, id string) m128Monitor {
	f.t.Helper()
	var m m128Monitor
	if err := db.QueryRow(f.ctx,
		`SELECT execution_revision, enabled, config, updated_at, last_result_ts, xmin::text,
		        (SELECT execution_revision FROM monitor_schedule s WHERE s.monitor_id = m.id),
		        ARRAY(SELECT r.execution_revision FROM monitor_execution_revisions r
		               WHERE r.monitor_id = m.id ORDER BY 1)
		   FROM monitors m WHERE id = $1`, id).Scan(&m.revision, &m.enabled, &m.config, &m.updatedAt,
		&m.lastResultTS, &m.xmin, &m.schedule, &m.timeline); err != nil {
		f.t.Fatalf("read monitor %s: %v", id, err)
	}
	return m
}

// m128Epoch is one service_evaluation_epochs row, with its boundary checked against its creation.
type m128Epoch struct {
	seq                       int64
	revisionID, state, projID string
	snapshot, hash            string
	effectiveAt, createdAt    time.Time
}

func (f *m128) epochs(db m128Querier, serviceID string) []m128Epoch {
	f.t.Helper()
	rows, err := db.Query(f.ctx,
		`SELECT epoch_seq, revision_id::text, state, project_id::text, snapshot::text, snapshot_hash, effective_at, created_at
		   FROM service_evaluation_epochs WHERE service_id = $1 ORDER BY epoch_seq`, serviceID)
	if err != nil {
		f.t.Fatalf("read epochs: %v", err)
	}
	defer rows.Close()
	var out []m128Epoch
	for rows.Next() {
		var e m128Epoch
		if err := rows.Scan(&e.seq, &e.revisionID, &e.state, &e.projID, &e.snapshot, &e.hash, &e.effectiveAt, &e.createdAt); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *m128) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func revText(r *int64) string {
	if r == nil {
		return "none"
	}
	return strconv.FormatInt(*r, 10)
}

// ceilMinute is the boundary BumpEpochsForMonitor gives an epoch written at t.
func ceilMinute(t time.Time) time.Time {
	if b := t.Truncate(time.Minute); b.Equal(t) {
		return b
	}
	return t.Truncate(time.Minute).Add(time.Minute)
}

// TestMigration00128RevisesACompositeWhoseMeaningItChanges: every class of composite the migration
// reads, with what it now writes, and a second run that writes nothing.
func TestMigration00128RevisesACompositeWhoseMeaningItChanges(t *testing.T) {
	f := newM128(t)
	C1 := strings.ToUpper(f.c1)
	quorum := func(children, q string) map[string]string {
		return map[string]string{"children": children, "mode": "quorum", "quorum": q}
	}
	type tc struct {
		name    string
		enabled bool
		config  map[string]string
		want    map[string]string // the stored config after the migration
		revise  bool              // a new execution revision, its timeline row and an epoch
		paused  bool              // enabled = false and no schedule row
		id, svc string
		before  m128Monitor
		epochs  int
	}
	cases := []*tc{
		{name: "a quorum above the distinct children", enabled: true,
			config: quorum(f.c1+","+f.c2+","+C1, "3"), want: quorum(f.c1+","+f.c2, "2"), revise: true},
		{name: "a child named twice in a quorum, the quorum within", enabled: true,
			config: quorum(f.c1+","+f.c1+","+f.c2, "2"), want: quorum(f.c1+","+f.c2, "2"), revise: true},
		{name: "a quorum composite with no child left", enabled: true,
			config: quorum(" , ,", "2"), want: quorum("", "2"), revise: true, paused: true},
		{name: "a quorum of 0 with no child", enabled: true,
			config: quorum("", "0"), want: quorum("", "0"), revise: true, paused: true},
		{name: "a quorum that is not an integer, no child", enabled: true,
			config: quorum("", "x"), want: quorum("", "x"), revise: true, paused: true},
		{name: "mode all with no children key", enabled: true,
			config: map[string]string{"mode": "all"}, want: map[string]string{"mode": "all"}, revise: true, paused: true},
		{name: "mode any with children of white space", enabled: true,
			config: map[string]string{"children": "  ", "mode": "any"}, want: map[string]string{"children": "", "mode": "any"}, revise: true, paused: true},
		// Spelling alone: the same children vote, so nothing is revised.
		{name: "letter case and white space, mode all", enabled: true,
			config: map[string]string{"children": " " + C1 + " , " + f.c2 + " ", "mode": "all"},
			want:   map[string]string{"children": f.c1 + "," + f.c2, "mode": "all"}},
		{name: "letter case in a quorum, no duplicate", enabled: true,
			config: quorum(C1+","+f.c2+","+f.c3, "2"), want: quorum(f.c1+","+f.c2+","+f.c3, "2")},
		{name: "a duplicate in mode all is no extra vote", enabled: true,
			config: map[string]string{"children": f.c1 + "," + C1 + "," + f.c2, "mode": "all"},
			want:   map[string]string{"children": f.c1 + "," + f.c2, "mode": "all"}},
		{name: "already in the form", enabled: true,
			config: quorum(f.c1+","+f.c2, "2"), want: quorum(f.c1+","+f.c2, "2")},
		{name: "already paused, no child", enabled: false,
			config: quorum(" ", "2"), want: quorum("", "2")},
	}
	for _, c := range cases {
		c.id = f.composite(c.enabled, c.config)
		c.svc = f.service(c.id)
	}
	// One service naming two composites the migration revises gets one epoch, describing both.
	pairA := f.composite(true, quorum(f.c1+","+f.c2+","+C1, "3"))
	pairB := f.composite(true, map[string]string{"children": "", "mode": "all"})
	pair := f.service(pairA, f.push, pairB)

	for _, c := range cases {
		c.before = f.read(f.pool, c.id)
		c.epochs = len(f.epochs(f.pool, c.svc))
	}
	pairEpochs := len(f.epochs(f.pool, pair))
	audits := f.count(`SELECT count(*) FROM audit_logs`)

	// The database's clock, which writes updated_at, not the test's: a container's clock may trail it.
	var start time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT statement_timestamp()`).Scan(&start); err != nil {
		t.Fatal(err)
	}
	f.upgrade()

	for _, c := range cases {
		got := f.read(f.pool, c.id)
		if !maps.Equal(got.config, c.want) {
			t.Errorf("%s: stored config = %v, want %v", c.name, got.config, c.want)
		}
		if want := c.enabled && !c.paused; got.enabled != want {
			t.Errorf("%s: enabled = %v after 00128, want %v", c.name, got.enabled, want)
		}
		epochs := f.epochs(f.pool, c.svc)
		if !c.revise {
			if got.revision != c.before.revision || !slices.Equal(got.timeline, c.before.timeline) {
				t.Errorf("%s: execution revision %d, timeline %v after 00128, want %d and %v: a change of spelling is no revision",
					c.name, got.revision, got.timeline, c.before.revision, c.before.timeline)
			}
			if !got.updatedAt.Equal(c.before.updatedAt) {
				t.Errorf("%s: updated_at moved from %s to %s", c.name, c.before.updatedAt, got.updatedAt)
			}
			if len(epochs) != c.epochs {
				t.Errorf("%s: %d epochs after 00128, want %d: a change of spelling opens no epoch", c.name, len(epochs), c.epochs)
			}
			if (got.schedule == nil) != (c.before.schedule == nil) || (got.schedule != nil && *got.schedule != *c.before.schedule) {
				t.Errorf("%s: schedule revision %s after 00128, want %s", c.name, revText(got.schedule), revText(c.before.schedule))
			}
			continue
		}
		want := c.before.revision + 1
		if got.revision != want {
			t.Errorf("%s: execution revision %d after 00128, want %d", c.name, got.revision, want)
		}
		if !slices.Equal(got.timeline, append(slices.Clone(c.before.timeline), want)) {
			t.Errorf("%s: timeline %v after 00128, want %v and a row for %d", c.name, got.timeline, c.before.timeline, want)
		}
		if got.lastResultTS != nil {
			t.Errorf("%s: last_result_ts = %v after the revision, want it reset as a PATCH resets it", c.name, got.lastResultTS)
		}
		if got.updatedAt.Before(start) {
			t.Errorf("%s: updated_at %s is not the migration's write", c.name, got.updatedAt)
		}
		switch {
		case c.paused && got.schedule != nil:
			t.Errorf("%s: schedule row at revision %d after the pause, want none: a paused monitor expects no run", c.name, *got.schedule)
		case !c.paused && (got.schedule == nil || *got.schedule != want):
			t.Errorf("%s: schedule revision %s after 00128, want %d", c.name, revText(got.schedule), want)
		}
		if len(epochs) != c.epochs+1 {
			t.Errorf("%s: %d epochs after 00128, want %d: the service whose SLI names it gets one", c.name, len(epochs), c.epochs+1)
			continue
		}
		last := epochs[len(epochs)-1]
		if last.state != "effective" || !last.effectiveAt.Equal(ceilMinute(last.createdAt)) {
			t.Errorf("%s: the new epoch is %s at %s (created %s), want effective at the next minute boundary",
				c.name, last.state, last.effectiveAt, last.createdAt)
		}
		if !strings.Contains(last.snapshot, `"Enabled": `+strconv.FormatBool(!c.paused)) {
			t.Errorf("%s: the new epoch's snapshot does not describe the monitor as enabled = %v: %s", c.name, !c.paused, last.snapshot)
		}
	}
	if got := f.epochs(f.pool, pair); len(got) != pairEpochs+1 {
		t.Errorf("a service naming two revised composites has %d epochs after 00128, want %d: one epoch, describing both", len(got), pairEpochs+1)
	} else if s := got[len(got)-1].snapshot; !strings.Contains(s, `"quorum": "2"`) || !strings.Contains(s, `"Enabled": false`) {
		t.Errorf("the pair's epoch does not describe both revised composites: %s", s)
	}
	if n := f.count(`SELECT count(*) FROM audit_logs`); n != audits {
		t.Errorf("%d audit rows after 00128, want %d: the migration writes none", n, audits)
	}

	// A second run writes nothing: no row of any of these tables.
	type counts struct{ epochs, timeline, schedule, metric int }
	snap := func() (map[string]string, counts) {
		xmins := map[string]string{}
		rows, err := f.pool.Query(f.ctx, `SELECT id::text, xmin::text FROM monitors WHERE project_id = $1`, f.projID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, x string
			if err := rows.Scan(&id, &x); err != nil {
				t.Fatal(err)
			}
			xmins[id] = x
		}
		rows.Close()
		return xmins, counts{
			epochs:   f.count(`SELECT count(*) FROM service_evaluation_epochs WHERE project_id = $1`, f.projID),
			timeline: f.count(`SELECT count(*) FROM monitor_execution_revisions WHERE project_id = $1`, f.projID),
			schedule: f.count(`SELECT count(*) FROM monitor_schedule WHERE project_id = $1`, f.projID),
			metric:   f.count(`SELECT coalesce(sum(value), 0)::int FROM service_metric_events`),
		}
	}
	x1, n1 := snap()
	f.rerun00128()
	x2, n2 := snap()
	if !maps.Equal(x1, x2) {
		t.Errorf("the second run of 00128 rewrote monitors")
	}
	if n1 != n2 {
		t.Errorf("the second run of 00128 wrote rows: %+v, then %+v", n1, n2)
	}
}

// TestMigration00128OpensTheEpochAPatchWould: the migration, run on a fixture, and a PATCH carrying
// its result, run on the same fixture, write the same rows — the epoch's snapshot byte for byte (as
// the database renders it) and its hash, sequence, declaration revision, state and boundary rule; the
// monitor's revision, timeline and schedule. The service's SLI holds a push monitor whose token is
// encrypted at rest, which the migration, holding no key, must not try to decrypt.
func TestMigration00128OpensTheEpochAPatchWould(t *testing.T) {
	f := newM128(t)
	q := f.composite(true, map[string]string{"children": f.c1 + "," + f.c2 + "," + strings.ToUpper(f.c1), "mode": "quorum", "quorum": "3"})
	p := f.composite(true, map[string]string{"children": " , ,", "mode": "quorum", "quorum": "2"})
	s1 := f.service(q, f.push, f.c3)
	s2 := f.service(p)

	// The migration, in a transaction rolled back after its rows are read.
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck // a no-op after the Rollback below
	apply00128InTx(t, f.ctx, tx)
	migQ, migP := f.read(tx, q), f.read(tx, p)
	migE1, migE2 := f.epochs(tx, s1), f.epochs(tx, s2)
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	// The twin: a PATCH of each composite to what the migration made of it, through the store's door,
	// on the rows as version 127 stored them. 00128 is recorded as applied without running, so the
	// upgrade brings the schema to the head of the tree and leaves the rows to the PATCH.
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (128, true)`); err != nil {
		t.Fatalf("record 00128 as applied: %v", err)
	}
	st := f.upgrade()
	st.WithCipher(f.cipher)
	for _, w := range []struct {
		id  string
		got m128Monitor
	}{{q, migQ}, {p, migP}} {
		m, err := st.GetMonitor(f.ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		m.Config, m.Enabled = w.got.config, w.got.enabled
		if _, err := st.UpdateMonitorByPrincipal(f.ctx, m, fixtureActor, true, nil); err != nil {
			t.Fatalf("the twin PATCH: %v", err)
		}
	}
	patQ, patP := f.read(f.pool, q), f.read(f.pool, p)
	patE1, patE2 := f.epochs(f.pool, s1), f.epochs(f.pool, s2)

	for _, w := range []struct {
		name     string
		mig, pat m128Monitor
	}{{"quorum composite", migQ, patQ}, {"paused composite", migP, patP}} {
		if w.mig.revision != w.pat.revision || w.mig.enabled != w.pat.enabled || !maps.Equal(w.mig.config, w.pat.config) ||
			!slices.Equal(w.mig.timeline, w.pat.timeline) || (w.mig.schedule == nil) != (w.pat.schedule == nil) ||
			(w.mig.schedule != nil && *w.mig.schedule != *w.pat.schedule) || (w.mig.lastResultTS == nil) != (w.pat.lastResultTS == nil) {
			t.Errorf("%s: the migration wrote revision %d enabled %v config %v timeline %v schedule %s; the PATCH %d %v %v %v %s",
				w.name, w.mig.revision, w.mig.enabled, w.mig.config, w.mig.timeline, revText(w.mig.schedule),
				w.pat.revision, w.pat.enabled, w.pat.config, w.pat.timeline, revText(w.pat.schedule))
		}
	}
	for _, w := range []struct {
		name     string
		mig, pat []m128Epoch
	}{{"the quorum composite's service", migE1, patE1}, {"the paused composite's service", migE2, patE2}} {
		if len(w.mig) != len(w.pat) || len(w.mig) != 2 {
			t.Errorf("%s: %d epochs after the migration, %d after the PATCH, want 2 each", w.name, len(w.mig), len(w.pat))
			continue
		}
		m, p := w.mig[1], w.pat[1]
		if m.snapshot != p.snapshot {
			t.Errorf("%s: the migration's snapshot\n  %s\nthe PATCH's\n  %s", w.name, m.snapshot, p.snapshot)
		}
		if m.hash != p.hash || m.seq != p.seq || m.revisionID != p.revisionID || m.state != p.state || m.projID != p.projID {
			t.Errorf("%s: the migration's epoch %+v, the PATCH's %+v", w.name, m, p)
		}
		for _, e := range []m128Epoch{m, p} {
			if !e.effectiveAt.Equal(ceilMinute(e.createdAt)) {
				t.Errorf("%s: epoch effective at %s, created %s, want the next minute boundary", w.name, e.effectiveAt, e.createdAt)
			}
		}
	}
}

// TestMigration00128RevisionActsAsAPatch: what the new revision and epoch are FOR. A result of the old
// revision is refused as stale, as after a PATCH; a service whose SLI composite the migration paused
// counts the minutes after it as excluded, as for an ordinary pause; and a later rename opens no
// further epoch, because the migration's epoch already describes the stored composite.
func TestMigration00128RevisionActsAsAPatch(t *testing.T) {
	f := newM128(t)
	stale := map[string]string{"children": f.c1 + "," + f.c2 + "," + strings.ToUpper(f.c1), "mode": "quorum", "quorum": "3"}
	migrated := f.composite(true, stale)
	paused := f.composite(true, map[string]string{"children": "", "mode": "all"})
	ordinary := f.composite(true, map[string]string{"children": f.c1, "mode": "all"})
	sMig, sPaused, sOrdinary := f.service(migrated), f.service(paused), f.service(ordinary)

	st := f.upgrade()
	st.WithCipher(f.cipher)
	// The twins, after the migration so it does not read them: patched, stored as migrated was, gets a
	// PATCH with the config the migration wrote; ordinary, which the migration leaves alone, a PATCH
	// pausing it.
	patched := f.composite(true, stale)
	for _, w := range []struct {
		id      string
		config  map[string]string
		enabled bool
	}{{patched, map[string]string{"children": f.c1 + "," + f.c2, "mode": "quorum", "quorum": "2"}, true}, {ordinary, nil, false}} {
		m, err := st.GetMonitor(f.ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		m.Enabled = w.enabled
		if w.config != nil {
			m.Config = w.config
		}
		if _, err := st.UpdateMonitorByPrincipal(f.ctx, m, fixtureActor, w.config != nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a result of the old revision is stale", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		for i, id := range []string{migrated, patched} {
			o, err := st.RecordScheduledResult(f.ctx, domain.Heartbeat{MonitorID: id, Ts: now.Add(time.Duration(i) * time.Second), Up: true, ExecutionRevision: 1})
			if err != nil {
				t.Fatal(err)
			}
			if o.Reason != ReasonStaleRevision || o.Inserted {
				t.Errorf("monitor %d (%s): a result of revision 1 = %+v, want stale_revision and nothing inserted",
					i, map[int]string{0: "migrated", 1: "patched"}[i], o)
			}
			o, err = st.RecordScheduledResult(f.ctx, domain.Heartbeat{MonitorID: id, Ts: now.Add(time.Duration(i)*time.Second + 500*time.Millisecond), Up: true, ExecutionRevision: 2})
			if err != nil {
				t.Fatal(err)
			}
			if !o.Applied {
				t.Errorf("monitor %d: a result of revision 2 = %+v, want applied", i, o)
			}
		}
	})

	t.Run("a paused SLI composite's minutes are excluded", func(t *testing.T) {
		// Both services' rows an hour back again, so the minute after each pause is a closed bucket:
		// the later of their newest boundaries.
		for _, svc := range []string{sPaused, sOrdinary} {
			for _, table := range []string{"service_definition_revisions", "service_evaluation_epochs"} {
				if _, err := f.pool.Exec(f.ctx, `UPDATE `+table+` SET effective_at = effective_at - interval '1 hour' WHERE service_id = $1`, svc); err != nil {
					t.Fatal(err)
				}
			}
		}
		var bucket time.Time
		if err := f.pool.QueryRow(f.ctx, `SELECT max(effective_at) FROM service_evaluation_epochs WHERE service_id = ANY($1)`,
			[]string{sPaused, sOrdinary}).Scan(&bucket); err != nil {
			t.Fatal(err)
		}
		for _, w := range []struct{ name, svc string }{{"paused by 00128", sPaused}, {"paused by a PATCH", sOrdinary}} {
			var epochAt time.Time
			if err := f.pool.QueryRow(f.ctx, `SELECT max(effective_at) FROM service_evaluation_epochs WHERE service_id = $1`, w.svc).Scan(&epochAt); err != nil {
				t.Fatal(err)
			}
			if epochAt.After(bucket) {
				t.Fatalf("%s: the pause's epoch is effective at %s, after the bucket %s", w.name, epochAt, bucket)
			}
			if _, err := st.MaterializeServiceRange(f.ctx, f.projID, w.svc, bucket, bucket.Add(domain.CanonicalBucket)); err != nil {
				t.Fatalf("%s: materialize: %v", w.name, err)
			}
			var good, bad, unknown, excluded int64
			if err := f.pool.QueryRow(f.ctx,
				`SELECT good_us, bad_us, unknown_us, excluded_us FROM service_reliability_buckets WHERE service_id = $1 AND bucket_start = $2`,
				w.svc, bucket).Scan(&good, &bad, &unknown, &excluded); err != nil {
				t.Fatalf("%s: read the bucket: %v", w.name, err)
			}
			if excluded != domain.CanonicalBucket.Microseconds() || good != 0 || bad != 0 || unknown != 0 {
				t.Errorf("%s: the minute after the pause is good %d, bad %d, unknown %d, excluded %d µs, want all of it excluded",
					w.name, good, bad, unknown, excluded)
			}
		}
	})

	t.Run("a later rename opens no epoch", func(t *testing.T) {
		before := len(f.epochs(f.pool, sMig))
		m, err := st.GetMonitor(f.ctx, migrated)
		if err != nil {
			t.Fatal(err)
		}
		m.Name = "renamed after 00128"
		if _, err := st.UpdateMonitorByPrincipal(f.ctx, m, fixtureActor, false, nil); err != nil {
			t.Fatal(err)
		}
		if after := len(f.epochs(f.pool, sMig)); after != before {
			t.Errorf("PATCH {\"name\"} after 00128 opened %d epochs, want none: the migration's epoch already describes the composite", after-before)
		}
	})
}

// TestMigration00128OpensAnEpochForEveryServiceNamingAComposite: the migration opens an epoch for
// every service whose SLI names a composite it revises, however many — a PATCH refuses above
// MaxServicesPerMonitor services, the migration does not (iter-0232 round 8, replacing round 7's
// default 10, under which such a database stopped every start).
func TestMigration00128OpensAnEpochForEveryServiceNamingAComposite(t *testing.T) {
	f := newM128(t)
	id := f.composite(true, map[string]string{"children": f.c1 + "," + f.c2 + "," + strings.ToUpper(f.c1), "mode": "quorum", "quorum": "3"})
	services := make([]string, MaxServicesPerMonitor+1)
	for i := range services {
		services[i] = f.service(id)
	}
	fanout := f.count(`SELECT coalesce(sum(value), 0)::int FROM service_metric_events WHERE kind = 'epoch_fanout'`)

	f.upgrade()

	if got := f.read(f.pool, id); got.revision != 2 || got.config["quorum"] != "2" {
		t.Fatalf("the composite after 00128: revision %d, config %v, want revision 2 and quorum 2", got.revision, got.config)
	}
	boundaries := map[time.Time]bool{}
	for i, svc := range services {
		epochs := f.epochs(f.pool, svc)
		if len(epochs) != 2 {
			t.Errorf("service %d of %d: %d epochs after 00128, want 2: every service naming the composite gets one", i+1, len(services), len(epochs))
			continue
		}
		e := epochs[1]
		if e.seq != 2 || e.state != "effective" || !strings.Contains(e.snapshot, `"quorum": "2"`) {
			t.Errorf("service %d: the new epoch is #%d %s, snapshot %s; want #2, effective, describing the quorum of 2", i+1, e.seq, e.state, e.snapshot)
		}
		boundaries[e.effectiveAt] = true
	}
	if len(boundaries) != 1 {
		t.Errorf("the epochs begin at %d instants, want one: the migration's epochs begin together", len(boundaries))
	}
	if got := f.count(`SELECT coalesce(sum(value), 0)::int FROM service_metric_events WHERE kind = 'epoch_fanout'`) - fanout; got != len(services) {
		t.Errorf("epoch_fanout grew by %d, want %d: one per epoch, as a PATCH counts them", got, len(services))
	}
}

// TestMigration00128OpensNoEpochEffectiveBeforeItWasCreated: an epoch begins at the first minute
// boundary at or after its creation. The migration resolves one boundary for all its epochs and writes
// them in later statements, so a minute turning in between gave an epoch a boundary already past when
// it was written — its whole first minute, the part before the change included, counted under it
// (iter-0232 round 8; found by -count=200). The boundary of the first attempt is read a minute early,
// as that turn reads it; the migration must notice and open the epochs again at the next boundary.
func TestMigration00128OpensNoEpochEffectiveBeforeItWasCreated(t *testing.T) {
	f := newM128(t)
	id := f.composite(true, map[string]string{"children": f.c1 + "," + f.c2 + "," + strings.ToUpper(f.c1), "mode": "quorum", "quorum": "3"})
	paused := f.composite(true, map[string]string{"children": " , ", "mode": "all"})
	services := []string{f.service(id), f.service(id, f.push), f.service(paused), f.service(id, paused)}
	fanout := f.count(`SELECT coalesce(sum(value), 0)::int FROM service_metric_events WHERE kind = 'epoch_fanout'`)
	var attempts []int
	boundaryLag00128 = func(attempt int) time.Duration {
		attempts = append(attempts, attempt)
		if attempt == 0 {
			return time.Minute
		}
		return 0
	}
	t.Cleanup(func() { boundaryLag00128 = nil })

	f.upgrade()

	for i, svc := range services {
		epochs := f.epochs(f.pool, svc)
		if len(epochs) != 2 {
			t.Errorf("service %d: %d epochs after 00128, want 2: one new epoch, none left from a discarded attempt", i+1, len(epochs))
			continue
		}
		if e := epochs[1]; e.state != "effective" || !e.effectiveAt.Equal(ceilMinute(e.createdAt)) {
			t.Errorf("service %d: the new epoch is %s at %s (created %s), want effective at the first minute boundary at or after its creation",
				i+1, e.state, e.effectiveAt, e.createdAt)
		}
	}
	if got := f.count(`SELECT coalesce(sum(value), 0)::int FROM service_metric_events WHERE kind = 'epoch_fanout'`) - fanout; got != len(services) {
		t.Errorf("epoch_fanout grew by %d, want %d: a discarded attempt's epochs are not counted", got, len(services))
	}
	if !slices.Equal(attempts, []int{0, 1}) {
		t.Errorf("the epochs were opened in attempts %v, want [0 1]: the first one's boundary was already past", attempts)
	}
}

// apply00128InTx runs the body of 00128 inside tx, with the ledger policy a migration takes when
// Migrate is given none.
func apply00128InTx(t *testing.T, ctx context.Context, tx pgx.Tx) {
	t.Helper()
	if err := compositeChildrenCanonicalTx(ctx, tx, ledgerPolicy00128(ctx)); err != nil {
		t.Fatalf("run the body of 00128: %v", err)
	}
}
