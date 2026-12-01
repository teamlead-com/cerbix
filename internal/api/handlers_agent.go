package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// agentLongPollHold bounds how long GET /agent/jobs holds an empty request waiting for a
// job (a max-hold fallback in case a NOTIFY is missed on a listener reconnect).
const agentLongPollHold = 20 * time.Second

// pullJobLeaseSeconds is how long a claimed pull job stays leased before it becomes
// re-claimable (a crashed agent's jobs are re-delivered rather than lost). It covers a
// normal probe+report round for a batch and is well under a job's TTL (~interval), so a
// job re-leases at most a few times before its TTL purges it.
const pullJobLeaseSeconds = 30

// maxAgentClaimBatch caps how many jobs one claim may lease, regardless of the ?max= the
// agent requests, so the lease window isn't overrun by an oversized batch.
const maxAgentClaimBatch = 64

// AgentRouter registers the HTTP-pull agent endpoints, gated by a shared bearer token
// (WithAgentToken). It is mounted outside the session-auth middleware because agents
// are not users. Without a token configured, the endpoints are disabled (404).
func (h *Handler) AgentRouter() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agent/jobs", h.agentAuth(h.agentJobs))
	mux.HandleFunc("GET /api/v1/agent/v2/jobs", h.agentAuth(h.agentJobsV2))
	mux.HandleFunc("GET /api/v1/agent/v3/jobs", h.agentAuth(h.agentJobsV3))
	mux.HandleFunc("GET /api/v1/agent/v4/jobs", h.agentAuth(h.agentJobsV4))
	mux.HandleFunc("POST /api/v1/agent/results", h.agentAuth(h.agentResults))
	mux.HandleFunc("POST /api/v1/agent/backfill", h.agentAuth(h.agentBackfill))
	mux.HandleFunc("GET /api/v1/agent/tests", h.agentAuth(h.agentTests))
	mux.HandleFunc("GET /api/v1/agent/v2/tests", h.agentAuth(h.agentTestsV2))
	mux.HandleFunc("GET /api/v1/agent/v3/tests", h.agentAuth(h.agentTestsV3))
	mux.HandleFunc("POST /api/v1/agent/test-results", h.agentAuth(h.agentTestResult))
	mux.HandleFunc("POST /api/v1/agent/heartbeat", h.agentAuth(h.agentHeartbeat))
	return maxBytes(mux, agentMaxBody)
}

// agentEnabled reports whether any agent auth (config or database) is configured.
func (h *Handler) agentEnabled() bool {
	return h.agentToken != "" || len(h.agentRegionTokens) > 0 || h.agentDBTokens
}

// agentDBAuthorized checks a bearer against database-managed agent tokens. A database
// token authorizes exactly its region: the request MUST carry that region. (Every agent
// endpoint requires a region — see agentAuth — so a token can only ever act on the region
// it was minted for; there is no region-less path that would let one region's token forge
// another's results.)
func (h *Handler) agentDBAuthorized(ctx context.Context, bearer, region string) bool {
	if !h.agentDBTokens || bearer == "" || region == "" {
		return false
	}
	tokenRegion, ok, err := h.store.ResolveAgentTokenRegion(ctx, store.HashToken(bearer))
	if err != nil {
		h.logger.Warn("agent_token_resolve_failed", "error", err.Error())
		return false
	}
	return ok && tokenRegion == region
}

// agentAuthorized checks a bearer token against the agent auth policy. Every agent request
// carries a region; it is authorized by the instance-wide catch-all token or by exactly
// that region's configured token. A per-region token is scoped to its own region — it
// cannot authorize a request for any other region (nor a region-less one).
func (h *Handler) agentAuthorized(bearer, region string) bool {
	eq := func(a, b string) bool { return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
	if eq(bearer, h.agentToken) {
		return true
	}
	if region == "" {
		return false
	}
	return eq(bearer, h.agentRegionTokens[region])
}

// agentAuth wraps a handler with the agent-token check (constant-time, region-scoped).
func (h *Handler) agentAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.agentEnabled() {
			http.NotFound(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		region := r.URL.Query().Get("region")
		if !h.agentAuthorized(got, region) && !h.agentDBAuthorized(r.Context(), got, region) {
			writeError(w, http.StatusUnauthorized, "invalid agent token for this region")
			return
		}
		next(w, r)
	}
}

// agentJobs claims up to `max` due jobs for the agent's region and returns their raw
// CheckJob payloads (the agent decodes and probes them). A job is delivered once.
func (h *Handler) agentJobs(w http.ResponseWriter, r *http.Request) {
	h.agentJobsProtocol(w, r, 1)
}

func (h *Handler) agentJobsV2(w http.ResponseWriter, r *http.Request) {
	if !requireEnvelopeCapability(w, r, 1) {
		return
	}
	h.agentJobsProtocol(w, r, 2)
}

// agentJobsV3 serves the carrier generation that carries envelope v2. Capability is
// re-asserted on EVERY claim, not taken from a heartbeat: the heartbeat says what an agent
// was a moment ago, the header says what it is for this request (§4.7, D-0160).
func (h *Handler) agentJobsV3(w http.ResponseWriter, r *http.Request) {
	if !requireEnvelopeCapability(w, r, 2) {
		return
	}
	h.agentJobsProtocol(w, r, 3)
}

// agentJobsV4 serves the carrier generation that carries JOB IDENTITY (FR-032). It requires the
// LEDGER capability, not the credential one: identity applies to every monitor, so gating this
// endpoint on an envelope generation would make an ordinary HTTP monitor's ledger eligibility
// depend on a capability its dispatch never needs (§13.0). Nothing enqueues generation 4 while
// `ledger.carrier_enabled` is false, which a B1 binary refuses to have set true at all.
func (h *Handler) agentJobsV4(w http.ResponseWriter, r *http.Request) {
	if !requireLedgerCapability(w, r) {
		return
	}
	// A generation-4 claim also returns every OLDER generation, envelope-bearing ones included, so
	// the envelope floor still applies here. This is not the ledger capability being derived from
	// the credential one — an agent announces them independently — it is the claim's cumulative
	// range needing the capability its widest older generation requires.
	if !requireEnvelopeCapability(w, r, dispatch.EnvelopeV2) {
		return
	}
	h.agentJobsProtocol(w, r, 4)
}

// requireLedgerCapability enforces the per-claim ledger declaration, on every claim rather than
// from a heartbeat, for the reason requireEnvelopeCapability gives below: the heartbeat says what
// an agent was a moment ago, the header says what it is for THIS request.
// The domain is EXACT, not a floor. The envelope capability is generational — declaring more than
// an endpoint needs is legitimate during a rollout — but the ledger capability has exactly one
// value in this generation, and the heartbeat that announces it is already closed to 0|1. A floor
// here would make `X-Cerbix-Ledger: 2` a silent yes for a capability nobody has defined, which is
// the open half of a contract §17.6 calls closed (reviewer [455]).
func requireLedgerCapability(w http.ResponseWriter, r *http.Request) bool {
	declared, err := strconv.Atoi(r.Header.Get("X-Cerbix-Ledger"))
	if err != nil || declared != 1 {
		writeError(w, http.StatusBadRequest,
			"ledger capability 1 is required on every claim to this endpoint")
		return false
	}
	return true
}

// requireEnvelopeCapability enforces the per-claim capability declaration. A claim may
// declare MORE than the endpoint needs (a capability-2 agent polling the older endpoint
// during a rollout is legitimate), never less.
func requireEnvelopeCapability(w http.ResponseWriter, r *http.Request, minimum int) bool {
	declared, err := strconv.Atoi(r.Header.Get("X-Cerbix-Credential-Envelope"))
	if err != nil || declared < minimum {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("credential_envelope capability %d is required on every claim to this endpoint", minimum))
		return false
	}
	return true
}

// declaredWorkflowKinds reads the per-claim announcement, under the SAME bound and grammar the
// heartbeat's is checked against — it reaches a SQL parameter, and one spelling of the rule is one
// place for it to be wrong.
func declaredWorkflowKinds(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	raw := strings.TrimSpace(r.Header.Get(workflowKindsHeader))
	if raw == "" {
		return nil, true
	}
	kinds := strings.Split(raw, ",")
	if len(kinds) > maxAnnouncedWorkflowKinds {
		writeError(w, http.StatusBadRequest, "too many "+workflowKindsHeader+" entries")
		return nil, false
	}
	for i, k := range kinds {
		kinds[i] = strings.TrimSpace(k)
		if !announcedWorkflowKind.MatchString(kinds[i]) {
			writeError(w, http.StatusBadRequest, "malformed "+workflowKindsHeader+" entry")
			return nil, false
		}
	}
	return kinds, true
}

// workflowKindsHeader carries the per-claim capability declaration, mirroring
// X-Cerbix-Credential-Envelope. Absent means "nothing beyond the ordinary types", which is what
// every agent that predates FR-029 sends and is a correct answer rather than a missing one.
const workflowKindsHeader = "X-Cerbix-Workflow-Kinds"

func (h *Handler) agentJobsProtocol(w http.ResponseWriter, r *http.Request, protocolVersion int) {
	region := r.URL.Query().Get("region")
	if region == "" {
		writeError(w, http.StatusBadRequest, "region is required")
		return
	}
	max := 16
	if v := r.URL.Query().Get("max"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			max = n
		}
	}
	// Bound the batch so a single claim can't lease an unbounded number of jobs (which
	// would blow past the lease window before the agent finishes and cause needless
	// re-probing). The agent's own claimBatch is 16; 64 is generous headroom.
	if max > maxAgentClaimBatch {
		max = maxAgentClaimBatch
	}
	claim := h.store.ClaimPullJobs
	switch protocolVersion {
	case 2:
		claim = h.store.ClaimPullJobsV2
	case 3:
		claim = h.store.ClaimPullJobsV3
	case 4:
		claim = h.store.ClaimPullJobsV4
	}
	// FR-029 invariant 6: what this CLAIM says it can run, re-asserted per request exactly as the
	// envelope capability is — a heartbeat says what an agent was a moment ago, the header says what
	// it is for this request. An agent that declares nothing claims only jobs that require nothing.
	kinds, ok := declaredWorkflowKinds(w, r)
	if !ok {
		return
	}
	claimed, err := claim(r.Context(), region, max, pullJobLeaseSeconds, kinds)
	if err != nil {
		h.serverError(w, "agent_claim_jobs", err)
		return
	}
	// Long-poll: if nothing is due, hold the request until a job is enqueued for this
	// region (LISTEN/NOTIFY) or the max hold elapses, then claim once more. This cuts
	// the query rate to near-zero while keeping dispatch near-instant, over plain HTTP.
	if len(claimed) == 0 && h.pullWaiter != nil {
		h.pullWaiter.Wait(r.Context(), region, agentLongPollHold)
		if claimed, err = claim(r.Context(), region, max, pullJobLeaseSeconds, kinds); err != nil {
			h.serverError(w, "agent_claim_jobs", err)
			return
		}
	}
	// jobs[i], tokens[i] and protocolVersions[i] are parallel: the agent echoes the tokens
	// it finished on its results POST to ack (delete) those jobs; anything left un-acked
	// re-leases. protocolVersions carries the SERVER's stamp of each row's carrier
	// generation — a capable claim mixes generations, and the agent must not read the
	// generation out of the payload, which is the part an attacker can edit (D-0160).
	jobs := make([]json.RawMessage, 0, len(claimed))
	tokens := make([]string, 0, len(claimed))
	protocolVersions := make([]int, 0, len(claimed))
	for _, c := range claimed {
		jobs = append(jobs, json.RawMessage(c.Payload))
		tokens = append(tokens, c.Token)
		protocolVersions = append(protocolVersions, c.ProtocolVersion)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "tokens": tokens, "protocol_versions": protocolVersions})
}

// enforceRegionScope rejects (403) a result batch that contains a heartbeat for a
// monitor outside the agent's region — so a compromised region token cannot forge
// results for another region's monitors. Skipped when region is empty (catch-all token
// or an agent that does not send its region). Heartbeats for deleted monitors are
// tolerated (they fall out at insert). Returns false and writes the error on rejection.
func (h *Handler) enforceRegionScope(w http.ResponseWriter, r *http.Request, region string, hbs []domain.Heartbeat) bool {
	if region == "" {
		// A scoped ingest without a region cannot be verified — reject rather than
		// wave it through. (The catch-all token can reach here region-less; a
		// per-region/DB token is already rejected at agentAuth.)
		writeError(w, http.StatusBadRequest, "region is required")
		return false
	}
	if len(hbs) == 0 {
		return true
	}
	ids := make([]string, 0, len(hbs))
	seen := map[string]bool{}
	for _, hb := range hbs {
		if hb.MonitorID != "" && !seen[hb.MonitorID] {
			seen[hb.MonitorID] = true
			ids = append(ids, hb.MonitorID)
		}
	}
	regions, err := h.store.MonitorRegions(r.Context(), ids)
	if err != nil {
		h.serverError(w, "agent_monitor_regions", err)
		return false
	}
	for id, reg := range regions {
		if reg != region {
			writeError(w, http.StatusForbidden, "result for monitor "+id+" is outside region "+region)
			return false
		}
	}
	return true
}

// agentResults ingests heartbeats produced by the agent into the same pipeline as
// RabbitMQ results (via the result sink).
func (h *Handler) agentResults(w http.ResponseWriter, r *http.Request) {
	if h.results == nil {
		writeError(w, http.StatusNotImplemented, "result ingestion is not available")
		return
	}
	var body struct {
		Results []domain.Heartbeat `json:"results"`
		Ack     []string           `json:"ack"` // claim tokens of the jobs these results complete
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !h.enforceRegionScope(w, r, r.URL.Query().Get("region"), body.Results) {
		return
	}
	for _, hb := range body.Results {
		if err := h.results.PublishResult(r.Context(), hb); err != nil {
			h.serverError(w, "agent_publish_result", err)
			return
		}
	}
	// Ack only after the results are accepted into the pipeline: acking deletes the
	// leased jobs, so a failure above leaves them to re-lease and be retried. A stale
	// token (its lease already lapsed and was re-claimed) simply matches nothing.
	if err := h.store.AckPullJobs(r.Context(), body.Ack); err != nil {
		h.serverError(w, "agent_ack_jobs", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accepted": len(body.Results)})
}

// agentBackfill ingests HISTORICAL heartbeats buffered by an agent during a network
// outage. Unlike /results, these bypass the alert pipeline (status transitions,
// incidents, escalations) and only append to the heartbeats table for SLA/SLI
// continuity — replaying old down→up events must not fire alerts after the fact. It is
// idempotent, so a re-sent buffer is not double-counted.
func (h *Handler) agentBackfill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Results []domain.Heartbeat `json:"results"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !h.enforceRegionScope(w, r, r.URL.Query().Get("region"), body.Results) {
		return
	}
	inserted, skipped, err := h.store.RecordHistoricalResults(r.Context(), body.Results)
	if err != nil {
		h.serverError(w, "agent_backfill", err)
		return
	}
	if skipped > 0 {
		// Out-of-bounds (future/1970/missing) or deleted-monitor rows dropped — not applied
		// to SLA. Surfaced for the operator (a broken agent clock shows here).
		h.logger.Warn("agent_backfill_skipped", "skipped", skipped, "received", len(body.Results))
	}
	writeJSON(w, http.StatusOK, map[string]any{"inserted": inserted, "skipped": skipped, "received": len(body.Results)})
}

// agentTests hands the agent one pending "Test connection" job for its region (if any)
// to run and report back — the pull-transport equivalent of the RabbitMQ test-RPC. The
// response is {"test": {"id","job"}} or {"test": null}.
func (h *Handler) agentTests(w http.ResponseWriter, r *http.Request) {
	h.agentTestsProtocol(w, r, 1)
}

func (h *Handler) agentTestsV2(w http.ResponseWriter, r *http.Request) {
	if !requireEnvelopeCapability(w, r, 1) {
		return
	}
	h.agentTestsProtocol(w, r, 2)
}

func (h *Handler) agentTestsV3(w http.ResponseWriter, r *http.Request) {
	if !requireEnvelopeCapability(w, r, 2) {
		return
	}
	h.agentTestsProtocol(w, r, 3)
}

func (h *Handler) agentTestsProtocol(w http.ResponseWriter, r *http.Request, protocolVersion int) {
	region := r.URL.Query().Get("region")
	if region == "" {
		writeError(w, http.StatusBadRequest, "region is required")
		return
	}
	claim := h.store.ClaimPullTest
	switch protocolVersion {
	case 2:
		claim = h.store.ClaimPullTestV2
	case 3:
		claim = h.store.ClaimPullTestV3
	}
	id, payload, rowProtocolVersion, ok, err := claim(r.Context(), region)
	if err != nil {
		h.serverError(w, "agent_claim_test", err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"test": nil})
		return
	}
	// protocol_version is the server's stamp of this row's carrier generation, for the same
	// reason as on the jobs claim: a capable claim mixes generations and the agent must not
	// take the generation from the payload (D-0160).
	writeJSON(w, http.StatusOK, map[string]any{"test": map[string]any{
		"id": id, "job": json.RawMessage(payload), "protocol_version": rowProtocolVersion,
	}})
}

// agentTestResult stores the heartbeat an agent produced for a test, which the waiting
// /monitors/test request then returns to the operator.
func (h *Handler) agentTestResult(w http.ResponseWriter, r *http.Request) {
	region := r.URL.Query().Get("region")
	if region == "" {
		writeError(w, http.StatusBadRequest, "region is required")
		return
	}
	var body struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.ID == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	// Scope the write to the agent's own region: agentAuth has already proven the
	// bearer owns `region`, and the store only updates a pending test that belongs to
	// it, so a region's token cannot poison another region's test result by guessing
	// its id.
	if err := h.store.SavePullTestResult(r.Context(), body.ID, region, body.Result); err != nil {
		h.serverError(w, "agent_test_result", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// agentHeartbeat records that an agent is alive for its region (so the region reads as
// live in the picker and the region-worker alert).
// An announcement is bounded and grammar-checked: `<kind>@<version>`, a handful at most. The core
// stores it and an existential query reads it, so it is untrusted input reaching a table.
const maxAnnouncedWorkflowKinds = 8

var announcedWorkflowKind = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}@[0-9]{1,3}$`)

func (h *Handler) agentHeartbeat(w http.ResponseWriter, r *http.Request) {
	region := r.URL.Query().Get("region")
	agentID := r.URL.Query().Get("agent_id")
	if region == "" || agentID == "" {
		writeError(w, http.StatusBadRequest, "region and agent_id are required")
		return
	}
	// FR-046 D2: the agent id is the second half of the heartbeat's primary key, so a long one
	// cannot be stored; it is refused with its sentence, not answered with a 500. The region is
	// not measured here (§7): an older token or the file may name a longer one.
	if !textWithin(w, domain.FieldAgentID, agentID, domain.AgentIDMax) {
		return
	}
	var body struct {
		Capabilities struct {
			CredentialEnvelope int `json:"credential_envelope"`
			// FR-029: the `<kind>@<version>` tokens this agent's binary executes. Absent from an
			// agent older than this release, which is exactly right — it announces no canary
			// capability and the scheduler never sends it one.
			WorkflowKinds []string `json:"workflow_kinds"`
			// FR-032: whether this agent reads job identity. Absent from an older agent, which
			// announces nothing and is therefore never raised to generation 4 — the absence is a
			// correct answer, not a missing one.
			Ledger int `json:"ledger"`
		} `json:"capabilities"`
		CredentialReady bool `json:"credential_ready"`
	}
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	// The ceiling is the newest envelope generation core understands. It has to move with
	// that generation: leaving it at 1 rejected the heartbeat of every capability-2 agent,
	// so the region looked dead to the readiness check and core would never have emitted
	// the generation those agents exist to consume. Caught by the live smoke, not by a
	// unit test — the ceiling and the generation live in different packages.
	if body.Capabilities.CredentialEnvelope < 0 || body.Capabilities.CredentialEnvelope > dispatch.EnvelopeV2 {
		writeError(w, http.StatusBadRequest, "unsupported credential_envelope capability")
		return
	}
	// FR-032: the ledger capability is a CLOSED domain, 0 or 1. It is persisted into an existential
	// query — `capabilities->>'ledger' >= 1` decides whether core may raise a region to generation
	// 4 — so an out-of-range value would either be a silent yes or a number nobody defined. Same
	// shape as the envelope capability above, for the same reason.
	if body.Capabilities.Ledger < 0 || body.Capabilities.Ledger > 1 {
		writeError(w, http.StatusBadRequest, "unsupported ledger capability")
		return
	}
	if body.CredentialReady && body.Capabilities.CredentialEnvelope < dispatch.EnvelopeV1 {
		writeError(w, http.StatusBadRequest, "credential_ready requires a credential_envelope capability")
		return
	}
	// Bounded and shape-checked before it reaches a JSONB column an existential query reads: an
	// unbounded list from an executor is a place to put arbitrary data into the core's own tables.
	if len(body.Capabilities.WorkflowKinds) > maxAnnouncedWorkflowKinds {
		writeError(w, http.StatusBadRequest, "too many workflow_kinds")
		return
	}
	for _, k := range body.Capabilities.WorkflowKinds {
		if !announcedWorkflowKind.MatchString(k) {
			writeError(w, http.StatusBadRequest, "malformed workflow_kinds entry")
			return
		}
	}
	if err := h.store.RecordAgentCapabilities(r.Context(), region, agentID,
		body.Capabilities.CredentialEnvelope, body.CredentialReady, body.Capabilities.WorkflowKinds,
		body.Capabilities.Ledger); err != nil {
		h.serverError(w, "agent_heartbeat", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Agent-token admin (global-admin; database-managed alternative to config tokens) ---

// createAgentToken issues a new per-region agent token, returning the secret once.
func (h *Handler) createAgentToken(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	var body struct {
		Name   string `json:"name"`
		Region string `json:"region"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Region) == "" {
		writeError(w, http.StatusBadRequest, "name and region are required")
		return
	}
	if !textWithin(w, domain.TextFieldName, body.Name, domain.TokenNameMax) { // FR-046, stored as sent
		return
	}
	// FR-046 D2: a new token's region has one rule and one answer — its length is part of its
	// pattern. A token of an older release keeps its region; nothing reads it here again.
	if !domain.ValidRegion(body.Region) {
		writeError(w, http.StatusBadRequest, domain.RegionRuleSentence)
		return
	}
	plaintext := generateTokenSecret()
	created, err := h.store.CreateAgentToken(r.Context(), body.Name, body.Region, store.HashToken(plaintext))
	if err != nil {
		h.serverError(w, "create_agent_token", err)
		return
	}
	h.logEvent(r, "agent_token_issued", "token_id", created.ID, "name", created.Name, "region", created.Region)
	// iter-0230 D: a global admin's instance act (org NULL). The token's value and hash stay out.
	h.audit(r, "", "agenttoken.create", agentTokenAuditTarget(created))
	// The secret is shown only here — configure it as the agent's pull.token.
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": created.ID, "name": created.Name, "region": created.Region, "token": plaintext,
	})
}

func (h *Handler) listAgentTokens(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	tokens, err := h.store.ListAgentTokens(r.Context())
	if err != nil {
		h.serverError(w, "list_agent_tokens", err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (h *Handler) revokeAgentToken(w http.ResponseWriter, r *http.Request) {
	if !h.requireGlobalAdmin(w, r) {
		return
	}
	id := r.PathValue("tokenID")
	// The token's name and region, for the audit row, are read before the revoke; the row is
	// best-effort like every audit write, so a failed read leaves the id alone in it.
	target := agentTokenAuditTarget(domain.AgentToken{ID: id})
	if tokens, err := h.store.ListAgentTokens(r.Context()); err == nil {
		for _, t := range tokens {
			if t.ID == id {
				target = agentTokenAuditTarget(t)
				break
			}
		}
	}
	if err := h.store.RevokeAgentToken(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	} else if err != nil {
		h.serverError(w, "revoke_agent_token", err)
		return
	}
	h.audit(r, "", "agenttoken.revoke", target) // iter-0230 D: a global admin's instance act
	w.WriteHeader(http.StatusNoContent)
}
