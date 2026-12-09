package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// version returns the running build (any authenticated user) — surfaced in
// the SPA sidebar footer.
func (h *Handler) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildinfo.Current())
}

// me returns the current user and their memberships. It describes a USER: a token principal
// (an API token, whose id is synthetic, or an OIDC machine identity) gets 403 rather than a
// lookup of an id that names no user (sec-hardening-2 H-3 fix 5).
func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	user, err := h.store.GetUser(r.Context(), p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		// The person was deleted after the session named them (iter-0232 round 7): what their next
		// request gets, whose session went with them.
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err != nil {
		h.serverError(w, "get_user", err)
		return
	}
	_, totpEnabled, _ := h.store.GetTOTP(r.Context(), p.UserID)
	// FR-041a §4.2: writeMe adds the phone (masked, D35) and telephony_enabled.
	h.writeMe(w, r, map[string]any{
		"user":         user,
		"memberships":  emptyIfNil(p.Memberships),
		"totp_enabled": totpEnabled,
	})
}

// listOrganizations lists organizations visible to the caller. A token principal gets the
// organizations of its own memberships, by id, under the allow-list rule of getOrganization — never
// a lookup by its user id, which for an API token is synthetic and not a uuid (sec-hardening-2 H-3
// fix 5); a token that may read none gets an empty list.
func (h *Handler) listOrganizations(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	var (
		orgs []domain.Organization
		err  error
	)
	switch {
	case p.IsGlobalAdmin:
		orgs, err = h.store.ListOrganizations(r.Context())
	case p.ViaToken:
		orgs = []domain.Organization{}
		seen := map[string]bool{}
		for _, m := range p.Memberships {
			if seen[m.OrgID] || !tokenReadsOrg(p, m.OrgID) {
				continue
			}
			seen[m.OrgID] = true
			org, gerr := h.store.GetOrganization(r.Context(), m.OrgID)
			if errors.Is(gerr, store.ErrNotFound) {
				continue
			}
			if gerr != nil {
				err = gerr
				break
			}
			orgs = append(orgs, org)
		}
	default:
		orgs, err = h.store.ListOrganizationsForUser(r.Context(), p.UserID)
	}
	if err != nil {
		h.serverError(w, "list_organizations", err)
		return
	}
	if orgs == nil {
		orgs = []domain.Organization{} // a user of no organization: [], never null (iter-0232 round 4)
	}
	writeJSON(w, http.StatusOK, orgs)
}

// tokenReadsOrg is the token half of the organization read (sec-hardening-2 H-3 fix 5): a token
// reads its organization's metadata when it holds org:read or project:read there — through any
// membership, and only if its allow-list names one of them. A human member reads it as before.
func tokenReadsOrg(p authz.Principal, orgID string) bool {
	return p.CanAnyScopeInOrg(authz.ActionOrgRead, orgID) || p.CanAnyScopeInOrg(authz.ActionProjectRead, orgID)
}

// createOrganization creates an organization (global admin only).
func (h *Handler) createOrganization(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	if !p.Can(authz.ActionGlobalManage, "", "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct{ Slug, Name string }
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Slug) == "" || strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "slug and name are required")
		return
	}
	if !textWithin(w, domain.FieldSlug, body.Slug, domain.SlugMax) { // FR-046, stored as sent
		return
	}
	if !textWithin(w, domain.TextFieldName, body.Name, alerttext.NameMax) { // FR-044, stored as sent
		return
	}
	org, err := h.store.CreateOrganization(r.Context(), body.Slug, body.Name)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "an organization with that slug already exists")
		return
	}
	if err != nil {
		h.serverError(w, "create_organization", err)
		return
	}
	writeJSON(w, http.StatusCreated, org)
}

// getOrganization returns one organization if the caller belongs to it: outside it 404; any human
// member reads its metadata; a token needs org:read or project:read in its allow-list, else 403.
func (h *Handler) getOrganization(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if p.ViaToken && !tokenReadsOrg(p, orgID) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	org, err := h.store.GetOrganization(r.Context(), orgID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_organization", err)
		return
	}
	writeJSON(w, http.StatusOK, org)
}

// deleteOrganization permanently removes an organization (FR-019, global admin only).
// Irreversible: the DB cascade wipes all its projects (and their subtrees), memberships,
// org-level status pages, and org-scoped tokens/webhooks. Refused (409 managed_by_file)
// when the org owns file-provider-managed projects (spec func-org-deletion §7).
func (h *Handler) deleteOrganization(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	// Global-admin only, checked before any existence lookup (no existence leak).
	if !p.Can(authz.ActionGlobalManage, "", "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	orgID := r.PathValue("orgID")
	// The store names the organization by slug and name in the audit row it writes with the deletion
	// (iter-0232 round 7, step 13): an instance-level row (org_id NULL), so it survives the cascade
	// that removes the organization's own audit rows.
	err := h.store.DeleteOrganization(r.Context(), orgID, h.requestActor(r))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrManagedByFile):
		writeError(w, http.StatusConflict, "managed_by_file")
		return
	case err != nil:
		h.serverError(w, "delete_organization", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listProjects lists the projects of an org the caller may read: outside the org 404; a principal
// holding project:read through no membership of the org (or whose allow-list omits it) 403; the
// list is filtered by project:read on each project (sec-hardening-2 H-3 fix 5).
func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.CanAnyScopeInOrg(authz.ActionProjectRead, orgID) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	all, err := h.store.ListProjectsByOrg(r.Context(), orgID)
	if err != nil {
		h.serverError(w, "list_projects", err)
		return
	}
	visible := make([]domain.Project, 0, len(all))
	for _, proj := range all {
		if p.Can(authz.ActionProjectRead, orgID, proj.ID) {
			visible = append(visible, proj)
		}
	}
	writeJSON(w, http.StatusOK, visible)
}

// createProject creates a project in an org (org admin).
func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionOrgManage, orgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct{ Slug, Name string }
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Slug) == "" || strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "slug and name are required")
		return
	}
	if !textWithin(w, domain.FieldSlug, body.Slug, domain.SlugMax) { // FR-046, stored as sent
		return
	}
	if !textWithin(w, domain.TextFieldName, body.Name, alerttext.NameMax) { // FR-044, stored as sent
		return
	}
	proj, err := h.store.CreateProject(r.Context(), orgID, body.Slug, body.Name)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "a project with that slug already exists")
		return
	}
	if errors.Is(err, store.ErrNotFound) { // the organization: a global admin names any
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "create_project", err)
		return
	}
	writeJSON(w, http.StatusCreated, proj)
}

// getProject returns one project: invisible 404, visible without project:read 403 (the D-0212
// two-step, sec-hardening-2 H-3 fix 5).
func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	proj, err := h.store.GetProject(r.Context(), r.PathValue("projectID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_project", err)
		return
	}
	if !p.VisibleProject(proj.OrgID, proj.ID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionProjectRead, proj.OrgID, proj.ID) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	writeJSON(w, http.StatusOK, proj)
}

// patchProjectRequest is the project PATCH body. A nil field (absent or null, R6) changes nothing.
type patchProjectRequest struct {
	DefaultIncidentImpact *string `json:"default_incident_impact"`
}

// patchProject sets the impact the project's monitor auto-incidents open with (FR-042 §4.4).
// Refusal order: 404 (unknown or invisible) -> 403 (no project:manage) -> 400. A file-managed
// project is patched like any other. The audit row is the store's, written in its transaction.
func (h *Handler) patchProject(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectManage)
	if !ok {
		return
	}
	var req patchProjectRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.DefaultIncidentImpact == nil {
		writeJSON(w, http.StatusOK, proj)
		return
	}
	impact := domain.IncidentImpact(*req.DefaultIncidentImpact)
	if !impact.Valid() {
		writeError(w, http.StatusBadRequest, "default_incident_impact must be one of none, minor, major, critical")
		return
	}
	updated, err := h.store.SetProjectDefaultIncidentImpact(r.Context(), proj.ID, impact, auditActor(p))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "set_project_default_incident_impact", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// deleteProject permanently removes a project the caller org-administers (FR-018).
// Irreversible: the DB cascade wipes the project's monitors + history, incidents, SLA,
// escalation/on-call, channels, and project-scoped tokens/webhooks/status-pages. Refused
// (409 managed_by_file) for file-provider-owned projects (spec func-project-deletion §7).
func (h *Handler) deleteProject(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	proj, err := h.store.GetProject(r.Context(), r.PathValue("projectID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "delete_project", err)
		return
	}
	// Invisible ⇒ 404 (never leak existence); then require org-manage on the owning org
	// (same right as creating a project — org admin / global admin).
	if !p.VisibleProject(proj.OrgID, proj.ID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionOrgManage, proj.OrgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	switch err := h.store.DeleteProject(r.Context(), proj.OrgID, proj.ID, h.requestActor(r)); {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrManagedByFile):
		writeError(w, http.StatusConflict, "managed_by_file")
		return
	case err != nil:
		h.serverError(w, "delete_project", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listMembers lists an org's memberships (org admin).
func (h *Handler) listMembers(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionOrgManage, orgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	members, err := h.store.ListOrgMembers(r.Context(), orgID)
	if err != nil {
		h.serverError(w, "list_members", err)
		return
	}
	writeJSON(w, http.StatusOK, emptyIfNil(members))
}

// memberAccess loads a membership and checks the caller may manage the org it
// belongs to. Writes 404 (hidden) / 403 and returns ok=false on failure.
func (h *Handler) memberAccess(w http.ResponseWriter, r *http.Request) (domain.Membership, bool) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	m, err := h.store.GetMembership(r.Context(), r.PathValue("membershipID"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && m.OrgID != orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.Membership{}, false
	}
	if err != nil {
		h.serverError(w, "get_membership", err)
		return domain.Membership{}, false
	}
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.Membership{}, false
	}
	if !p.Can(authz.ActionOrgManage, orgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return domain.Membership{}, false
	}
	return m, true
}

// isLastOrgAdmin reports whether m is the org's sole org-level admin, so
// demoting or removing it would leave the org without an admin.
func (h *Handler) isLastOrgAdmin(r *http.Request, m domain.Membership) (bool, error) {
	if m.ProjectID != "" || m.Role != domain.RoleOrgAdmin {
		return false, nil
	}
	n, err := h.store.CountOrgAdmins(r.Context(), m.OrgID)
	if err != nil {
		return false, err
	}
	return n <= 1, nil
}

// updateMember changes a member's role (org admin). The last org-level admin
// cannot be demoted, to avoid locking the org out.
func (h *Handler) updateMember(w http.ResponseWriter, r *http.Request) {
	m, ok := h.memberAccess(w, r)
	if !ok {
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	role := domain.Role(body.Role)
	if !role.Valid() {
		writeError(w, http.StatusBadRequest, "invalid role")
		return
	}
	// A global admin may demote an org's last org_admin (and appoint a new
	// one afterwards) — consistent with deleting the user account entirely.
	if p, _ := h.principal(r); role != domain.RoleOrgAdmin && !p.IsGlobalAdmin {
		last, err := h.isLastOrgAdmin(r, m)
		if err != nil {
			h.serverError(w, "count_org_admins", err)
			return
		}
		if last {
			writeError(w, http.StatusBadRequest, "cannot demote the last org admin")
			return
		}
	}
	// An org-level membership may only hold an org role; a project membership a
	// project role. Re-validate the resulting membership.
	m.Role = role
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.store.UpdateMembershipRole(r.Context(), m.ID, role, h.requestActor(r))
	if errors.Is(err, store.ErrNotFound) {
		// Removed (or cascaded with its project) between memberAccess and the write (iter-0206).
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "update_member", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// removeMember revokes a membership (org admin). The last org-level admin
// cannot be removed.
func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	m, ok := h.memberAccess(w, r)
	if !ok {
		return
	}
	// A global admin may leave an org without an org_admin (and appoint a new
	// one afterwards) — consistent with deleting the user account entirely.
	if p, _ := h.principal(r); !p.IsGlobalAdmin {
		last, err := h.isLastOrgAdmin(r, m)
		if err != nil {
			h.serverError(w, "count_org_admins", err)
			return
		}
		if last {
			writeError(w, http.StatusBadRequest, "cannot remove the last org admin")
			return
		}
	}
	if _, err := h.store.DeleteMembership(r.Context(), m.ID, h.requestActor(r)); errors.Is(err, store.ErrNotFound) {
		// Removed (or cascaded with its project) between memberAccess and the write (iter-0206).
		writeError(w, http.StatusNotFound, "not found")
		return
	} else if err != nil {
		h.serverError(w, "remove_member", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// addMember grants a user a role in the org or one of its projects (org admin).
func (h *Handler) addMember(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionOrgManage, orgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct {
		UserID    string `json:"user_id"`
		Email     string `json:"email"`
		ProjectID string `json:"project_id"`
		Role      string `json:"role"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !h.optionalIDs(w, &body.UserID, &body.ProjectID) {
		return
	}
	// Add by email (an already-provisioned user) when no user_id is given.
	userID := body.UserID
	if userID == "" && strings.TrimSpace(body.Email) != "" {
		user, err := h.store.GetUserByEmail(r.Context(), strings.TrimSpace(body.Email))
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "no user with that email; they must sign in once first")
			return
		}
		if err != nil {
			h.serverError(w, "get_user_by_email", err)
			return
		}
		userID = user.ID
	}
	m := domain.Membership{
		UserID:    userID,
		OrgID:     orgID,
		ProjectID: body.ProjectID,
		Role:      domain.Role(body.Role),
	}
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.store.CreateMembership(r.Context(), m, h.requestActor(r))
	if errors.Is(err, store.ErrMembershipRefused) {
		// The memberships table's own constraints: a duplicate, an unknown user, a project not of the
		// organization (iter-0232 round 7, step 12). Any other error is the server's.
		writeError(w, http.StatusBadRequest, "could not create membership")
		return
	}
	if err != nil {
		h.serverError(w, "create_membership", err)
		return
	}
	h.logEvent(r, "member_added", "org_id", orgID, "target_user_id", created.UserID, "role", string(created.Role))
	writeJSON(w, http.StatusCreated, created)
}

// changePassword lets a local user change their own password. A token principal is refused before
// any store call: its id is synthetic and names no user (review of iter-0211, finding 1).
func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if p.ViaToken {
		writeError(w, http.StatusForbidden, "a password belongs to an interactive local account")
		return
	}
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.NewPassword) < h.effectiveMinPasswordLen() {
		writeError(w, http.StatusBadRequest, "new password too short")
		return
	}
	if len(body.NewPassword) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, "new password too long")
		return
	}
	hash, err := h.store.PasswordHashByID(r.Context(), p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "not a local account")
		return
	}
	if err != nil {
		h.serverError(w, "password_hash", err)
		return
	}
	valid, err := auth.VerifyPassword(hash, body.CurrentPassword)
	if err != nil || !valid {
		writeError(w, http.StatusBadRequest, "current password incorrect")
		return
	}
	newHash, err := auth.HashPassword(body.NewPassword)
	if err != nil {
		h.serverError(w, "hash_password", err)
		return
	}
	// The new hash and the revocation of every OTHER session are one transaction
	// (sec-hardening-2 H-5): a stolen/stale session elsewhere can't survive the credential
	// change, and a failed revocation is a 500 with the old password still in place. The
	// caller's own session is kept (it just proved the current password); a bearer/JWT caller
	// has no session token, so all interactive sessions are dropped.
	n, err := h.store.ChangePassword(r.Context(), p.UserID, newHash, auth.SessionTokenFrom(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "not a local account")
		return
	}
	if err != nil {
		h.serverError(w, "change_password", err)
		return
	}
	h.logEvent(r, "password_changed", "sessions_invalidated", n)
	w.WriteHeader(http.StatusNoContent)
}

// Request-body caps for the externally reachable routers. The public router is
// unauthenticated (status pages, push pings, subscribe) and takes only small JSON,
// so it gets a tight cap. The agent router is token-authed but ingests batches
// (a reconnecting agent's backfill can carry thousands of heartbeats), so it gets a
// larger one. Both bound memory against an oversized body.
//
// The session/bearer API router gets a default cap too (sec-hardening-2 H-6): handlers with a
// smaller cap of their own keep it — the inner MaxBytesReader is the tighter one. The one exception
// is the Alertmanager receiver: a grouped webhook (max_alerts: 0 sends the whole group) can exceed
// 1 MiB, so it gets the agent ingest's 16 MiB (owner ruling on the iter-0209 review, D-0276).
const (
	publicMaxBody       = 64 << 10 // 64 KiB
	agentMaxBody        = 16 << 20 // 16 MiB
	apiMaxBody          = 1 << 20  // 1 MiB
	alertmanagerMaxBody = 16 << 20 // 16 MiB
)

// maxBytes caps every request body on the wrapped handler at limit bytes: a read past
// the limit fails, which decodeJSON surfaces as a 400. Applied at the router edge so
// it covers handlers regardless of how they read the body.
func maxBytes(next http.Handler, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

// hasJSONContentType answers 415 unless auth.HasJSONContentType holds — the one content-type rule
// of sec-hardening-2 H-4 (S4), shared with the /auth/local/* handlers. Every API decoder calls it
// when, and only when, it decodes a body: body-less mutations are unaffected, and a request that
// declares an empty body keeps the decoder's own 400.
func hasJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	if !auth.HasJSONContentType(r) {
		writeError(w, http.StatusUnsupportedMediaType, auth.JSONContentTypeError)
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !hasJSONContentType(w, r) {
		return false
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	// One decoder rule everywhere (iter-0141 P1-3): the body is a single JSON value, and a
	// trailing value — which DisallowUnknownFields cannot see — fails closed.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "request body must be a single JSON value")
		return false
	}
	return true
}

// logEvent records an operational INFO event stamped with the acting principal
// — the log-side counterpart of the tenant-facing audit trail.
func (h *Handler) logEvent(r *http.Request, msg string, kv ...any) {
	p, _ := h.principal(r)
	h.logger.Info(msg, append([]any{"user_id", p.UserID}, kv...)...)
}

func (h *Handler) serverError(w http.ResponseWriter, op string, err error) {
	// A client abandoning the request (page closed mid-load) is not a server
	// failure — keep it out of the ERROR stream.
	if errors.Is(err, context.Canceled) {
		h.logger.Debug("request_canceled", "op", op)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// FR-046 D6, the safety net: an index entry too large to be stored is the request's value, not
	// the server's fault — 400, and an error line naming the operation and, where PostgreSQL gives
	// one, the constraint. Never the value, and never err's text, which may quote the statement.
	if constraint, ok := store.IndexEntryTooLarge(err); ok {
		attrs := []any{"op", op}
		if constraint != "" {
			attrs = append(attrs, "constraint", constraint)
		}
		h.logger.Error("api_value_too_long", attrs...)
		writeError(w, http.StatusBadRequest, "a value is too long")
		return
	}
	// iter-0230 C (D-0295), the same kind of net: a value PostgreSQL refuses because of what it is —
	// an id that is not a UUID, a text with a NUL character — came with the request. 400 with a
	// sentence of its own; the log names the operation and the SQLSTATE, never the value.
	if sentence, sqlstate, ok := requestValueRefused(err); ok {
		h.logger.Info("api_request_value_refused", "op", op, "sqlstate", sqlstate)
		writeError(w, http.StatusBadRequest, sentence)
		return
	}
	// iter-0232 round 6 (item 10): the person acting was deleted while the request ran, and the
	// write's foreign key on its actor refused it (store.ActingUserGone). Nothing was kept, and the
	// person no longer exists: the answer their next request gets, 401, not a server failure.
	if store.ActingUserGone(err) {
		h.logger.Info("api_actor_deleted_meanwhile", "op", op)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// iter-0232 round 7 (the owner's rule for every route): a deadlock victim (40P01) is 503 with
	// Retry-After: 1, a foreign key that met its row deleted meanwhile (23503) is 409 — each with a
	// sentence of its own and one WARN line naming the operation (and the constraint), never the
	// database's value or text. Nothing of the request was kept. A door that answers either itself
	// (above, or in its handler) keeps its answer; this is what no door claimed.
	if auth.WriteStoreConflict(w, h.logger, op, err) {
		return
	}
	h.logger.Error("api_error", "op", op, "error", err.Error())
	writeError(w, http.StatusInternalServerError, "internal error")
}
