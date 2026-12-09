package store

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The target texts of the audit rows internal/api's acts write (iter-0229 B, iter-0230 D, D-0295). They
// moved here from internal/api in iter-0232 round 7 (step 13), when each row came to be written in its
// act's transaction, from the rows that transaction reads and writes; the texts are unchanged, byte
// for byte. A target names what was acted on and never carries a credential: not a token's value or
// hash, not a page's unlisted token, not a phone number, not a webhook's URL (domain.Webhook.AuditTarget).
// They are exported so a test's fake store writes the same text the store does.

// AgentTokenAuditTarget names an agent token: "<name> · region <region> · token <id>", or "token <id>"
// when its name is not known.
func AgentTokenAuditTarget(t domain.AgentToken) string {
	if t.Name == "" {
		return "token " + t.ID
	}
	return t.Name + " · region " + t.Region + " · token " + t.ID
}

// MemberAuditTarget is the target of an add or role change, the same on the organization and the
// project paths: "<role> · user <id>", plus " · project <id>" for a project-scoped membership.
func MemberAuditTarget(m domain.Membership) string {
	return string(m.Role) + " · " + MemberRemoveAuditTarget(m)
}

// MemberRemoveAuditTarget is the target of a removal: "user <id>[ · project <id>]".
func MemberRemoveAuditTarget(m domain.Membership) string {
	t := "user " + m.UserID
	if m.ProjectID != "" {
		t += " · project " + m.ProjectID
	}
	return t
}

// StatusPageAuditTarget names a page: "page <slug> · id <id>" — the slug a person knows it by, and the
// id, because a deleted page's slug can be taken again. Built from these two fields only, so the
// unlisted page's secret token can never reach an audit row through it.
func StatusPageAuditTarget(sp domain.StatusPage) string {
	return "page " + sp.Slug + " · id " + sp.ID
}

// StatusPageCreateAuditTarget is a new page's target: its name, its visibility and, for a page of one
// project, the project's id.
func StatusPageCreateAuditTarget(sp domain.StatusPage) string {
	t := StatusPageAuditTarget(sp) + " · visibility " + string(sp.Visibility)
	if sp.ProjectID != "" {
		t += " · project " + sp.ProjectID
	}
	return t
}

// StatusPageUpdateAuditTarget is an edit's target: the page and what the edit changed — "title" (its
// text is not repeated: the page shows it), "visibility <old> → <new>", or "nothing". The token an
// edit to unlisted mints is implied by the visibility and never named.
func StatusPageUpdateAuditTarget(before, after domain.StatusPage) string {
	var changed []string
	if after.Title != before.Title {
		changed = append(changed, "title")
	}
	if after.Visibility != before.Visibility {
		changed = append(changed, "visibility "+string(before.Visibility)+" → "+string(after.Visibility))
	}
	return StatusPageAuditTarget(after) + " · changed: " + changedList(changed)
}

// ComponentAuditTarget names a component: "page <slug> · component <id> · <name>".
func ComponentAuditTarget(pageSlug string, c domain.Component) string {
	return "page " + pageSlug + " · component " + c.ID + " · " + c.Name
}

// ComponentUpdateAuditTarget is a component edit's target: the component, by its new name, and the
// presentation fields the edit changed, or "nothing". Texts are not repeated.
func ComponentUpdateAuditTarget(pageSlug string, before, after domain.Component) string {
	var changed []string
	if after.Name != before.Name {
		changed = append(changed, "name")
	}
	if after.Description != before.Description {
		changed = append(changed, "description")
	}
	if after.GroupName != before.GroupName {
		changed = append(changed, "group")
	}
	if after.Position != before.Position {
		changed = append(changed, "position")
	}
	if after.ManualStatus != before.ManualStatus {
		changed = append(changed, "manual_status")
	}
	return ComponentAuditTarget(pageSlug, after) + " · changed: " + changedList(changed)
}

// SubscriberRemoveAuditTarget is a subscriber's removal: "page <slug>" — never the address.
func SubscriberRemoveAuditTarget(pageSlug string) string { return "page " + pageSlug }

// changedList joins the names of changed fields, or says "nothing".
func changedList(changed []string) string {
	if len(changed) == 0 {
		return "nothing"
	}
	return strings.Join(changed, ", ")
}

// UserAuditTarget is the target of a person's own phone row: "user <id>", never the number. Those
// rows go to the instance trail (org NULL): the request names no organization, and the number pages
// every project the person reaches, whichever organization it is in (iter-0230 D).
func UserAuditTarget(userID string) string { return "user " + userID }

// UserGlobalAdminAuditTarget is a global-admin flip: "<email> · user <id> → <true|false>".
func UserGlobalAdminAuditTarget(email, userID string, admin bool) string {
	return fmt.Sprintf("%s · user %s → %v", email, userID, admin)
}

// UserDeleteAuditTarget is a person's deletion: "<email> · user <id>" — once the person is gone, the
// id alone names no one.
func UserDeleteAuditTarget(email, userID string) string { return email + " · user " + userID }

// OrgDeleteAuditTarget is an organization's deletion: "org <slug> · <name> · id <id>" — once the
// organization is gone, its id alone names nothing.
func OrgDeleteAuditTarget(slug, name, id string) string {
	return "org " + slug + " · " + name + " · id " + id
}

// ProjectSLAAuditTarget is a project objective's write or clear: "<project slug> <window>".
func ProjectSLAAuditTarget(projectSlug, window string) string { return projectSlug + " " + window }

// TokenAuditTarget is a `token.create` row's target: "<role> · <name>", plus the allow-list when one
// was given (FR-025 D12: the list is visible in the audit row).
func TokenAuditTarget(t domain.ApiToken) string {
	target := string(t.Role) + " · " + t.Name
	if t.Actions != nil {
		target += " · actions: " + strings.Join(t.Actions, ",")
		if len(t.Actions) == 0 {
			target += "(none)"
		}
	}
	return target
}

// OutboxReplayAuditTarget is a dead event's replay: "event <id>", and " (+<n> of its incident)" when
// the replay released the incident's other dead events too (FR-048 D6).
func OutboxReplayAuditTarget(id string, replayed int) string {
	target := "event " + id
	if replayed > 1 {
		target += " (+" + strconv.Itoa(replayed-1) + " of its incident)"
	}
	return target
}

// OutboxReplayAllAuditTarget is a replay of every dead event: "<n> events".
func OutboxReplayAllAuditTarget(replayed int) string { return strconv.Itoa(replayed) + " events" }

// TelephonySettingsAuditTarget is the instance's telephony settings: "telephony".
const TelephonySettingsAuditTarget = "telephony"
