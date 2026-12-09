package api

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/dispatch"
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
	// The test writes no monitor, but every text of its spec reaches the check executor or the
	// database (a pull region's queued test, a secret named by a reference): a NUL character is the
	// shared 400 before anything else is checked or run, as a create holds it (iter-0232 round 6).
	if !monitorTextsStorable(w, []string{body.Type, body.Target, body.Method, body.Region}, [][]string{body.Conditions}, body.Config) {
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
		h.writeTestConnectionError(w, r, m, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"up": hb.Up, "latency_ms": hb.LatencyMS, "code": hb.Code, "msg": hb.Msg,
	})
}

// monitorCreateBody is what POST …/monitors takes — and each monitor of a multi-region set (POST
// …/monitor-sets, iter-0232 round 5), which is checked exactly as a single create.
type monitorCreateBody struct {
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
	// Optional (iter-0232 round 4, item 7): the channels the new monitor is linked to, written
	// with the monitor in its one transaction.
	NotificationChannelIDs []string `json:"notification_channel_ids"`
}

func (h *Handler) createMonitor(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	var body monitorCreateBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if !h.monitorCreateIDs(w, &body) || !monitorCreateTexts(w, &body) {
		return
	}
	m, links, ok := h.monitorFromCreateBody(w, r, proj, &body, true)
	if !ok {
		return
	}
	p, _ := h.principal(r) // projectAccess above already required one
	// The monitor, its dependency edges, its channel links and its audit record are ONE transaction
	// in the store (iter-0232 round 4, item 7): a parent or a channel that is not the project's — one
	// deleted meanwhile included — is refused there, under its row lock, and nothing is created or
	// audited. There is no second write after the create, and no rollback by DELETE.
	created, err := h.store.CreateMonitorWithLinksByPrincipal(r.Context(), m, links, auditActor(p))
	if err != nil {
		h.writeMonitorCreateError(w, err)
		return
	}
	h.logEvent(r, "monitor_created", "monitor_id", created.ID, "name", created.Name, "type", string(created.Type), "project_id", created.ProjectID)
	writeJSON(w, http.StatusCreated, created.Redacted())
}

// monitorCreateIDs holds the body's ids to the one rule before anything else is checked or created
// (iter-0232 round 3): a malformed one is the rule's 400. A channel id is required wherever it is
// listed: an empty one is malformed too.
func (h *Handler) monitorCreateIDs(w http.ResponseWriter, body *monitorCreateBody) bool {
	return h.optionalIDs(w, &body.EscalationPolicyID) && h.idList(w, body.DependsOn) && h.idList(w, body.NotificationChannelIDs) &&
		h.compositeChildIDs(w, body.Type, body.Config)
}

// monitorTextsStorable holds every text of a monitor's body — the type's own and those its type
// ignores (`method` but on http, `region` on a composite, which Normalize drops) — to the one rule for
// text: a NUL character or bytes that are not UTF-8 are 400 unstorableTextSentence, before any other
// check but the id rule, whatever the type (iter-0232 round 5). Before, an ignored text was dropped
// unrefused, and a NUL in `type` or a region was answered by validation's own sentence.
func monitorTextsStorable(w http.ResponseWriter, scalars []string, lists [][]string, config map[string]string) bool {
	bad := false
	for _, v := range scalars {
		bad = bad || unstorableText(v)
	}
	for _, l := range lists {
		for _, v := range l {
			bad = bad || unstorableText(v)
		}
	}
	for k, v := range config {
		bad = bad || unstorableText(k) || unstorableText(v)
	}
	if bad {
		writeError(w, http.StatusBadRequest, unstorableTextSentence)
		return false
	}
	return true
}

// monitorCreateTexts is monitorTextsStorable for a create body.
func monitorCreateTexts(w http.ResponseWriter, body *monitorCreateBody) bool {
	return monitorTextsStorable(w, []string{body.Name, body.Description, body.Type, body.Target, body.Method, body.Region},
		[][]string{body.Conditions, body.Tags}, body.Config)
}

// monitorFromCreateBody builds the monitor a create body asks for — the instance defaults, the
// typed settings, the push token — and makes every check of a create before the store: validation,
// a composite's children (unless checkChildren is false: a set's composite, whose children the
// server creates), the escalation policy. It answers the refusal itself and reports whether it did
// not.
func (h *Handler) monitorFromCreateBody(w http.ResponseWriter, r *http.Request, proj domain.Project, body *monitorCreateBody, checkChildren bool) (domain.Monitor, store.MonitorLinks, bool) {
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
		return domain.Monitor{}, store.MonitorLinks{}, false
	}
	if domain.CredentialedType(m.Type) {
		if !h.secretsEnabled && m.Config["password_ref"] != "" {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return domain.Monitor{}, store.MonitorLinks{}, false
		}
		prepared, err := domain.PrepareCredentialSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return domain.Monitor{}, store.MonitorLinks{}, false
		}
		m.Config = prepared
	} else if domain.HasTypedSettings(m.Type) {
		// A plain typed schema (websocket tls_skip_verify, sec-hardening-2 H-2): validated as strictly
		// as the file provider does.
		prepared, err := domain.PrepareTypedSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return domain.Monitor{}, store.MonitorLinks{}, false
		}
		m.Config = prepared
	}
	// Push monitors are passive: give them a secret token for their heartbeat URL.
	if m.Type == domain.MonitorPush {
		m.PushToken = generatePushToken()
	}
	if err := m.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return domain.Monitor{}, store.MonitorLinks{}, false
	}
	if checkChildren && !h.compositeChildrenOK(w, r, m, proj.ID) {
		return domain.Monitor{}, store.MonitorLinks{}, false
	}
	if !h.escalationPolicyInProject(w, r, m.EscalationPolicyID, proj.ID) {
		return domain.Monitor{}, store.MonitorLinks{}, false
	}
	return m, store.MonitorLinks{DependsOn: body.DependsOn, NotificationChannelIDs: body.NotificationChannelIDs}, true
}

// writeMonitorCreateError answers what the store's create door returned: its typed refusals with
// their 400s (404 for a tenant deleted meanwhile, and for the secret inventory turned off), anything
// else as a server error.
func (h *Handler) writeMonitorCreateError(w http.ResponseWriter, err error) {
	// The project, or its organization, was deleted after the access check: the check's own answer.
	if errors.Is(err, store.ErrMonitorTenantGone) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if writeDependencyRefusal(w, err) {
		return
	}
	if errors.Is(err, store.ErrRoutingReferenceNotInProject) {
		writeError(w, http.StatusBadRequest, "routing reference is not in this project")
		return
	}
	if errors.Is(err, store.ErrSecretsFeatureDisabled) {
		writeError(w, http.StatusNotFound, "feature_disabled")
		return
	}
	var missing store.SecretRefNotFoundError
	if errors.As(err, &missing) {
		writeError(w, http.StatusBadRequest, secretRefNotFoundSentence(missing))
		return
	}
	if writeEscalationPolicyGone(w, err) {
		return
	}
	h.serverError(w, "create_monitor", err)
}

// writeEscalationPolicyGone answers a monitor write whose escalation policy was deleted after
// escalationPolicyInProject found it (iter-0232 round 6, item 10) with that check's own refusal, and
// reports whether it answered.
func writeEscalationPolicyGone(w http.ResponseWriter, err error) bool {
	var gone store.EscalationPolicyNotInProjectError
	if !errors.As(err, &gone) {
		return false
	}
	writeError(w, http.StatusBadRequest, "escalation policy "+gone.PolicyID+" is not in this project")
	return true
}

// writeDependencyRefusal answers the store's typed graph refusals with their 400 and reports whether
// it answered.
func writeDependencyRefusal(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrDependencyCycle):
		writeError(w, http.StatusBadRequest, "dependencies would create a cycle")
		return true
	case errors.Is(err, store.ErrDependencyForeign):
		writeError(w, http.StatusBadRequest, "dependencies must be other monitors of the same project")
		return true
	}
	return false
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
	if !decodeJSON(w, r, &body) || !h.optionalIDs(w, body.EscalationPolicyID) ||
		(body.DependsOn != nil && !h.idList(w, *body.DependsOn)) || (body.Config != nil && !h.compositeChildIDs(w, string(mon.Type), *body.Config)) {
		return
	}
	// Every text sent, whatever the type does with it (iter-0232 round 5).
	var scalars []string
	for _, v := range []*string{body.Name, body.Description, body.Target, body.Method, body.Region} {
		if v != nil {
			scalars = append(scalars, *v)
		}
	}
	var lists [][]string
	for _, l := range []*[]string{body.Conditions, body.Tags} {
		if l != nil {
			lists = append(lists, *l)
		}
	}
	var config map[string]string
	if body.Config != nil {
		config = *body.Config
	}
	if !monitorTextsStorable(w, scalars, lists, config) {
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
	p, _ := h.principal(r) // monitorAccess above already required one
	// A PATCH without `config` leaves the stored config and its references exactly as they are
	// (sec-hardening-3 T-1d, S20): the settings were not this request's business. The dependency
	// edges are written in the update's own transaction, after the file-ownership check under the
	// monitor's row lock: a cycle, a foreign parent, a file-managed monitor or any other refusal
	// rejects the whole update with the fields and the edges unchanged (iter-0232 round 3, P1-3).
	updated, err := h.store.UpdateMonitorByPrincipal(r.Context(), mon, auditActor(p), body.Config != nil, body.DependsOn)
	if writeDependencyRefusal(w, err) {
		return
	}
	if err != nil {
		if errors.Is(err, store.ErrSecretsFeatureDisabled) {
			writeError(w, http.StatusNotFound, "feature_disabled")
			return
		}
		var missing store.SecretRefNotFoundError
		if errors.As(err, &missing) {
			writeError(w, http.StatusBadRequest, secretRefNotFoundSentence(missing))
			return
		}
		if h.rejectIfManaged(w, r, mon.ID, err) {
			return
		}
		if writeEscalationPolicyGone(w, err) {
			return
		}
		// Deleted after monitorAccess found it (iter-0232 round 6, item 10): that check's own answer.
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "update_monitor", err)
		return
	}
	if body.DependsOn != nil {
		updated.DependsOn = dedupeIDs(*body.DependsOn) // the request's order, as a create answers
	}
	h.logEvent(r, "monitor_updated", "monitor_id", updated.ID, "name", updated.Name, "enabled", updated.Enabled, "project_id", updated.ProjectID)
	writeJSON(w, http.StatusOK, updated.Redacted())
}

// rejectIfManaged maps store.ErrManagedByFile to 409 with tenant-safe provenance (spec §8):
// a file-managed monitor's declarative fields are read-only through normal CRUD. Returns
// true when it handled the error. Every route that refuses a file-managed monitor answers
// through it (iter-0232 round 2, defect 9).
//
// store.ErrServiceManagedByFile — the monitor is the UI's, but a service a file provider owns
// declares it, so deleting it would rewrite the provider's declaration — is 409 `managed_by_file`
// with the SERVICE's provenance, marked `"via": "service"` (iter-0232 round 3, item 4): the
// monitor has no provenance of its own, and the file to edit is the service's. The monitor's own
// provenance carries no `via`. A bare ErrServiceManagedByFile without the service's provenance
// (no route produces one today) is the code alone.
func (h *Handler) rejectIfManaged(w http.ResponseWriter, r *http.Request, monitorID string, err error) bool {
	if errors.Is(err, store.ErrServiceManagedByFile) && !errors.Is(err, store.ErrManagedByFile) {
		var declared *store.ServiceDeclaresMonitorError
		if !errors.As(err, &declared) {
			writeError(w, http.StatusConflict, "managed_by_file")
			return true
		}
		management := fileProvenance(declared.Service)
		management["via"] = "service"
		writeJSON(w, http.StatusConflict, map[string]any{"error": "managed_by_file", "management": management})
		return true
	}
	if !errors.Is(err, store.ErrManagedByFile) {
		return false
	}
	body := map[string]any{"error": "managed_by_file"}
	if fm, ok, perr := h.store.MonitorProvenance(r.Context(), monitorID); perr == nil && ok {
		body["management"] = fileProvenance(fm)
	}
	writeJSON(w, http.StatusConflict, body)
	return true
}

// fileProvenance is a 409 managed_by_file's `management` block for a file provider's provenance. It
// names the bundle path only when there is one, as managementDTO's `path,omitempty` does on a
// monitor's read: never `"path": ""` (iter-0232 round 4, item 21).
func fileProvenance(fm store.FileManagement) map[string]any {
	out := map[string]any{"source": "file", "provider": fm.Provider, "uid": fm.UID, "read_only": true}
	if fm.SourcePath != "" {
		out["path"] = fm.SourcePath
	}
	return out
}

func (h *Handler) deleteMonitor(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectWrite)
	if !ok {
		return
	}
	p, _ := h.principal(r) // monitorAccess above already required one
	if err := h.store.DeleteMonitorByPrincipal(r.Context(), mon.ID, auditActor(p)); err != nil {
		if h.rejectIfManaged(w, r, mon.ID, err) || targetGone(w, err) { // gone: deleted after monitorAccess (iter-0232 round 7)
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
	writeJSON(w, http.StatusOK, emptyIfNil(hbs))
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

// secretRefNotFoundSentence is the refusal of a secret reference the project's inventory lacks: the
// store's sentence without its "store: " (iter-0232 item 19). Name and setting are the request's.
func secretRefNotFoundSentence(e store.SecretRefNotFoundError) string {
	return fmt.Sprintf("secret reference %q for setting %q was not found in the project", e.Name, e.Setting)
}

// writeTestConnectionError answers a "Test connection" that did not produce a result: 502, the result
// is unknown — not "down" — so the operator brings up a worker rather than mistaking it for a target
// outage. The body is a sentence of its own for each known cause (iter-0232 item 19, D-0297):
//   - no worker or agent of the region answered (dispatch.ErrTestUnanswered, with the region and, for
//     AMQP, the broker's reply code);
//   - the credential could not be materialized (dispatch.ErrTestCredentialRejected, with its fixed
//     reason);
//   - the executor refused the job (domain.ProbeError, `probe_error: <reason>` of a closed set).
//
// Anything else — a broker's error, an agent queue's, a database's — is the server's: logged with its
// text, answered with a sentence that names only the region. A value of the request PostgreSQL refused
// is still the request's 400 (serverError's net).
func (h *Handler) writeTestConnectionError(w http.ResponseWriter, r *http.Request, m domain.Monitor, err error) {
	region := m.Region
	if region == "" {
		region = domain.DefaultRegion
	}
	var probeErr domain.ProbeError
	switch {
	case errors.Is(err, dispatch.ErrTestUnanswered), errors.Is(err, dispatch.ErrTestCredentialRejected):
		writeError(w, http.StatusBadGateway, refusalText(err, dispatch.ErrTestUnanswered, dispatch.ErrTestCredentialRejected))
	case errors.As(err, &probeErr):
		writeError(w, http.StatusBadGateway, probeErr.Error())
	default:
		if _, _, ok := requestValueRefused(err); ok {
			h.serverError(w, "test_monitor", err)
			return
		}
		p, _ := h.principal(r)
		h.logger.Warn("test_connection_failed", "user_id", p.UserID, "region", region, "error", err.Error())
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("the test could not be dispatched to region %q; the result is unknown", region))
	}
}
