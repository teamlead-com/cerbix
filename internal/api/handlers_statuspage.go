package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/sla"
	"github.com/teamlead-com/cerbix/internal/store"
)

type createStatusPageRequest struct {
	Slug       string `json:"slug" contract:"required"`
	Title      string `json:"title" contract:"required"`
	Visibility string `json:"visibility"`
	ProjectID  string `json:"project_id" contract:"format=uuid"`
}

type updateStatusPageRequest struct {
	Title      *string `json:"title"`
	Visibility *string `json:"visibility"`
}

type createComponentRequest struct {
	Name         string `json:"name" contract:"required"`
	Description  string `json:"description"`
	Group        string `json:"group"`
	Position     int    `json:"position"`
	MonitorID    string `json:"monitor_id" contract:"format=uuid"`
	ServiceID    string `json:"service_id" contract:"format=uuid"`
	ManualStatus string `json:"manual_status"`
}

// statusPageAccess loads a status page and applies the D-0212 two-step (sec-hardening-2 H-3): a
// principal with no membership in the page's org gets 404; a member without the action gets 403.
// The action is org:manage when requireManage is set, else status_page:read held through ANY
// membership of the org — project-only members read the org's pages (OWNER, 2026-11-13), and an
// action-scoped token reads them only when its allow-list names the action.
func (h *Handler) statusPageAccess(w http.ResponseWriter, r *http.Request, requireManage bool) (domain.StatusPage, bool) {
	p, _ := h.principal(r)
	sp, err := h.store.GetStatusPage(r.Context(), r.PathValue("pageID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.StatusPage{}, false
	}
	if err != nil {
		h.serverError(w, "get_status_page", err)
		return domain.StatusPage{}, false
	}
	if !p.InOrg(sp.OrgID) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.StatusPage{}, false
	}
	allowed := p.CanAnyScopeInOrg(authz.ActionStatusPageRead, sp.OrgID)
	if requireManage {
		allowed = p.Can(authz.ActionOrgManage, sp.OrgID, "")
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "forbidden")
		return domain.StatusPage{}, false
	}
	return sp, true
}

// statusPageFor is the page as this principal may read it: the unlisted token goes to org
// managers only (sec-hardening-2 H-3 fix 4) — every other reader gets "" and has_unlisted_token,
// and opens the page through the authenticated preview, as for an internal page.
func statusPageFor(p authz.Principal, sp domain.StatusPage) domain.StatusPage {
	sp.HasUnlistedToken = sp.UnlistedToken != ""
	if !p.Can(authz.ActionOrgManage, sp.OrgID, "") {
		sp.UnlistedToken = ""
	}
	return sp
}

// listStatusPages lists an org's status pages (status_page:read through any membership).
func (h *Handler) listStatusPages(w http.ResponseWriter, r *http.Request) {
	p, _ := h.principal(r)
	orgID := r.PathValue("orgID")
	if !p.InOrg(orgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.CanAnyScopeInOrg(authz.ActionStatusPageRead, orgID) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	pages, err := h.store.ListStatusPagesByOrg(r.Context(), orgID)
	if err != nil {
		h.serverError(w, "list_status_pages", err)
		return
	}
	for i := range pages {
		pages[i] = statusPageFor(p, pages[i])
	}
	writeJSON(w, http.StatusOK, pages)
}

// createStatusPage creates a status page for an org (org admin). An unlisted page
// gets a generated secret token if none was supplied.
func (h *Handler) createStatusPage(w http.ResponseWriter, r *http.Request) {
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
	var body createStatusPageRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Visibility == "" {
		body.Visibility = string(domain.VisibilityInternal)
	}
	sp := domain.StatusPage{
		OrgID:      orgID,
		ProjectID:  body.ProjectID,
		Slug:       body.Slug,
		Title:      body.Title,
		Visibility: domain.Visibility(body.Visibility),
	}
	if sp.Visibility == domain.VisibilityUnlisted {
		sp.UnlistedToken = randomToken()
	}
	if !textWithin(w, domain.FieldSlug, sp.Slug, domain.SlugMax) { // FR-046, stored as sent
		return
	}
	if !textWithin(w, domain.TextFieldTitle, sp.Title, alerttext.NameMax) { // FR-044: a page's title is a name
		return
	}
	if err := sp.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.store.CreateStatusPage(r.Context(), sp)
	if statusPageCreateRefused(err) {
		writeError(w, http.StatusBadRequest, "could not create status page")
		return
	}
	if err != nil {
		h.serverError(w, "create_status_page", err)
		return
	}
	h.audit(r, created.OrgID, "statuspage.create", statusPageCreateAuditTarget(created))
	writeJSON(w, http.StatusCreated, statusPageFor(p, created))
}

// statusPageCreateRefused reports a store error the request itself caused, answered 400 "could not
// create status page": a slug already taken (23505), a project that does not exist (23503), a project
// id that is not a UUID (22P02), and an index entry too large (FR-046 D6), all of which answered so
// before; and a project that is not the organization's (store.ErrStatusPageProjectNotFound, defect K,
// iter-0227), which the store now returns for a project that does not exist too — one answer, so the
// door does not tell whether another organization's project exists. Every other error is the
// server's (500).
func statusPageCreateRefused(err error) bool {
	if errors.Is(err, store.ErrStatusPageProjectNotFound) {
		return true
	}
	if _, ok := store.IndexEntryTooLarge(err); ok {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "23505", "23503", "22P02":
		return true
	}
	return false
}

// statusPageAuditTarget names a page in an audit row: "page <slug> · id <id>" — the slug a person
// knows it by, and the id, because a deleted page's slug can be taken again (defect B, iter-0229).
// Built from these two fields only, so the unlisted page's secret token can never reach an audit
// row through it.
func statusPageAuditTarget(sp domain.StatusPage) string {
	return "page " + sp.Slug + " · id " + sp.ID
}

// statusPageCreateAuditTarget is a new page's target: its name, its visibility and, for a page of
// one project, the project's id.
func statusPageCreateAuditTarget(sp domain.StatusPage) string {
	t := statusPageAuditTarget(sp) + " · visibility " + string(sp.Visibility)
	if sp.ProjectID != "" {
		t += " · project " + sp.ProjectID
	}
	return t
}

// statusPageUpdateAuditTarget is an edit's target: the page and what the edit changed — "title"
// (its text is not repeated: the page shows it), "visibility <old> → <new>", or "nothing". The token
// an edit to unlisted mints is implied by the visibility and never named.
func statusPageUpdateAuditTarget(before, after domain.StatusPage) string {
	var changed []string
	if after.Title != before.Title {
		changed = append(changed, "title")
	}
	if after.Visibility != before.Visibility {
		changed = append(changed, "visibility "+string(before.Visibility)+" → "+string(after.Visibility))
	}
	return statusPageAuditTarget(after) + " · changed: " + changedList(changed)
}

// changedList joins the names of changed fields, or says "nothing".
func changedList(changed []string) string {
	if len(changed) == 0 {
		return "nothing"
	}
	return strings.Join(changed, ", ")
}

// getStatusPage returns a status page's configuration (status_page:read).
func (h *Handler) getStatusPage(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, false)
	if !ok {
		return
	}
	p, _ := h.principal(r)
	writeJSON(w, http.StatusOK, statusPageFor(p, sp))
}

// updateStatusPage edits a page's title and/or visibility (org admin). Slug and
// org are immutable. Switching to unlisted mints a token if none exists;
// switching away from unlisted clears it.
func (h *Handler) updateStatusPage(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, true)
	if !ok {
		return
	}
	before := sp
	var body updateStatusPageRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Title != nil {
		title, ok := textChange(w, domain.TextFieldTitle, *body.Title, sp.Title, alerttext.NameMax) // FR-044 D3
		if !ok {
			return
		}
		sp.Title = title
	}
	if body.Visibility != nil {
		sp.Visibility = domain.Visibility(*body.Visibility)
	}
	switch {
	case sp.Visibility == domain.VisibilityUnlisted && sp.UnlistedToken == "":
		sp.UnlistedToken = randomToken()
	case sp.Visibility != domain.VisibilityUnlisted:
		sp.UnlistedToken = ""
	}
	if err := sp.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.store.UpdateStatusPage(r.Context(), sp)
	if errors.Is(err, store.ErrNotFound) {
		// Deleted after statusPageAccess read it (defect G, iter-0229).
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "update_status_page", err)
		return
	}
	h.audit(r, updated.OrgID, "statuspage.update", statusPageUpdateAuditTarget(before, updated))
	p, _ := h.principal(r)
	writeJSON(w, http.StatusOK, statusPageFor(p, updated))
}

// deleteStatusPage removes a page and its components (org admin).
func (h *Handler) deleteStatusPage(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, true)
	if !ok {
		return
	}
	if err := h.store.DeleteStatusPage(r.Context(), sp.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Deleted after statusPageAccess read it (defect G, iter-0229).
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "delete_status_page", err)
		return
	}
	h.audit(r, sp.OrgID, "statuspage.delete", statusPageAuditTarget(sp))
	w.WriteHeader(http.StatusNoContent)
}

// listComponents lists a page's components (status_page:read).
func (h *Handler) listComponents(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, false)
	if !ok {
		return
	}
	comps, err := h.store.ListComponentsByPage(r.Context(), sp.ID)
	if err != nil {
		h.serverError(w, "list_components", err)
		return
	}
	writeJSON(w, http.StatusOK, comps)
}

// createComponent adds a component to a page (org admin). A monitor-backed
// component must reference a monitor within the page's organization.
func (h *Handler) createComponent(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, true)
	if !ok {
		return
	}
	var body createComponentRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.MonitorID != "" && !serviceUUIDPattern.MatchString(body.MonitorID) {
		writeError(w, http.StatusBadRequest, "monitor_id must be a UUID")
		return
	}
	if body.ServiceID != "" && !serviceUUIDPattern.MatchString(body.ServiceID) {
		writeError(w, http.StatusBadRequest, "service_id must be a UUID")
		return
	}
	c := domain.Component{
		StatusPageID: sp.ID,
		Name:         body.Name,
		Description:  body.Description,
		GroupName:    body.Group,
		Position:     body.Position,
		MonitorID:    body.MonitorID,
		ServiceID:    body.ServiceID,
		ManualStatus: domain.ComponentStatus(body.ManualStatus),
	}
	if !textWithin(w, domain.TextFieldName, c.Name, alerttext.NameMax) { // FR-044
		return
	}
	// FR-046 D1: the description and the group, as sent.
	if !textWithin(w, domain.FieldDescription, c.Description, domain.ComponentDescriptionMax) ||
		!textWithin(w, domain.FieldGroup, c.GroupName, domain.ComponentGroupMax) {
		return
	}
	if err := c.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.store.CreateComponent(r.Context(), c)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The page existed during authorization but disappeared before the transactional create.
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrComponentBindingNotFound):
		// A binding that does not exist and one that belongs to another organization answer the
		// same: the difference is a cross-tenant existence oracle.
		writeError(w, http.StatusBadRequest, "binding not found")
		return
	case errors.Is(err, store.ErrPageComponentCeiling):
		writeError(w, http.StatusBadRequest, "the page is at its component ceiling")
		return
	case errors.Is(err, store.ErrComponentConversionTarget):
		// A binding outside the page's project, or a dormant pair that cannot share one
		// `source_project`. The store names the reason; repeating it here is what an operator can
		// act on, and the alternative was the deferred trigger's constraint text.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		// Anything left is infrastructure, and a 400 would tell the caller their request was wrong
		// when it was not. It goes through `serverError`, which logs the cause and answers 500.
		h.serverError(w, "create_component", err)
		return
	}
	h.audit(r, sp.OrgID, "statuspage.component.create", componentAuditTarget(sp, created))
	writeJSON(w, http.StatusCreated, created)
}

// componentAuditTarget names a component in an audit row: "page <slug> · component <id> · <name>".
func componentAuditTarget(sp domain.StatusPage, c domain.Component) string {
	return "page " + sp.Slug + " · component " + c.ID + " · " + c.Name
}

// deleteComponent removes a component (org admin on its page's org).
func (h *Handler) deleteComponent(w http.ResponseWriter, r *http.Request) {
	c, err := h.store.GetComponent(r.Context(), r.PathValue("componentID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_component", err)
		return
	}
	sp, err := h.store.GetStatusPage(r.Context(), c.StatusPageID)
	if errors.Is(err, store.ErrNotFound) {
		// The page was deleted after the component was read (defect G, iter-0229).
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_status_page", err)
		return
	}
	p, _ := h.principal(r)
	if !p.InOrg(sp.OrgID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !p.Can(authz.ActionOrgManage, sp.OrgID, "") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := h.store.DeleteComponent(r.Context(), c.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Deleted, or its page deleted, after it was read (defect G, iter-0229).
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "delete_component", err)
		return
	}
	h.audit(r, sp.OrgID, "statuspage.component.delete", componentAuditTarget(sp, c))
	w.WriteHeader(http.StatusNoContent)
}

// renderStatusPageAuthed renders a page for an authenticated org member, at any
// visibility.
func (h *Handler) renderStatusPageAuthed(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, false)
	if !ok {
		return
	}
	h.writeStatusPageRender(w, r, sp, false) // authed preview: full detail
}

// renderStatusPagePublic renders a page without a session, enforcing visibility:
// public is served to anyone, unlisted requires the matching ?token=, and
// internal pages are hidden (404).
func (h *Handler) renderStatusPagePublic(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.publicStatusPage(w, r)
	if !ok {
		return
	}
	// §15.0's rate bound: a few seconds of shared bytes, keyed to the exact access shape so an
	// unlisted page's render is unreachable without its token — and COALESCED, so N simultaneous
	// cold requests cost ONE render rather than N ([318] P1-2).
	key := statusPageCacheKey(cacheRender, sp, true, r.URL.Query().Get("token"))
	body, hit, err := h.renderCache.do(key, func() ([]byte, bool, error) {
		rec := &bufferedResponse{header: http.Header{}, status: http.StatusOK}
		h.writeStatusPageRender(rec, r, sp, true) // public: strip internal ids
		// ONLY a successful render is cached. A 503 over the safe limit or a 500 must be
		// re-derived, or one bad moment would be served for the whole TTL.
		return rec.bytesWithStatus(), rec.status == http.StatusOK, nil
	})
	if err != nil {
		h.serverError(w, "render_status_page", err)
		return
	}
	writeBufferedResponse(w, body, hit)
}

// publicStatusPage resolves the slug and applies the public visibility gate, for every public
// route that serves a page's content (the render and the incident history, §13.4): public is
// served to anyone, unlisted only with the matching ?token=, internal and anything else is 404.
func (h *Handler) publicStatusPage(w http.ResponseWriter, r *http.Request) (domain.StatusPage, bool) {
	sp, err := h.store.GetStatusPageBySlug(r.Context(), r.PathValue("slug"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.StatusPage{}, false
	}
	if err != nil {
		h.serverError(w, "get_status_page_by_slug", err)
		return domain.StatusPage{}, false
	}
	switch sp.Visibility {
	case domain.VisibilityPublic:
		return sp, true
	case domain.VisibilityUnlisted:
		if tok := r.URL.Query().Get("token"); tok != "" && tok == sp.UnlistedToken {
			return sp, true
		}
	}
	writeError(w, http.StatusNotFound, "not found")
	return domain.StatusPage{}, false
}

// dayPoint is one day of a component's 90-day availability strip.
type dayPoint struct {
	Day           string  `json:"day"` // YYYY-MM-DD (UTC)
	UptimePercent float64 `json:"uptime_percent"`
	Total         int64   `json:"total"`
}

type componentView struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Group       string                 `json:"group,omitempty"`
	Description string                 `json:"description,omitempty"`
	Status      domain.ComponentStatus `json:"status"`
	Uptime90d   *float64               `json:"uptime_90d,omitempty"`
	Daily       []dayPoint             `json:"daily,omitempty"`
	// The three fields below are AUTHENTICATED-only enrichment (§15.0): `source` is internal
	// topology, and `reason` / `unavailable` are operator diagnostics. A public page states what
	// is true about the service, never how cerbix is wired or which of its reads failed.
	Source domain.ComponentSource `json:"source,omitempty"`
	Reason string                 `json:"reason,omitempty"`
	// Unavailable marks a component whose state could not be READ (invariant 71a), as opposed to
	// one whose measurement is genuinely absent. PUBLIC: a failed read that looked like a calm
	// value would be the quiet lie this whole phase exists to remove.
	Unavailable bool `json:"unavailable,omitempty"`
	// UptimeWithheld names why `uptime_90d` is absent — insufficient history, a storage gap, zero
	// decidable time, coverage below the minimum, or facts spanning definition revisions. PUBLIC,
	// because a missing number without its reason is indistinguishable from a number nobody
	// bothered to compute (§11.2/§11.3).
	UptimeWithheld string `json:"withheld_reason,omitempty"`
	// UptimeSince is the UTC day `uptime_90d`'s data starts when the 90-day window is incomplete.
	// PUBLIC, for the same reason as `withheld_reason`: a number that names a window must not
	// claim more history than it has (D-0268).
	UptimeSince *time.Time `json:"uptime_since,omitempty"`
}

type statusPageRender struct {
	Slug       string            `json:"slug"`
	Title      string            `json:"title"`
	Visibility domain.Visibility `json:"visibility"`
	// Summary is the worst MEASURED status, unchanged in name and type so every shipped client
	// keeps parsing it. SummaryState and Unmeasured are the halves it cannot express: a page can
	// be operational AND partly unmeasured, and those two facts must not be merged (invariant 67).
	Summary         domain.ComponentStatus  `json:"summary"`
	SummaryState    domain.PageSummaryState `json:"summary_state"`
	Unmeasured      int                     `json:"unmeasured_count"`
	Components      []componentView         `json:"components"`
	ActiveIncidents []incidentDetailView    `json:"active_incidents"`
	RecentIncidents []incidentDetailView    `json:"recent_incidents"`
	// RecentIncidentsMore says the 90-day window holds more past incidents than RecentIncidents
	// carries; the rest are served by the incident history (func-status-pages-incidents.md §13.3).
	RecentIncidentsMore bool                       `json:"recent_incidents_more"`
	Maintenance         []domain.MaintenanceWindow `json:"maintenance"`
	UpdatedAt           time.Time                  `json:"updated_at"`
}

// incidentDetailView is an incident enriched for the status page: its full
// timeline (updates), plus the published postmortem when one exists (resolved
// incidents only). Used for both active and past incidents so each can expand.
type incidentDetailView struct {
	domain.Incident
	AffectedComponentIDs []string                `json:"affected_component_ids"`
	Updates              []domain.IncidentUpdate `json:"updates"`
	Postmortem           *domain.Postmortem      `json:"postmortem,omitempty"`
}

type affectedComponentIndex struct {
	byMonitor map[string][]string
	byService map[string][]string
}

// newAffectedComponentIndex scans the page's rendered components once. Component.Source is the
// discriminator: dormant monitor/service columns must not create a second relation after a
// component conversion. Input order owns display order; the per-anchor seen sets guard duplicate
// component rows without changing that order.
func newAffectedComponentIndex(comps []domain.Component) affectedComponentIndex {
	index := affectedComponentIndex{
		byMonitor: make(map[string][]string),
		byService: make(map[string][]string),
	}
	seenMonitor := make(map[string]map[string]struct{})
	seenService := make(map[string]map[string]struct{})
	appendUnique := func(values map[string][]string, seen map[string]map[string]struct{}, anchor, componentID string) {
		if anchor == "" || componentID == "" {
			return
		}
		if seen[anchor] == nil {
			seen[anchor] = make(map[string]struct{})
		}
		if _, ok := seen[anchor][componentID]; ok {
			return
		}
		seen[anchor][componentID] = struct{}{}
		values[anchor] = append(values[anchor], componentID)
	}
	for _, component := range comps {
		switch component.Source {
		case domain.ComponentSourceMonitor:
			appendUnique(index.byMonitor, seenMonitor, component.MonitorID, component.ID)
		case domain.ComponentSourceService:
			appendUnique(index.byService, seenService, component.ServiceID, component.ID)
		}
	}
	return index
}

// affectedComponentIDs returns page-local public component identifiers for the incident's one
// canonical anchor. Service wins if malformed stored data carries both anchors.
func (index affectedComponentIndex) affectedComponentIDs(in domain.Incident) []string {
	var ids []string
	switch {
	case in.ServiceID != "":
		ids = index.byService[in.ServiceID]
	case in.MonitorID != "":
		ids = index.byMonitor[in.MonitorID]
	}
	if ids == nil {
		return []string{}
	}
	return ids
}

// enrichIncidents attaches each incident's update timeline, and (when
// withPostmortem) its published postmortem. N+1 is fine: the status page shows
// few incidents (active now, resolved over 90 days).
func (h *Handler) enrichIncidents(w http.ResponseWriter, r *http.Request, incs []domain.Incident, componentIndex affectedComponentIndex, withPostmortem, public bool) ([]incidentDetailView, bool) {
	ctx := r.Context()
	out := make([]incidentDetailView, 0, len(incs))
	if len(incs) == 0 {
		return out, true
	}
	// TWO statements for the whole list, not two per incident ([318] P1-1). A page with fifty
	// resolved incidents used to cost a hundred round trips on an unauthenticated surface.
	ids := make([]string, 0, len(incs))
	for _, in := range incs {
		ids = append(ids, in.ID)
	}
	timelines, err := h.store.IncidentTimelines(ctx, ids)
	if err != nil {
		h.serverError(w, "list_incident_updates", err)
		return nil, false
	}
	postmortems := map[string]domain.Postmortem{}
	if withPostmortem {
		if postmortems, err = h.store.PostmortemsForIncidents(ctx, ids); err != nil {
			h.serverError(w, "get_postmortem", err)
			return nil, false
		}
	}
	for _, in := range incs {
		affected := componentIndex.affectedComponentIDs(in)
		updates := timelines[in.ID]
		var pm *domain.Postmortem
		if got, ok := postmortems[in.ID]; ok {
			pm = &got
		}
		// On the public endpoint, strip internal ids / actors from the incident AND its timeline
		// updates + postmortem before they leave the server to an unauthenticated viewer (each
		// carried its own id, incident id, and author UUID). The updates are COPIED first: they
		// come from a shared map now, and redacting in place would mutate what another call sees.
		if public {
			in = in.PublicRedacted()
			red := make([]domain.IncidentUpdate, len(updates))
			for i, u := range updates {
				red[i] = u.PublicRedacted()
			}
			updates = red
			if pm != nil {
				redPM := pm.PublicRedacted()
				pm = &redPM
			}
		}
		out = append(out, incidentDetailView{
			Incident:             in,
			AffectedComponentIDs: affected,
			Updates:              updates,
			Postmortem:           pm,
		})
	}
	return out, true
}

// bufferedResponse captures a render so the SAME bytes can be served and shared. Computing the
// view twice, or caching a struct a later handler could mutate, would let the two diverge.
type bufferedResponse struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (b *bufferedResponse) Header() http.Header { return b.header }
func (b *bufferedResponse) WriteHeader(s int)   { b.status = s }
func (b *bufferedResponse) Write(p []byte) (int, error) {
	return b.body.Write(p)
}

// bytesWithStatus packs the status ahead of the body, so a coalesced waiter reproduces the whole
// response — a refusal shared as a 200 would be worse than no coalescing at all.
func (b *bufferedResponse) bytesWithStatus() []byte {
	out := make([]byte, 0, b.body.Len()+4)
	out = append(out, byte(b.status>>8), byte(b.status))
	return append(out, b.body.Bytes()...)
}

// writeBufferedResponse unpacks what the cache stored and writes it, marking a served-from-cache
// answer so operators (and the tests) can tell the two apart.
func writeBufferedResponse(w http.ResponseWriter, packed []byte, hit bool) {
	status, body := http.StatusOK, packed
	if len(packed) >= 2 {
		status, body = int(packed[0])<<8|int(packed[1]), packed[2:]
	}
	w.Header().Set("Content-Type", "application/json")
	if hit {
		w.Header().Set("X-Cerbix-Cache", "hit")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeStatusPageRender assembles and writes a page's public view: each
// component's derived status and 90-day uptime, the worst-of summary, and the
// unresolved incidents across the projects the components draw from.
func (h *Handler) writeStatusPageRender(w http.ResponseWriter, r *http.Request, sp domain.StatusPage, public bool) {
	ctx := r.Context()
	comps, ok := h.pageComponents(w, r, sp, public)
	if !ok {
		return
	}
	now := time.Now()
	win90, _ := sla.WindowByName("90d")
	resolved, err := h.resolveComponents(ctx, comps, true)
	if err != nil {
		h.serverError(w, "resolve_components", err)
		return
	}
	views := make([]componentView, 0, len(comps))
	for _, c := range comps {
		res := resolved[c.ID]
		view := componentView{
			ID: c.ID, Name: c.Name, Group: c.GroupName, Description: c.Description,
			Status: res.Status, Uptime90d: res.Uptime90d, Daily: res.Daily,
		}
		// `unavailable` is PUBLIC (§15.0, invariant 71a): it says our own read failed, which is a
		// statement about cerbix and not about the customer's topology. Without it, a failed read
		// would be byte-identical to the calm "no data" — the exact confusion that invariant
		// forbids. `withheld_reason` is public for the same reason a missing number always carries
		// one; `source` and `reason` stay authenticated, because those describe internal wiring.
		view.Unavailable = res.Unavailable
		view.UptimeWithheld = res.UptimeWithheld
		view.UptimeSince = res.UptimeSince
		if !public {
			view.Source = c.Source
			view.Reason = res.Reason
		}
		views = append(views, view)
	}
	summary := summarize(comps, resolved)

	// Active incidents, resolved-incident history (last 90 days), and active or upcoming
	// maintenance — for ALL the page's projects in two statements and one, not per project. The
	// per-project loop made an unauthenticated render O(projects), which is the same amplification
	// the component projections had to remove ([318] P1-1).
	// ONE owner for the page's project set (D-0180), the same call the feed and the subscriber
	// inverse derive from. This used to be rebuilt here from the resolved components, which is how
	// three surfaces came to disagree — and rebuilding it "the same way" is not a single owner: the
	// review's mutation removing the own-project arm from this loop left every API test green,
	// because nothing here was asking the owner anything.
	projects, err := h.store.StatusPageProjectIDs(ctx, sp.ID)
	if err != nil {
		h.serverError(w, "status_page_projects", err)
		return
	}
	sort.Strings(projects) // deterministic argument order, so two identical pages issue identical SQL
	historyCutoff := now.Add(-win90.Duration)
	incidents, err := h.store.IncidentsForPage(ctx, projects, historyCutoff, now, pastIncidentsOnPage)
	if err != nil {
		h.serverError(w, "page_incidents", err)
		return
	}
	active, recent := incidents.Active, incidents.Recent
	maints, err := h.store.MaintenanceForPage(ctx, projects, now)
	if err != nil {
		h.serverError(w, "page_maintenance", err)
		return
	}

	// Both lists arrive ordered from SQL (resolved DESC, starts_at ASC); re-sorting here would be
	// a second ordering owner that could drift from the one the query states.

	// Enrich incidents so each can expand: active ones show their timeline
	// (latest update inline), past ones their timeline + postmortem.
	componentIndex := newAffectedComponentIndex(comps)
	activeViews, ok := h.enrichIncidents(w, r, active, componentIndex, false, public)
	if !ok {
		return
	}
	recentViews, ok := h.enrichIncidents(w, r, recent, componentIndex, true, public)
	if !ok {
		return
	}
	// Strip internal project/monitor ids from maintenance windows on the public endpoint.
	if public {
		for i := range maints {
			maints[i] = maints[i].PublicRedacted()
		}
	}

	writeJSON(w, http.StatusOK, statusPageRender{
		Slug:                sp.Slug,
		Title:               sp.Title,
		Visibility:          sp.Visibility,
		Summary:             summary.Status,
		SummaryState:        summary.State,
		Unmeasured:          summary.UnmeasuredCount,
		Components:          views,
		ActiveIncidents:     activeViews,
		RecentIncidents:     recentViews,
		RecentIncidentsMore: incidents.RecentMore,
		Maintenance:         maints,
		UpdatedAt:           sp.UpdatedAt,
	})
}

// pageComponents reads a page's components and enforces the absolute fail-closed public ceiling
// (§15.0, invariant 71b), for the render and the incident history alike. An unauthenticated render
// is the one surface an attacker can amplify for free, so above the bound the page refuses AS A
// WHOLE and names the numbers. A truncated subset would be worse than a refusal: it would look like
// a complete page that happens to be healthy. The AUTHENTICATED view keeps listing everything, so
// the operator can see and fix what the public page cannot serve.
func (h *Handler) pageComponents(w http.ResponseWriter, r *http.Request, sp domain.StatusPage, public bool) ([]domain.Component, bool) {
	comps, err := h.store.ListComponentsByPage(r.Context(), sp.ID)
	if err != nil {
		h.serverError(w, "list_components", err)
		return nil, false
	}
	if public && len(comps) > publicComponentHardCeiling {
		h.logger.Error("status page exceeds the public safe limit",
			slog.String("page", sp.ID), slog.Int("components", len(comps)),
			slog.Int("limit", publicComponentHardCeiling))
		writeError(w, http.StatusServiceUnavailable, fmt.Sprintf(
			"status_page_over_safe_limit: this page has %d components, above the public limit of %d",
			len(comps), publicComponentHardCeiling))
		return nil, false
	}
	return comps, true
}

// randomToken returns a 128-bit hex token for unlisted status pages.
func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error()) // fail closed — never issue a predictable token
	}
	return hex.EncodeToString(b)
}

// listSubscribers returns a page's subscribers, confirmed and pending alike
// (org admin) — the owner-facing view of who receives incident emails.
func (h *Handler) listSubscribers(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, true)
	if !ok {
		return
	}
	subs, err := h.store.ListSubscribersByPage(r.Context(), sp.ID)
	if err != nil {
		h.serverError(w, "list_subscribers", err)
		return
	}
	writeJSON(w, http.StatusOK, subs)
}

// deleteSubscriber removes a subscriber from a page (org admin).
func (h *Handler) deleteSubscriber(w http.ResponseWriter, r *http.Request) {
	sp, ok := h.statusPageAccess(w, r, true)
	if !ok {
		return
	}
	if err := h.store.DeleteSubscriber(r.Context(), sp.ID, r.PathValue("subscriberID")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "delete_subscriber", err)
		return
	}
	h.audit(r, sp.OrgID, "subscriber.remove", "page "+sp.Slug)
	w.WriteHeader(http.StatusNoContent)
}
