package api

import (
	"net/http"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-044 §4.1 (func-alert-text-bounds.md): the API doors' length checks. FR-046 (func-field-bounds.md)
// reuses them with its own field words and limits (internal/domain/fieldbounds.go); its byte limit and
// its settings writes, which compare with the value in force, call the domain checks directly. Each door passes the value
// as it stores it — trimmed where it trims, as sent where it stores as sent (D1) — and the limit from
// internal/alerttext. A refusal is 400 with D2's sentence, `<field> must be at most <N> characters`.

// textWithin answers the refusal of a new value over max and reports false; true when it is within.
func textWithin(w http.ResponseWriter, field, value string, max int) bool {
	if err := domain.CheckNewText(field, value, max); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// textChange applies D3 to a value written to an existing entity: it returns the value to store —
// the stored one when rule 2 keeps it — or answers the refusal and reports false.
func textChange(w http.ResponseWriter, field, sent, stored string, max int) (string, bool) {
	v, err := domain.CheckTextChange(field, sent, stored, max)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	return v, true
}
