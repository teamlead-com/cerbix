package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/settings"
)

// iter-0232 round 7, step 13 (round 6's open defect 4): an audited act and its audit row are both
// written or neither is.
//
// Before, the handler wrote the row after the act committed (h.audit → RecordAudit), on a transaction
// of its own: a person deleted between their request's authentication and that write left the act
// standing with no row — the row's foreign key on its actor refused it, and the refusal was a WARN
// audit_record_failed. Now every act's store method writes the row in the act's own transaction: a
// person deleted meanwhile is refused at that row (store.ActingUserGone), the whole act rolls back,
// and the answer is round 6's 401 for a person deleted meanwhile (default 15).
//
// Each case runs the request twice: by a live global admin (the act and exactly one row naming them),
// and by a global admin whose user row is deleted right before the request (401, the act absent, no
// row). The three phone routes are not here: their door reads the person first and answers a deleted
// one 403 before any act (internal/store, TestEveryAuditedActWritesItsRowInItsTransaction covers them).

type auditInTxCase struct {
	action string
	// prepare seeds what the act needs (as the live admin) and answers the request and whether the act
	// stands.
	prepare func(t *testing.T, e *auditInTxEnv) (method, path, body string, stands func() bool)
}

type auditInTxEnv struct {
	*boundsDB
	h http.Handler
}

func (e *auditInTxEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.conn.QueryRow(e.ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (e *auditInTxEnv) exists(t *testing.T, query string, args ...any) func() bool {
	return func() bool { return e.count(t, query, args...) > 0 }
}

// person creates a real global admin, the principal of one request.
func (e *auditInTxEnv) person(t *testing.T, email string) authz.Principal {
	t.Helper()
	u, err := e.st.CreateLocalUser(e.ctx, email, "Person", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	return authz.Principal{UserID: u.ID, IsGlobalAdmin: true}
}

func (e *auditInTxEnv) user(t *testing.T, email string) string {
	t.Helper()
	u, err := e.st.CreateLocalUser(e.ctx, email, "Member", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// id answers the id of a 2xx response of the live admin's seeding request.
func (e *auditInTxEnv) id(t *testing.T, label string, method, path, body string) string {
	t.Helper()
	rec := do(e.h, e.admin, method, path, body)
	if rec.Code < 200 || rec.Code > 299 {
		t.Fatalf("%s = %d %s", label, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if id, _ := out["id"].(string); id != "" {
		return id
	}
	if tok, ok := out["api_token"].(map[string]any); ok {
		return tok["id"].(string)
	}
	t.Fatalf("%s: no id in %s", label, rec.Body.String())
	return ""
}

func auditInTxCases() []auditInTxCase {
	page := func(t *testing.T, e *auditInTxEnv, slug string) string {
		return e.id(t, "page", http.MethodPost, "/api/v1/organizations/"+e.orgID+"/status-pages",
			`{"slug":`+js(slug)+`,"title":"Status","visibility":"public"}`)
	}
	component := func(t *testing.T, e *auditInTxEnv, slug string) (string, string) {
		p := page(t, e, slug)
		return p, e.id(t, "component", http.MethodPost, "/api/v1/status-pages/"+p+"/components", `{"name":"API"}`)
	}
	webhook := func(t *testing.T, e *auditInTxEnv) string {
		return e.id(t, "webhook", http.MethodPost, "/api/v1/organizations/"+e.orgID+"/webhooks", `{"url":"https://hooks.example.com/in"}`)
	}
	member := func(t *testing.T, e *auditInTxEnv, email, projectID, role string) string {
		body := `{"user_id":` + js(e.user(t, email)) + `,"role":` + js(role)
		if projectID != "" {
			return e.id(t, "project member", http.MethodPost, "/api/v1/projects/"+projectID+"/members", body+`}`)
		}
		return e.id(t, "member", http.MethodPost, "/api/v1/organizations/"+e.orgID+"/members", body+`}`)
	}
	project := func(t *testing.T, e *auditInTxEnv, slug string) string {
		p, err := e.st.CreateProject(e.ctx, e.orgID, slug, "Project "+slug)
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	deadEvent := func(t *testing.T, e *auditInTxEnv) string {
		var id string
		if err := e.conn.QueryRow(e.ctx, `INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
			VALUES ('monitor_transition', '{}', 'dead', 10, 'boom') RETURNING id`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	return []auditInTxCase{
		{"agenttoken.create", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			name := e.uniq("edge")
			return http.MethodPost, "/api/v1/agent-tokens", `{"name":` + js(name) + `,"region":"eu-1"}`,
				e.exists(t, `SELECT count(*) FROM agent_tokens WHERE name = $1`, name)
		}},
		{"agenttoken.revoke", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := e.id(t, "agent token", http.MethodPost, "/api/v1/agent-tokens", `{"name":`+js(e.uniq("edge"))+`,"region":"eu-1"}`)
			return http.MethodDelete, "/api/v1/agent-tokens/" + id, "",
				e.exists(t, `SELECT count(*) FROM agent_tokens WHERE id = $1 AND revoked_at IS NOT NULL`, id)
		}},
		{"member.add", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			u := e.user(t, e.uniq("joining")+"@example.com")
			return http.MethodPost, "/api/v1/organizations/" + e.orgID + "/members", `{"user_id":` + js(u) + `,"role":"viewer"}`,
				e.exists(t, `SELECT count(*) FROM memberships WHERE user_id = $1`, u)
		}},
		{"member.role_change", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			m := member(t, e, e.uniq("promoted")+"@example.com", "", "viewer")
			return http.MethodPatch, "/api/v1/organizations/" + e.orgID + "/members/" + m, `{"role":"editor"}`,
				e.exists(t, `SELECT count(*) FROM memberships WHERE id = $1 AND role = 'editor'`, m)
		}},
		{"member.remove", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			m := member(t, e, e.uniq("leaving")+"@example.com", "", "viewer")
			return http.MethodDelete, "/api/v1/organizations/" + e.orgID + "/members/" + m, "",
				func() bool { return e.count(t, `SELECT count(*) FROM memberships WHERE id = $1`, m) == 0 }
		}},
		{"member.add", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			u := e.user(t, e.uniq("project-joining")+"@example.com")
			return http.MethodPost, "/api/v1/projects/" + e.projID + "/members", `{"user_id":` + js(u) + `,"role":"viewer"}`,
				e.exists(t, `SELECT count(*) FROM memberships WHERE user_id = $1 AND project_id = $2`, u, e.projID)
		}},
		{"member.role_change", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			m := member(t, e, e.uniq("project-promoted")+"@example.com", e.projID, "viewer")
			return http.MethodPatch, "/api/v1/projects/" + e.projID + "/members/" + m, `{"role":"editor"}`,
				e.exists(t, `SELECT count(*) FROM memberships WHERE id = $1 AND role = 'editor'`, m)
		}},
		{"member.remove", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			m := member(t, e, e.uniq("project-leaving")+"@example.com", e.projID, "viewer")
			return http.MethodDelete, "/api/v1/projects/" + e.projID + "/members/" + m, "",
				func() bool { return e.count(t, `SELECT count(*) FROM memberships WHERE id = $1`, m) == 0 }
		}},
		{"statuspage.component.update", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			_, c := component(t, e, e.uniq("cu"))
			return http.MethodPatch, "/api/v1/components/" + c, `{"name":"Renamed"}`,
				e.exists(t, `SELECT count(*) FROM components WHERE id = $1 AND name = 'Renamed'`, c)
		}},
		{"outbox.replay", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := deadEvent(t, e)
			return http.MethodPost, "/api/v1/admin/outbox/dead/" + id + "/replay", "",
				e.exists(t, `SELECT count(*) FROM outbox_events WHERE id = $1 AND status <> 'dead'`, id)
		}},
		{"outbox.replay_all", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := deadEvent(t, e)
			return http.MethodPost, "/api/v1/admin/outbox/dead/replay-all", "",
				e.exists(t, `SELECT count(*) FROM outbox_events WHERE id = $1 AND status <> 'dead'`, id)
		}},
		{"statuspage.create", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			slug := e.uniq("new-page")
			return http.MethodPost, "/api/v1/organizations/" + e.orgID + "/status-pages", `{"slug":` + js(slug) + `,"title":"Status","visibility":"public"}`,
				e.exists(t, `SELECT count(*) FROM status_pages WHERE slug = $1`, slug)
		}},
		{"statuspage.update", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := page(t, e, e.uniq("pu"))
			return http.MethodPatch, "/api/v1/status-pages/" + p, `{"title":"Renamed"}`,
				e.exists(t, `SELECT count(*) FROM status_pages WHERE id = $1 AND title = 'Renamed'`, p)
		}},
		{"statuspage.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := page(t, e, e.uniq("pd"))
			return http.MethodDelete, "/api/v1/status-pages/" + p, "",
				func() bool { return e.count(t, `SELECT count(*) FROM status_pages WHERE id = $1`, p) == 0 }
		}},
		{"statuspage.component.create", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := page(t, e, e.uniq("cc"))
			return http.MethodPost, "/api/v1/status-pages/" + p + "/components", `{"name":"Created"}`,
				e.exists(t, `SELECT count(*) FROM components WHERE status_page_id = $1 AND name = 'Created'`, p)
		}},
		{"statuspage.component.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			_, c := component(t, e, e.uniq("cd"))
			return http.MethodDelete, "/api/v1/components/" + c, "",
				func() bool { return e.count(t, `SELECT count(*) FROM components WHERE id = $1`, c) == 0 }
		}},
		{"subscriber.remove", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := page(t, e, e.uniq("sr"))
			var sub string
			if err := e.conn.QueryRow(e.ctx, `INSERT INTO subscribers (status_page_id, email, confirm_token)
				VALUES ($1, 'reader@example.com', $2) RETURNING id`, p, e.uniq("confirm")).Scan(&sub); err != nil {
				t.Fatal(err)
			}
			return http.MethodDelete, "/api/v1/status-pages/" + p + "/subscribers/" + sub, "",
				func() bool { return e.count(t, `SELECT count(*) FROM subscribers WHERE id = $1`, sub) == 0 }
		}},
		{"org.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			org, err := e.st.CreateOrganization(e.ctx, e.uniq("doomed-org"), "Doomed")
			if err != nil {
				t.Fatal(err)
			}
			return http.MethodDelete, "/api/v1/organizations/" + org.ID, "",
				func() bool { return e.count(t, `SELECT count(*) FROM organizations WHERE id = $1`, org.ID) == 0 }
		}},
		{"project.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := project(t, e, e.uniq("doomed-project"))
			return http.MethodDelete, "/api/v1/projects/" + p, "",
				func() bool { return e.count(t, `SELECT count(*) FROM projects WHERE id = $1`, p) == 0 }
		}},
		{"user.global_admin", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			u := e.user(t, e.uniq("raised")+"@example.com")
			return http.MethodPatch, "/api/v1/admin/users/" + u, `{"is_global_admin":true}`,
				e.exists(t, `SELECT count(*) FROM users WHERE id = $1 AND is_global_admin`, u)
		}},
		{"user.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			u := e.user(t, e.uniq("removed")+"@example.com")
			return http.MethodDelete, "/api/v1/admin/users/" + u, "",
				func() bool { return e.count(t, `SELECT count(*) FROM users WHERE id = $1`, u) == 0 }
		}},
		{"token.create", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			name := e.uniq("ci")
			return http.MethodPost, "/api/v1/organizations/" + e.orgID + "/tokens", `{"name":` + js(name) + `,"role":"viewer"}`,
				e.exists(t, `SELECT count(*) FROM api_tokens WHERE name = $1`, name)
		}},
		{"token.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := e.id(t, "api token", http.MethodPost, "/api/v1/organizations/"+e.orgID+"/tokens", `{"name":`+js(e.uniq("ci"))+`,"role":"viewer"}`)
			return http.MethodDelete, "/api/v1/tokens/" + id, "",
				func() bool { return e.count(t, `SELECT count(*) FROM api_tokens WHERE id = $1`, id) == 0 }
		}},
		{"project.sla_target", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := project(t, e, e.uniq("sla-set"))
			return http.MethodPut, "/api/v1/projects/" + p + "/sla-target", `{"window":"30d","objective":99.5}`,
				e.exists(t, `SELECT count(*) FROM sla_targets WHERE project_id = $1`, p)
		}},
		{"project.sla_target_clear", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			p := project(t, e, e.uniq("sla-clear"))
			if rec := do(e.h, e.admin, http.MethodPut, "/api/v1/projects/"+p+"/sla-target", `{"window":"30d","objective":99.5}`); rec.Code != http.StatusOK {
				t.Fatalf("seed objective = %d %s", rec.Code, rec.Body.String())
			}
			return http.MethodDelete, "/api/v1/projects/" + p + "/sla-target?window=30d", "",
				func() bool { return e.count(t, `SELECT count(*) FROM sla_targets WHERE project_id = $1`, p) == 0 }
		}},
		{"webhook.create", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			url := "https://" + e.uniq("hooks") + ".example.com/in"
			return http.MethodPost, "/api/v1/organizations/" + e.orgID + "/webhooks", `{"url":` + js(url) + `}`,
				e.exists(t, `SELECT count(*) FROM webhooks WHERE url = $1`, url)
		}},
		{"webhook.toggle", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := webhook(t, e)
			return http.MethodPatch, "/api/v1/webhooks/" + id, `{"enabled":false}`,
				e.exists(t, `SELECT count(*) FROM webhooks WHERE id = $1 AND NOT enabled`, id)
		}},
		{"webhook.delete", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			id := webhook(t, e)
			return http.MethodDelete, "/api/v1/webhooks/" + id, "",
				func() bool { return e.count(t, `SELECT count(*) FROM webhooks WHERE id = $1`, id) == 0 }
		}},
		{"settings.telephony.update", func(t *testing.T, e *auditInTxEnv) (string, string, string, func() bool) {
			host := e.uniq("cerbix") + ".example.com"
			return http.MethodPut, "/api/v1/settings/telephony",
				`{"enabled":true,"provider":"generic_http","generic_http":{"method":"POST","url":"https://sms.example/send","content_type":"application/x-www-form-urlencoded","body_template":"To={{to}}&Body={{text}}"},"public_base_url":"https://` + host + `","confirm_unroutable":true}`,
				e.exists(t, `SELECT count(*) FROM instance_settings WHERE telephony::text LIKE '%' || $1 || '%'`, host)
		}},
	}
}

func TestAnAuditedActAndItsRowAreBothWrittenOrNeither(t *testing.T) {
	d := newBoundsDB(t)
	set := settings.New(d.st, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := set.Load(d.ctx); err != nil {
		t.Fatal(err)
	}
	e := &auditInTxEnv{boundsDB: d, h: api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithSettings(set).Router()}
	rows := func(t *testing.T, action, actor string) int {
		return e.count(t, `SELECT count(*) FROM audit_logs WHERE action = $1 AND actor_user_id = $2`, action, actor)
	}
	for i, c := range auditInTxCases() {
		t.Run(c.action, func(t *testing.T) {
			// A live person: the act, and exactly one row naming them.
			live := e.person(t, e.uniq("live")+"@example.com")
			method, path, body, stands := c.prepare(t, e)
			rec := do(e.h, live, method, path, body)
			if rec.Code < 200 || rec.Code > 299 || !stands() || rows(t, c.action, live.UserID) != 1 {
				t.Fatalf("case %d %s by a live person = %d %s; act stands %v; %d %s rows naming them, want 2xx, the act and one row",
					i, c.action, rec.Code, strings.TrimSpace(rec.Body.String()), stands(), rows(t, c.action, live.UserID), c.action)
			}
			// A person deleted after their request was authenticated: neither, and 401.
			gone := e.person(t, e.uniq("gone")+"@example.com")
			method, path, body, stands = c.prepare(t, e)
			before := e.count(t, `SELECT count(*) FROM audit_logs WHERE action = $1`, c.action)
			if _, err := e.conn.Exec(e.ctx, `DELETE FROM users WHERE id = $1`, gone.UserID); err != nil {
				t.Fatal(err)
			}
			rec = do(e.h, gone, method, path, body)
			after := e.count(t, `SELECT count(*) FROM audit_logs WHERE action = $1`, c.action)
			if rec.Code != http.StatusUnauthorized || strings.TrimSpace(rec.Body.String()) != `{"error":"unauthorized"}` || stands() || after != before {
				t.Fatalf("case %d %s by a person deleted meanwhile = %d %s; act stands %v; %d new %s rows, want 401 {\"error\":\"unauthorized\"}, no act and no row",
					i, c.action, rec.Code, strings.TrimSpace(rec.Body.String()), stands(), after-before, c.action)
			}
		})
	}
}
