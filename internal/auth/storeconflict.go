package auth

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
)

// The two store errors a request meets through no fault of its own or of the server's (iter-0232
// round 7, the owner's rule for every route): a transaction PostgreSQL aborted to break a deadlock
// with another one (40P01), and a write whose foreign key met a row deleted meanwhile (23503). Each
// is answered with a sentence of its own — never the database's value or its error text — and a WARN
// line naming the operation, instead of a 500 and an ERROR. They are shared by the API's serverError,
// the sign-in doors of this package and the telephony callbacks, so every route answers them alike.
const (
	// DeadlockSentence answers a deadlock victim: 503, Retry-After: 1. Nothing of the request was
	// kept — PostgreSQL rolled its transaction back — and the same request may succeed at once.
	DeadlockSentence = "the request conflicted with another one; try again"
	// ReferenceGoneSentence answers a foreign key that met its row deleted meanwhile: 409. Nothing
	// was kept; read again, and send the request again if what it refers to still exists.
	ReferenceGoneSentence = "a record the request refers to was deleted meanwhile; try again"
)

// StoreConflict is one of the two store errors above, as a response: its status, sentence and,
// for a foreign key, the constraint's name (schema, never a value).
type StoreConflict struct {
	Status     int
	Sentence   string
	Constraint string
}

// StoreConflictOf reports whether err — anywhere in its chain — is a deadlock victim (40P01) or a
// foreign-key violation (23503), recognised by the SQLSTATE and never by the message, which follows
// the server's language and may quote a value.
//
// A door that answers either of them on its own — a deleted actor's 401 (store.ActingUserGone), a
// deleted parent's 404, a binding's 400, a retried transaction's last run — decides before it calls
// this; what reaches it is what no door claimed.
func StoreConflictOf(err error) (StoreConflict, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return StoreConflict{}, false
	}
	switch pgErr.Code {
	case "40P01":
		return StoreConflict{Status: http.StatusServiceUnavailable, Sentence: DeadlockSentence}, true
	case "23503":
		return StoreConflict{Status: http.StatusConflict, Sentence: ReferenceGoneSentence, Constraint: pgErr.ConstraintName}, true
	}
	return StoreConflict{}, false
}

// Log writes the conflict's one WARN line: `api_deadlock` with op, or `api_reference_gone` with op
// and constraint.
func (c StoreConflict) Log(logger *slog.Logger, op string) {
	if c.Status == http.StatusServiceUnavailable {
		logger.Warn("api_deadlock", "op", op)
		return
	}
	logger.Warn("api_reference_gone", "op", op, "constraint", c.Constraint)
}

// SetHeaders sets the conflict's headers: Retry-After: 1 for a deadlock victim.
func (c StoreConflict) SetHeaders(h http.Header) {
	if c.Status == http.StatusServiceUnavailable {
		h.Set("Retry-After", "1")
	}
}

// WriteStoreConflict answers err as JSON {"error": sentence} and logs it when it is one of the two
// conflicts, and reports whether it did; otherwise it writes nothing.
func WriteStoreConflict(w http.ResponseWriter, logger *slog.Logger, op string, err error) bool {
	c, ok := StoreConflictOf(err)
	if !ok {
		return false
	}
	c.Log(logger, op)
	c.SetHeaders(w.Header())
	writeJSONError(w, c.Status, c.Sentence)
	return true
}

// storeFailed answers a store error that reached a sign-in's response: one of the two conflicts as
// WriteStoreConflict answers it, anything else 500 {"error":"internal error"} with the ERROR line
// `<op>_failed` the door always wrote (kv, then the error's text).
func (a *Authenticator) storeFailed(w http.ResponseWriter, op string, err error, kv ...any) {
	if a.storeConflictOrLog(w, op, err, kv...) {
		return
	}
	writeJSONError(w, http.StatusInternalServerError, "internal error")
}

// storeFailedText is storeFailed for the identity provider's doors (/auth/login, /auth/callback),
// whose every refusal is plain text for the browser that followed a redirect: a conflict is answered
// with its status, its headers and its sentence alone as text/plain (iter-0232 round 8), logged as on
// every route; anything else is the text `internal error` with the door's ERROR line.
func (a *Authenticator) storeFailedText(w http.ResponseWriter, op string, err error, kv ...any) {
	if c, ok := StoreConflictOf(err); ok {
		c.Log(a.logger, op)
		c.SetHeaders(w.Header())
		http.Error(w, c.Sentence, c.Status)
		return
	}
	a.logger.Error(op+"_failed", append(kv, "error", err.Error())...)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// logStoreError logs a store error that a door answers on its own — a sign-out, a reset request, a
// grant a sign-in goes on without (iter-0232 round 8): one of the two conflicts as its WARN line,
// with none of the database's text, anything else as the ERROR line `<op>_failed` the door always
// wrote (kv, then the error's text). It writes no answer.
func (a *Authenticator) logStoreError(op string, err error, kv ...any) {
	if c, ok := StoreConflictOf(err); ok {
		c.Log(a.logger, op)
		return
	}
	a.logger.Error(op+"_failed", append(kv, "error", err.Error())...)
}

// storeConflictOrLog answers a conflict and reports true, or writes the ERROR line `<op>_failed` and
// reports false, leaving the 500 to the caller.
func (a *Authenticator) storeConflictOrLog(w http.ResponseWriter, op string, err error, kv ...any) bool {
	if WriteStoreConflict(w, a.logger, op, err) {
		return true
	}
	a.logger.Error(op+"_failed", append(kv, "error", err.Error())...)
	return false
}
