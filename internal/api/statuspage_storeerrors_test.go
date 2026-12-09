package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// Defect G (iter-0229 round 2, D-0294): the status page, component and subscriber handlers answer
// a server failure 500 through serverError — never 400 with the store's text — and a page or a
// component deleted between the handler's reads 404, never 500. A cause the request itself made
// keeps the answer it had.

// wantError asserts the whole response: the status and a body that is exactly {"error": want}.
func wantError(t *testing.T, label string, rec *httptest.ResponseRecorder, code int, want string) {
	t.Helper()
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != code || body["error"] != want || len(body) != 1 {
		t.Errorf("%s = %d %s, want %d {\"error\":%q}", label, rec.Code, truncate(strings.TrimSpace(rec.Body.String())), code, want)
	}
}

func quietHandler(st api.Store) *api.Handler {
	return api.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8)
}

// ── updateComponent: the store's error classified ─────────────────────────────────────────

// updateComponentErrStore is the fake store with UpdateComponent failing with err, wrapped as the
// real store wraps the error of its UPDATE.
type updateComponentErrStore struct {
	*fakeStore
	err error
}

func (s updateComponentErrStore) UpdateComponent(context.Context, string, domain.Component, store.AuditActor) (domain.Component, error) {
	if errors.Is(s.err, store.ErrNotFound) {
		return domain.Component{}, s.err
	}
	return domain.Component{}, fmt.Errorf("store: update component: %w", s.err)
}

// The texts pgx gives a position outside PostgreSQL's integer (the UPDATE's sixth argument).
const (
	encodeOverMax  = "failed to encode args[5]: unable to encode 3000000000 into binary format for int4 (OID 23): 3000000000 is greater than maximum value for int4"
	encodeUnderMin = "failed to encode args[5]: unable to encode -3000000000 into binary format for int4 (OID 23): -3000000000 is less than minimum value for int4"
	// The sentences the request's two causes are answered with (iter-0230 C4): neither quotes the
	// store, the statement or PostgreSQL.
	nulSentence      = "a text value contains a NUL character or is not valid UTF-8"
	positionSentence = "position must be between -2147483648 and 2147483647"
)

// TestUpdateComponentStoreErrors: an infrastructure failure of UpdateComponent is 500 "internal
// error" and its text is not in the answer; the two causes a request can make — a text with a NUL
// character (22021) and a position outside PostgreSQL's integer — are 400 with a sentence of their
// own and nothing of the store's text (iter-0230 C4: the position is refused before the store is
// asked); a component gone meanwhile keeps 404.
func TestUpdateComponentStoreErrors(t *testing.T) {
	const path = "/api/v1/components/c1"
	for _, tc := range []struct {
		name     string
		err      error
		body     string
		wantCode int
		wantErr  string
	}{
		{"connection reset", errors.New("connection reset by peer"), `{"name":"API"}`, http.StatusInternalServerError, "internal error"},
		{"admin shutdown", &pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"}, `{"name":"API"}`, http.StatusInternalServerError, "internal error"},
		// A deadlock victim is serverError's net since iter-0232 round 7: 503, try again.
		{"deadlock", &pgconn.PgError{Severity: "ERROR", Code: "40P01", Message: "deadlock detected"}, `{"name":"API"}`, http.StatusServiceUnavailable, auth.DeadlockSentence},
		{"deadline", context.DeadlineExceeded, `{"name":"API"}`, http.StatusInternalServerError, "internal error"},
		{"canceled", context.Canceled, `{"name":"API"}`, http.StatusInternalServerError, "internal error"},
		// An encode failure with a position PostgreSQL can hold is not the request's: 500.
		{"encode failure, position in range", errors.New(encodeOverMax), `{"name":"API","position":7}`, http.StatusInternalServerError, "internal error"},
		{"NUL character", &pgconn.PgError{Severity: "ERROR", Code: "22021", Message: `invalid byte sequence for encoding "UTF8": 0x00`}, `{"name":"A\u0000PI"}`, http.StatusBadRequest, nulSentence},
		{"position over int4", errors.New(encodeOverMax), `{"name":"API","position":3000000000}`, http.StatusBadRequest, positionSentence},
		{"position under int4", errors.New(encodeUnderMin), `{"name":"API","position":-3000000000}`, http.StatusBadRequest, positionSentence},
		{"component gone", store.ErrNotFound, `{"name":"API"}`, http.StatusNotFound, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := quietHandler(updateComponentErrStore{fakeStore: seededStore(), err: tc.err}).Router()
			rec := do(h, o1Admin, http.MethodPatch, path, tc.body)
			wantError(t, "update component on "+tc.name, rec, tc.wantCode, tc.wantErr)
		})
	}
	// A valid edit is answered as before.
	if rec := do(newHandler(seededStore()), o1Admin, http.MethodPatch, path, `{"name":"API v2","position":3}`); rec.Code != http.StatusOK {
		t.Fatalf("valid update = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// ── a page or a component deleted between the handler's reads (fake store) ──────────────────

// pageGoneStore is the fake store as it is when the component's page is deleted after the
// component was read: GetStatusPage answers the real store's not-found.
type pageGoneStore struct{ *fakeStore }

func (pageGoneStore) GetStatusPage(context.Context, string) (domain.StatusPage, error) {
	return domain.StatusPage{}, store.ErrNotFound
}

// TestComponentPageDeletedBetweenReads: every handler that reads a component and then its page —
// deleteComponent and the three behind componentAccess (update, conversion preview, conversion
// confirm) — answers a page deleted between the two reads 404 "not found", as for a missing page.
func TestComponentPageDeletedBetweenReads(t *testing.T) {
	h := quietHandler(pageGoneStore{seededStore()}).Router()
	for _, tc := range []struct{ name, method, path, body string }{
		{"delete component", http.MethodDelete, "/api/v1/components/c1", ""},
		{"update component", http.MethodPatch, "/api/v1/components/c1", `{"name":"API"}`},
		{"conversion preview", http.MethodPost, "/api/v1/components/c1/conversion/preview", `{"source":"manual"}`},
		{"conversion confirm", http.MethodPost, "/api/v1/components/c1/conversion", `{"source":"manual","revision":0,"page_generation":0}`},
	} {
		wantError(t, tc.name+" with the page gone", do(h, o1Admin, tc.method, tc.path, tc.body), http.StatusNotFound, "not found")
	}
}

// writeGoneStore is the fake store as it is when the row is deleted after the handler's access
// read: the write itself answers the real store's not-found.
type writeGoneStore struct{ *fakeStore }

func (writeGoneStore) DeleteComponent(context.Context, string, store.AuditActor) error {
	return store.ErrNotFound
}
func (writeGoneStore) UpdateStatusPage(context.Context, domain.StatusPage, store.AuditActor) (domain.StatusPage, error) {
	return domain.StatusPage{}, store.ErrNotFound
}
func (writeGoneStore) DeleteStatusPage(context.Context, string, store.AuditActor) error {
	return store.ErrNotFound
}

// TestStatusPageWriteAfterDeletion: a component or page deleted between the handler's read and its
// write — deleteComponent, updateStatusPage, deleteStatusPage — is 404 "not found", not 500.
func TestStatusPageWriteAfterDeletion(t *testing.T) {
	h := quietHandler(writeGoneStore{seededStore()}).Router()
	for _, tc := range []struct{ name, method, path, body string }{
		{"delete component", http.MethodDelete, "/api/v1/components/c1", ""},
		{"update status page", http.MethodPatch, "/api/v1/status-pages/sp1", `{"title":"Renamed"}`},
		{"delete status page", http.MethodDelete, "/api/v1/status-pages/sp1", ""},
	} {
		wantError(t, tc.name+" after a concurrent deletion", do(h, o1Admin, tc.method, tc.path, tc.body), http.StatusNotFound, "not found")
	}
}

// ── subscribe: the store's error classified ──────────────────────────────────────────────

type createSubscriberErrStore struct {
	*fakeStore
	err error
}

func (s createSubscriberErrStore) CreateSubscriber(context.Context, domain.Subscriber) (domain.Subscriber, error) {
	return domain.Subscriber{}, fmt.Errorf("store: create subscriber: %w", s.err)
}

// TestSubscribeStoreErrors: a server failure of CreateSubscriber is 500 "internal error" instead of
// 400 "could not subscribe"; the page deleted between the slug read and the insert (the subscriber's
// key to its page, 23503) is 404 "not found", the answer for a page that does not exist.
func TestSubscribeStoreErrors(t *testing.T) {
	const path = "/api/v1/public/status-pages/acme-status/subscribers"
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
		wantErr  string
	}{
		{"connection reset", errors.New("connection reset by peer"), http.StatusInternalServerError, "internal error"},
		{"admin shutdown", &pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"}, http.StatusInternalServerError, "internal error"},
		{"token collision", &pgconn.PgError{Severity: "ERROR", Code: "23505", ConstraintName: "subscribers_confirm_token_key"}, http.StatusInternalServerError, "internal error"},
		{"page deleted meanwhile", &pgconn.PgError{Severity: "ERROR", Code: "23503", ConstraintName: "subscribers_status_page_id_fkey"}, http.StatusNotFound, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hd := quietHandler(createSubscriberErrStore{fakeStore: seededStore(), err: tc.err})
			hd.WithMailer(&fakeMailer{})
			rec := do(hd.PublicRouter(), outsider, http.MethodPost, path, `{"email":"a@x.com"}`)
			wantError(t, "subscribe on "+tc.name, rec, tc.wantCode, tc.wantErr)
		})
	}
	// A valid subscription is answered as before.
	if rec := do(newPublicHandlerWithMailer(seededStore(), &fakeMailer{}), outsider, http.MethodPost, path, `{"email":"a@x.com"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("valid subscribe = %d %s, want 202", rec.Code, rec.Body.String())
	}
}

// ── the same over the real store ─────────────────────────────────────────────────────────

// raceStore is the real store with a deletion injected between the handler's reads: each hook runs
// once, before the call it is named after, and then the real call runs.
type raceStore struct {
	*store.Store
	beforeGetStatusPage    func(id string)
	beforeUpdateStatusPage func(id string)
	beforeDeleteStatusPage func(id string)
	beforeDeleteComponent  func(id string)
	beforeCreateSubscriber func(pageID string)
	updateComponentCtx     func(context.Context) context.Context
}

func once(f *func(string), arg string) {
	if *f != nil {
		g := *f
		*f = nil
		g(arg)
	}
}

func (s *raceStore) GetStatusPage(ctx context.Context, id string) (domain.StatusPage, error) {
	once(&s.beforeGetStatusPage, id)
	return s.Store.GetStatusPage(ctx, id)
}

func (s *raceStore) UpdateStatusPage(ctx context.Context, sp domain.StatusPage, actor store.AuditActor) (domain.StatusPage, error) {
	once(&s.beforeUpdateStatusPage, sp.ID)
	return s.Store.UpdateStatusPage(ctx, sp, actor)
}

func (s *raceStore) DeleteStatusPage(ctx context.Context, id string, actor store.AuditActor) error {
	once(&s.beforeDeleteStatusPage, id)
	return s.Store.DeleteStatusPage(ctx, id, actor)
}

func (s *raceStore) DeleteComponent(ctx context.Context, id string, actor store.AuditActor) error {
	once(&s.beforeDeleteComponent, id)
	return s.Store.DeleteComponent(ctx, id, actor)
}

func (s *raceStore) CreateSubscriber(ctx context.Context, sub domain.Subscriber) (domain.Subscriber, error) {
	once(&s.beforeCreateSubscriber, sub.StatusPageID)
	return s.Store.CreateSubscriber(ctx, sub)
}

func (s *raceStore) UpdateComponent(ctx context.Context, orgID string, c domain.Component, actor store.AuditActor) (domain.Component, error) {
	if s.updateComponentCtx != nil {
		ctx = s.updateComponentCtx(ctx)
	}
	return s.Store.UpdateComponent(ctx, orgID, c, actor)
}

// page creates a status page (public, so the public routes reach it) with one manual component,
// and returns their ids.
func (d *boundsDB) pageWithComponent() (pageID, componentID string) {
	d.t.Helper()
	slug := d.uniq("defect-g")
	pageID = d.createdID("create page", d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages",
		`{"slug":"`+slug+`","title":"G","visibility":"public"}`))
	componentID = d.createdID("create component", d.do(http.MethodPost, "/api/v1/status-pages/"+pageID+"/components",
		`{"name":"Web","manual_status":"operational"}`))
	return pageID, componentID
}

// TestUpdateComponentStoreErrorsRealStore: over the real store, the causes a request can make are
// 400 with their own sentence and nothing of the store's text (iter-0230 C4), and a real
// infrastructure failure (the database call's deadline passed) is 500 with nothing of its text.
func TestUpdateComponentStoreErrorsRealStore(t *testing.T) {
	d := newBoundsDB(t)
	_, cid := d.pageWithComponent()
	path := "/api/v1/components/" + cid
	for _, tc := range []struct{ name, body, want string }{
		{"NUL in the name", `{"name":"W\u0000eb"}`, nulSentence},
		{"NUL in the description", `{"name":"Web","description":"a\u0000b"}`, nulSentence},
		{"NUL in the group", `{"name":"Web","group":"g\u0000"}`, nulSentence},
		{"position over int4", `{"name":"Web","position":3000000000}`, positionSentence},
		{"position under int4", `{"name":"Web","position":-3000000000}`, positionSentence},
	} {
		wantError(t, tc.name, d.do(http.MethodPatch, path, tc.body), http.StatusBadRequest, tc.want)
	}
	d.created("valid update", d.do(http.MethodPatch, path, `{"name":"Web 2","position":2147483647}`))

	rs := &raceStore{Store: d.st, updateComponentCtx: func(ctx context.Context) context.Context {
		past, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return past
	}}
	h := quietHandler(rs).Router()
	wantError(t, "update component past its deadline", do(h, d.admin, http.MethodPatch, path, `{"name":"Web 3"}`),
		http.StatusInternalServerError, "internal error")
}

// TestStatusPageDeletedBetweenReadsRealStore: the deletions injected between the handler's reads,
// on the real store. Each one answers 404 "not found".
func TestStatusPageDeletedBetweenReadsRealStore(t *testing.T) {
	d := newBoundsDB(t)
	deletePage := func(id string) {
		if err := d.st.DeleteStatusPage(d.ctx, id, fixtureAuditActor); err != nil {
			t.Fatalf("delete page %s: %v", id, err)
		}
	}
	deleteComponent := func(id string) {
		if err := d.st.DeleteComponent(d.ctx, id, fixtureAuditActor); err != nil {
			t.Fatalf("delete component %s: %v", id, err)
		}
	}

	// The page deleted after the component was read: deleteComponent and componentAccess.
	for _, tc := range []struct{ name, method, suffix, body string }{
		{"delete component", http.MethodDelete, "", ""},
		{"update component", http.MethodPatch, "", `{"name":"Web"}`},
		{"conversion preview", http.MethodPost, "/conversion/preview", `{"source":"manual"}`},
		{"conversion confirm", http.MethodPost, "/conversion", `{"source":"manual","revision":0,"page_generation":0}`},
	} {
		_, cid := d.pageWithComponent()
		rs := &raceStore{Store: d.st, beforeGetStatusPage: deletePage}
		rec := do(quietHandler(rs).Router(), d.admin, tc.method, "/api/v1/components/"+cid+tc.suffix, tc.body)
		wantError(t, tc.name+" with the page deleted between the reads", rec, http.StatusNotFound, "not found")
	}

	// The component deleted after it was read, before its deletion.
	_, cid := d.pageWithComponent()
	rs := &raceStore{Store: d.st, beforeDeleteComponent: deleteComponent}
	wantError(t, "delete component deleted meanwhile",
		do(quietHandler(rs).Router(), d.admin, http.MethodDelete, "/api/v1/components/"+cid, ""), http.StatusNotFound, "not found")

	// The page deleted after statusPageAccess read it, before its update or deletion.
	pid, _ := d.pageWithComponent()
	rs = &raceStore{Store: d.st, beforeUpdateStatusPage: deletePage}
	wantError(t, "update status page deleted meanwhile",
		do(quietHandler(rs).Router(), d.admin, http.MethodPatch, "/api/v1/status-pages/"+pid, `{"title":"T"}`), http.StatusNotFound, "not found")
	pid, _ = d.pageWithComponent()
	rs = &raceStore{Store: d.st, beforeDeleteStatusPage: deletePage}
	wantError(t, "delete status page deleted meanwhile",
		do(quietHandler(rs).Router(), d.admin, http.MethodDelete, "/api/v1/status-pages/"+pid, ""), http.StatusNotFound, "not found")

	// The page deleted after the public subscribe read it by its slug, before the insert.
	pid, _ = d.pageWithComponent()
	page, err := d.st.GetStatusPage(d.ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	rs = &raceStore{Store: d.st, beforeCreateSubscriber: deletePage}
	hd := quietHandler(rs)
	hd.WithMailer(&fakeMailer{})
	wantError(t, "subscribe to a page deleted meanwhile",
		do(hd.PublicRouter(), d.admin, http.MethodPost, "/api/v1/public/status-pages/"+page.Slug+"/subscribers", `{"email":"a@example.com"}`),
		http.StatusNotFound, "not found")

	// Untouched, every one of them still answers as before.
	pid, cid = d.pageWithComponent()
	d.created("update component", d.do(http.MethodPatch, "/api/v1/components/"+cid, `{"name":"Web 2"}`))
	d.created("update page", d.do(http.MethodPatch, "/api/v1/status-pages/"+pid, `{"title":"T2"}`))
	if rec := d.do(http.MethodDelete, "/api/v1/components/"+cid, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete component = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if rec := d.do(http.MethodDelete, "/api/v1/status-pages/"+pid, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete page = %d %s, want 204", rec.Code, rec.Body.String())
	}
}

// malformedIDSentence is the answer to an id the request carried that is not a UUID, when the
// store is what found it out (iter-0230 C2).
const malformedIDSentence = "an id in the request is not a UUID"

// TestStatusPageDoorsRefuseRequestValues (iter-0230 C1–C3, iter-0229's item 13), on the real store:
// a NUL character in any text of a status page or a component, a component's position outside
// PostgreSQL's integer, a malformed id in the path and a malformed service or monitor id in a
// conversion are 400 — never 500 — and say nothing of the store.
func TestStatusPageDoorsRefuseRequestValues(t *testing.T) {
	d := newBoundsDB(t)
	pageID, cid := d.pageWithComponent()
	pages := "/api/v1/organizations/" + d.orgID + "/status-pages"
	for _, tc := range []struct {
		name, method, path, body, want string
	}{
		{"create component: NUL in the name", http.MethodPost, "/api/v1/status-pages/" + pageID + "/components", `{"name":"W\u0000eb"}`, nulSentence},
		{"create component: NUL in the description", http.MethodPost, "/api/v1/status-pages/" + pageID + "/components", `{"name":"Web","description":"a\u0000b"}`, nulSentence},
		{"create component: NUL in the group", http.MethodPost, "/api/v1/status-pages/" + pageID + "/components", `{"name":"Web","group":"g\u0000"}`, nulSentence},
		{"create component: position over int4", http.MethodPost, "/api/v1/status-pages/" + pageID + "/components", `{"name":"Web","position":3000000000}`, positionSentence},
		{"create component: position under int4", http.MethodPost, "/api/v1/status-pages/" + pageID + "/components", `{"name":"Web","position":-3000000000}`, positionSentence},
		{"create status page: NUL in the title", http.MethodPost, pages, `{"slug":"nul-title","title":"T\u0000"}`, nulSentence},
		{"create status page: NUL in the slug", http.MethodPost, pages, `{"slug":"nul\u0000slug","title":"T"}`, nulSentence},
		{"update status page: NUL in the title", http.MethodPatch, "/api/v1/status-pages/" + pageID, `{"title":"T\u0000"}`, nulSentence},
		{"get status page: malformed id", http.MethodGet, "/api/v1/status-pages/not-a-uuid", "", malformedIDSentence},
		{"update status page: malformed id", http.MethodPatch, "/api/v1/status-pages/not-a-uuid", `{"title":"T"}`, malformedIDSentence},
		{"delete status page: malformed id", http.MethodDelete, "/api/v1/status-pages/not-a-uuid", "", malformedIDSentence},
		{"components of a malformed page id", http.MethodGet, "/api/v1/status-pages/not-a-uuid/components", "", malformedIDSentence},
		{"update component: malformed id", http.MethodPatch, "/api/v1/components/not-a-uuid", `{"name":"Web"}`, malformedIDSentence},
		{"delete component: malformed id", http.MethodDelete, "/api/v1/components/not-a-uuid", "", malformedIDSentence},
		{"delete subscriber: malformed id", http.MethodDelete, "/api/v1/status-pages/" + pageID + "/subscribers/not-a-uuid", "", malformedIDSentence},
		{"preview: malformed service_id", http.MethodPost, "/api/v1/components/" + cid + "/conversion/preview", `{"source":"service","service_id":"not-a-uuid"}`, "an id in the request is not a UUID"},
		{"preview: malformed monitor_id", http.MethodPost, "/api/v1/components/" + cid + "/conversion/preview", `{"source":"monitor","monitor_id":"not-a-uuid"}`, "an id in the request is not a UUID"},
		{"confirm: malformed service_id", http.MethodPost, "/api/v1/components/" + cid + "/conversion", `{"source":"service","service_id":"not-a-uuid","revision":1,"page_generation":1}`, "an id in the request is not a UUID"},
		{"confirm: malformed monitor_id", http.MethodPost, "/api/v1/components/" + cid + "/conversion", `{"source":"monitor","monitor_id":"not-a-uuid","revision":1,"page_generation":1}`, "an id in the request is not a UUID"},
	} {
		wantError(t, tc.name, d.do(tc.method, tc.path, tc.body), http.StatusBadRequest, tc.want)
	}
}

// conversionErrStore is the fake store with a component conversion's preview and confirm failing
// with err, wrapped as the store wraps the errors of its statements.
type conversionErrStore struct {
	*fakeStore
	err error
}

func (s conversionErrStore) PreviewComponentConversion(context.Context, string, string, store.ComponentConversionTarget) (store.ComponentConversionPlan, error) {
	return store.ComponentConversionPlan{}, fmt.Errorf("store: preview component conversion: %w", s.err)
}

func (s conversionErrStore) ConfirmComponentConversion(context.Context, string, string, store.ComponentConversionTarget, int64, int64, store.GraphActor) (domain.Component, error) {
	return domain.Component{}, fmt.Errorf("store: confirm component conversion: %w", s.err)
}

// TestComponentConversionPageGoneMeanwhile (iter-0230 A, iter-0229's review note P3-1): when the
// store reports the page or the component deleted between its statements as a wrapped not-found,
// the preview and the confirm answer 404 "not found"; a real server error stays 500.
func TestComponentConversionPageGoneMeanwhile(t *testing.T) {
	const comp = "/api/v1/components/c1"
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
		wantErr  string
	}{
		{"page or component deleted meanwhile", store.ErrNotFound, http.StatusNotFound, "not found"},
		{"connection reset", errors.New("connection reset by peer"), http.StatusInternalServerError, "internal error"},
	} {
		h := quietHandler(conversionErrStore{fakeStore: seededStore(), err: tc.err}).Router()
		wantError(t, "preview on "+tc.name, do(h, o1Admin, http.MethodPost, comp+"/conversion/preview", `{"source":"manual"}`),
			tc.wantCode, tc.wantErr)
		wantError(t, "confirm on "+tc.name, do(h, o1Admin, http.MethodPost, comp+"/conversion",
			`{"source":"manual","revision":1,"page_generation":1}`), tc.wantCode, tc.wantErr)
	}
}
