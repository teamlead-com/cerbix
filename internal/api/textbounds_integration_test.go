package api_test

// FR-044 / NFR-037 (func-alert-text-bounds.md §4.1, §6 I1–I2, §7): every door of §4.1 that is an
// API handler, over the REAL store, in a database of its own (created from
// CERBIX_TEST_DATABASE_DSN and dropped at cleanup). The bundle doors, the system's incident door and
// the sign-in are tested where they live (internal/store, internal/auth).

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
	"github.com/teamlead-com/cerbix/internal/store"
)

type boundsDB struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	conn   *pgx.Conn
	h      http.Handler
	admin  authz.Principal
	orgID  string
	projID string
	seq    int
	dsn    string // the test's own database
}

func newBoundsDB(t *testing.T) *boundsDB {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the FR-044 door tests")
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
	name := fmt.Sprintf("cerbix_test_api_textbounds_%d_%d", os.Getpid(), time.Now().UnixNano())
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
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	d := &boundsDB{t: t, ctx: ctx, st: st, conn: conn, dsn: dsn}
	d.h = api.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).Router()
	ga, err := st.CreateLocalUser(ctx, "ga@example.com", "Global Admin", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	d.admin = authz.Principal{UserID: ga.ID, IsGlobalAdmin: true}
	// An enabled SMS provider, so a phone channel's create and edit reach the name (a gateway, no
	// account id needed).
	ts := domain.TelephonySettings{Enabled: true, Provider: domain.TelephonyProviderGenericHTTP,
		GenericHTTP: domain.TelephonyGenericHTTP{Method: "POST", URL: "https://sms.example/send",
			ContentType: "application/x-www-form-urlencoded", BodyTemplate: "To={{to}}&Body={{text}}"}}
	ts.Normalize()
	if err := st.SaveTelephonySettings(ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatalf("save telephony settings: %v", err)
	}
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "prod", "Prod")
	if err != nil {
		t.Fatal(err)
	}
	d.orgID, d.projID = org.ID, proj.ID
	return d
}

func js(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (d *boundsDB) uniq(prefix string) string {
	d.seq++
	return fmt.Sprintf("%s-%d", prefix, d.seq)
}

func (d *boundsDB) do(method, path, body string) *httptest.ResponseRecorder {
	return do(d.h, d.admin, method, path, body)
}

// created asserts a 2xx and returns the response object.
func (d *boundsDB) created(label string, rec *httptest.ResponseRecorder) map[string]any {
	d.t.Helper()
	if rec.Code < 200 || rec.Code > 299 {
		d.t.Fatalf("%s = %d %s, want 2xx", label, rec.Code, truncate(rec.Body.String()))
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		d.t.Fatalf("%s: decode %s: %v", label, truncate(rec.Body.String()), err)
	}
	return out
}

func (d *boundsDB) createdID(label string, rec *httptest.ResponseRecorder) string {
	d.t.Helper()
	id, _ := d.created(label, rec)["id"].(string)
	if id == "" {
		d.t.Fatalf("%s: no id in %s", label, truncate(rec.Body.String()))
	}
	return id
}

// refused asserts D2's refusal exactly: 400, `{"error":"<field> must be at most <N> characters"}`.
func refused(t *testing.T, label string, rec *httptest.ResponseRecorder, field string, max int) {
	t.Helper()
	want := fmt.Sprintf("%s must be at most %d characters", field, max)
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusBadRequest || body["error"] != want || len(body) != 1 {
		t.Fatalf("%s = %d %s, want 400 {\"error\":%q}", label, rec.Code, truncate(rec.Body.String()), want)
	}
}

func truncate(s string) string {
	if len(s) > 300 {
		n := 300
		for n > 0 && !utf8.RuneStart(s[n]) { // never split a character
			n--
		}
		return s[:n] + "…"
	}
	return s
}

// TestTruncateCutsAtCharacterBoundary: the failure-message helper above never splits a character —
// a message of multibyte text whose 300th byte falls inside a character is cut before it, and the
// result is valid UTF-8 of at most 300 bytes plus the ellipsis.
func TestTruncateCutsAtCharacterBoundary(t *testing.T) {
	s := strings.Repeat("a", 299) + strings.Repeat("я", 10) // byte 300 is the middle of the first "я"
	got := truncate(s)
	if !utf8.ValidString(got) {
		t.Fatalf("truncate split a character: %q", got[len(got)-8:])
	}
	if body := strings.TrimSuffix(got, "…"); body != strings.Repeat("a", 299) {
		t.Fatalf("truncate kept %d bytes %q, want the 299 bytes before the split character", len(body), body[len(body)-4:])
	}
	if short := "ok я"; truncate(short) != short {
		t.Fatalf("truncate changed a short message: %q", truncate(short))
	}
}

func (d *boundsDB) stored(table, col, id string) string {
	d.t.Helper()
	var v string
	if err := d.conn.QueryRow(d.ctx, `SELECT `+col+` FROM `+table+` WHERE id = $1`, id).Scan(&v); err != nil {
		d.t.Fatalf("read %s.%s: %v", table, col, err)
	}
	return v
}

// setStored writes a value by SQL, past every door: an old row from before the limit.
func (d *boundsDB) setStored(table, col, id, v string) {
	d.t.Helper()
	if _, err := d.conn.Exec(d.ctx, `UPDATE `+table+` SET `+col+` = $2 WHERE id = $1`, id, v); err != nil {
		d.t.Fatalf("set %s.%s: %v", table, col, err)
	}
}

// --- entities with a short name, for the change doors ---

func (d *boundsDB) monitorBody(name string) string {
	return `{"name":` + js(name) + `,"type":"http","target":"https://example.com/health"}`
}

func (d *boundsDB) newMonitor() string {
	return d.createdID("create monitor", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("m")))
}

func (d *boundsDB) textChannelBody(name string) string {
	return `{"type":"webhook","name":` + js(name) + `,"config":{"url":"https://hooks.example.com/x"}}`
}

func (d *boundsDB) newTextChannel() string {
	return d.createdID("create text channel",
		d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.textChannelBody("hook")))
}

func (d *boundsDB) phoneChannelBody(name string) string {
	d.seq++
	return fmt.Sprintf(`{"type":"sms","name":%s,"recipient":"number","number":"+9053211%05d"}`, js(name), d.seq)
}

func (d *boundsDB) newPhoneChannel() string {
	return d.createdID("create phone channel",
		d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.phoneChannelBody("pager")))
}

func (d *boundsDB) statusPageBody(title string) string {
	return `{"slug":` + js(d.uniq("sp")) + `,"title":` + js(title) + `}`
}

func (d *boundsDB) newStatusPage() string {
	return d.createdID("create status page",
		d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages", d.statusPageBody("Status")))
}

func (d *boundsDB) newComponent() string {
	sp := d.newStatusPage()
	return d.createdID("create component", d.do(http.MethodPost, "/api/v1/status-pages/"+sp+"/components", `{"name":"api"}`))
}

func (d *boundsDB) policyBody(name *string, channel string) string {
	b := `{"repeat_last":false,"steps":[{"after_seconds":0,"targets":[{"type":"channel","id":"` + channel + `"}]}]`
	if name != nil {
		b = `{"name":` + js(*name) + "," + b[1:]
	}
	return b + "}"
}

func (d *boundsDB) scheduleBody(name *string, channel string) string {
	b := `{"shift_seconds":86400,"anchor_at":"2026-01-01T00:00:00Z","participants":["` + channel + `"]}`
	if name != nil {
		b = `{"name":` + js(*name) + "," + b[1:]
	}
	return b
}

func ptr(s string) *string { return &s }

// door is one row of §4.1's table reached through the API: write sends a value of the field and
// answers the response; read returns the value as stored by that response (or "" when the door
// answers nothing to compare with).
type door struct {
	name  string
	field string
	max   int
	trims bool // the door removes the white space at the ends before storing (D1 counts after)
	write func(d *boundsDB, v string) *httptest.ResponseRecorder
	read  func(d *boundsDB, rec *httptest.ResponseRecorder) string
}

func respField(key string) func(d *boundsDB, rec *httptest.ResponseRecorder) string {
	return func(d *boundsDB, rec *httptest.ResponseRecorder) string {
		v, _ := d.created("read "+key, rec)[key].(string)
		return v
	}
}

func apiDoors() []door {
	name, title, body := domain.TextFieldName, domain.TextFieldTitle, domain.TextFieldBody
	nm, tm, bm := alerttext.NameMax, alerttext.TitleMax, alerttext.BodyMax
	return []door{
		{"POST monitor", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody(v))
		}, respField("name")},
		{"PATCH monitor", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPatch, "/api/v1/monitors/"+d.newMonitor(), `{"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST service", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/services", `{"slug":`+js(d.uniq("svc"))+`,"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST project", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/projects", `{"slug":`+js(d.uniq("proj"))+`,"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST organization", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/organizations", `{"slug":`+js(d.uniq("org"))+`,"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST text channel", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.textChannelBody(v))
		}, respField("name")},
		{"POST phone channel", name, nm, true, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/notification-channels", d.phoneChannelBody(v))
		}, respField("name")},
		{"PATCH text channel", name, nm, true, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPatch, "/api/v1/notification-channels/"+d.newTextChannel(), `{"name":`+js(v)+`}`)
		}, respField("name")},
		{"PATCH phone channel", name, nm, true, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPatch, "/api/v1/notification-channels/"+d.newPhoneChannel(), `{"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST status page", title, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages", d.statusPageBody(v))
		}, respField("title")},
		{"PATCH status page", title, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPatch, "/api/v1/status-pages/"+d.newStatusPage(), `{"title":`+js(v)+`}`)
		}, respField("title")},
		{"POST component", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/status-pages/"+d.newStatusPage()+"/components", `{"name":`+js(v)+`}`)
		}, respField("name")},
		{"PATCH component", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPatch, "/api/v1/components/"+d.newComponent(), `{"name":`+js(v)+`}`)
		}, respField("name")},
		{"POST escalation policy", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/escalation-policies", d.policyBody(&v, d.newTextChannel()))
		}, respField("name")},
		{"PUT escalation policy", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			ch := d.newTextChannel()
			id := d.createdID("create policy", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/escalation-policies", d.policyBody(ptr("p"), ch)))
			return d.do(http.MethodPut, "/api/v1/escalation-policies/"+id, d.policyBody(&v, ch))
		}, respField("name")},
		{"POST on-call schedule", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/oncall-schedules", d.scheduleBody(&v, d.newTextChannel()))
		}, respField("name")},
		{"PUT on-call schedule", name, nm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			ch := d.newTextChannel()
			id := d.createdID("create schedule", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/oncall-schedules", d.scheduleBody(ptr("s"), ch)))
			return d.do(http.MethodPut, "/api/v1/oncall-schedules/"+id, d.scheduleBody(&v, ch))
		}, respField("name")},
		{"POST incident title", title, tm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/incidents", `{"title":`+js(v)+`,"body":"b"}`)
		}, respField("title")},
		{"POST incident opening body", body, bm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			return d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/incidents", `{"title":"t","body":`+js(v)+`}`)
		}, func(d *boundsDB, rec *httptest.ResponseRecorder) string {
			id, _ := d.created("incident", rec)["id"].(string)
			var b string
			if err := d.conn.QueryRow(d.ctx, `SELECT body FROM incident_updates WHERE incident_id = $1 ORDER BY created_at LIMIT 1`, id).Scan(&b); err != nil {
				d.t.Fatalf("opening body: %v", err)
			}
			return b
		}},
		{"POST incident update body", body, bm, false, func(d *boundsDB, v string) *httptest.ResponseRecorder {
			id := d.createdID("create incident", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/incidents", `{"title":"t","body":"b"}`))
			return d.do(http.MethodPost, "/api/v1/incidents/"+id+"/updates", `{"body":`+js(v)+`}`)
		}, respField("body")},
	}
}

// I1: for every API door of §4.1 — a value of exactly the limit is accepted and stored, one character
// more is refused with D2's sentence and nothing before it, the count is in code points (the limit
// in four-byte characters is accepted), and a door that trims counts after trimming while a door
// that stores as sent counts the spaces.
func TestFR044EveryAPIDoorBoundsItsField(t *testing.T) {
	d := newBoundsDB(t)
	for _, dr := range apiDoors() {
		at := strings.Repeat("a", dr.max)
		rec := dr.write(d, at)
		if got := dr.read(d, rec); got != at {
			t.Errorf("%s: exactly the limit stored as %d characters, want %d", dr.name, utf8.RuneCountInString(got), dr.max)
		}
		refused(t, dr.name+" one over", dr.write(d, at+"a"), dr.field, dr.max)
		four := strings.Repeat("𝄞", dr.max)
		if got := dr.read(d, dr.write(d, four)); got != four {
			t.Errorf("%s: the limit in four-byte characters was not stored whole", dr.name)
		}
		padded := "  " + at + " "
		if dr.trims {
			if got := dr.read(d, dr.write(d, padded)); got != at {
				t.Errorf("%s: a door that trims stored %q…, want the limit trimmed", dr.name, truncate(got))
			}
		} else {
			refused(t, dr.name+" padded past the limit", dr.write(d, padded), dr.field, dr.max)
		}
	}
}

// editable is one entity of I2 behind its change door.
type editable struct {
	name   string
	table  string
	col    string
	field  string
	trims  bool
	create func(d *boundsDB) string
	// write sends a change; a nil name omits it (a PUT of the whole object cannot omit it: nil there
	// is never passed).
	write func(d *boundsDB, id string, name *string) *httptest.ResponseRecorder
	put   bool
}

func editables() []editable {
	return []editable{
		{"monitor", "monitors", "name", domain.TextFieldName, false, (*boundsDB).newMonitor,
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				if n == nil {
					return d.do(http.MethodPatch, "/api/v1/monitors/"+id, `{"interval_seconds":120}`)
				}
				return d.do(http.MethodPatch, "/api/v1/monitors/"+id, `{"name":`+js(*n)+`,"interval_seconds":120}`)
			}, false},
		{"status page", "status_pages", "title", domain.TextFieldTitle, false, (*boundsDB).newStatusPage,
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				if n == nil {
					return d.do(http.MethodPatch, "/api/v1/status-pages/"+id, `{"visibility":"public"}`)
				}
				return d.do(http.MethodPatch, "/api/v1/status-pages/"+id, `{"title":`+js(*n)+`,"visibility":"public"}`)
			}, false},
		{"component", "components", "name", domain.TextFieldName, false, (*boundsDB).newComponent,
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				if n == nil {
					return d.do(http.MethodPatch, "/api/v1/components/"+id, `{"description":"edited"}`)
				}
				return d.do(http.MethodPatch, "/api/v1/components/"+id, `{"name":`+js(*n)+`,"description":"edited"}`)
			}, false},
		{"text channel", "notification_channels", "name", domain.TextFieldName, true, (*boundsDB).newTextChannel,
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				if n == nil {
					return d.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"config":{"url":"https://hooks.example.com/y"}}`)
				}
				return d.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"name":`+js(*n)+`,"config":{"url":"https://hooks.example.com/y"}}`)
			}, false},
		{"phone channel", "notification_channels", "name", domain.TextFieldName, true, (*boundsDB).newPhoneChannel,
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				if n == nil {
					return d.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"enabled":false}`)
				}
				// The name alone: when D3's rule 2 keeps the stored name the handler sends the store a patch
				// that names nothing, which must still answer 200.
				return d.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"name":`+js(*n)+`}`)
			}, false},
		{"escalation policy", "escalation_policies", "name", domain.TextFieldName, false,
			func(d *boundsDB) string {
				return d.createdID("create policy", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/escalation-policies",
					d.policyBody(ptr("p"), d.newTextChannel())))
			},
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				return d.do(http.MethodPut, "/api/v1/escalation-policies/"+id, d.policyBody(n, d.policyChannel(id)))
			}, true},
		{"on-call schedule", "oncall_schedules", "name", domain.TextFieldName, false,
			func(d *boundsDB) string {
				return d.createdID("create schedule", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/oncall-schedules",
					d.scheduleBody(ptr("s"), d.newTextChannel())))
			},
			func(d *boundsDB, id string, n *string) *httptest.ResponseRecorder {
				return d.do(http.MethodPut, "/api/v1/oncall-schedules/"+id, d.scheduleBody(n, d.scheduleChannel(id)))
			}, true},
	}
}

func (d *boundsDB) policyChannel(id string) string {
	d.t.Helper()
	var ch string
	if err := d.conn.QueryRow(d.ctx, `SELECT steps->0->'targets'->0->>'id' FROM escalation_policies WHERE id = $1`, id).Scan(&ch); err != nil {
		d.t.Fatalf("policy channel: %v", err)
	}
	return ch
}

func (d *boundsDB) scheduleChannel(id string) string {
	d.t.Helper()
	var ch string
	if err := d.conn.QueryRow(d.ctx, `SELECT participants->>0 FROM oncall_schedules WHERE id = $1`, id).Scan(&ch); err != nil {
		d.t.Fatalf("schedule channel: %v", err)
	}
	return ch
}

func ok2xx(t *testing.T, label string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code < 200 || rec.Code > 299 {
		t.Fatalf("%s = %d %s, want 2xx", label, rec.Code, truncate(rec.Body.String()))
	}
}

// I2 (D3): an old row whose name is over the limit even when trimmed survives every edit of the
// entity that leaves the name alone — omitted (where the door can omit it), sent as stored, sent with
// other white space at its ends — with the stored bytes unchanged, on the doors that trim too; a
// change to another long value is 400 (the phone channel's included, not 500). A short stored name
// sent back padded past the limit is refused where the door stores as sent and stored trimmed where
// it trims. A name over the limit only by its outer spaces, sent trimmed, is stored (rule 1).
func TestFR044OldLongNamesSurviveEdits(t *testing.T) {
	d := newBoundsDB(t)
	max := alerttext.NameMax
	long := "  " + strings.Repeat("Ł", max+30) + " "
	other := strings.Repeat("Ж", max+30)
	for _, e := range editables() {
		id := e.create(d)
		d.setStored(e.table, e.col, id, long)

		if !e.put {
			ok2xx(t, e.name+": name omitted", e.write(d, id, nil))
			if got := d.stored(e.table, e.col, id); got != long {
				t.Errorf("%s: name omitted changed the stored name to %q", e.name, truncate(got))
			}
		}
		ok2xx(t, e.name+": name as stored", e.write(d, id, ptr(long)))
		if got := d.stored(e.table, e.col, id); got != long {
			t.Errorf("%s: name sent as stored changed the stored bytes to %q", e.name, truncate(got))
		}
		ok2xx(t, e.name+": other white space at the ends", e.write(d, id, ptr("\t"+strings.TrimSpace(long)+"   ")))
		if got := d.stored(e.table, e.col, id); got != long {
			t.Errorf("%s: other white space changed the stored bytes to %q", e.name, truncate(got))
		}
		refused(t, e.name+": changed to another long value", e.write(d, id, ptr(other)), e.field, max)
		if got := d.stored(e.table, e.col, id); got != long {
			t.Errorf("%s: a refused change wrote %q", e.name, truncate(got))
		}

		short := "short name"
		d.setStored(e.table, e.col, id, short)
		padded := short + strings.Repeat(" ", max)
		if e.trims {
			ok2xx(t, e.name+": short name padded (door trims)", e.write(d, id, ptr(padded)))
			if got := d.stored(e.table, e.col, id); got != short {
				t.Errorf("%s: padded short name stored as %q, want it trimmed", e.name, got)
			}
		} else {
			refused(t, e.name+": short name padded past the limit", e.write(d, id, ptr(padded)), e.field, max)
			if got := d.stored(e.table, e.col, id); got != short {
				t.Errorf("%s: a refused padded write stored %q", e.name, got)
			}
		}

		spacey := strings.Repeat(" ", 10) + strings.Repeat("e", max-5) // over only by its outer spaces
		d.setStored(e.table, e.col, id, spacey)
		ok2xx(t, e.name+": over only by its spaces, sent trimmed", e.write(d, id, ptr(strings.TrimSpace(spacey))))
		if got := d.stored(e.table, e.col, id); got != strings.TrimSpace(spacey) {
			t.Errorf("%s: a value within the limit was not stored (got %q)", e.name, truncate(got))
		}
	}
}

// D2, §7: the Alertmanager receiver cuts — a 50,000-character description, and a 50,000-character
// alertname without a description: the incident opens, its title at most 200 and its opening body
// 10,000. (Each alert carries a fingerprint: an external key of 50,000 bytes is §9's, not this.)
func TestFR044AlertmanagerCutsTitleAndBody(t *testing.T) {
	d := newBoundsDB(t)
	huge := strings.Repeat("d", 50000)
	payload := `{"alerts":[
		{"status":"firing","fingerprint":"fp-desc","labels":{"alertname":"HighLatency"},"annotations":{"summary":` + js(" "+strings.Repeat("s", 300)) + `,"description":` + js(huge) + `}},
		{"status":"firing","fingerprint":"fp-name","labels":{"alertname":` + js(strings.Repeat("n", 50000)) + `}}]}`
	rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/alerts/alertmanager", payload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"opened":2`) {
		t.Fatalf("alertmanager = %d %s, want both incidents opened", rec.Code, truncate(rec.Body.String()))
	}
	for _, fp := range []string{"fp-desc", "fp-name"} {
		var title, body string
		if err := d.conn.QueryRow(d.ctx, `
			SELECT i.title, u.body FROM incidents i JOIN incident_updates u ON u.incident_id = i.id
			 WHERE i.external_key = $1 ORDER BY u.created_at LIMIT 1`, fp).Scan(&title, &body); err != nil {
			t.Fatalf("%s: %v", fp, err)
		}
		if n := utf8.RuneCountInString(title); n != alerttext.TitleMax || !strings.HasSuffix(title, "…") {
			t.Errorf("%s: title is %d characters, want %d ending in …", fp, n, alerttext.TitleMax)
		}
		if strings.HasPrefix(title, " ") {
			t.Errorf("%s: the cut title keeps a space at its start", fp)
		}
		if n := utf8.RuneCountInString(body); n != alerttext.BodyMax || !strings.HasSuffix(body, "…") {
			t.Errorf("%s: opening body is %d characters, want %d ending in …", fp, n, alerttext.BodyMax)
		}
	}
	// A short alert is stored as it is.
	rec = d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/alerts/alertmanager",
		`{"alerts":[{"status":"firing","fingerprint":"fp-short","labels":{"alertname":"Disk"},"annotations":{"description":"disk 91%"}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("short alert = %d", rec.Code)
	}
	var title, body string
	if err := d.conn.QueryRow(d.ctx, `
		SELECT i.title, u.body FROM incidents i JOIN incident_updates u ON u.incident_id = i.id
		 WHERE i.external_key = 'fp-short' ORDER BY u.created_at LIMIT 1`).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != "Disk" || body != "disk 91%" {
		t.Fatalf("short alert stored as %q / %q", title, body)
	}
}

// D2, §7: converting a composite whose old name is long and starts with spaces — the service's name is
// the monitor's cut to 120, and the description names the monitor by that same cut name.
func TestFR044CompositeConversionCutsTheName(t *testing.T) {
	d := newBoundsDB(t)
	a := d.createdID("child a", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("edge-a")))
	b := d.createdID("child b", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("edge-b")))
	comp := d.createdID("composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"Edge","type":"composite","config":{"children":"`+a+","+b+`","mode":"all"}}`))
	long := "   " + strings.Repeat("E", 300)
	d.setStored("monitors", "name", comp, long)
	d.setStored("monitors", "slug", comp, "edge")
	got := d.created("convert", d.do(http.MethodPost, "/api/v1/monitors/"+comp+"/convert-to-service", `{"sli":["`+a+`","`+b+`"]}`))
	svc, _ := got["service"].(map[string]any)
	want := alerttext.Cut(long, alerttext.NameMax)
	if svc["name"] != want || utf8.RuneCountInString(want) != alerttext.NameMax || strings.HasPrefix(want, " ") {
		t.Fatalf("service name = %q, want the monitor's name cut to %d (%q)", svc["name"], alerttext.NameMax, want)
	}
	if svc["description"] != "Converted from the composite monitor "+want+"." {
		t.Fatalf("description = %q, want it to name the monitor by the cut name", svc["description"])
	}
}
