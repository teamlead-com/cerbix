package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// listAllUsers returns every user of the instance with aggregated memberships
// (global admin only) — including users outside any organization, who are
// invisible in the org-scoped member lists.
func (h *Handler) listAllUsers(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if unstorableText(q) { // refused here, not by the database (iter-0232 round 5)
		writeError(w, http.StatusBadRequest, unstorableTextSentence)
		return
	}
	users, err := h.store.ListAllUsers(r.Context(), q)
	if err != nil {
		h.serverError(w, "list_users", err)
		return
	}
	if users == nil {
		users = []domain.AdminUser{} // a search nobody matches: [], never null (iter-0232 round 4)
	}
	writeJSON(w, http.StatusOK, users)
}

// updateAdminUser toggles the global-admin flag (global admin only). Changing
// your own flag is rejected, and the last global admin cannot be demoted.
func (h *Handler) updateAdminUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	p, _ := h.principal(r)
	userID := r.PathValue("userID")
	var body struct {
		IsGlobalAdmin *bool `json:"is_global_admin"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.IsGlobalAdmin == nil {
		writeError(w, http.StatusBadRequest, "is_global_admin is required")
		return
	}
	if userID == p.UserID {
		writeError(w, http.StatusBadRequest, "cannot change your own global-admin flag")
		return
	}
	u, err := h.store.GetUser(r.Context(), userID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_user", err)
		return
	}
	// sec-hardening-2 H-1: a machine identity never holds instance-wide rights (an API token does
	// that job). Clearing a flag a machine somehow holds stays allowed.
	if *body.IsGlobalAdmin && u.Kind == domain.UserKindMachine {
		writeError(w, http.StatusBadRequest, "a machine identity cannot be a global admin")
		return
	}
	if u.IsGlobalAdmin && !*body.IsGlobalAdmin {
		n, err := h.store.CountGlobalAdmins(r.Context())
		if err != nil {
			h.serverError(w, "count_global_admins", err)
			return
		}
		if n <= 1 {
			writeError(w, http.StatusBadRequest, "cannot demote the last global admin")
			return
		}
	}
	if err := h.store.SetGlobalAdminByPrincipal(r.Context(), userID, *body.IsGlobalAdmin, h.requestActor(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "set_global_admin", err)
		return
	}
	h.logEvent(r, "user_global_admin_changed", "target_user_id", userID, "email", u.Email, "is_global_admin", *body.IsGlobalAdmin)
	u.IsGlobalAdmin = *body.IsGlobalAdmin
	writeJSON(w, http.StatusOK, u)
}

// deleteAdminUser removes a user entirely (global admin only): memberships and
// sessions cascade in the database. Self-deletion and deleting the last global
// admin are rejected.
func (h *Handler) deleteAdminUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	p, _ := h.principal(r)
	userID := r.PathValue("userID")
	if userID == p.UserID {
		writeError(w, http.StatusBadRequest, "cannot delete your own account")
		return
	}
	u, err := h.store.GetUser(r.Context(), userID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_user", err)
		return
	}
	// The path segment is any spelling the database accepts for the id (upper case, braces, no
	// hyphens), so the self-check above alone could be walked around: compare the row's own id, and
	// act on that id from here on.
	if u.ID == p.UserID {
		writeError(w, http.StatusBadRequest, "cannot delete your own account")
		return
	}
	userID = u.ID
	if u.IsGlobalAdmin {
		n, err := h.store.CountGlobalAdmins(r.Context())
		if err != nil {
			h.serverError(w, "count_global_admins", err)
			return
		}
		if n <= 1 {
			writeError(w, http.StatusBadRequest, "cannot delete the last global admin")
			return
		}
	}
	if err := h.store.DeleteUser(r.Context(), userID, h.requestActor(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "delete_user", err)
		return
	}
	h.logEvent(r, "user_deleted", "target_user_id", userID, "email", u.Email)
	w.WriteHeader(http.StatusNoContent)
}
