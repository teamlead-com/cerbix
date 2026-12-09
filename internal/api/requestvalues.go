package api

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The sentences a request value PostgreSQL refuses is answered with (iter-0230 C, D-0295). Neither
// names the value, the statement or the database: the value may be long or private, and the
// statement's text is the server's.
const (
	malformedIDSentence    = "an id in the request is not a UUID"
	unstorableTextSentence = domain.UnstorableTextSentence
)

// The one rule for an id in a request (iter-0232 rounds 2 and 3, D-0297): an id that is not a UUID
// (domain.IsUUID, the one definition on every route) is the request's fault — 400
// malformedIDSentence on every route, whoever asks, before anything else is checked — and one with a
// NUL character or bytes that are not UTF-8 is 400 unstorableTextSentence, checked first; a
// well-formed id that names nothing is each route's own 404. It replaces the 404 some routes gave a
// malformed id (an unknown id to them), the sentences some gave it of their own, and the second,
// stricter definition some routes held a path id to after rights were checked (round 3).

// idSyntax is implemented by a store whose entities are not named by UUIDs — the package's test fake,
// which names them p1, o1, inc1 — to say which text names one. The database's store does not
// implement it: an id is then a UUID (domain.IsUUID).
type idSyntax interface {
	WellFormedID(id string) bool
}

// uuidIDText is the API's id syntax, a Handler's unless its store says otherwise.
var uuidIDText = domain.IsUUID

// unstorableText reports a text PostgreSQL's text cannot hold: a NUL character, or bytes that are
// not UTF-8.
func unstorableText(v string) bool { return domain.UnstorableText(v) }

// idValueRefused returns the sentence a malformed id is refused with, or "" for a well-formed one.
func (h *Handler) idValueRefused(v string) string {
	switch {
	case unstorableText(v):
		return unstorableTextSentence
	case !h.wellFormedID(v):
		return malformedIDSentence
	}
	return ""
}

// canonicalID is the one spelling of a well-formed id: lower case (iter-0232 round 4). A UUID's
// input is case-insensitive, so the API takes either case, and turns it into the case every id
// this server issues is spelled in before a handler sees it: a statement that compares an id as
// text — an on-call participant, an escalation target, a declaration's member, a composite's
// child — and a handler that compares two ids in Go then meet one spelling, and one parent named
// in two cases is one parent. The rule is applied at the API's boundary, by the helpers below and
// by idCheckedMux, never by a statement in the store.
func canonicalID(v string) string { return strings.ToLower(v) }

// idRefusal checks the id *v under the one rule: it returns the sentence a malformed id is refused
// with, or "" after rewriting *v to its canonical spelling.
func (h *Handler) idRefusal(v *string) string {
	if sentence := h.idValueRefused(*v); sentence != "" {
		return sentence
	}
	*v = canonicalID(*v)
	return ""
}

// The body's ids are checked by three helpers, each of which answers 400 for the first malformed id
// and rewrites every id it accepts to its canonical spelling in place, so a handler holds only the
// spelling the store and every comparison expect (iter-0232 round 4). They differ in what an empty
// string is:
//
//   - optionalIDs: a scalar field that may be left out — "" is the field omitted, and a nil pointer
//     (a PATCH's absent field) is skipped. A route whose field is a pointer, so that its presence
//     means something, first turns "" into the field left out with emptyIDsOmitted (iter-0232 round
//     5): an optional id's "" is the field left out on every route, unless openapi.yaml documents a
//     meaning of its own for it;
//   - requiredIDs: a field the operation cannot do without — "" is a malformed id, 400 before
//     anything is read, published or written;
//   - idList: a list of ids — every element is an id, so an empty element is a malformed one.
//
// A route takes no other way to an id: idValueRefused, which leaves the spelling as sent, is this
// file's own (TestIDsReachAHandlerOnlyThroughTheHelpers); idRefusal serves a route whose refusal has
// a body of its own.

// optionalIDs checks the given optional ids: nil and "" are fields left out.
func (h *Handler) optionalIDs(w http.ResponseWriter, ids ...*string) bool {
	for _, id := range ids {
		if id == nil || *id == "" {
			continue
		}
		if !h.refuseID(w, id) {
			return false
		}
	}
	return true
}

// emptyIDsOmitted turns every optional id sent as "" into the field left out (a nil pointer), so a
// route that tells a present field from an absent one — a phone channel's fields, a change's
// decision — reads "" as it reads no field at all (iter-0232 round 5).
func emptyIDsOmitted(ids ...**string) {
	for _, id := range ids {
		if *id != nil && **id == "" {
			*id = nil
		}
	}
}

// requiredIDs checks the given required ids: "" is a malformed id.
func (h *Handler) requiredIDs(w http.ResponseWriter, ids ...*string) bool {
	for _, id := range ids {
		if !h.refuseID(w, id) {
			return false
		}
	}
	return true
}

// idList checks every element of a list of ids, rewriting each in place: "" is a malformed id.
func (h *Handler) idList(w http.ResponseWriter, ids []string) bool {
	for i := range ids {
		if !h.refuseID(w, &ids[i]) {
			return false
		}
	}
	return true
}

// queryID reads an optional id from the request's query: ok is false after a 400 for a malformed
// one; present is false when the query does not carry it, or carries it empty — an optional id's ""
// is the parameter left out (iter-0232 round 5).
func (h *Handler) queryID(w http.ResponseWriter, r *http.Request, name string) (id string, present, ok bool) {
	id = r.URL.Query().Get(name)
	if id == "" {
		return "", false, true
	}
	return id, true, h.refuseID(w, &id)
}

// refuseID answers 400 for a malformed id and reports whether *v was well formed, rewritten to its
// canonical spelling.
func (h *Handler) refuseID(w http.ResponseWriter, v *string) bool {
	if sentence := h.idRefusal(v); sentence != "" {
		writeError(w, http.StatusBadRequest, sentence)
		return false
	}
	return true
}

// compositeChildIDs holds a composite's children — config.children, a comma-separated list of
// monitor ids — to the one rule for an id, as every other id of the body (iter-0232 round 4): a
// malformed child, an empty element among them included, is 400 with the rule's sentence before any
// default is applied or the monitor validated, and every child is rewritten to its canonical
// spelling, the list to "id,id" without spaces. A child named more than once — in either case — is
// one child, kept where it is first named (iter-0232 round 5), as every other list of ids is one set
// of members: it is one vote of a quorum, and a quorum is judged against the children that remain.
// An absent or empty children is no list, and stays Validate's to refuse; a monitor of another type
// is not judged here.
func (h *Handler) compositeChildIDs(w http.ResponseWriter, monitorType string, config map[string]string) bool {
	raw := config["children"]
	if domain.MonitorType(monitorType) != domain.MonitorComposite || raw == "" {
		return true
	}
	ids := strings.Split(raw, ",")
	for i := range ids {
		ids[i] = strings.TrimSpace(ids[i])
	}
	if !h.idList(w, ids) {
		return false
	}
	config["children"] = strings.Join(firstOfEach(ids), ",")
	return true
}

// firstOfEach is ids with every repeat removed, each id kept where it first appears.
func firstOfEach(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// pathIDWildcard matches a route's wildcard that carries an entity's id: every such wildcard is named
// `…ID`. The others — a slug, a secret's name, a token, a short reference, a route key — are no UUID.
var pathIDWildcard = regexp.MustCompile(`\{([A-Za-z_]*ID)\}`)

// pathIDsWellFormed answers 400 for the first malformed id among the named path values, and sets
// every well-formed one to its canonical spelling, so the handler's r.PathValue reads that.
func (h *Handler) pathIDsWellFormed(w http.ResponseWriter, r *http.Request, names ...string) bool {
	for _, name := range names {
		v := r.PathValue(name)
		if !h.refuseID(w, &v) {
			return false
		}
		r.SetPathValue(name, v)
	}
	return true
}

// idCheckedMux registers every route with its path ids checked — and spelled canonically — before the
// handler runs, so the rule holds on every route without a handler remembering it, and on a route
// added later.
type idCheckedMux struct {
	*http.ServeMux
	h *Handler
}

func (m idCheckedMux) Handle(pattern string, next http.Handler) {
	var names []string
	for _, wildcard := range pathIDWildcard.FindAllStringSubmatch(pattern, -1) {
		names = append(names, wildcard[1])
	}
	if len(names) > 0 {
		inner := next
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if m.h.pathIDsWellFormed(w, r, names...) {
				inner.ServeHTTP(w, r)
			}
		})
	}
	m.ServeMux.Handle(pattern, next)
}

func (m idCheckedMux) HandleFunc(pattern string, next func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(next))
}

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

// validOnCallSchedule is the schedule's own validation and, after it, a refusal of a participant that
// is not a channel id at all (iter-0230 C5). The store refuses one too, with the typed
// *store.OnCallParticipantError that routingReferenceError answers with the same sentence (iter-0232
// item 18). Whether the channel is in the schedule's project is still the store's to decide (400
// "routing reference is not in this project").
func validOnCallSchedule(sc domain.OnCallSchedule) error {
	if err := sc.Validate(); err != nil {
		return err
	}
	for i, p := range sc.Participants {
		if !domain.IsChannelID(p) {
			return errors.New(participantNotChannelSentence(i + 1))
		}
	}
	return nil
}

// participantNotChannelSentence refuses the on-call participant at position (1-based) that is not a
// channel id: the handler's own check and the store's typed refusal answer it alike.
func participantNotChannelSentence(position int) string {
	return fmt.Sprintf("on-call schedule: participant %d is not a channel id", position)
}
