package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 7, step 13: every audited act internal/api starts writes its audit row in its own
// transaction. Per path, two runs: an actor who exists — the act, and exactly one row with the action,
// the organization (or none) and the target text byte for byte as the API wrote it after the act
// before; and an actor whose user row does not exist — the audit row's insert fails (its foreign key,
// store.ActingUserGone) and the act must roll back with it: nothing of the act, no row. A row written
// after the act's commit, in a transaction of its own, fails the second run.

type auditInTxWorld struct {
	st              *Store
	ctx             context.Context
	org, project    string
	orgSlug, pjSlug string
	seq             int
}

func (w *auditInTxWorld) uniq(prefix string) string {
	w.seq++
	return fmt.Sprintf("%s-%d", prefix, w.seq)
}

// number is a phone number no other person of the world holds.
func (w *auditInTxWorld) number() string {
	w.seq++
	return fmt.Sprintf("+1555010%04d", w.seq)
}

func (w *auditInTxWorld) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := w.st.pool.QueryRow(w.ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// auditInTxCase prepares one act: what it does for an actor, whether it stands, and the row it writes.
type auditInTxCase struct {
	name    string
	action  string
	prepare func(t *testing.T, w *auditInTxWorld) (act func(actor AuditActor) error, stands func() bool, org, target string)
}

// goneActorID names no user: the audit row's foreign key refuses it, as it refuses a person deleted
// while the act ran.
const goneActorID = "1b4e28ba-2fa1-41d2-883f-0016d3cca427"

func auditInTxStoreCases() []auditInTxCase {
	page := func(t *testing.T, w *auditInTxWorld, slug string) domain.StatusPage {
		sp, err := w.st.CreateStatusPage(w.ctx, domain.StatusPage{OrgID: w.org, Slug: slug, Title: "Status",
			Visibility: domain.VisibilityPublic}, fixtureActor)
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	component := func(t *testing.T, w *auditInTxWorld, sp domain.StatusPage, name string) domain.Component {
		c, err := w.st.CreateComponent(w.ctx, domain.Component{StatusPageID: sp.ID, Name: name}, fixtureActor)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	user := func(t *testing.T, w *auditInTxWorld, prefix string) (string, string) {
		email := w.uniq(prefix) + "@example.com"
		return phoneUser(t, w.st, w.ctx, email), email
	}
	membership := func(t *testing.T, w *auditInTxWorld, projectID string) domain.Membership {
		u, _ := user(t, w, "member")
		m, err := w.st.CreateMembership(w.ctx, domain.Membership{UserID: u, OrgID: w.org, ProjectID: projectID, Role: domain.RoleViewer}, fixtureActor)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	webhook := func(t *testing.T, w *auditInTxWorld) domain.Webhook {
		h, err := w.st.CreateWebhook(w.ctx, domain.Webhook{OrgID: w.org, ProjectID: w.project, URL: "https://hooks.example.com/in/secret-path",
			Secret: "s", Enabled: true, CreatedBy: "ops"}, fixtureActor)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	exists := func(t *testing.T, w *auditInTxWorld, query string, args ...any) func() bool {
		return func() bool { return w.count(t, query, args...) > 0 }
	}
	gone := func(t *testing.T, w *auditInTxWorld, query string, args ...any) func() bool {
		return func() bool { return w.count(t, query, args...) == 0 }
	}
	deadEvent := func(t *testing.T, w *auditInTxWorld) string {
		var id string
		if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
			VALUES ($1, '{}', 'dead', 10, 'boom') RETURNING id`, domain.TopicMonitorTransition).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	return []auditInTxCase{
		{"CreateAgentToken", "agenttoken.create", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			name := w.uniq("edge")
			return func(a AuditActor) error {
					_, err := w.st.CreateAgentToken(w.ctx, name, "eu-1", HashToken(name), a)
					return err
				}, exists(t, w, `SELECT count(*) FROM agent_tokens WHERE name = $1`, name), "",
				name + " · region eu-1 · token " + "<id>"
		}},
		{"RevokeAgentToken", "agenttoken.revoke", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			name := w.uniq("edge")
			tok, err := w.st.CreateAgentToken(w.ctx, name, "eu-1", HashToken(name), fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { _, err := w.st.RevokeAgentToken(w.ctx, tok.ID, a); return err },
				exists(t, w, `SELECT count(*) FROM agent_tokens WHERE id = $1 AND revoked_at IS NOT NULL`, tok.ID), "",
				name + " · region eu-1 · token " + tok.ID
		}},
		{"CreateProjectMembership", "member.add", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, _ := user(t, w, "joining")
			return func(a AuditActor) error {
					_, err := w.st.CreateProjectMembership(w.ctx, w.project, u, domain.RoleEditor, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM memberships WHERE user_id = $1`, u), w.org,
				"editor · user " + u + " · project " + w.project
		}},
		{"UpdateProjectMembershipRole", "member.role_change", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			m := membership(t, w, w.project)
			return func(a AuditActor) error {
					_, err := w.st.UpdateProjectMembershipRole(w.ctx, w.project, m.ID, domain.RoleEditor, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM memberships WHERE id = $1 AND role = 'editor'`, m.ID), w.org,
				"editor · user " + m.UserID + " · project " + w.project
		}},
		{"DeleteProjectMembership", "member.remove", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			m := membership(t, w, w.project)
			return func(a AuditActor) error {
					_, err := w.st.DeleteProjectMembership(w.ctx, w.project, m.ID, a)
					return err
				},
				gone(t, w, `SELECT count(*) FROM memberships WHERE id = $1`, m.ID), w.org,
				"user " + m.UserID + " · project " + w.project
		}},
		{"CreateMembership", "member.add", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, _ := user(t, w, "joining")
			return func(a AuditActor) error {
					_, err := w.st.CreateMembership(w.ctx, domain.Membership{UserID: u, OrgID: w.org, Role: domain.RoleViewer}, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM memberships WHERE user_id = $1`, u), w.org,
				"viewer · user " + u
		}},
		{"UpdateMembershipRole", "member.role_change", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			m := membership(t, w, "")
			return func(a AuditActor) error {
					_, err := w.st.UpdateMembershipRole(w.ctx, m.ID, domain.RoleEditor, a)
					return err
				},
				exists(t, w, `SELECT count(*) FROM memberships WHERE id = $1 AND role = 'editor'`, m.ID), w.org,
				"editor · user " + m.UserID
		}},
		{"DeleteMembership", "member.remove", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			m := membership(t, w, "")
			return func(a AuditActor) error { _, err := w.st.DeleteMembership(w.ctx, m.ID, a); return err },
				gone(t, w, `SELECT count(*) FROM memberships WHERE id = $1`, m.ID), w.org,
				"user " + m.UserID
		}},
		{"UpdateComponent", "statuspage.component.update", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("cu"))
			c := component(t, w, sp, "API")
			next := domain.Component{ID: c.ID, StatusPageID: sp.ID, Name: "Renamed", GroupName: "Core", Position: 3}
			return func(a AuditActor) error { _, err := w.st.UpdateComponent(w.ctx, w.org, next, a); return err },
				exists(t, w, `SELECT count(*) FROM components WHERE id = $1 AND name = 'Renamed'`, c.ID), w.org,
				"page " + sp.Slug + " · component " + c.ID + " · Renamed · changed: name, group, position"
		}},
		{"ReplayDeadOutbox", "outbox.replay", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			id := deadEvent(t, w)
			return func(a AuditActor) error { _, err := w.st.ReplayDeadOutbox(w.ctx, id, a); return err },
				exists(t, w, `SELECT count(*) FROM outbox_events WHERE id = $1 AND status <> 'dead'`, id), "",
				"event " + id
		}},
		{"ReplayAllDeadOutbox", "outbox.replay_all", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			deadEvent(t, w)
			deadEvent(t, w)
			n := w.count(t, `SELECT count(*) FROM outbox_events WHERE status = 'dead'`)
			return func(a AuditActor) error { _, err := w.st.ReplayAllDeadOutbox(w.ctx, a); return err },
				gone(t, w, `SELECT count(*) FROM outbox_events WHERE status = 'dead'`), "",
				fmt.Sprintf("%d events", n)
		}},
		{"CreateStatusPage", "statuspage.create", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			slug := w.uniq("new-page")
			return func(a AuditActor) error {
					_, err := w.st.CreateStatusPage(w.ctx, domain.StatusPage{OrgID: w.org, ProjectID: w.project, Slug: slug,
						Title: "Status", Visibility: domain.VisibilityUnlisted, UnlistedToken: "a-page-secret"}, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM status_pages WHERE slug = $1`, slug), w.org,
				"page " + slug + " · id <id> · visibility unlisted · project " + w.project
		}},
		{"UpdateStatusPage", "statuspage.update", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("pu"))
			next := sp
			next.Title, next.Visibility, next.UnlistedToken = "Renamed", domain.VisibilityUnlisted, "a-page-secret"
			return func(a AuditActor) error { _, err := w.st.UpdateStatusPage(w.ctx, next, a); return err },
				exists(t, w, `SELECT count(*) FROM status_pages WHERE id = $1 AND title = 'Renamed'`, sp.ID), w.org,
				"page " + sp.Slug + " · id " + sp.ID + " · changed: title, visibility public → unlisted"
		}},
		{"DeleteStatusPage", "statuspage.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("pd"))
			return func(a AuditActor) error { return w.st.DeleteStatusPage(w.ctx, sp.ID, a) },
				gone(t, w, `SELECT count(*) FROM status_pages WHERE id = $1`, sp.ID), w.org,
				"page " + sp.Slug + " · id " + sp.ID
		}},
		{"CreateComponent", "statuspage.component.create", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("cc"))
			return func(a AuditActor) error {
					_, err := w.st.CreateComponent(w.ctx, domain.Component{StatusPageID: sp.ID, Name: "Created"}, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM components WHERE status_page_id = $1`, sp.ID), w.org,
				"page " + sp.Slug + " · component <id> · Created"
		}},
		{"DeleteComponent", "statuspage.component.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("cd"))
			c := component(t, w, sp, "Going")
			return func(a AuditActor) error { return w.st.DeleteComponent(w.ctx, c.ID, a) },
				gone(t, w, `SELECT count(*) FROM components WHERE id = $1`, c.ID), w.org,
				"page " + sp.Slug + " · component " + c.ID + " · Going"
		}},
		{"DeleteSubscriber", "subscriber.remove", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			sp := page(t, w, w.uniq("sr"))
			var sub string
			if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO subscribers (status_page_id, email, confirm_token)
				VALUES ($1, 'reader@example.com', $2) RETURNING id`, sp.ID, w.uniq("confirm")).Scan(&sub); err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { return w.st.DeleteSubscriber(w.ctx, sp.ID, sub, a) },
				gone(t, w, `SELECT count(*) FROM subscribers WHERE id = $1`, sub), w.org,
				"page " + sp.Slug
		}},
		{"DeleteOrganization", "org.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			slug := w.uniq("doomed")
			org, err := w.st.CreateOrganization(w.ctx, slug, "Doomed Org")
			if err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { return w.st.DeleteOrganization(w.ctx, org.ID, a) },
				gone(t, w, `SELECT count(*) FROM organizations WHERE id = $1`, org.ID), "",
				"org " + slug + " · Doomed Org · id " + org.ID
		}},
		{"DeleteProject", "project.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			p, err := w.st.CreateProject(w.ctx, w.org, w.uniq("doomed"), "Doomed")
			if err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { return w.st.DeleteProject(w.ctx, w.org, p.ID, a) },
				gone(t, w, `SELECT count(*) FROM projects WHERE id = $1`, p.ID), w.org,
				p.ID
		}},
		{"SetGlobalAdminByPrincipal", "user.global_admin", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, email := user(t, w, "raised")
			return func(a AuditActor) error { return w.st.SetGlobalAdminByPrincipal(w.ctx, u, true, a) },
				exists(t, w, `SELECT count(*) FROM users WHERE id = $1 AND is_global_admin`, u), "",
				email + " · user " + u + " → true"
		}},
		{"DeleteUser", "user.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, email := user(t, w, "removed")
			return func(a AuditActor) error { return w.st.DeleteUser(w.ctx, u, a) },
				gone(t, w, `SELECT count(*) FROM users WHERE id = $1`, u), "",
				email + " · user " + u
		}},
		{"CreateApiToken", "token.create", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			name := w.uniq("ci")
			return func(a AuditActor) error {
					_, err := w.st.CreateApiToken(w.ctx, domain.ApiToken{OrgID: w.org, ProjectID: w.project, Name: name,
						Role: domain.RoleEditor, CreatedBy: "ops", Actions: []string{"gate:evaluate", "change:record"}}, HashToken(name), a)
					return err
				}, exists(t, w, `SELECT count(*) FROM api_tokens WHERE name = $1`, name), w.org,
				"editor · " + name + " · actions: gate:evaluate,change:record"
		}},
		{"DeleteApiToken", "token.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			name := w.uniq("ci")
			tok, err := w.st.CreateApiToken(w.ctx, domain.ApiToken{OrgID: w.org, Name: name, Role: domain.RoleViewer}, HashToken(name), fixtureActor)
			if err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { return w.st.DeleteApiToken(w.ctx, tok.ID, a) },
				gone(t, w, `SELECT count(*) FROM api_tokens WHERE id = $1`, tok.ID), w.org,
				name
		}},
		{"UpsertProjectSLATarget", "project.sla_target", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			return func(a AuditActor) error {
					_, err := w.st.UpsertProjectSLATarget(w.ctx, w.project, "7d", 99.5, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM sla_targets WHERE project_id = $1 AND window_name = '7d'`, w.project), w.org,
				w.pjSlug + " 7d"
		}},
		{"DeleteProjectSLATarget", "project.sla_target_clear", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			if _, err := w.st.UpsertProjectSLATarget(w.ctx, w.project, "30d", 99.5, fixtureActor); err != nil {
				t.Fatal(err)
			}
			return func(a AuditActor) error { return w.st.DeleteProjectSLATarget(w.ctx, w.project, "30d", a) },
				gone(t, w, `SELECT count(*) FROM sla_targets WHERE project_id = $1 AND window_name = '30d'`, w.project), w.org,
				w.pjSlug + " 30d"
		}},
		{"CreateWebhook", "webhook.create", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			url := "https://" + w.uniq("hooks") + ".example.com/in/secret-path"
			return func(a AuditActor) error {
					_, err := w.st.CreateWebhook(w.ctx, domain.Webhook{OrgID: w.org, URL: url, Secret: "s", Enabled: true, CreatedBy: "ops"}, a)
					return err
				}, exists(t, w, `SELECT count(*) FROM webhooks WHERE url = $1`, url), w.org,
				"webhook <id> · " + url[len("https://"):len(url)-len("/in/secret-path")]
		}},
		{"SetWebhookEnabled", "webhook.toggle", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			h := webhook(t, w)
			return func(a AuditActor) error { return w.st.SetWebhookEnabled(w.ctx, h.ID, false, a) },
				exists(t, w, `SELECT count(*) FROM webhooks WHERE id = $1 AND NOT enabled`, h.ID), w.org,
				"webhook " + h.ID + " · hooks.example.com · project " + w.project + " → enabled=false"
		}},
		{"DeleteWebhook", "webhook.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			h := webhook(t, w)
			return func(a AuditActor) error { return w.st.DeleteWebhook(w.ctx, h.ID, a) },
				gone(t, w, `SELECT count(*) FROM webhooks WHERE id = $1`, h.ID), w.org,
				"webhook " + h.ID + " · hooks.example.com · project " + w.project
		}},
		{"SaveTelephonySettings", "settings.telephony.update", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			ts := twilioTS(true, tsAuthToken)
			ts.PublicBaseURL = "https://" + w.uniq("cerbix") + ".example.com"
			return func(a AuditActor) error {
					return w.st.SaveTelephonySettings(w.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, a)
				}, exists(t, w, `SELECT count(*) FROM instance_settings WHERE telephony::text LIKE '%' || $1 || '%'`, ts.PublicBaseURL), "",
				"telephony"
		}},
		{"SetUserPhone", "user.phone.set", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, _ := user(t, w, "phone-set")
			number := w.number()
			return func(a AuditActor) error { _, _, err := w.st.SetUserPhone(w.ctx, u, number, a); return err },
				exists(t, w, `SELECT count(*) FROM user_phones WHERE user_id = $1`, u), "",
				"user " + u
		}},
		{"VerifyUserPhone", "user.phone.verify", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, _ := user(t, w, "phone-verify")
			code := mustSetPhone(t, w.st, w.ctx, u, w.number())
			return func(a AuditActor) error { _, err := w.st.VerifyUserPhone(w.ctx, u, code, a); return err },
				exists(t, w, `SELECT count(*) FROM user_phones WHERE user_id = $1 AND verified_at IS NOT NULL`, u), "",
				"user " + u
		}},
		{"DeleteUserPhone", "user.phone.delete", func(t *testing.T, w *auditInTxWorld) (func(AuditActor) error, func() bool, string, string) {
			u, _ := user(t, w, "phone-delete")
			mustSetPhone(t, w.st, w.ctx, u, w.number())
			return func(a AuditActor) error { return w.st.DeleteUserPhone(w.ctx, u, a) },
				gone(t, w, `SELECT count(*) FROM user_phones WHERE user_id = $1`, u), "",
				"user " + u
		}},
	}
}

// newAuditInTxWorld is a store with a cipher (the phone, webhook and telephony writes need one), one
// organization and one project.
func newAuditInTxWorld(t *testing.T) *auditInTxWorld {
	t.Helper()
	st, ctx, _ := telephonyStore(t)
	org, err := st.CreateOrganization(ctx, "audit-in-tx", "Audit In Tx")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "audited", "Audited")
	if err != nil {
		t.Fatal(err)
	}
	return &auditInTxWorld{st: st, ctx: ctx, org: org.ID, project: proj.ID, orgSlug: org.Slug, pjSlug: proj.Slug}
}

func TestEveryAuditedActWritesItsRowInItsTransaction(t *testing.T) {
	w := newAuditInTxWorld(t)
	type row struct {
		org, actor, action, target string
		viaToken                   bool
	}
	rowsOf := func(t *testing.T, action string, since time.Time) []row {
		t.Helper()
		rs, err := w.st.pool.Query(w.ctx, `SELECT COALESCE(org_id::text, ''), COALESCE(actor_user_id::text, ''), via_token, action, target
			  FROM audit_logs WHERE action = $1 AND created_at >= $2 ORDER BY created_at`, action, since)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.org, &r.actor, &r.viaToken, &r.action, &r.target); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := rs.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	cases := auditInTxStoreCases()
	if len(cases) != 32 {
		t.Fatalf("%d paths, want the 32 audited acts of internal/api", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// An actor whose user row does not exist: the row's insert fails, and the act with it.
			act, stands, _, _ := c.prepare(t, w)
			since := w.now(t)
			err := act(AuditActor{ActorUserID: goneActorID, Label: "gone@example.com"})
			if !ActingUserGone(err) {
				t.Fatalf("%s by an actor who does not exist: %v, want ActingUserGone", c.name, err)
			}
			if stands() {
				t.Fatalf("%s by an actor who does not exist: the act stands without its audit row", c.name)
			}
			if got := rowsOf(t, c.action, since); len(got) != 0 {
				t.Fatalf("%s by an actor who does not exist: rows %v, want none", c.name, got)
			}

			// An actor who exists: the act and exactly its row.
			actorID := phoneUser(t, w.st, w.ctx, w.uniq("actor")+"@example.com")
			act, stands, org, target := c.prepare(t, w)
			since = w.now(t)
			if err := act(AuditActor{ActorUserID: actorID, Label: "actor"}); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if !stands() {
				t.Fatalf("%s: the act did not happen", c.name)
			}
			got := rowsOf(t, c.action, since)
			if len(got) != 1 || got[0].org != org || got[0].actor != actorID || got[0].viaToken ||
				!sameTarget(got[0].target, target) {
				t.Fatalf("%s: rows %+v, want exactly [{org:%s actor:%s action:%s target:%s}]", c.name, got, org, actorID, c.action, target)
			}
		})
	}
}

// sameTarget compares a target with one that may name an id the act generated as "<id>" (a uuid).
func sameTarget(got, want string) bool {
	const hole = "<id>"
	for {
		i := strings.Index(want, hole)
		if i < 0 {
			return got == want
		}
		if len(got) < i+36 || got[:i] != want[:i] || !pgUUIDText(got[i:i+36]) {
			return false
		}
		got, want = got[i+36:], want[i+len(hole):]
	}
}

func (w *auditInTxWorld) now(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := w.st.pool.QueryRow(w.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// The race the step names, forced on every path: the acting person's deletion (DeleteUser) holds the
// person's row and waits on a holder; the act queues behind it at the person's row (keyShareActorTx);
// the holder lets go and the deletion commits. Before, the act committed without its actor and the
// row, written after it, was refused — the act stood without its row. Now the act's own row is
// refused (ActingUserGone, the API's 401) and nothing of the act is kept. No side may be a 40P01
// victim, and no retrying door may run twice: the order the actor's lock takes (after the act's
// tenant, before its rows) is the order DeleteUser takes them in.
func TestAnAuditedActRacingItsActorsDeletionKeepsNothing(t *testing.T) {
	w := newAuditInTxWorld(t)
	for _, c := range auditInTxStoreCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx := raceCtx(t)
			actorID, hold := leavingUser(t, w.st, ctx, w.uniq("leaving-actor")+"@example.com")
			act, stands, _, _ := c.prepare(t, w)
			// The deletion's own user.delete row names the actor as its target; it is not the act's.
			const rowsOfTheAct = `SELECT count(*) FROM audit_logs WHERE action = $1 AND target NOT LIKE '%' || $2`
			before := w.count(t, rowsOfTheAct, c.action, actorID)
			werr := raceAgainst(t, w.st, ctx, hold,
				func(ctx context.Context) error { return w.st.DeleteUser(ctx, actorID, fixtureActor) },
				func(context.Context) error { return act(AuditActor{ActorUserID: actorID, Label: "leaving"}) })
			if !ActingUserGone(werr) {
				t.Fatalf("%s by a person deleted while it ran: %v, want ActingUserGone", c.name, werr)
			}
			if stands() {
				t.Fatalf("%s by a person deleted while it ran: the act stands without its audit row", c.name)
			}
			if after := w.count(t, rowsOfTheAct, c.action, actorID); after != before {
				t.Fatalf("%s by a person deleted while it ran: %d new rows, want none", c.name, after-before)
			}
		})
	}
}
