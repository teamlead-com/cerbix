package api

import (
	"net/url"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The audit targets of the rows iter-0230 D added (D-0295). A target names what was acted on; it
// never carries a credential.

// agentTokenAuditTarget names an agent token in an audit row: "<name> · region <region> · token <id>",
// or "token <id>" when its name is not known. Never its value or its hash.
func agentTokenAuditTarget(t domain.AgentToken) string {
	if t.Name == "" {
		return "token " + t.ID
	}
	return t.Name + " · region " + t.Region + " · token " + t.ID
}

// webhookAuditTarget names an incident webhook in an audit row: "webhook <id> · <host>[ · project
// <id>]" (iter-0230 D) — its creation, its deletion, and its toggle, which adds " → enabled=<bool>".
// Not its URL: an incoming-webhook URL's path or query is often the credential itself. Never the
// signing secret.
func webhookAuditTarget(hook domain.Webhook) string {
	t := "webhook " + hook.ID
	if u, err := url.Parse(hook.URL); err == nil && u.Host != "" {
		t += " · " + u.Host
	}
	if hook.ProjectID != "" {
		t += " · project " + hook.ProjectID
	}
	return t
}
