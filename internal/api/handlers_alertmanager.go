package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// alertmanagerPayload is the subset of Prometheus Alertmanager's webhook payload
// (schema version 4) that the receiver consumes.
type alertmanagerPayload struct {
	Alerts []alertmanagerAlert `json:"alerts"`
}

type alertmanagerAlert struct {
	Status      string            `json:"status"` // "firing" | "resolved"
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	Fingerprint string            `json:"fingerprint"`
}

// alertmanagerWebhook ingests an Alertmanager webhook and opens/closes incidents.
// It is authed like any project write (a service-account bearer token in
// Alertmanager's http_config): a firing alert opens an incident correlated by its
// fingerprint (idempotent — a second firing reuses the open one), and a resolved
// alert closes the incident that fingerprint opened. Unknown fingerprints on a
// resolve are ignored. The response reports how many incidents were opened/resolved.
func (h *Handler) alertmanagerWebhook(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectWrite)
	if !ok {
		return
	}
	p, _ := h.principal(r)

	var payload alertmanagerPayload
	if !decodeJSON(w, r, &payload) {
		return
	}
	// Every text of the batch is held to what PostgreSQL's text can hold before the first alert is
	// acted on (iter-0232 round 4): a NUL or bytes that are not UTF-8 in any alert — its status, its
	// fingerprint, a label's or an annotation's key or value — is 400 for the whole batch, which then
	// writes nothing. Checked one by one instead, the alerts before it were opened and committed and
	// the answer still said the batch was refused.
	if alertmanagerBatchUnstorable(payload) {
		writeError(w, http.StatusBadRequest, unstorableTextSentence)
		return
	}

	var opened, resolved, ignored int
	for _, a := range payload.Alerts {
		key := a.Fingerprint
		if key == "" {
			key = a.Labels["alertname"] // fall back to alertname when no fingerprint is sent
		}
		if key == "" {
			ignored++
			continue
		}
		// FR-046 D4: a long key, or one that spells a hash, is stored as its hash; a long key's raw
		// form is the second candidate of the lookup, for an incident opened before the change. The
		// key is never logged.
		key, legacy := domain.AlertmanagerKeys(key)
		switch strings.ToLower(a.Status) {
		case "resolved":
			did, err := h.resolveExternalIncident(r, proj.ID, key, legacy, p.UserID, auditActor(p))
			if err != nil {
				// The project, and its incidents with it, deleted after projectAccess (iter-0232 round 7).
				if targetGone(w, err) {
					return
				}
				h.serverError(w, "alertmanager_resolve", err)
				return
			}
			if did {
				resolved++
			} else {
				ignored++
			}
		case "firing", "":
			did, err := h.openExternalIncident(r, proj.ID, key, legacy, a, p.UserID, auditActor(p))
			if err != nil {
				if targetGone(w, err) { // the project deleted after projectAccess (iter-0232 round 7)
					return
				}
				h.serverError(w, "alertmanager_open", err)
				return
			}
			if did {
				opened++
			} else {
				ignored++ // already open — idempotent no-op
			}
		default:
			ignored++
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"opened": opened, "resolved": resolved, "ignored": ignored})
}

// alertmanagerBatchUnstorable reports a batch with a text PostgreSQL's text cannot hold anywhere in
// it (unstorableText).
func alertmanagerBatchUnstorable(payload alertmanagerPayload) bool {
	for _, a := range payload.Alerts {
		if unstorableText(a.Status) || unstorableText(a.Fingerprint) {
			return true
		}
		for _, m := range []map[string]string{a.Labels, a.Annotations} {
			for k, v := range m {
				if unstorableText(k) || unstorableText(v) {
					return true
				}
			}
		}
	}
	return false
}

// openExternalIncident opens an incident for a firing alert unless one is already
// open for the same fingerprint. Returns whether it opened a new incident.
//
// key is the stored form of the alert's key and legacy its raw form when the key is over
// domain.AlertmanagerKeyRawMax ("" otherwise; FR-046 D4). The lookup of both forms runs before the
// insert, so an incident opened before the change under the raw key is found and no second one is
// opened beside it; two such alerts at once both find it, since it is committed before either reads.
func (h *Handler) openExternalIncident(r *http.Request, projectID, key, legacy string, a alertmanagerAlert,
	author string, actor store.AuditActor) (bool, error) {
	if _, err := h.store.FindOpenIncidentByExternalKey(r.Context(), projectID, key, legacy); err == nil {
		return false, nil // already open — idempotent
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	inc := domain.Incident{
		ProjectID:   projectID,
		Title:       alerttext.Cut(alertTitle(a), alerttext.TitleMax), // FR-044 D2: a machine door cuts
		Status:      domain.IncidentInvestigating,
		Impact:      alertImpact(a.Labels["severity"]),
		Source:      domain.SourceAPI,
		ExternalKey: key,
	}
	// The receiver is a PRINCIPAL write (D1): Alertmanager posts with a project-write token, and that
	// token is who opened the incident. It comes through the principal door like the manual create.
	// FR-044 D2: the opening body is cut to alerttext.BodyMax whatever alertBody composed it from —
	// refusing would lose the alert and the rest of the same request.
	body := alerttext.Cut(alertBody(a), alerttext.BodyMax)
	if _, err := h.store.CreateIncidentByPrincipal(r.Context(), inc, domain.ImpactBasisAlertmanager, body, author, actor); err != nil {
		// D8b: a duplicate delivery that arrives CONCURRENTLY loses the partial unique index rather
		// than the read above. It is the same event as the sequential duplicate and gets the same
		// answer — ignored, 200, no incident of its own — instead of the 500 it used to get.
		if errors.Is(err, store.ErrAlreadyOpen) {
			return false, nil
		}
		return false, err
	}
	if h.metrics != nil {
		h.metrics.RecordIncidentOpened()
	}
	return true, nil
}

// resolveExternalIncident closes the open incident for a fingerprint, if any. key and legacy are
// as for openExternalIncident.
func (h *Handler) resolveExternalIncident(r *http.Request, projectID, key, legacy, author string,
	actor store.AuditActor) (bool, error) {
	inc, err := h.store.FindOpenIncidentByExternalKey(r.Context(), projectID, key, legacy)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil // nothing open for this fingerprint — ignore
	}
	if err != nil {
		return false, err
	}
	upd := domain.IncidentUpdate{
		IncidentID: inc.ID,
		Status:     domain.IncidentResolved,
		Body:       "Resolved by Alertmanager.",
		Author:     author,
	}
	if _, err := h.store.AddIncidentUpdateByPrincipal(r.Context(), upd, actor); err != nil {
		// D8b, the resolve half: both requests found the incident open, the winner resolved it, and
		// the loser's update is refused as terminal. That mapping is scoped to THIS path — the human
		// route keeps telling an operator that the incident is already resolved.
		if errors.Is(err, store.ErrIncidentTerminal) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// alertTitle prefers the annotation summary, then alertname, then a generic label.
func alertTitle(a alertmanagerAlert) string {
	if s := strings.TrimSpace(a.Annotations["summary"]); s != "" {
		return s
	}
	if n := strings.TrimSpace(a.Labels["alertname"]); n != "" {
		return n
	}
	return "External alert"
}

// alertBody composes the opening update body from the alert's description/labels.
func alertBody(a alertmanagerAlert) string {
	if d := strings.TrimSpace(a.Annotations["description"]); d != "" {
		return d
	}
	if n := a.Labels["alertname"]; n != "" {
		return fmt.Sprintf("Alertmanager alert %q is firing.", n)
	}
	return "Alertmanager alert is firing."
}

// alertImpact maps an Alertmanager severity label onto an incident impact.
func alertImpact(severity string) domain.IncidentImpact {
	switch strings.ToLower(severity) {
	case "critical", "page":
		return domain.ImpactCritical
	case "warning", "major":
		return domain.ImpactMajor
	default:
		return domain.ImpactMinor
	}
}
