package api

import (
	"net/http"
	"strconv"

	"github.com/teamlead-com/cerbix/internal/authz"
)

// An audited act writes its audit row in its own transaction, in the store (iter-0232 round 7, step
// 13): the store method of the act takes the request's principal (requestActor) as its last argument.
// No handler writes a row after its act committed — TestNoHandlerWritesAnAuditRowAfterItsAct.

// listAudit returns an org's recent audit entries (org admin).
func (h *Handler) listAudit(w http.ResponseWriter, r *http.Request) {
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
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil {
			limit = n
		}
	}
	entries, err := h.store.ListAuditByOrg(r.Context(), orgID, limit)
	if err != nil {
		h.serverError(w, "list_audit", err)
		return
	}
	writeJSON(w, http.StatusOK, emptyIfNil(entries))
}

// listGlobalAudit returns the instance-level audit entries — what belongs to no organization: a
// global admin's own acts (`user.global_admin`, `user.delete`, `org.delete`, agent token issue and
// revoke, dead-outbox replays, the instance's telephony settings and routes) and a person's own
// account (`user.kind_human`, `user.phone.*`). Global admin only, and a separate store read from the
// org listing: the org view must not be widenable into this one by a parameter.
func (h *Handler) listGlobalAudit(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil {
			limit = n
		}
	}
	entries, err := h.store.ListGlobalAudit(r.Context(), limit)
	if err != nil {
		h.serverError(w, "list_global_audit", err)
		return
	}
	writeJSON(w, http.StatusOK, emptyIfNil(entries))
}
