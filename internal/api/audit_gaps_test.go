package api_test

// iter-0230 D (D-0295, iter-0229's items 14–16): the instance acts a global admin performs and an
// incident webhook's creation and deletion leave an audit row, and an organization's deletion names
// the organization it deleted. No row carries a secret: no agent token, no signing secret, no hash,
// no webhook URL (whose path or query may itself be a credential).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// lastAudit is the newest audit row the fake store recorded, or fails.
func lastAudit(t *testing.T, fs *fakeStore, label string) domain.AuditEntry {
	t.Helper()
	if len(fs.audit) == 0 {
		t.Fatalf("%s wrote no audit row", label)
	}
	return fs.audit[0]
}

func wantAuditRow(t *testing.T, label string, got domain.AuditEntry, org, action string, targetParts ...string) {
	t.Helper()
	if got.OrgID != org || got.Action != action {
		t.Fatalf("%s audit row = org %q action %q, want org %q action %q", label, got.OrgID, got.Action, org, action)
	}
	for _, part := range targetParts {
		if !strings.Contains(got.Target, part) {
			t.Fatalf("%s audit target %q does not name %q", label, got.Target, part)
		}
	}
}

func wantNoSecret(t *testing.T, label string, got domain.AuditEntry, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(got.Target, s) {
			t.Fatalf("%s audit target %q carries a secret (%q)", label, got.Target, s)
		}
	}
}

// TestAgentTokenIssueAndRevokeAreAudited: issuing and revoking an agent token is a global admin's
// instance act — org NULL — naming the token's id, name and region, never its value or hash.
func TestAgentTokenIssueAndRevokeAreAudited(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	rec := do(h, globalAdmin, http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge-1","region":"geo3"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue = %d %s", rec.Code, rec.Body.String())
	}
	var issued struct{ ID, Token string }
	_ = json.Unmarshal(rec.Body.Bytes(), &issued)
	row := lastAudit(t, fs, "issue")
	wantAuditRow(t, "issue", row, "", "agenttoken.create", issued.ID, "edge-1", "geo3")
	var hash string
	for k := range fs.agentTokens {
		hash = k
	}
	wantNoSecret(t, "issue", row, issued.Token, hash)

	if rec := do(h, globalAdmin, http.MethodDelete, "/api/v1/agent-tokens/"+issued.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body.String())
	}
	row = lastAudit(t, fs, "revoke")
	wantAuditRow(t, "revoke", row, "", "agenttoken.revoke", issued.ID, "edge-1", "geo3")
	wantNoSecret(t, "revoke", row, issued.Token, hash)

	// A refused revoke (no such token) writes nothing.
	n := len(fs.audit)
	if rec := do(h, globalAdmin, http.MethodDelete, "/api/v1/agent-tokens/at-nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke of a missing token = %d", rec.Code)
	}
	if len(fs.audit) != n {
		t.Fatalf("a refused revoke wrote an audit row: %+v", fs.audit[0])
	}
}

// TestDeadOutboxReplayIsAudited: replaying one dead event, and every dead event, is a global admin's
// instance act naming the event, or how many were requeued.
func TestDeadOutboxReplayIsAudited(t *testing.T) {
	fs := seededStore()
	fs.deadOutbox = map[string]domain.OutboxEventView{
		"e-1": {ID: "e-1"}, "e-2": {ID: "e-2"}, "e-3": {ID: "e-3"},
	}
	h := newHandler(fs)
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/e-1/replay", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d %s", rec.Code, rec.Body.String())
	}
	wantAuditRow(t, "replay", lastAudit(t, fs, "replay"), "", "outbox.replay", "event e-1")
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/replay-all", ""); rec.Code != http.StatusOK {
		t.Fatalf("replay all = %d %s", rec.Code, rec.Body.String())
	}
	wantAuditRow(t, "replay all", lastAudit(t, fs, "replay all"), "", "outbox.replay_all", "2 events")
	n := len(fs.audit)
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/e-9/replay", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("replay of a missing event = %d", rec.Code)
	}
	if len(fs.audit) != n {
		t.Fatalf("a refused replay wrote an audit row: %+v", fs.audit[0])
	}
}

// TestADeadOutboxChainReplayIsAuditedWithItsCount: FR-048 D6 — the replay of one dead incident event
// requeues the incident's other dead events too, and the audit row says so: `event <id>` when the
// replay set the named row alone pending, `event <id> (+N of its incident)` when it set N more.
func TestADeadOutboxChainReplayIsAuditedWithItsCount(t *testing.T) {
	fs := seededStore()
	inc := func(id, incident string) domain.OutboxEventView {
		return domain.OutboxEventView{ID: id, Topic: "incident_event", Payload: json.RawMessage(`{"incident":{"id":"` + incident + `"}}`)}
	}
	fs.deadOutbox = map[string]domain.OutboxEventView{
		"e-1": inc("e-1", "inc-a"), "e-2": inc("e-2", "inc-a"), "e-3": inc("e-3", "inc-a"),
		"e-4": inc("e-4", "inc-b"),
		"m-1": {ID: "m-1", Topic: "monitor_transition", Payload: json.RawMessage(`{"incident":{"id":"inc-a"}}`)},
	}
	h := newHandler(fs)
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/e-2/replay", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d %s", rec.Code, rec.Body.String())
	}
	if got := lastAudit(t, fs, "chain replay"); got.Action != "outbox.replay" || got.Target != "event e-2 (+2 of its incident)" {
		t.Fatalf("chain replay audit row = %q %q, want outbox.replay %q", got.Action, got.Target, "event e-2 (+2 of its incident)")
	}
	if rec := do(h, globalAdmin, http.MethodPost, "/api/v1/admin/outbox/dead/e-4/replay", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("replay = %d %s", rec.Code, rec.Body.String())
	}
	if got := lastAudit(t, fs, "lone replay"); got.Action != "outbox.replay" || got.Target != "event e-4" {
		t.Fatalf("lone replay audit row = %q %q, want outbox.replay %q", got.Action, got.Target, "event e-4")
	}
	if _, left := fs.deadOutbox["m-1"]; !left {
		t.Fatal("a replay of an incident's event requeued a row of another topic")
	}
}

// TestIncidentWebhookCreateAndDeleteAreAudited: creating and deleting an incident webhook is the
// organization's act, in its trail like the toggle, naming the webhook by id and host — never the
// signing secret, and never the URL's path or query.
func TestIncidentWebhookCreateAndDeleteAreAudited(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	const secretPath, signing = "/services/T000/B000/hook-path-credential", "whsec_given_signing_secret"
	rec := do(h, o1Admin, http.MethodPost, "/api/v1/organizations/o1/webhooks",
		`{"url":"https://hooks.example.com`+secretPath+`?key=query-credential","secret":"`+signing+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	row := lastAudit(t, fs, "create")
	wantAuditRow(t, "create", row, "o1", "webhook.create", "webhook wh-new", "hooks.example.com")
	wantNoSecret(t, "create", row, signing, secretPath, "query-credential")

	if rec := do(h, o1Admin, http.MethodDelete, "/api/v1/webhooks/wh-new", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	row = lastAudit(t, fs, "delete")
	wantAuditRow(t, "delete", row, "o1", "webhook.delete", "webhook wh-new", "hooks.example.com")
	wantNoSecret(t, "delete", row, signing, secretPath, "query-credential")
}

// TestOrgDeleteAuditNamesTheOrganization: the instance row an organization's deletion leaves keeps
// its slug and name — once it is gone, its id alone names nothing.
func TestOrgDeleteAuditNamesTheOrganization(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	if rec := do(h, globalAdmin, http.MethodDelete, "/api/v1/organizations/o1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	wantAuditRow(t, "org delete", lastAudit(t, fs, "org delete"), "", "org.delete", "acme", "Acme", "o1")
}

// TestIncidentWebhookToggleAuditNamesNoURL: pausing or resuming an incident webhook names it as its
// creation and deletion do — `webhook <id> · <host>[ · project <id>]`, then the new state — and never
// carries its URL's path or query, which may be the credential itself.
func TestIncidentWebhookToggleAuditNamesNoURL(t *testing.T) {
	fs := seededStore()
	h := newHandler(fs)
	const secretPath = "/services/T000/B000/hook-path-credential"
	fs.webhooks["wh-t"] = domain.Webhook{ID: "wh-t", OrgID: "o1", ProjectID: "p1",
		URL: "https://hooks.example.com" + secretPath + "?key=query-credential", Secret: "whsec_toggle_secret", Enabled: true}
	if rec := do(h, o1Admin, http.MethodPatch, "/api/v1/webhooks/wh-t", `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d %s", rec.Code, rec.Body.String())
	}
	row := lastAudit(t, fs, "toggle")
	wantAuditRow(t, "toggle", row, "o1", "webhook.toggle")
	if want := "webhook wh-t · hooks.example.com · project p1 → enabled=false"; row.Target != want {
		t.Fatalf("toggle audit target = %q, want %q", row.Target, want)
	}
	wantNoSecret(t, "toggle", row, secretPath, "query-credential", "whsec_toggle_secret")
}
