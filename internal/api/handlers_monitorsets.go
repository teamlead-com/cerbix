package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// POST /api/v1/projects/{projectID}/monitor-sets (iter-0232 round 5, D-0297's amendment of
// docs/specs/func-multi-region-quorum.md): a multi-region set — 2 to 32 members and the quorum
// composite over them — created in ONE request and ONE transaction, whole or not at all.
//
// Every monitor of the set is checked as POST …/monitors checks it, by the same code
// (monitorCreateIDs, monitorFromCreateBody, writeMonitorCreateError), and a refusal of one is that
// sentence with `member`: the member's index in `members`, or "composite". The body's own faults have
// no `member`.

// Bounds of a set's members.
const (
	monitorSetMinMembers = 2
	monitorSetMaxMembers = 32
)

// The sentences of a set's own refusals.
const (
	setMembersSentence         = "a set has between 2 and 32 members"
	setRegionRepeatedSentence  = "two members of a set have the same region"
	setQuorumSentence          = "quorum must be between 1 and the number of members"
	setCompositeConfigSentence = "the composite's config.children, config.mode and config.quorum are set by the server"
	setMemberCompositeSentence = "a member of a set cannot be a composite"
	setCompositeTypeSentence   = "the set's composite must be of type composite"
	setInvalidJSONBodySentence = "invalid JSON body"
	// setCompositeMember is `member` for a refusal of the composite.
	setCompositeMember = "composite"
)

// monitorSetAnswer is the 201: the composite and the members, in the request's order, each as POST
// …/monitors answers it.
type monitorSetAnswer struct {
	Composite domain.Monitor   `json:"composite"`
	Members   []domain.Monitor `json:"members"`
}

func (h *Handler) createMonitorSet(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	var body struct {
		Members   []json.RawMessage `json:"members"`
		Composite json.RawMessage   `json:"composite"`
		Quorum    *int              `json:"quorum"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	members := make([]monitorCreateBody, len(body.Members))
	for i, raw := range body.Members {
		if !decodeMonitorCreateBody(raw, &members[i]) {
			writeSetRefusal(w, http.StatusBadRequest, setInvalidJSONBodySentence, i)
			return
		}
	}
	var composite monitorCreateBody
	if !decodeMonitorCreateBody(body.Composite, &composite) {
		writeSetRefusal(w, http.StatusBadRequest, setInvalidJSONBodySentence, setCompositeMember)
		return
	}

	// 1. Every id of every monitor, before any other check: the one rule for ids; then every text.
	for i := range members {
		if !h.setStep(w, i, func(w http.ResponseWriter) bool { return h.monitorCreateIDs(w, &members[i]) }) {
			return
		}
	}
	if !h.setStep(w, setCompositeMember, func(w http.ResponseWriter) bool { return h.monitorCreateIDs(w, &composite) }) {
		return
	}
	// Then every text of every monitor, as the single create holds it.
	for i := range members {
		if !h.setStep(w, i, func(w http.ResponseWriter) bool { return monitorCreateTexts(w, &members[i]) }) {
			return
		}
	}
	if !h.setStep(w, setCompositeMember, func(w http.ResponseWriter) bool { return monitorCreateTexts(w, &composite) }) {
		return
	}

	// 2. The body's own faults.
	if len(members) < monitorSetMinMembers || len(members) > monitorSetMaxMembers {
		writeError(w, http.StatusBadRequest, setMembersSentence)
		return
	}
	regions := make(map[string]bool, len(members))
	for _, m := range members {
		region := strings.ToLower(strings.TrimSpace(m.Region))
		if region == "" {
			region = domain.DefaultRegion
		}
		if regions[region] {
			writeError(w, http.StatusBadRequest, setRegionRepeatedSentence)
			return
		}
		regions[region] = true
	}
	if body.Quorum == nil || *body.Quorum < 1 || *body.Quorum > len(members) {
		writeError(w, http.StatusBadRequest, setQuorumSentence)
		return
	}
	for _, k := range []string{"children", "mode", "quorum"} {
		if _, present := composite.Config[k]; present {
			writeError(w, http.StatusBadRequest, setCompositeConfigSentence)
			return
		}
	}

	// 3. Each member as the single create checks it.
	drafts := make([]store.MonitorDraft, len(members))
	for i := range members {
		if members[i].Type == string(domain.MonitorComposite) {
			writeSetRefusal(w, http.StatusBadRequest, setMemberCompositeSentence, i)
			return
		}
		var m domain.Monitor
		var links store.MonitorLinks
		if !h.setStep(w, i, func(w http.ResponseWriter) bool {
			var ok bool
			m, links, ok = h.monitorFromCreateBody(w, r, proj, &members[i], true)
			return ok
		}) {
			return
		}
		drafts[i] = store.MonitorDraft{Monitor: m, Links: links}
	}

	// 4. The composite, its config set by the server. Its children are the members the store creates;
	// until they exist, placeholders of their number stand in for them, so the composite is validated
	// as the single create validates one. The store writes the members' ids in their place.
	if composite.Type != string(domain.MonitorComposite) {
		writeSetRefusal(w, http.StatusBadRequest, setCompositeTypeSentence, setCompositeMember)
		return
	}
	composite.Config = maps.Clone(composite.Config)
	if composite.Config == nil {
		composite.Config = map[string]string{}
	}
	placeholders := make([]string, len(members))
	for i := range placeholders {
		placeholders[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
	}
	composite.Config["children"] = strings.Join(placeholders, ",")
	composite.Config["mode"] = "quorum"
	composite.Config["quorum"] = strconv.Itoa(*body.Quorum)
	var compositeDraft store.MonitorDraft
	if !h.setStep(w, setCompositeMember, func(w http.ResponseWriter) bool {
		m, links, ok := h.monitorFromCreateBody(w, r, proj, &composite, false)
		compositeDraft = store.MonitorDraft{Monitor: m, Links: links}
		return ok
	}) {
		return
	}

	p, _ := h.principal(r) // projectAccess above already required one
	comp, created, err := h.store.CreateMonitorSetByPrincipal(r.Context(), drafts, compositeDraft, auditActor(p))
	if err != nil {
		// A tenant deleted meanwhile is no member's fault: the access check's answer, with no member.
		if errors.Is(err, store.ErrMonitorTenantGone) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		var refused store.MonitorSetMemberError
		if errors.As(err, &refused) {
			var member any = refused.Member
			if refused.Member == store.MonitorSetComposite {
				member = setCompositeMember
			}
			h.setStep(w, member, func(w http.ResponseWriter) bool {
				h.writeMonitorCreateError(w, refused.Err)
				return false
			})
			return
		}
		h.writeMonitorCreateError(w, err)
		return
	}
	out := monitorSetAnswer{Composite: comp.Redacted(), Members: make([]domain.Monitor, len(created))}
	for i, m := range created {
		out.Members[i] = m.Redacted()
		h.logEvent(r, "monitor_created", "monitor_id", m.ID, "name", m.Name, "type", string(m.Type), "project_id", m.ProjectID)
	}
	h.logEvent(r, "monitor_created", "monitor_id", comp.ID, "name", comp.Name, "type", string(comp.Type), "project_id", comp.ProjectID)
	writeJSON(w, http.StatusCreated, out)
}

// decodeMonitorCreateBody decodes one monitor of a set as decodeJSON decodes POST …/monitors: an
// unknown field is refused. An absent composite is an empty body, refused for its type.
func decodeMonitorCreateBody(raw json.RawMessage, dst *monitorCreateBody) bool {
	if len(raw) == 0 {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil
}

// setStep runs one check of the single create against a recorder and, when it refused, answers that
// refusal naming the member: the single create's status and sentence, with `member`. A server error
// is the server's, not a member's, and is answered as the single create answered it.
func (h *Handler) setStep(w http.ResponseWriter, member any, check func(w http.ResponseWriter) bool) bool {
	rec := &refusalRecorder{header: http.Header{}}
	if check(rec) {
		return true
	}
	var said struct {
		Error string `json:"error"`
	}
	// The net's 409 for a reference deleted meanwhile (serverError, iter-0232 round 7) is the
	// server's, not a member's refusal: it is answered as the single create answered it.
	if rec.status < 500 && json.Unmarshal(rec.body.Bytes(), &said) == nil && said.Error != "" &&
		said.Error != auth.ReferenceGoneSentence {
		writeSetRefusal(w, rec.status, said.Error, member)
		return false
	}
	maps.Copy(w.Header(), rec.header)
	if rec.status == 0 {
		rec.status = http.StatusInternalServerError
	}
	w.WriteHeader(rec.status)
	_, _ = w.Write(rec.body.Bytes())
	return false
}

// writeSetRefusal answers {"error": sentence, "member": member}.
func writeSetRefusal(w http.ResponseWriter, status int, sentence string, member any) {
	writeJSON(w, status, map[string]any{"error": sentence, "member": member})
}

// refusalRecorder keeps what a check of the single create answered, for setStep.
type refusalRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *refusalRecorder) Header() http.Header { return c.header }

func (c *refusalRecorder) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *refusalRecorder) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(b)
}
