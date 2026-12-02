package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// auditWriteTimeout bounds the audit row's write, which runs on a context of its own (see audit).
// One INSERT normally takes milliseconds, so 3 s covers waiting for a pooled connection under load,
// while bounding how long a response can be held after its act committed: the HTTP server
// deliberately has no WriteTimeout, so nothing else bounds it. Past the bound the write is
// abandoned and audit_record_failed is logged. A var, not a const, so a test can shorten it.
var auditWriteTimeout = 3 * time.Second

// audit records an access-relevant action for the request's principal,
// best-effort (a failure is logged, never fatal to the mutation that triggered it).
//
// It is called after the act committed, so the row is written on a context of its own: a client
// that closes the connection right then cancels the request's context, and the act would stand
// without its row (P3-R2-1, iter-0228). context.WithoutCancel keeps the request's values (the
// principal among them) and drops only its cancellation; auditWriteTimeout bounds the write instead.
func (h *Handler) audit(r *http.Request, orgID, action, target string) {
	p, _ := h.principal(r)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), auditWriteTimeout)
	defer cancel()
	err := h.store.RecordAudit(ctx, domain.AuditEntry{
		OrgID:       orgID,
		ActorUserID: p.AuditUserID(),
		ViaToken:    p.ViaToken,
		Action:      action,
		Target:      target,
	})
	if err != nil && h.logger != nil {
		h.logger.Warn("audit_record_failed", "action", action, "org", orgID, "error", err.Error())
	}
}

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
	writeJSON(w, http.StatusOK, entries)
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
	writeJSON(w, http.StatusOK, entries)
}
