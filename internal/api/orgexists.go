package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/store"
)

// routeRegistrar is what Router registers its routes on.
type routeRegistrar interface {
	Handle(pattern string, next http.Handler)
}

// orgCheckedMux registers every route whose path names an organization ({orgID}) with the
// organization's existence checked before its handler runs (iter-0232 round 3, API 5b). A global
// admin has every organization in reach (Principal.InOrg), so a well-formed id that names no
// organization reached the handlers, which read and wrote as if it did: the lists answered 200 with
// an empty or null list and the creates 400 "could not create …". Every such route answers 404
// "not found" — the answer a member gets for an organization they are not in — for every principal
// for whom the organization is in reach. For any other principal nothing is looked up: the handler
// answers as it did, 404 "not found" on every route and 403 "forbidden" on the delete of an
// organization, which a global admin alone may make; so the answer tells such a principal nothing
// about which organizations exist.
//
// It sits inside the id check of the wrapped registrar: a malformed id is refused as malformed
// before the organization is looked up. An organization deleted after the check and before the
// handler's write is the handler's own answer, as before.
type orgCheckedMux struct {
	next routeRegistrar
	h    *Handler
}

func (m orgCheckedMux) Handle(pattern string, next http.Handler) {
	if strings.Contains(pattern, "{orgID}") {
		inner := next
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if m.h.organizationInReachExists(w, r, r.PathValue("orgID")) {
				inner.ServeHTTP(w, r)
			}
		})
	}
	m.next.Handle(pattern, next)
}

func (m orgCheckedMux) HandleFunc(pattern string, next func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(next))
}

// organizationInReachExists answers 404 "not found" and returns false when the organization is in
// the principal's reach and does not exist; it answers nothing and returns true otherwise.
func (h *Handler) organizationInReachExists(w http.ResponseWriter, r *http.Request, orgID string) bool {
	p, ok := h.principal(r)
	if !ok || !p.InOrg(orgID) {
		return true
	}
	_, err := h.store.GetOrganization(r.Context(), orgID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return false
	case err != nil:
		h.serverError(w, "get_organization", err)
		return false
	}
	return true
}
