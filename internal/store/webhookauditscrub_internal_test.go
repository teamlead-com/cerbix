package store

// iter-0232 item 26 (D-0297): migration 00126 rewrites the webhook.toggle audit rows written before
// iter-0230, whose target was the webhook's whole URL (`<url> → enabled=<bool>`), into the form the
// product writes since — domain.Webhook.ToggleAuditTarget, read here rather than copied, so the two
// cannot drift. Run on the real migration from 00125, in whichever storage mode the test database is.

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
)

func TestWebhookToggleAuditRowsLoseTheirURL(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "whscrub", 125)
	defer cleanup()

	one := func(q string, args ...any) string {
		t.Helper()
		var v string
		if err := db.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return v
	}
	org := one(`INSERT INTO organizations (slug, name) VALUES ('whscrub', 'Scrub') RETURNING id::text`)
	other := one(`INSERT INTO organizations (slug, name) VALUES ('whscrub-other', 'Other') RETURNING id::text`)
	proj := one(`INSERT INTO projects (org_id, slug, name) VALUES ($1, 'api', 'API') RETURNING id::text`, org)

	toggledAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	before, after := toggledAt.Add(-time.Hour), toggledAt.Add(time.Hour)
	hook := func(orgID, project, u string, created time.Time) string {
		t.Helper()
		var p any
		if project != "" {
			p = project
		}
		return one(`INSERT INTO webhooks (org_id, project_id, url, created_at) VALUES ($1, $2, $3, $4) RETURNING id::text`,
			orgID, p, u, created)
	}
	row := func(action, target string) string {
		t.Helper()
		return one(`INSERT INTO audit_logs (org_id, action, target, created_at) VALUES ($1, $2, $3, $4) RETURNING id::text`,
			org, action, target, toggledAt)
	}
	old := func(u string, enabled bool) string {
		return u + " → enabled=" + map[bool]string{true: "true", false: "false"}[enabled]
	}
	const marker = "url removed"

	type tc struct {
		name    string
		url     string
		enabled bool
		// project puts the webhook on the project; noHook stores no webhook (deleted since).
		project, noHook bool
		// product: the expected target is the product's own ToggleAuditTarget of the webhook,
		// byte for byte. Otherwise want is it.
		product bool
		want    func(id string) string
		row     string
		hookID  string
	}
	cases := []*tc{
		// The URL parses: the product's form, byte for byte, host as url.Parse gives it.
		{name: "org-wide", url: "https://hooks.example.com/services/T0/B0/SECRETA?token=SECRETB", enabled: false, product: true},
		{name: "project, userinfo, port, fragment", url: "http://user:SECRETC@10.0.0.5:8080/hook#SECRETD", enabled: true, project: true, product: true},
		{name: "IPv6 literal", url: "https://[2001:db8::1]:8443/SECRETE", enabled: true, product: true},
		{name: "IPv4-mapped IPv6 literal", url: "https://[::ffff:192.0.2.1]/SECRETF", enabled: true, product: true},
		{name: "non-ASCII host", url: "https://bücher.example/SECRETG", enabled: false, product: true},
		{name: "case kept, empty port", url: "https://Hooks.Example.COM:/SECRETH", enabled: true, product: true},
		{name: "query without a path", url: "https://q.example.com?SECRETI", enabled: true, product: true},
		{name: "valid escapes", url: "https://u%41:p%42@e.example.com/p%20SECRETJ#f%2F", enabled: false, product: true},
		{name: "the suffix inside the URL", url: "https://s.example.com/a → enabled=true/SECRETK", enabled: false, product: true},
		{name: "last @ splits userinfo", url: "https://a@SECRETL@l.example.com/x", enabled: true, product: true},
		// The URL does not parse: the fixed marker in the host's place, nothing of the URL.
		{name: "leading space", url: " https://lead.example.com/SECRETM", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "space in host", url: "https://bad host.example.com/SECRETN", enabled: false,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=false" }},
		{name: "bad escape in path", url: "https://h.example.com/%zzSECRETO", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "control byte", url: "https://c.example.com/\x01SECRETP", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "ASCII escape in host", url: "https://%41.example.com/SECRETQ", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "two colons in host", url: "https://h.example.com:80:90/SECRETR", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "IPv4 in brackets", url: "https://[192.0.2.1]/SECRETS", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "bad userinfo", url: "https://us er@u.example.com/SECRETT", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		// Outside the subset the migration reproduces, although url.Parse accepts it: the marker,
		// never a host the product would not have written.
		{name: "non-ASCII escape in host", url: "https://b%C3%BCcher.example/SECRETU", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		{name: "empty host", url: "https:///SECRETV", enabled: true,
			want: func(id string) string { return "webhook " + id + " · " + marker + " → enabled=true" }},
		// The webhook cannot be named: deleted since — no id and no project, the host stays.
		{name: "deleted webhook", url: "https://gone.example.com/SECRETW", enabled: false, noHook: true,
			want: func(string) string { return "webhook · gone.example.com → enabled=false" }},
	}
	for _, c := range cases {
		if !c.noHook {
			p := ""
			if c.project {
				p = proj
			}
			c.hookID = hook(org, p, c.url, before)
		}
		c.row = row("webhook.toggle", old(c.url, c.enabled))
	}
	// Two webhooks of the organization with the same URL: which was toggled is not known.
	dupURL := "https://dup.example.com/SECRETX"
	hook(org, "", dupURL, before)
	hook(org, proj, dupURL, before)
	dupRow := row("webhook.toggle", old(dupURL, true))
	// One with the URL, created AFTER the toggle: not the toggled webhook.
	laterURL := "https://later.example.com/SECRETY"
	hook(org, "", laterURL, after)
	laterRow := row("webhook.toggle", old(laterURL, true))
	// One with the URL in ANOTHER organization only.
	elsewhereURL := "https://elsewhere.example.com/SECRETZ"
	hook(other, "", elsewhereURL, before)
	elsewhereRow := row("webhook.toggle", old(elsewhereURL, false))
	// A row without the toggle's suffix: the URL is scrubbed all the same.
	bareURL := "https://bare.example.com/SECRET1"
	bareHook := hook(org, "", bareURL, before)
	bareRow := row("webhook.toggle", bareURL)

	// Rows the migration must not touch: one the current product wrote, one of each shape it can
	// write, and a URL under another action.
	current := domain.Webhook{ID: hook(org, proj, "https://now.example.com/SECRET2", before), ProjectID: proj,
		URL: "https://now.example.com/SECRET2"}
	keep := map[string]string{}
	// An IPv6 zone may hold a space (%20), a `]` or a non-ASCII byte, which url.Parse keeps in u.Host
	// unescaped: the product's row then has a space, or even " · ", in its host (round 3, P3-2).
	zoned := []domain.Webhook{
		{ID: current.ID, URL: "https://[fe80::1%25en%200]:8443/SECRET4", ProjectID: proj},
		{ID: current.ID, URL: "https://[fe80::1%25en%200]/SECRET5"},
		{ID: current.ID, URL: "https://[fe80::1%25eth%20·%20project%20x%5D]/SECRET6", ProjectID: proj},
	}
	for _, h := range zoned {
		u, err := url.Parse(h.URL)
		if err != nil || !strings.Contains(u.Host, " ") {
			t.Fatalf("%s: url.Parse gives the host %q (%v); want one with a space", h.URL, u.Host, err)
		}
	}
	for _, target := range []string{
		current.ToggleAuditTarget(true),
		domain.Webhook{ID: current.ID, URL: " not a url"}.ToggleAuditTarget(false),
		domain.Webhook{ID: current.ID, URL: " not a url", ProjectID: proj}.ToggleAuditTarget(true),
		zoned[0].ToggleAuditTarget(true),
		zoned[1].ToggleAuditTarget(false),
		zoned[2].ToggleAuditTarget(true),
	} {
		keep[row("webhook.toggle", target)] = target
	}
	keep[row("webhook.create", "https://create.example.com/SECRET3")] = "https://create.example.com/SECRET3"

	xmins := func() map[string]string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT id::text, xmin::text FROM audit_logs`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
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
	at125 := xmins()

	if err := goose.UpToContext(ctx, db, "migrations", 126); err != nil {
		t.Fatalf("up to 126: %v", err)
	}
	if v := one(`SELECT max(version_id)::text FROM goose_db_version WHERE is_applied`); v != "126" {
		t.Fatalf("the probe is at version %s after migrating to 126", v)
	}
	target := func(id string) string { return one(`SELECT target FROM audit_logs WHERE id = $1`, id) }
	check := func(label string) {
		t.Helper()
		for _, c := range cases {
			want := ""
			if c.product {
				h := domain.Webhook{ID: c.hookID, URL: c.url}
				if c.project {
					h.ProjectID = proj
				}
				want = h.ToggleAuditTarget(c.enabled)
				if u, err := url.Parse(c.url); err != nil || u.Host == "" {
					t.Fatalf("%s: url.Parse gives no host (%v); the case is not one whose URL parses", c.name, err)
				}
			} else {
				want = c.want(c.hookID)
			}
			if got := target(c.row); got != want {
				t.Errorf("%s %s: target %q, want %q", label, c.name, got, want)
			}
		}
		for id, want := range map[string]string{
			dupRow:       "webhook · dup.example.com → enabled=true",
			laterRow:     "webhook · later.example.com → enabled=true",
			elsewhereRow: "webhook · elsewhere.example.com → enabled=false",
			bareRow:      "webhook " + bareHook + " · bare.example.com",
		} {
			if got := target(id); got != want {
				t.Errorf("%s: target %q, want %q", label, got, want)
			}
		}
		for id, want := range keep {
			if got := target(id); got != want {
				t.Errorf("%s: a row the migration must leave reads %q, want %q", label, got, want)
			}
		}
		if n := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'webhook.toggle' AND target LIKE '%SECRET%'`); n != "0" {
			t.Errorf("%s: %s webhook.toggle rows still carry a URL's path, query or userinfo", label, n)
		}
	}
	check("after 00126")
	after126 := xmins()
	for id := range keep {
		if after126[id] != at125[id] {
			t.Errorf("00126 touched row %s, which was already in the product's form or another action's", id)
		}
	}

	// Idempotent: the Down restores nothing, and the Up run again changes no row — none is even
	// rewritten with its own value.
	if err := goose.DownToContext(ctx, db, "migrations", 125); err != nil {
		t.Fatalf("down to 125: %v", err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 126); err != nil {
		t.Fatalf("up to 126 again: %v", err)
	}
	check("after a second 00126")
	for id, x := range xmins() {
		if after126[id] != x {
			t.Errorf("the second run of 00126 touched row %s", id)
		}
	}
}
