package api

import (
	"github.com/teamlead-com/cerbix/internal/domain"
)

// The audit targets of the rows iter-0230 D added (D-0295). A target names what was acted on; it
// never carries a credential. A webhook's is domain.Webhook.AuditTarget: migration 00126 has to
// reproduce it, and its test reads the same builder.

// agentTokenAuditTarget names an agent token in an audit row: "<name> · region <region> · token <id>",
// or "token <id>" when its name is not known. Never its value or its hash.
func agentTokenAuditTarget(t domain.AgentToken) string {
	if t.Name == "" {
		return "token " + t.ID
	}
	return t.Name + " · region " + t.Region + " · token " + t.ID
}
