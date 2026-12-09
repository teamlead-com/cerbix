package store

import (
	"maps"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/prober"
)

// iter-0232 round 5: a composite stored before round 4 kept its children as they were sent. A child
// in upper case named no monitor to the evaluation — MonitorStatuses answers by the database's
// lower-case id — so it was a down vote however its monitor was, and convert-to-service found fewer
// live children than declared; a child named twice was two votes of a quorum. 00128 writes every
// composite's children in the API's form: trimmed, lower case, each once where first named. Every
// reader then reads one form — the evaluation, the conversion, and the SPA, which parses the text.
func TestMigration00128WritesACompositesChildrenOnceInLowerCase(t *testing.T) {
	// A database at version 127 holding the rows, written as that version stores them (newV127).
	v := newV127(t)
	ctx := v.ctx
	_, projID := v.seedTenant("kids")
	n := 0
	ins := func(typ, status string, config map[string]string) string {
		t.Helper()
		n++
		name := "m" + strings.Repeat("x", n)
		var id string
		if err := v.pool.QueryRow(ctx,
			`INSERT INTO monitors (project_id, name, slug, type, target, interval_seconds, timeout_seconds, status, config)
			 VALUES ($1, $2, $2, $3, '', 60, 10, $4, $5) RETURNING id`,
			projID, name, typ, status, config).Scan(&id); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
		return id
	}
	child := func(status string) string {
		t.Helper()
		id := ins("http", status, map[string]string{})
		if _, err := v.pool.Exec(ctx, `UPDATE monitors SET target = 'https://example.com/health' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b, down := child("up"), child("up"), child("down")
	A := strings.ToUpper(a)

	type tc struct {
		name, children, want string
		config               map[string]string
		up                   bool // the evaluation's verdict once the children are read as one form
		convert              bool
		id                   string
	}
	cases := []*tc{
		{name: "a child in upper case, with spaces", children: " " + A + " , " + b, want: a + "," + b, up: true, convert: true},
		// down is not up: one down vote of a quorum of 2. Named twice it was two, and the set went down.
		{name: "a child named twice, in two cases", children: down + "," + a + "," + strings.ToUpper(down), want: down + "," + a,
			config: map[string]string{"mode": "quorum", "quorum": "2"}, up: true, convert: true},
		{name: "empty elements", children: a + ",," + b + ",", want: a + "," + b, up: true},
		{name: "already in the form", children: a + "," + b, want: a + "," + b, up: true},
	}
	for _, c := range cases {
		config := map[string]string{"children": c.children, "mode": "all"}
		for k, v := range c.config {
			config[k] = v
		}
		c.id = ins("composite", "pending", config)
	}
	// Another type's config is not read, whatever it holds.
	other := ins("http", "pending", map[string]string{"children": A + "," + A})

	xmins := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		rows, err := v.pool.Query(ctx, `SELECT id::text, xmin::text FROM monitors WHERE project_id = $1`, projID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, x string
			if err := rows.Scan(&id, &x); err != nil {
				t.Fatal(err)
			}
			out[id] = x
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := xmins()
	st := v.upgrade()
	after := xmins()
	v.rerun00128() // idempotent: rewrites nothing
	for id, x := range xmins() {
		if after[id] != x {
			t.Errorf("the second run of 00128 rewrote monitor %s", id)
		}
	}

	statuses := prober.NewRunner().WithChildStatus(st.MonitorStatuses)
	for _, c := range cases {
		mon, err := st.GetMonitor(ctx, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := mon.Config["children"]; got != c.want {
			t.Errorf("%s: stored children = %q, want %q", c.name, got, c.want)
		}
		if hb := statuses.Run(ctx, mon); hb.Up != c.up {
			t.Errorf("%s: evaluated up = %v (%q), want %v", c.name, hb.Up, hb.Msg, c.up)
		}
		if c.convert {
			if _, err := st.ConvertCompositeToService(ctx, projID, c.id, mon.ChildIDs(), GraphActor{Label: "test"}); err != nil {
				t.Errorf("%s: convert-to-service: %v", c.name, err)
			}
		}
	}
	if before[cases[3].id] != after[cases[3].id] {
		t.Errorf("00128 rewrote a composite whose children were already in the form")
	}
	if before[other] != after[other] {
		t.Errorf("00128 rewrote an http monitor's config")
	}
	var otherChildren string
	if err := v.pool.QueryRow(ctx, `SELECT config->>'children' FROM monitors WHERE id = $1`, other).Scan(&otherChildren); err != nil {
		t.Fatal(err)
	}
	if otherChildren != A+","+A {
		t.Errorf("an http monitor's config changed: children %q", otherChildren)
	}
}

// iter-0232 round 6 (P1-1): 00128 collapses a composite's children, and a quorum composite's integer
// quorum was judged against the children as written. A quorum above the distinct children that remain
// is a composite that never goes down — down votes cannot reach it — and that no request without a
// config can change: Validate refuses the merged monitor, so PATCH {"enabled": false} answers 400. The
// quorum becomes N, the number of distinct children, when N >= 1; with N = 0 the composite is paused
// (enabled = false) and its config is left as the collapse wrote it — since round 7 whatever the quorum
// and the mode. A quorum that is not an integer, or none, is not brought down. What the migration
// writes beside the config (a revision, its timeline and schedule rows, epochs) is
// TestMigration00128RevisesACompositeWhoseMeaningItChanges's.
func TestMigration00128BringsAQuorumWithinItsDistinctChildren(t *testing.T) {
	// A database at version 127 holding the rows, written as that version stores them (newV127).
	v := newV127(t)
	ctx := v.ctx
	_, projID := v.seedTenant("quorum")
	n := 0
	ins := func(typ, status string, config map[string]string) string {
		t.Helper()
		n++
		name := "q" + strconv.Itoa(n)
		var id string
		if err := v.pool.QueryRow(ctx,
			`INSERT INTO monitors (project_id, name, slug, type, target, interval_seconds, timeout_seconds, status, config)
			 VALUES ($1, $2, $2, $3, 'https://example.com/health', 60, 10, $4, $5) RETURNING id`,
			projID, name, typ, status, config).Scan(&id); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
		return id
	}
	up1, up2 := ins("http", "up", map[string]string{}), ins("http", "up", map[string]string{})
	down1, down2 := ins("http", "down", map[string]string{}), ins("http", "down", map[string]string{})
	quorum := func(children, q string) map[string]string {
		return map[string]string{"children": children, "mode": "quorum", "quorum": q}
	}

	type tc struct {
		name   string
		config map[string]string
		want   map[string]string // the stored config after the migration
		paused bool
		up     *bool // the production evaluation's verdict, when the case asks for one
		id     string
	}
	yes, no := true, false
	cases := []*tc{
		// The owner's case: one child in two cases, a quorum of 3. The collapse leaves two children, so
		// the quorum is 2, and the composite goes down when both are down.
		{name: "a child in two cases, quorum 3, both down",
			config: quorum(down1+","+down2+","+strings.ToUpper(down1), "3"),
			want:   quorum(down1+","+down2, "2"), up: &no},
		// Two votes of 2 are needed: one child down is not the quorum.
		{name: "a child in two cases, quorum 3, one down",
			config: quorum(strings.ToUpper(up1)+","+down1+","+up1, "3"),
			want:   quorum(up1+","+down1, "2"), up: &yes},
		{name: "a quorum with leading zeros above the children",
			config: quorum(down1+","+down2, "003"), want: quorum(down1+","+down2, "2"), up: &no},
		{name: "a quorum above any int",
			config: quorum(up1+","+up2, "100000000000000000000"), want: quorum(up1+","+up2, "2"), up: &yes},
		{name: "a quorum of 1 over two children named three times, kept",
			config: quorum(up1+","+up2+","+up2, "1"), want: quorum(up1+","+up2, "1")},
		// N = 0: no child remains. Nothing can be voted, so the composite is paused, and its config is
		// only what the collapse made of it.
		{name: "no child left after the collapse",
			config: quorum(" , ,", "2"), want: quorum("", "2"), paused: true},
		{name: "no children key at all",
			config: map[string]string{"mode": "quorum", "quorum": "1"},
			want:   map[string]string{"mode": "quorum", "quorum": "1"}, paused: true},
		// The quorum is not read: one that is not an integer, none, or another mode.
		{name: "a quorum that is not an integer",
			config: quorum(up1+","+strings.ToUpper(up1), "2.5"), want: quorum(up1, "2.5")},
		{name: "a quorum with a sign",
			config: quorum(up1+","+strings.ToUpper(up1), "+3"), want: quorum(up1, "+3")},
		{name: "an empty quorum",
			config: quorum(up1+","+strings.ToUpper(up1), ""), want: quorum(up1, "")},
		{name: "no quorum key",
			config: map[string]string{"children": up1 + "," + strings.ToUpper(up1), "mode": "quorum"},
			want:   map[string]string{"children": up1, "mode": "quorum"}},
		// Round 7 (the owner's addition to round 6's default 12): a composite with no child is paused
		// whatever its quorum — and its mode (TestMigration00128RevisesACompositeWhoseMeaningItChanges).
		{name: "no child and a quorum that is not an integer",
			config: quorum("", "x"), want: quorum("", "x"), paused: true},
		{name: "no child and a quorum of 0",
			config: quorum("", "0"), want: quorum("", "0"), paused: true},
		{name: "mode all with a quorum above the children",
			config: map[string]string{"children": up1 + "," + strings.ToUpper(up1), "mode": "all", "quorum": "3"},
			want:   map[string]string{"children": up1, "mode": "all", "quorum": "3"}},
	}
	for _, c := range cases {
		c.id = ins("composite", "pending", c.config)
		// A participant's standing expectation, as the store keeps one for every enabled monitor.
		if _, err := v.pool.Exec(ctx,
			`INSERT INTO monitor_schedule (project_id, monitor_id, next_due_at, interval_in_force, execution_revision)
			 VALUES ($1, $2, now(), 60, 1)`, projID, c.id); err != nil {
			t.Fatalf("%s: schedule: %v", c.name, err)
		}
	}

	xmin := func(id string) string {
		t.Helper()
		var x string
		if err := v.pool.QueryRow(ctx, `SELECT xmin::text FROM monitors WHERE id = $1`, id).Scan(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	st := v.upgrade()
	after := map[string]string{}
	for _, c := range cases {
		after[c.id] = xmin(c.id)
	}
	var schedules int
	if err := v.pool.QueryRow(ctx, `SELECT count(*) FROM monitor_schedule WHERE project_id = $1`, projID).Scan(&schedules); err != nil {
		t.Fatal(err)
	}
	v.rerun00128() // idempotent: rewrites nothing
	for _, c := range cases {
		if xmin(c.id) != after[c.id] {
			t.Errorf("%s: the second run of 00128 rewrote the monitor", c.name)
		}
	}
	var schedulesAgain int
	if err := v.pool.QueryRow(ctx, `SELECT count(*) FROM monitor_schedule WHERE project_id = $1`, projID).Scan(&schedulesAgain); err != nil {
		t.Fatal(err)
	}
	if schedulesAgain != schedules {
		t.Errorf("the second run of 00128 changed the standing expectations: %d, then %d", schedules, schedulesAgain)
	}

	// docs/runbook.md's query finds exactly the composites the migration paused.
	runbook, err := os.ReadFile("../../docs/runbook.md")
	if err != nil {
		t.Fatal(err)
	}
	_, query, ok := strings.Cut(string(runbook), "Such paused composites are found with:\n\n```sql\n")
	if query, _, ok = strings.Cut(query, "```"); !ok {
		t.Fatal("docs/runbook.md has no query for the composites 00128 paused")
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text FROM (`+strings.TrimSuffix(strings.TrimSpace(query), ";")+`) q`)
	if err != nil {
		t.Fatalf("the runbook's query: %v", err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		found[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if found[c.id] != c.paused {
			t.Errorf("%s: the runbook's query finds it = %v, want %v", c.name, found[c.id], c.paused)
		}
	}

	statuses := prober.NewRunner().WithChildStatus(st.MonitorStatuses)
	for _, c := range cases {
		var raw map[string]string
		var enabled bool
		var scheduled int
		if err := v.pool.QueryRow(ctx,
			`SELECT config, enabled, (SELECT count(*) FROM monitor_schedule s WHERE s.monitor_id = m.id)
			   FROM monitors m WHERE id = $1`, c.id).Scan(&raw, &enabled, &scheduled); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !maps.Equal(raw, c.want) {
			t.Errorf("%s: stored config = %v, want %v", c.name, raw, c.want)
		}
		if enabled == c.paused {
			t.Errorf("%s: enabled = %v after 00128, want %v", c.name, enabled, !c.paused)
		}
		// A paused monitor expects no run: the schedule row of a monitor that stopped participating
		// is gone, as UpdateMonitor leaves it when a monitor is disabled.
		if want := map[bool]int{true: 0, false: 1}[c.paused]; scheduled != want {
			t.Errorf("%s: %d schedule rows after 00128, want %d", c.name, scheduled, want)
		}
		if c.up == nil {
			continue
		}
		mon, err := st.GetMonitor(ctx, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err := mon.Validate(); err != nil {
			t.Errorf("%s: the migrated composite is not valid: %v", c.name, err)
		}
		if hb := statuses.Run(ctx, mon); hb.Up != *c.up {
			t.Errorf("%s: evaluated up = %v (%q), want %v", c.name, hb.Up, hb.Msg, *c.up)
		}
	}
}
