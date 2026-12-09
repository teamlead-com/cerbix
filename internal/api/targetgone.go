package api

import (
	"errors"
	"net/http"

	"github.com/teamlead-com/cerbix/internal/store"
)

// targetGone answers a store's ErrNotFound for the row a door acts on — deleted after the handler's
// access check found it, before or while the store call ran — as that check answers a row it does
// not find: 404 {"error":"not found"}, never a server error (iter-0232 round 7). It reports whether
// it answered. Only a door whose store call can mean nothing else by ErrNotFound calls it: an
// ErrNotFound for an object the request REFERENCES keeps that door's own answer.
func targetGone(w http.ResponseWriter, err error) bool {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return true
	}
	return false
}
