package domain

import (
	"net/url"
	"strconv"
)

// AuditTarget names the webhook in an audit row: "webhook <id> · <host>[ · project <id>]" (iter-0230
// D, D-0295) — its creation, its deletion and, with ToggleAuditTarget, its toggle. Not its URL: an
// incoming-webhook URL's path or query is often the credential itself. Never the signing secret. A
// URL that does not parse, or has no host, contributes no host. Migration 00126 rewrites the toggle
// rows written before iter-0230, which carried the whole URL, into this form (iter-0232).
func (h Webhook) AuditTarget() string {
	t := "webhook " + h.ID
	if u, err := url.Parse(h.URL); err == nil && u.Host != "" {
		t += " · " + u.Host
	}
	if h.ProjectID != "" {
		t += " · project " + h.ProjectID
	}
	return t
}

// ToggleAuditTarget is the target of a webhook.toggle row: AuditTarget and " → enabled=<bool>".
func (h Webhook) ToggleAuditTarget(enabled bool) string {
	return h.AuditTarget() + " → enabled=" + strconv.FormatBool(enabled)
}
