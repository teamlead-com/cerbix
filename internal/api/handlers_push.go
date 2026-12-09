package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/store"
)

// pushHeartbeat is the unauthenticated push endpoint for dead-man's-switch monitors: the
// watched service POSTs here every interval. Each call records an up heartbeat (or a down
// one with ?status=down) via the dedicated PushRecorder — a trusted server-side entrypoint
// (NOT the shared ResultSink), applied durably within the request and running the same
// status/notification/incident post-commit flow as an active check. received_at is the DB
// clock captured at the token lookup, so ordering never degrades into processed_at.
func (h *Handler) pushHeartbeat(w http.ResponseWriter, r *http.Request) {
	// A token is no id, but it is text: one with a NUL character or bytes that are not UTF-8 is the
	// request's fault, answered as every such text is (iter-0232 round 3) — not the 404 of a token
	// that names no monitor, which the lookup below, hashing the token, would give it.
	token := r.PathValue("token")
	if unstorableText(token) {
		writeError(w, http.StatusBadRequest, unstorableTextSentence)
		return
	}
	mon, receivedAt, err := h.store.GetMonitorByPushToken(r.Context(), token)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_monitor_by_push_token", err)
		return
	}
	if h.pushRecorder == nil {
		writeError(w, http.StatusNotImplemented, "push ingestion is not available")
		return
	}
	up := r.URL.Query().Get("status") != "down"
	msg := r.URL.Query().Get("msg")
	// iter-0230 C5: a message PostgreSQL's text cannot hold is the sender's, refused before the
	// recorder is asked — as the store's failure it was a 503, which tells the sender to retry a
	// push that can never be stored.
	if unstorableText(msg) {
		writeError(w, http.StatusBadRequest, unstorableTextSentence)
		return
	}
	if msg == "" {
		if up {
			msg = "push ok"
		} else {
			msg = "push reported down"
		}
	}
	// observedAt (raw client timestamp) is not accepted by this endpoint yet → zero/absent.
	if err := h.pushRecorder.Record(r.Context(), mon.ID, up, msg, receivedAt, time.Time{}); err != nil {
		// The sender retries on its next interval; a 200 here would acknowledge a result that was
		// never stored. The answer is the push's own for every store error; a deadlock or a
		// reference deleted meanwhile is logged as the general rule's WARN line, with none of the
		// database's text (iter-0232 round 8).
		if c, ok := auth.StoreConflictOf(err); ok {
			c.Log(h.logger, "record_push_result")
		} else {
			h.logger.Error("record_push_result_failed", "monitor_id", mon.ID, "error", err.Error())
		}
		writeError(w, http.StatusServiceUnavailable, "could not record the result")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "monitor_id": mon.ID, "up": up})
}

// generatePushToken returns a new push-endpoint secret.
func generatePushToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error()) // fail closed — never issue a predictable secret
	}
	return "cbxp_" + hex.EncodeToString(b)
}
