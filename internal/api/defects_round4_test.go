package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 (small defects, round 4, D-0297): the API halves of items 14, 15, 18, 19, 20 and 23.

// ── item 14: the component deleted between the plan and the page read ──────────────────────

// listRaceStore is the real store with a deletion injected before the conversion preview's second
// transaction — the read of the page's components — after its plan was computed in the first.
type listRaceStore struct {
	*store.Store
	beforeListComponentsByPage func(pageID string)
}

func (s *listRaceStore) ListComponentsByPage(ctx context.Context, pageID string) ([]domain.Component, error) {
	once(&s.beforeListComponentsByPage, pageID)
	return s.Store.ListComponentsByPage(ctx, pageID)
}

// TestConversionPreviewOfAComponentDeletedAfterItsPlanIsNotFound: the plan is computed in one
// transaction and the page's components are read in a second; a component, or its whole page,
// deleted between the two used to answer 200 over a list without it. It is 404, as for a component
// deleted before the plan.
func TestConversionPreviewOfAComponentDeletedAfterItsPlanIsNotFound(t *testing.T) {
	d := newBoundsDB(t)
	for _, tc := range []struct {
		name   string
		delete func(pageID, componentID string) error
	}{
		{"the component deleted", func(_, cid string) error { return d.st.DeleteComponent(d.ctx, cid, fixtureAuditActor) }},
		{"its page deleted", func(pid, _ string) error { return d.st.DeleteStatusPage(d.ctx, pid, fixtureAuditActor) }},
	} {
		pid, cid := d.pageWithComponent()
		rs := &listRaceStore{Store: d.st, beforeListComponentsByPage: func(string) {
			if err := tc.delete(pid, cid); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}}
		rec := do(quietHandler(rs).Router(), d.admin, http.MethodPost, "/api/v1/components/"+cid+"/conversion/preview",
			`{"source":"manual","manual_status":"degraded"}`)
		wantError(t, "preview with "+tc.name+" after the plan", rec, http.StatusNotFound, "not found")
		if rs.beforeListComponentsByPage != nil {
			t.Fatalf("%s: the deletion was never injected — the preview did not read the page's components", tc.name)
		}
	}
	// Untouched, the preview still answers 200.
	_, cid := d.pageWithComponent()
	d.created("untouched preview", d.do(http.MethodPost, "/api/v1/components/"+cid+"/conversion/preview",
		`{"source":"manual","manual_status":"degraded"}`))
}

// ── item 15: a stale preview is 409 ───────────────────────────────────────────────────────────

// TestConversionPreviewStaleIs409: the preview's stale refusal (a component changed under it) is
// answered as the confirm's: 409 with the documented code and the store's sentence without its prefix.
func TestConversionPreviewStaleIs409(t *testing.T) {
	err := fmt.Errorf("%w: component revision 4, read as 3 while it was previewed", store.ErrComponentConversionStale)
	h := quietHandler(conversionErrStore{fakeStore: seededStore(), err: err}).Router()
	wantError(t, "stale preview", do(h, o1Admin, http.MethodPost, "/api/v1/components/c1/conversion/preview", `{"source":"manual"}`),
		http.StatusConflict, "page_configuration_stale: component conversion preview is stale: component revision 4, read as 3 while it was previewed")
}

// ── item 18: the store's participant refusal, mapped ───────────────────────────────────────────

type participantErrStore struct{ *fakeStore }

func (participantErrStore) CreateOnCallSchedule(context.Context, domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	return domain.OnCallSchedule{}, &store.OnCallParticipantError{Position: 1}
}

func (participantErrStore) UpdateOnCallSchedule(context.Context, domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	return domain.OnCallSchedule{}, &store.OnCallParticipantError{Position: 1}
}

// TestOnCallParticipantRefusedByTheStoreIs400: the handler's own check comes first and stays; a
// participant only the store refuses (its typed *store.OnCallParticipantError) is the same 400, not
// the 500 an untyped error was.
func TestOnCallParticipantRefusedByTheStoreIs400(t *testing.T) {
	fs := seededStore()
	h := quietHandler(participantErrStore{fs}).Router()
	const ch = "00000000-0000-4000-8000-000000000001"
	body := `{"name":"primary","shift_seconds":3600,"anchor_at":"2026-12-01T00:00:00Z","participants":["` + ch + `"]}`
	wantError(t, "create refused by the store", do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/oncall-schedules", body),
		http.StatusBadRequest, "on-call schedule: participant 1 is not a channel id")
	// The handler's own check, unchanged.
	wantError(t, "create refused by the handler", do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/oncall-schedules",
		`{"name":"primary","shift_seconds":3600,"anchor_at":"2026-12-01T00:00:00Z","participants":["`+ch+`","x"]}`),
		http.StatusBadRequest, "on-call schedule: participant 2 is not a channel id")
}

// ── item 19: the refusals answered inline ─────────────────────────────────────────────────────

type inlineRefusalStore struct {
	*fakeStore
	err error
}

func (s inlineRefusalStore) AddIncidentUpdateByPrincipal(context.Context, domain.IncidentUpdate, store.AuditActor) (domain.IncidentUpdate, error) {
	return domain.IncidentUpdate{}, s.err
}

func (s inlineRefusalStore) CreateComponent(context.Context, domain.Component, store.AuditActor) (domain.Component, error) {
	return domain.Component{}, s.err
}

func (s inlineRefusalStore) CreateMonitorWithLinksByPrincipal(context.Context, domain.Monitor, store.MonitorLinks, store.AuditActor) (domain.Monitor, error) {
	return domain.Monitor{}, s.err
}

func (s inlineRefusalStore) UpdateMonitorByPrincipal(context.Context, domain.Monitor, store.AuditActor, bool, *[]string) (domain.Monitor, error) {
	return domain.Monitor{}, s.err
}

// TestInlineRefusalsCarryNoStorePrefix: each handler that answers a store refusal itself answers the
// refusal's sentence, never the "store: " the store gives every error.
func TestInlineRefusalsCarryNoStorePrefix(t *testing.T) {
	missing := store.SecretRefNotFoundError{Setting: "password_ref", Name: "db"}
	for _, tc := range []struct {
		name, method, path, body string
		err                      error
		want                     string
	}{
		{"incident status regression", http.MethodPost, "/api/v1/incidents/inc1/updates", `{"status":"investigating","body":"x"}`,
			fmt.Errorf("%w: investigating cannot follow identified", store.ErrStatusRegression),
			"incident status cannot move backward: investigating cannot follow identified"},
		{"component binding refused", http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"Web","manual_status":"operational"}`,
			fmt.Errorf("%w: the page is scoped to one project and this binding belongs to another", store.ErrComponentConversionTarget),
			"invalid conversion target for this component: the page is scoped to one project and this binding belongs to another"},
		{"create monitor, secret reference", http.MethodPost, "/api/v1/projects/p1/monitors",
			`{"name":"web","type":"http","target":"https://x.example/","interval_seconds":60,"timeout_seconds":5}`,
			fmt.Errorf("store: create monitor: %w", missing),
			`secret reference "db" for setting "password_ref" was not found in the project`},
		{"update monitor, secret reference", http.MethodPatch, "/api/v1/monitors/mon1", `{"name":"web"}`,
			missing, `secret reference "db" for setting "password_ref" was not found in the project`},
	} {
		h := quietHandler(inlineRefusalStore{fakeStore: seededStore(), err: tc.err}).Router()
		wantError(t, tc.name, do(h, o1Admin, tc.method, tc.path, tc.body), http.StatusBadRequest, tc.want)
	}
}

// TestTestConnectionAnswersNoInternalText: "Test connection" answers 502 — the result is unknown — with
// a sentence of its own for each known cause, and never the text of a broker, an agent queue or a
// database, which it logs instead.
func TestTestConnectionAnswersNoInternalText(t *testing.T) {
	const body = `{"type":"http","target":"https://x","region":"geo1"}`
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"no worker", fmt.Errorf("%w: no worker responded in region %q", dispatch.ErrTestUnanswered, "geo1"),
			http.StatusBadGateway, `the test was not answered: no worker responded in region "geo1"`},
		{"no worker queue", fmt.Errorf("%w: no worker queue for region %q (AMQP 312 NO_ROUTE)", dispatch.ErrTestUnanswered, "geo1"),
			http.StatusBadGateway, `the test was not answered: no worker queue for region "geo1" (AMQP 312 NO_ROUTE)`},
		{"credential", fmt.Errorf("%w: %s", dispatch.ErrTestCredentialRejected, "decrypt_failed"),
			http.StatusBadGateway, "credential test rejected: decrypt_failed"},
		{"credential, wrapped", fmt.Errorf("store: an enclosing step: %w", fmt.Errorf("%w: %s", dispatch.ErrTestCredentialRejected, "missing_reference")),
			http.StatusBadGateway, "credential test rejected: missing_reference"},
		{"probe error", domain.ProbeError{Reason: "decrypt_auth_failed"},
			http.StatusBadGateway, "probe_error: decrypt_auth_failed"},
		{"database", errors.New(`store: enqueue pull test: ERROR: relation "pull_tests" does not exist (SQLSTATE 42P01)`),
			http.StatusBadGateway, `the test could not be dispatched to region "geo1"; the result is unknown`},
		{"broker", errors.New("dispatch: test channel: Exception (504) Reason: \"channel/connection is not open\""),
			http.StatusBadGateway, `the test could not be dispatched to region "geo1"; the result is unknown`},
	} {
		h := quietHandler(seededStore()).WithTester(fakeProbe{err: tc.err}).Router()
		rec := do(h, o1Admin, http.MethodPost, "/api/v1/projects/p1/monitors/test", body)
		wantError(t, "test connection, "+tc.name, rec, tc.code, tc.want)
		if strings.Contains(rec.Body.String(), "store:") || strings.Contains(rec.Body.String(), "dispatch:") {
			t.Errorf("test connection, %s: the body carries internal text: %s", tc.name, rec.Body.String())
		}
	}
}

// ── item 20: a repeated revoke is audited once ─────────────────────────────────────────────────

// TestRepeatedAgentTokenRevokeIsAuditedOnce: revoking is idempotent; only the revoke that changed the
// token writes agenttoken.revoke.
func TestRepeatedAgentTokenRevokeIsAuditedOnce(t *testing.T) {
	d := newBoundsDB(t)
	id := d.createdID("create agent token", d.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":"geo3"}`))
	for i := 1; i <= 3; i++ {
		if rec := d.do(http.MethodDelete, "/api/v1/agent-tokens/"+id, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke %d = %d %s, want 204", i, rec.Code, rec.Body.String())
		}
	}
	var n int
	if err := d.conn.QueryRow(d.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'agenttoken.revoke'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d agenttoken.revoke rows after three revokes of one token, want 1", n)
	}
	if rec := d.do(http.MethodDelete, "/api/v1/agent-tokens/00000000-0000-4000-8000-0000000000dd", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke of an unknown token = %d, want 404", rec.Code)
	}
}

// ── item 23: a malformed incident id ───────────────────────────────────────────────────────────

// TestMalformedIncidentIDIs400: {incidentID} takes a UUID only — the short reference has a route of its
// own, by-ref, which keeps its one 404 — so a value that is not a UUID is the request's: 400 with
// iter-0230's sentence on every incident route, as a NUL already was, not 404.
func TestMalformedIncidentIDIs400(t *testing.T) {
	d := newBoundsDB(t)
	for _, tc := range []struct{ method, suffix, body string }{
		{http.MethodGet, "", ""},
		{http.MethodGet, "/updates", ""},
		{http.MethodGet, "/postmortem", ""},
		{http.MethodGet, "/phone-activity", ""},
		{http.MethodPost, "/updates", `{"status":"identified","body":"x"}`},
		{http.MethodPut, "/postmortem", `{"body":"x"}`},
		{http.MethodPost, "/acknowledge", ""},
	} {
		for _, bad := range []string{"not-a-uuid", "0000"} {
			wantError(t, tc.method+" "+bad+tc.suffix, d.do(tc.method, "/api/v1/incidents/"+bad+tc.suffix, tc.body),
				http.StatusBadRequest, "an id in the request is not a UUID")
		}
		for _, bad := range []string{"a%00b", "%FF%FE"} {
			wantError(t, tc.method+" "+bad+tc.suffix, d.do(tc.method, "/api/v1/incidents/"+bad+tc.suffix, tc.body),
				http.StatusBadRequest, "a text value contains a NUL character or is not valid UTF-8")
		}
		wantError(t, tc.method+" unknown"+tc.suffix,
			d.do(tc.method, "/api/v1/incidents/00000000-0000-4000-8000-0000000000ee"+tc.suffix, tc.body),
			http.StatusNotFound, "not found")
	}
	// by-ref keeps its one answer for a reference it cannot read.
	wantError(t, "by-ref malformed", d.do(http.MethodGet, "/api/v1/incidents/by-ref/not-a-uuid", ""), http.StatusNotFound, "not found")
}

// TestOIDCReloadErrorCarriesNoStoreText: a save whose provider rebuild fails reports reload_error. An
// IdP's own answer stays the diagnostic it is documented to be; the settings read back failing is the
// server's — a fixed sentence, its text logged.
func TestOIDCReloadErrorCarriesNoStoreText(t *testing.T) {
	ctrl := &fakeOIDC{active: true}
	h := newOIDCHandler(seededStore(), ctrl)
	full := `{"enabled":true,"issuer":"https://idp/x","client_id":"cerbix","client_secret":"keepme","redirect_url":"https://c/auth/callback"}`
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"settings unreadable", fmt.Errorf("%w: store: get oidc settings: ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", auth.ErrOIDCSettingsUnreadable),
			"the saved settings could not be read back; single sign-on was not reloaded"},
		{"IdP unreachable", errors.New(`Get "https://idp/x/.well-known/openid-configuration": dial tcp: connection refused`),
			`Get "https://idp/x/.well-known/openid-configuration": dial tcp: connection refused`},
	} {
		ctrl.syncErr = tc.err
		rec := do(h, globalAdmin, http.MethodPut, "/api/v1/settings/oidc", full)
		var v struct {
			ReloadError string `json:"reload_error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: save = %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if v.ReloadError != tc.want {
			t.Errorf("%s: reload_error = %q, want %q", tc.name, v.ReloadError, tc.want)
		}
	}
}
