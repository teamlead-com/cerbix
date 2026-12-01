package api

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The sentences a request value PostgreSQL refuses is answered with (iter-0230 C, D-0295). Neither
// names the value, the statement or the database: the value may be long or private, and the
// statement's text is the server's.
const (
	malformedIDSentence    = "an id in the request is not a UUID"
	unstorableTextSentence = "a text value contains a NUL character or is not valid UTF-8"
)

// requestValueRefused reports a PostgreSQL refusal that only a value passed to a statement can cause,
// and the sentence it is answered with. Every value the API passes is the request's or one read back
// from the database, and the database never holds what these refuse, so each is the request's fault:
//   - 22P02 raised by `string_to_uuid`: a text that is not a UUID where a UUID is expected — an id
//     in the path, the query or the body. No statement casts a STORED value to uuid (each `::uuid`
//     in internal/store casts a parameter); a 22P02 of any other routine — an integer cast of a
//     stored JSON field, say — is not this and stays the server's;
//   - 22021: a text with a NUL character (or bytes that are not UTF-8, which a path can carry),
//     which a PostgreSQL text cannot hold, so no stored text has one;
//   - 22P05: a JSON value with the escape `\u0000`, which a jsonb cannot hold either.
//
// The error is recognised by its code and, where the code has other causes, the routine that raised
// it — never by its message, which follows the server's language.
func requestValueRefused(err error) (sentence string, sqlstate string, ok bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", "", false
	}
	switch {
	case pgErr.Code == "22P02" && pgErr.Routine == "string_to_uuid":
		return malformedIDSentence, pgErr.Code, true
	case pgErr.Code == "22021", pgErr.Code == "22P05":
		return unstorableTextSentence, pgErr.Code, true
	}
	return "", "", false
}

// positionSentence refuses a component position PostgreSQL's integer cannot hold. pgx refuses such
// a value before the statement is sent, with a text that quotes the statement's argument, so it is
// decided here (iter-0230 C1, C4).
var positionSentence = "position must be between " + strconv.Itoa(math.MinInt32) + " and " + strconv.Itoa(math.MaxInt32)

// positionWithin answers 400 for a component position outside PostgreSQL's integer.
func positionWithin(w http.ResponseWriter, position int) bool {
	if position < math.MinInt32 || position > math.MaxInt32 {
		writeError(w, http.StatusBadRequest, positionSentence)
		return false
	}
	return true
}

// bindingIDsWellFormed answers 400 for a component binding's monitor or service id that is not a
// UUID (the request schema's `format: uuid`), before the store is asked.
func bindingIDsWellFormed(w http.ResponseWriter, monitorID, serviceID string) bool {
	if monitorID != "" && !serviceUUIDPattern.MatchString(monitorID) {
		writeError(w, http.StatusBadRequest, "monitor_id must be a UUID")
		return false
	}
	if serviceID != "" && !serviceUUIDPattern.MatchString(serviceID) {
		writeError(w, http.StatusBadRequest, "service_id must be a UUID")
		return false
	}
	return true
}

// validOnCallSchedule is the schedule's own validation and, after it, a refusal of a participant that
// is not a channel id at all (iter-0230 C5). The store refuses one too, but with an error of its own
// the handler cannot tell from a server failure, so it was answered 500. Whether the channel is in
// the schedule's project is still the store's to decide (400 "routing reference is not in this
// project").
func validOnCallSchedule(sc domain.OnCallSchedule) error {
	if err := sc.Validate(); err != nil {
		return err
	}
	for i, p := range sc.Participants {
		if !domain.IsChannelID(p) {
			return fmt.Errorf("on-call schedule: participant %d is not a channel id", i+1)
		}
	}
	return nil
}
