package api

import (
	"errors"
	"net/http"
	"sort"
	"strconv"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// projectAccess loads a project and checks the principal may act on it. It
// writes 404 (hidden) or 403 and returns ok=false on failure.
func (h *Handler) projectAccess(w http.ResponseWriter, r *http.Request, projectID string, action authz.Action) (domain.Project, bool) {
	p, _ := h.principal(r)
	proj, err := h.store.GetProject(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.Project{}, false
	}
	if err != nil {
		h.serverError(w, "get_project", err)
		return domain.Project{}, false
	}
	if !p.VisibleProject(proj.OrgID, proj.ID) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.Project{}, false
	}
	if !p.Can(action, proj.OrgID, proj.ID) {
		writeError(w, http.StatusForbidden, "forbidden")
		return domain.Project{}, false
	}
	return proj, true
}

// monitorAccess loads a monitor and its project, then checks access. It returns
// the project too so callers can make role-aware decisions (e.g. whether to reveal
// the push token) without re-fetching it.
func (h *Handler) monitorAccess(w http.ResponseWriter, r *http.Request, action authz.Action) (domain.Monitor, domain.Project, bool) {
	mon, err := h.store.GetMonitor(r.Context(), r.PathValue("monitorID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return domain.Monitor{}, domain.Project{}, false
	}
	if err != nil {
		h.serverError(w, "get_monitor", err)
		return domain.Monitor{}, domain.Project{}, false
	}
	proj, ok := h.projectAccess(w, r, mon.ProjectID, action)
	if !ok {
		return domain.Monitor{}, domain.Project{}, false
	}
	return mon, proj, true
}

// principalCan reports whether the request's principal may perform action on the
// given org/project — a non-erroring predicate (unlike projectAccess, which writes
// a 403). Used for role-aware response shaping.
func (h *Handler) principalCan(r *http.Request, action authz.Action, orgID, projectID string) bool {
	p, ok := h.principal(r)
	return ok && p.Can(action, orgID, projectID)
}

func (h *Handler) listMonitors(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectRead)
	if !ok {
		return
	}
	// The reader is chosen AFTER the authorization decision and never inferred from the
	// request (FR-028 D4): a writer's list decrypts the scenario, a viewer's never touches it.
	canWrite := h.principalCan(r, authz.ActionProjectWrite, proj.OrgID, proj.ID)
	list := h.store.ListMonitorsByProject
	if canWrite {
		list = h.store.ListMonitorsByProjectForWriter
	}
	monitors, err := list(r.Context(), proj.ID)
	if err != nil {
		h.serverError(w, "list_monitors", err)
		return
	}
	ids := make([]string, len(monitors))
	for i := range monitors {
		ids[i] = monitors[i].ID
	}
	prov, perr := h.store.MonitorProvenanceBatch(r.Context(), ids)
	if perr != nil {
		h.serverError(w, "list_monitors_provenance", perr)
		return
	}
	out := make([]monitorWithMgmt, len(monitors))
	for i := range monitors {
		m := monitors[i].Redacted() // never return secret config to the client
		if !canWrite {
			m = m.WithoutPushToken()        // viewers must not get the push bearer token
			m = m.WithoutWriterOnlyConfig() // ...nor the scenario, which may carry one (FR-028)
		}
		fm, ok := prov[monitors[i].ID]
		out[i] = monitorWithMgmt{Monitor: m, Management: mgmtFor(fm, ok)}
	}
	writeJSON(w, http.StatusOK, out)
}

// managementDTO is the read-only source-provenance block on monitor responses (spec §15).
// Tenant-safe: the path is relative, never an absolute filesystem path.
type managementDTO struct {
	Source   string `json:"source"` // "file" | "ui"
	Provider string `json:"provider,omitempty"`
	UID      string `json:"uid,omitempty"`
	Path     string `json:"path,omitempty"`
	ReadOnly bool   `json:"read_only"`
}

// monitorWithMgmt is a monitor response carrying its management provenance. domain.Monitor's
// JSON fields promote to the top level; `management` is added alongside.
type monitorWithMgmt struct {
	domain.Monitor
	Management managementDTO `json:"management"`
	// Delegation is FR-021 §16.1 seen from the monitor's side: which of its own alerts are being
	// delivered by a service instead, and who that service is. Present only on the detail, and
	// best-effort — a lookup that cannot conclude leaves it absent rather than claiming the monitor
	// pages for itself, which is a different statement from "we could not check".
	Delegation *monitorDelegationView `json:"delegation,omitempty"`
}

// monitorDelegationView keeps the two signals apart, because they are delegated apart: a service can
// be replacing this monitor's DOWN transitions while its budget signal is held, and a monitor page
// that said "delegated" without saying WHICH would be worse than saying nothing.
type monitorDelegationView struct {
	Live monitorSignalDelegationView `json:"live"`
	Burn monitorSignalDelegationView `json:"burn"`
}

type monitorSignalDelegationView struct {
	// Delegated is true only while this monitor's alerts for that signal are actually withheld.
	Delegated bool `json:"delegated"`
	// Owners are the services covering it, by slug and name — the chip's text.
	Owners []delegationOwnerView `json:"owners,omitempty"`
	// Reason says why NOT, and it is never empty when Delegated is false: "why is this monitor
	// still paging" is the question this block exists to answer.
	Reason string `json:"reason,omitempty"`
}

type delegationOwnerView struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

func newMonitorDelegationView(d store.MonitorDelegation) monitorDelegationView {
	sig := func(v store.DelegationVerdict) monitorSignalDelegationView {
		out := monitorSignalDelegationView{Delegated: v.Suppress(), Reason: v.FailOpenReason}
		for _, o := range v.Owners {
			out.Owners = append(out.Owners, delegationOwnerView{ID: o.ServiceID, Slug: o.Slug, Name: o.Name})
		}
		return out
	}
	return monitorDelegationView{Live: sig(d.Live), Burn: sig(d.Burn)}
}

// mgmtFor builds the provenance block: a provider row means file-managed/read-only; its
// absence means an ordinary UI/API monitor.
func mgmtFor(fm store.FileManagement, ok bool) managementDTO {
	if !ok {
		return managementDTO{Source: "ui"}
	}
	return managementDTO{Source: "file", Provider: fm.Provider, UID: fm.UID, Path: fm.SourcePath, ReadOnly: true}
}

type regionView struct {
	Name string `json:"name"`
	Live bool   `json:"live"` // has an active worker (consumer on checks.jobs.<name>)
}

// listRegions returns the worker-pool regions for the monitor form's region picker:
// the regions already in use (always incl. core) unioned with regions that have a
// live worker (from RabbitMQ), each flagged with its live status. Any authenticated
// caller may read it (regions are instance-wide infra labels, not tenant data).
func (h *Handler) listRegions(w http.ResponseWriter, r *http.Request) {
	inUse, err := h.store.ListRegions(r.Context())
	if err != nil {
		h.serverError(w, "list_regions", err)
		return
	}
	live := map[string]bool{}
	if h.liveRegions != nil {
		if l, lerr := h.liveRegions.LiveJobRegions(r.Context()); lerr == nil {
			live = l
		} else {
			h.logger.Warn("live_regions_unavailable", "error", lerr.Error())
		}
	}
	seen := map[string]bool{}
	out := []regionView{}
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, regionView{Name: name, Live: live[name]})
	}
	for _, n := range inUse {
		add(n) // already sorted, core first
	}
	// Live-only regions (a worker up before any monitor is assigned), appended sorted.
	liveOnly := make([]string, 0, len(live))
	for n := range live {
		if !seen[n] {
			liveOnly = append(liveOnly, n)
		}
	}
	sort.Strings(liveOnly)
	for _, n := range liveOnly {
		add(n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"regions": out})
}

// testMonitor runs a one-off probe against a monitor spec (before it is saved) and
// returns the result. The probe is dispatched to a worker in the spec's region, so a
// geo target is tested from its own region rather than from core. If no worker in that
// region answers, it returns 502. Push/composite monitors are not testable.
func (h *Handler) testMonitor(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	if h.tester == nil {
		writeError(w, http.StatusNotImplemented, "probing is not available in this deployment")
		return
	}
	var body struct {
		Type            string            `json:"type"`
		Target          string            `json:"target"`
		Method          string            `json:"method"`
		Region          string            `json:"region"`
		TimeoutSeconds  int               `json:"timeout_seconds"`
		IntervalSeconds int               `json:"interval_seconds"`
		Conditions      []string          `json:"conditions"`
		Config          map[string]string `json:"config"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	interval := body.IntervalSeconds
	if interval <= 0 {
		interval = 60 // irrelevant to a one-off probe, but domain validation wants it positive
	}
	timeout := body.TimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	m := domain.Monitor{
		ProjectID: proj.ID, Name: "probe-test", Type: domain.MonitorType(body.Type), Target: body.Target,
		Method: body.Method, Region: body.Region, IntervalSeconds: interval, TimeoutSeconds: timeout, Retries: 0,
		Conditions: body.Conditions, Config: body.Config,
		// Delivery hysteresis is not part of a probe, so the body above does not decode it — a
		// recovery_threshold here is an unknown field and a 400 (FR-043 §4.5, I16). The monitor
		// built for the probe still has to pass Validate, which refuses 0.
		RecoveryThreshold: 1,
	}
	m.Normalize()
	if domain.CredentialedType(m.Type) {
		if !h.secretsEnabled && m.Config["password_ref"] != "" {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		prepared, err := domain.PrepareCredentialSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		m.Config = prepared
	} else if domain.HasTypedSettings(m.Type) {
		// A plain typed schema (websocket tls_skip_verify, sec-hardening-2 H-2): validated as strictly
		// as the file provider does.
		prepared, err := domain.PrepareTypedSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		m.Config = prepared
	}
	if m.Type == domain.MonitorPush || m.Type == domain.MonitorComposite {
		writeError(w, http.StatusBadRequest, "this monitor type cannot be tested")
		return
	}
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// FR-028 stage 2, D10: this path builds an UNSAVED monitor and hands it to the tester,
	// which wraps it in an ordinary generation-1 job — so a scenario binding would travel as
	// the literal text `{{secret:name}}` and the probe would authenticate with a placeholder.
	// One fail-closed contract, stated rather than discovered: a scenario carrying bindings
	// is not testable before it is saved, and the response says which binding and why. A
	// literal is already refused by Validate above, on this surface like every other.
	if refs := domain.ScenarioSecretRefKeys(m.Config); len(refs) > 0 {
		binding, _ := domain.ScenarioBindingFromRefKey(refs[0])
		writeError(w, http.StatusBadRequest,
			"save the monitor before testing it: the secret binding "+binding+" is resolved from the project inventory at dispatch, and this path has no envelope to carry it")
		return
	}
	// A CANARY binding is the same contract and had no such rule, which is the sibling of the
	// nomination defect this iteration repairs (iter-0180, D-0248): `MaterializeTestExecutionConfig`
	// returns a generation-1 job for any type `CredentialedType` reports false for, and that is
	// false for `async_canary`. So a canary declaring a binding reached the tester with no envelope
	// to resolve it — refused far away at the executor gate, with a message about a missing field
	// rather than the one an operator can act on. Same fail-closed answer as the scenario half,
	// given here where the reason is known.
	if refs := domain.CanarySecretRefKeys(m.Config); len(refs) > 0 {
		binding, _ := domain.CanaryBindingFromRefKey(refs[0])
		writeError(w, http.StatusBadRequest,
			"save the monitor before testing it: the workflow binding "+binding+" is resolved from the project inventory at dispatch, and this path has no envelope to carry it")
		return
	}
	hb, err := h.tester.RunTest(r.Context(), m)
	if err != nil {
		// No worker in the target region (or the RPC failed): the probe result is
		// unknown, not "down" — surface it distinctly so the operator can bring up a
		// worker rather than mistaking it for a target outage.
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"up": hb.Up, "latency_ms": hb.LatencyMS, "code": hb.Code, "msg": hb.Msg,
	})
}

func (h *Handler) createMonitor(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	var body struct {
		Name               string            `json:"name"`
		Description        string            `json:"description"` // FR-030, optional, ≤ 200 code points
		Type               string            `json:"type"`
		Target             string            `json:"target"`
		Method             string            `json:"method"`
		IntervalSeconds    int               `json:"interval_seconds"`
		TimeoutSeconds     int               `json:"timeout_seconds"`
		Retries            *int              `json:"retries"` // nil = instance default; 0 is a real value
		FailureThreshold   int               `json:"failure_threshold"`
		RecoveryThreshold  *int              `json:"recovery_threshold"`       // nil = 1; 0 is refused by Validate, not defaulted (FR-043)
		ConfirmInterval    *int              `json:"confirm_interval_seconds"` // nil = default 10; 0 = off
		RenotifySeconds    *int              `json:"renotify_seconds"`         // nil = instance default; 0 = never re-notify
		GraceSeconds       int               `json:"grace_seconds"`
		Conditions         []string          `json:"conditions"`
		Tags               []string          `json:"tags"`
		Region             string            `json:"region"`
		Config             map[string]string `json:"config"`
		Enabled            *bool             `json:"enabled"`
		AutoIncident       *bool             `json:"auto_incident"`
		EscalationPolicyID string            `json:"escalation_policy_id"`
		DependsOn          []string          `json:"depends_on"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	// Apply instance-wide monitor defaults for any omitted field.
	def := domain.MonitorDefaults{IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, AutoIncident: true}
	if h.settings != nil {
		def = h.settings.MonitorDefaults()
	}
	if body.IntervalSeconds == 0 {
		body.IntervalSeconds = def.IntervalSeconds
	}
	if body.TimeoutSeconds == 0 {
		body.TimeoutSeconds = def.TimeoutSeconds
	}
	// Pointer-typed so an explicit 0 survives (0 retries / never re-notify are
	// real choices, unlike the zero-sentinel int fields above).
	retries := def.Retries
	if body.Retries != nil {
		retries = *body.Retries
	}
	if body.FailureThreshold == 0 {
		body.FailureThreshold = def.FailureThreshold
	}
	renotify := def.RenotifySeconds
	if body.RenotifySeconds != nil {
		renotify = *body.RenotifySeconds
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	autoIncident := def.AutoIncident // instance default; opt out per monitor
	if body.AutoIncident != nil {
		autoIncident = *body.AutoIncident
	}
	confirmInterval := 10 // accelerated confirmation-phase default; explicit 0 disables
	if body.ConfirmInterval != nil {
		confirmInterval = *body.ConfirmInterval
	}
	// FR-043 §4.5: this decoder is the one place an absent recovery_threshold becomes 1. An explicit
	// value — 0 included — is copied verbatim, and Validate below refuses it outside 1..10 or above 1
	// on push and composite (D3, D8). Nothing downstream clamps, and there is no instance default
	// (D12).
	recoveryThreshold := 1
	if body.RecoveryThreshold != nil {
		recoveryThreshold = *body.RecoveryThreshold
	}
	m := domain.Monitor{
		ProjectID:              proj.ID,
		Name:                   body.Name,
		Description:            body.Description,
		Type:                   domain.MonitorType(body.Type),
		Target:                 body.Target,
		Method:                 body.Method,
		IntervalSeconds:        body.IntervalSeconds,
		TimeoutSeconds:         body.TimeoutSeconds,
		Retries:                retries,
		FailureThreshold:       body.FailureThreshold,
		RecoveryThreshold:      recoveryThreshold,
		ConfirmIntervalSeconds: confirmInterval,
		RenotifySeconds:        renotify,
		GraceSeconds:           body.GraceSeconds,
		Conditions:             body.Conditions,
		Tags:                   body.Tags,
		Region:                 body.Region,
		Config:                 body.Config,
		Enabled:                enabled,
		AutoIncident:           autoIncident,
		EscalationPolicyID:     body.EscalationPolicyID,
	}
	m.Normalize()
	if !textWithin(w, domain.TextFieldName, m.Name, alerttext.NameMax) { // FR-044, stored as sent
		return
	}
	if domain.CredentialedType(m.Type) {
		if !h.secretsEnabled && m.Config["password_ref"] != "" {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		prepared, err := domain.PrepareCredentialSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		m.Config = prepared
	} else if domain.HasTypedSettings(m.Type) {
		// A plain typed schema (websocket tls_skip_verify, sec-hardening-2 H-2): validated as strictly
		// as the file provider does.
		prepared, err := domain.PrepareTypedSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		m.Config = prepared
	}
	// Push monitors are passive: give them a secret token for their heartbeat URL.
	if m.Type == domain.MonitorPush {
		m.PushToken = generatePushToken()
	}
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !h.compositeChildrenOK(w, r, m, proj.ID) {
		return
	}
	if !h.escalationPolicyInProject(w, r, m.EscalationPolicyID, proj.ID) {
		return
	}
	p, _ := h.principal(r) // projectAccess above already required one
	created, err := h.store.CreateMonitorByPrincipal(r.Context(), m, auditActor(p))
	if err != nil {
		if errors.Is(err, store.ErrSecretsFeatureDisabled) {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		var missing store.SecretRefNotFoundError
		if errors.As(err, &missing) {
			writeError(w, http.StatusBadRequest, missing.Error())
			return
		}
		h.serverError(w, "create_monitor", err)
		return
	}
	if len(body.DependsOn) > 0 {
		if !h.applyDependencies(w, r, &created, proj.ID, body.DependsOn) {
			// Keep the create atomic from the client's view: roll the monitor back. Audited as the
			// same principal's delete — the trail shows a create and a delete, which is what happened.
			_ = h.store.DeleteMonitorByPrincipal(r.Context(), created.ID, auditActor(p))
			return
		}
	}
	h.logEvent(r, "monitor_created", "monitor_id", created.ID, "name", created.Name, "type", string(created.Type), "project_id", created.ProjectID)
	writeJSON(w, http.StatusCreated, created.Redacted())
}

// applyDependencies replaces a monitor's parent set, translating the store's
// typed graph errors into 400s. On success it refreshes m.DependsOn.
func (h *Handler) applyDependencies(w http.ResponseWriter, r *http.Request, m *domain.Monitor, projectID string, parents []string) bool {
	err := h.store.ReplaceMonitorDependencies(r.Context(), m.ID, projectID, parents)
	switch {
	case errors.Is(err, store.ErrDependencyCycle):
		writeError(w, http.StatusBadRequest, "dependencies would create a cycle")
		return false
	case errors.Is(err, store.ErrDependencyForeign):
		writeError(w, http.StatusBadRequest, "dependencies must be other monitors of the same project")
		return false
	case err != nil:
		h.serverError(w, "replace_dependencies", err)
		return false
	}
	m.DependsOn = dedupeIDs(parents)
	return true
}

// dedupeIDs mirrors the store's normalization for the response body.
func dedupeIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// compositeChildrenOK verifies a composite monitor's children all exist within
// the same project (tenant isolation). A no-op for non-composite monitors.
func (h *Handler) compositeChildrenOK(w http.ResponseWriter, r *http.Request, m domain.Monitor, projectID string) bool {
	if m.Type != domain.MonitorComposite {
		return true
	}
	for _, id := range m.ChildIDs() {
		child, err := h.store.GetMonitor(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && child.ProjectID != projectID) {
			writeError(w, http.StatusBadRequest, "composite child is not a monitor in this project")
			return false
		}
		if err != nil {
			h.serverError(w, "get_child_monitor", err)
			return false
		}
	}
	return true
}

func (h *Handler) getMonitor(w http.ResponseWriter, r *http.Request) {
	mon, proj, ok := h.monitorAccess(w, r, authz.ActionProjectRead)
	if !ok {
		return
	}
	out := mon.Redacted()
	// The push token is a bearer capability — reveal it only to a caller who can
	// write the monitor; a read-only viewer must not be able to forge heartbeats. The
	// synthetic scenario is the same shape of question and gets the same answer: it may hold
	// a credential until FR-028 stage 2, so a viewer does not receive it, and a writer reads
	// it through the writer-mode store call rather than through a decryption this handler
	// performs itself (D4 — the mode follows the authorization decision).
	if !h.principalCan(r, authz.ActionProjectWrite, proj.OrgID, proj.ID) {
		out = out.WithoutPushToken()
		out = out.WithoutWriterOnlyConfig()
	} else if writable, werr := h.store.GetMonitorForWriter(r.Context(), mon.ID); werr == nil {
		writable.PushToken = out.PushToken
		out = writable.Redacted()
	} else if !errors.Is(werr, store.ErrNotFound) {
		h.serverError(w, "get_monitor_for_writer", werr)
		return
	}
	fm, ok, perr := h.store.MonitorProvenance(r.Context(), mon.ID)
	if perr != nil {
		h.serverError(w, "get_monitor_provenance", perr)
		return
	}
	detail := monitorWithMgmt{Monitor: out, Management: mgmtFor(fm, ok)}
	// Best-effort, like the service detail's own blocks: a failed lookup leaves the block absent
	// rather than reporting "not delegated", which would be a claim rather than an absence.
	if d, derr := h.store.MonitorDelegation(r.Context(), mon.ID, proj.ID); derr == nil {
		dv := newMonitorDelegationView(d)
		detail.Delegation = &dv
	} else {
		h.logEvent(r, "monitor_delegation_read_failed", "error", derr.Error())
	}
	writeJSON(w, http.StatusOK, detail)
}

// updateMonitor applies a partial update to a monitor (editor+). Type and
// push_token are immutable; only the provided fields change.
func (h *Handler) updateMonitor(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectWrite)
	if !ok {
		return
	}
	// sec-hardening-3 T-5: Monitor.Validate below runs on the monitor this handler read. Read through
	// the safe reader it lacked the writer-only scenario, so every partial update of a synthetic
	// monitor — the SPA's Pause/Resume among them — answered 400 "config.scenario is required". The
	// principal has just been found able to WRITE this monitor, so it reads what a writer reads; the
	// write-only password stays out either way.
	writable, err := h.store.GetMonitorForWriter(r.Context(), mon.ID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_monitor_for_writer", err)
		return
	}
	mon = writable
	var body struct {
		Name               *string            `json:"name"`
		Description        *string            `json:"description"` // FR-030: omitted = unchanged, "" = cleared
		Target             *string            `json:"target"`
		Method             *string            `json:"method"`
		IntervalSeconds    *int               `json:"interval_seconds"`
		TimeoutSeconds     *int               `json:"timeout_seconds"`
		Retries            *int               `json:"retries"`
		FailureThreshold   *int               `json:"failure_threshold"`
		RecoveryThreshold  *int               `json:"recovery_threshold"` // FR-043: omitted = the stored value
		ConfirmInterval    *int               `json:"confirm_interval_seconds"`
		RenotifySeconds    *int               `json:"renotify_seconds"`
		GraceSeconds       *int               `json:"grace_seconds"`
		Conditions         *[]string          `json:"conditions"`
		Tags               *[]string          `json:"tags"`
		Region             *string            `json:"region"`
		Config             *map[string]string `json:"config"`
		Enabled            *bool              `json:"enabled"`
		AutoIncident       *bool              `json:"auto_incident"`
		EscalationPolicyID *string            `json:"escalation_policy_id"`
		DependsOn          *[]string          `json:"depends_on"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Config != nil {
		// Preserve unchanged secrets: an empty submitted secret keeps the stored one
		// (the client never receives it, so it can't resend it).
		old := mon.Config
		next := *body.Config
		for k := range domain.SecretMonitorConfigKeys {
			if next[k] == "" && old[k] != "" {
				next[k] = old[k]
			}
		}
		mon.Config = next
	}
	if body.Name != nil {
		// FR-044 D3: against the stored name; an old long one is kept when sent back unchanged.
		name, ok := textChange(w, domain.TextFieldName, *body.Name, mon.Name, alerttext.NameMax)
		if !ok {
			return
		}
		mon.Name = name
	}
	if body.Description != nil {
		mon.Description = *body.Description
	}
	if body.Target != nil {
		mon.Target = *body.Target
	}
	if body.Method != nil {
		mon.Method = *body.Method
	}
	if body.IntervalSeconds != nil {
		mon.IntervalSeconds = *body.IntervalSeconds
	}
	if body.TimeoutSeconds != nil {
		mon.TimeoutSeconds = *body.TimeoutSeconds
	}
	if body.Retries != nil {
		mon.Retries = *body.Retries
	}
	if body.FailureThreshold != nil {
		mon.FailureThreshold = *body.FailureThreshold
	}
	// FR-043 §4.5: an omitted recovery_threshold keeps the stored value; an explicit one is copied
	// verbatim and judged by Validate, so raising an existing push or composite above 1 is a 400 (D8).
	// The run counter and the status are not touched by a threshold change (D10).
	if body.RecoveryThreshold != nil {
		mon.RecoveryThreshold = *body.RecoveryThreshold
	}
	if body.ConfirmInterval != nil {
		mon.ConfirmIntervalSeconds = *body.ConfirmInterval
	}
	if body.RenotifySeconds != nil {
		mon.RenotifySeconds = *body.RenotifySeconds
	}
	if body.GraceSeconds != nil {
		mon.GraceSeconds = *body.GraceSeconds
	}
	if body.Conditions != nil {
		mon.Conditions = *body.Conditions
	}
	if body.Tags != nil {
		mon.Tags = *body.Tags
	}
	if body.Region != nil {
		mon.Region = *body.Region
	}
	if body.Enabled != nil {
		mon.Enabled = *body.Enabled
	}
	if body.AutoIncident != nil {
		mon.AutoIncident = *body.AutoIncident
	}
	if body.EscalationPolicyID != nil {
		mon.EscalationPolicyID = *body.EscalationPolicyID
	}
	mon.Normalize()
	if domain.CredentialedType(mon.Type) && body.Config != nil {
		if !h.secretsEnabled && mon.Config["password_ref"] != "" {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		// A PATCH may legitimately omit the credential slot: the value is write-only, so a
		// client that read this monitor back never had it to resend. The store preserves
		// the stored ciphertext in that case; rejecting here made every other setting
		// unreachable without sending `"password": ""` as a placeholder.
		prepared, err := domain.PrepareCredentialSettings(mon.Type, mon.Config, domain.SurfaceAPIUpdate)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		mon.Config = prepared
	} else if domain.HasTypedSettings(mon.Type) && body.Config != nil {
		prepared, err := domain.PrepareTypedSettings(mon.Type, mon.Config, domain.SurfaceAPIUpdate)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		mon.Config = prepared
	}
	if err := mon.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !h.compositeChildrenOK(w, r, mon, mon.ProjectID) {
		return
	}
	if !h.escalationPolicyInProject(w, r, mon.EscalationPolicyID, mon.ProjectID) {
		return
	}
	// Validate + replace the dependency edges before touching the row, so a
	// cycle/foreign parent rejects the whole update with the fields unchanged.
	if body.DependsOn != nil {
		if !h.applyDependencies(w, r, &mon, mon.ProjectID, *body.DependsOn) {
			return
		}
	}
	p, _ := h.principal(r) // monitorAccess above already required one
	// A PATCH without `config` leaves the stored config and its references exactly as they are
	// (sec-hardening-3 T-1d, S20): the settings were not this request's business.
	updated, err := h.store.UpdateMonitorByPrincipal(r.Context(), mon, auditActor(p), body.Config != nil)
	if err != nil {
		if errors.Is(err, store.ErrSecretsFeatureDisabled) {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		var missing store.SecretRefNotFoundError
		if errors.As(err, &missing) {
			writeError(w, http.StatusBadRequest, missing.Error())
			return
		}
		if h.rejectIfManaged(w, r, mon.ID, err) {
			return
		}
		h.serverError(w, "update_monitor", err)
		return
	}
	h.logEvent(r, "monitor_updated", "monitor_id", updated.ID, "name", updated.Name, "enabled", updated.Enabled, "project_id", updated.ProjectID)
	writeJSON(w, http.StatusOK, updated.Redacted())
}

// rejectIfManaged maps store.ErrManagedByFile to 409 with tenant-safe provenance (spec §8):
// a file-managed monitor's declarative fields are read-only through normal CRUD. Returns
// true when it handled the error.
func (h *Handler) rejectIfManaged(w http.ResponseWriter, r *http.Request, monitorID string, err error) bool {
	if !errors.Is(err, store.ErrManagedByFile) {
		return false
	}
	body := map[string]any{"error": "managed_by_file"}
	if fm, ok, perr := h.store.MonitorProvenance(r.Context(), monitorID); perr == nil && ok {
		body["management"] = map[string]any{
			"source": "file", "provider": fm.Provider, "uid": fm.UID,
			"path": fm.SourcePath, "read_only": true,
		}
	}
	writeJSON(w, http.StatusConflict, body)
	return true
}

func (h *Handler) deleteMonitor(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectWrite)
	if !ok {
		return
	}
	p, _ := h.principal(r) // monitorAccess above already required one
	if err := h.store.DeleteMonitorByPrincipal(r.Context(), mon.ID, auditActor(p)); err != nil {
		if h.rejectIfManaged(w, r, mon.ID, err) {
			return
		}
		h.serverError(w, "delete_monitor", err)
		return
	}
	h.logEvent(r, "monitor_deleted", "monitor_id", mon.ID, "name", mon.Name, "project_id", mon.ProjectID)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) listHeartbeats(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectRead)
	if !ok {
		return
	}
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil {
			limit = n
		}
	}
	hbs, err := h.store.ListRecentHeartbeats(r.Context(), mon.ID, limit)
	if err != nil {
		h.serverError(w, "list_heartbeats", err)
		return
	}
	writeJSON(w, http.StatusOK, hbs)
}

// effectiveMonitorDefaults returns the resolved instance defaults (DB → config
// seed → built-ins) for any authenticated user: the monitor form prefills from
// them so Settings → Monitor defaults actually shapes UI-created monitors.
func (h *Handler) effectiveMonitorDefaults(w http.ResponseWriter, r *http.Request) {
	def := domain.MonitorDefaults{IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, AutoIncident: true}
	if h.settings != nil {
		def = h.settings.MonitorDefaults()
	}
	writeJSON(w, http.StatusOK, def)
}
