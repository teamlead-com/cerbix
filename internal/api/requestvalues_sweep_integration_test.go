package api_test

// iter-0230 C (D-0295): no request value a client can send is a server error, and no answer carries
// the text of a database error. The sweep drives EVERY route the API mounts — the session router,
// the public router, the agent router and the provider callbacks — over the real store, in a
// database of its own:
//
//   - every path parameter replaced, one at a time, by a malformed value ("not-a-uuid", a NUL
//     character and a byte that is not UTF-8), the others naming entities that exist, as a global
//     admin and as the organization's admin;
//   - every query parameter openapi.yaml declares as a UUID replaced by "not-a-uuid";
//   - for every operation with a JSON request body, every string field of its openapi.yaml schema,
//     one at a time, set to a value with a NUL character, and every UUID field to "not-a-uuid".
//
// Each answer must be a status other than 500, and its body must hold no database text (SQLSTATE,
// pgx, `ERROR:`, a statement's argument, PostgreSQL's sentences). The routes are read from the
// source, not listed here, so a route added later is swept without touching this file. A pattern
// one handler dispatches to several operations (compoundRoutes) is swept as each of its branches.
//
// The sweep also holds openapi.yaml to what it saw (iter-0230 round 2): an operation the sweep
// sends that answered 400 documents 400, and one that documents 400 answered it to some request of
// the sweep — a documented 400 nobody can reach is as wrong as a reachable one left out.
//
// And it holds every route to one rule for an id (iter-0232 round 2, D-0297): an id in the path, a
// UUID query parameter or a UUID field of the body that is not UUID text answers 400
// `an id in the request is not a UUID`, one with a NUL character or bytes that are not UTF-8 the NUL
// sentence — whoever asks, before any other check — and a well-formed id that names nothing is never
// one of the two (checkIDRule).
//
// Round 4 (iter-0232): a body's id that may not be empty — a required one, a list's element — is also
// sent empty and held to the rule, before anything is written or an agent's result published; every
// id of an existing entity is also sent in upper case and must be answered as in lower case, never
// echoed in upper case (checkUpperCaseIDs); and every sign-in operation openapi.yaml documents
// (/auth/*) is swept too, on an authenticator of the sweep's own, with no ERROR logged for a request
// value (checkAuthLogs).
//
// Round 6 (iter-0232): every id of a body is also sent as white space alone and as a UUID with a space
// at each end, both malformed under the rule, which judges an id as sent (idWhitespaceValues); the
// check executor of POST …/monitors/test fails the sweep when it is handed a text with a NUL; and the
// routes that write nothing are held to the reviewer's rule (checkWriteNothingRoutes).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// sweepAgentToken authenticates the sweep's agent requests (the static token, as in a test stack).
const sweepAgentToken = "sweep-agent-token-0123456789"

type sweepRoute struct {
	method, pattern string
}

func (r sweepRoute) String() string { return r.method + " " + r.pattern }

// compoundRoutes are the mounted patterns whose handler dispatches on the VALUES of its wildcards,
// each with the operations it serves. ServeMux refuses `GET /api/v1/incidents/by-ref/{ref}` beside
// `GET /api/v1/incidents/{incidentID}/updates`, so one two-segment pattern carries both, and
// getIncidentSubroute picks the operation (api.go). Sweeping the pattern itself would break only its
// first wildcard and keep one fixed second segment — the branch whose value it happened to pick — so
// the sweep sends each branch as the route openapi.yaml describes; the mux still routes every one of
// them to the compound pattern. TestSweepRoutesAreOpenAPIOperations fails on a compound pattern
// missing here, since no openapi.yaml operation carries a dispatcher's generic wildcards.
var compoundRoutes = map[sweepRoute][]sweepRoute{
	{"GET", "/api/v1/incidents/{first}/{second}"}: {
		{"GET", "/api/v1/incidents/by-ref/{ref}"},
		{"GET", "/api/v1/incidents/{incidentID}/updates"},
		{"GET", "/api/v1/incidents/{incidentID}/postmortem"},
		{"GET", "/api/v1/incidents/{incidentID}/phone-activity"},
	},
}

// undocumentedRoute is a route openapi.yaml leaves to another document on purpose: the agent
// protocol ("an agent route outside this document").
func undocumentedRoute(r sweepRoute) bool {
	return strings.HasPrefix(r.pattern, "/api/v1/agent/")
}

// mountedRoutes reads every "METHOD /api/v1/…" pattern the package registers on a ServeMux — the
// string literals and constants passed to Handle/HandleFunc in non-test files — with each compound
// pattern replaced by its branches.
func mountedRoutes(t *testing.T) []sweepRoute {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]string{}
	var calls []*ast.CallExpr
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, name := range n.Names {
					if i < len(n.Values) {
						if lit, ok := n.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[name.Name], _ = strconv.Unquote(lit.Value)
						}
					}
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") && len(n.Args) == 2 {
					calls = append(calls, n)
				}
			}
			return true
		})
	}
	seen := map[sweepRoute]bool{}
	var out []sweepRoute
	for _, c := range calls {
		var pattern string
		switch a := c.Args[0].(type) {
		case *ast.BasicLit:
			pattern, _ = strconv.Unquote(a.Value)
		case *ast.Ident:
			pattern = consts[a.Name]
		}
		method, path, ok := strings.Cut(pattern, " ")
		if !ok || !strings.HasPrefix(path, "/api/v1/") {
			continue
		}
		r := sweepRoute{method, path}
		expanded := []sweepRoute{r}
		if branches, ok := compoundRoutes[r]; ok {
			expanded = branches
			seen[r] = true
		}
		for _, x := range expanded {
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	for c := range compoundRoutes {
		if !seen[c] {
			t.Fatalf("compoundRoutes names %s, which the source no longer mounts", c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].pattern != out[j].pattern {
			return out[i].pattern < out[j].pattern
		}
		return out[i].method < out[j].method
	})
	if len(out) < 200 {
		t.Fatalf("read %d mounted routes from the source, want the whole API (200 or more)", len(out))
	}
	return out
}

// ── openapi.yaml ────────────────────────────────────────────────────────────────────────────────

type oaDoc struct {
	Tags       []struct{ Name string }   `yaml:"tags"`
	Paths      map[string]map[string]any `yaml:"paths"`
	Components struct {
		Schemas    map[string]map[string]any `yaml:"schemas"`
		Parameters map[string]map[string]any `yaml:"parameters"`
	} `yaml:"components"`
}

func readSweepOpenAPI(t *testing.T) oaDoc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var d oaDoc
	if err := yaml.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func (d oaDoc) resolve(s map[string]any) map[string]any {
	for i := 0; i < 8 && s != nil; i++ {
		ref, _ := s["$ref"].(string)
		if ref == "" {
			break
		}
		s = d.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
	}
	if all, ok := s["allOf"].([]any); ok {
		merged := map[string]any{"type": "object", "properties": map[string]any{}}
		var required []any
		for _, part := range all {
			p := d.resolve(asMap(part))
			for k, v := range asMap(p["properties"]) {
				asMap(merged["properties"])[k] = v
			}
			if r, ok := p["required"].([]any); ok {
				required = append(required, r...)
			}
			if p["type"] != nil && p["type"] != "object" && len(asMap(p["properties"])) == 0 {
				return p
			}
		}
		merged["required"] = required
		return merged
	}
	if one, ok := s["oneOf"].([]any); ok && len(one) > 0 {
		return d.resolve(asMap(one[0]))
	}
	return s
}

// pathItem is openapi.yaml's path item of a route pattern. The names of the wildcards do not matter
// to a client and may differ (the telephony routes are {route_key} in the source and {routeKey} in
// openapi.yaml), so a pattern is matched by its shape when its spelling is not there.
func (d oaDoc) pathItem(pattern string) map[string]any {
	if item, ok := d.Paths[pattern]; ok {
		return item
	}
	shape := sweepWildcard.ReplaceAllString(pattern, "{}")
	for p, item := range d.Paths {
		if sweepWildcard.ReplaceAllString(p, "{}") == shape {
			return item
		}
	}
	return nil
}

// operation returns the operation object of a route, or nil when openapi.yaml does not describe it.
func (d oaDoc) operation(r sweepRoute) map[string]any {
	item := d.pathItem(r.pattern)
	if item == nil {
		return nil
	}
	return asMap(item[strings.ToLower(r.method)])
}

func (d oaDoc) param(p map[string]any) map[string]any {
	if ref, _ := p["$ref"].(string); ref != "" {
		return d.Components.Parameters[strings.TrimPrefix(ref, "#/components/parameters/")]
	}
	return p
}

// queryParam is one query parameter an operation documents.
type queryParam struct {
	name string
	// uuid: the schema is `format: uuid`; text: a string or a list of strings, so a NUL and bytes
	// that are not UTF-8 can be sent in it (iter-0232 round 5).
	uuid, text, required bool
	sample               any // the schema's sample, for a required parameter the sweep does not break
}

// queryParams lists the query parameters a route documents — the path item's and the operation's.
func (d oaDoc) queryParams(r sweepRoute) []queryParam {
	var params []any
	if item := d.pathItem(r.pattern); item != nil {
		if ps, ok := item["parameters"].([]any); ok {
			params = append(params, ps...)
		}
	}
	if op := d.operation(r); op != nil {
		if ps, ok := op["parameters"].([]any); ok {
			params = append(params, ps...)
		}
	}
	var out []queryParam
	for _, p := range params {
		pm := d.param(asMap(p))
		if pm["in"] != "query" {
			continue
		}
		s := d.resolve(asMap(pm["schema"]))
		elem := s
		if s["type"] == "array" {
			elem = d.resolve(asMap(s["items"]))
		}
		required, _ := pm["required"].(bool)
		out = append(out, queryParam{name: pm["name"].(string), uuid: s["format"] == "uuid", text: elem["type"] == "string",
			required: required, sample: d.sample(s, 0)})
	}
	return out
}

// uuidQueryParams lists the query parameters of a route whose schema is a UUID.
func (d oaDoc) uuidQueryParams(r sweepRoute) []string {
	var out []string
	for _, p := range d.queryParams(r) {
		if p.uuid {
			out = append(out, p.name)
		}
	}
	return out
}

// bodySchema is the JSON request body's schema of a route, or nil.
func (d oaDoc) bodySchema(r sweepRoute) map[string]any {
	op := d.operation(r)
	if op == nil {
		return nil
	}
	content := asMap(asMap(op["requestBody"])["content"])
	return asMap(asMap(content["application/json"])["schema"])
}

// sample builds a value of a schema: its example, default or first enum when it has one, a
// plausible value otherwise. Only required properties are included.
func (d oaDoc) sample(s map[string]any, depth int) any {
	s = d.resolve(s)
	if s == nil || depth > 6 {
		return nil
	}
	if ex, ok := s["example"]; ok {
		return ex
	}
	if def, ok := s["default"]; ok && def != nil {
		return def
	}
	if enum, ok := s["enum"].([]any); ok && len(enum) > 0 {
		return enum[0]
	}
	switch s["type"] {
	case "object", nil:
		out := map[string]any{}
		props := asMap(s["properties"])
		req, _ := s["required"].([]any)
		for _, k := range req {
			name, _ := k.(string)
			if ps, ok := props[name]; ok {
				out[name] = d.sample(asMap(ps), depth+1)
			}
		}
		return out
	case "array":
		if v := d.sample(asMap(s["items"]), depth+1); v != nil {
			return []any{v}
		}
		return []any{}
	case "string":
		switch s["format"] {
		case "uuid":
			return "00000000-0000-4000-8000-000000000001"
		case "date-time":
			return "2026-01-01T00:00:00Z"
		case "uri", "url":
			return "https://example.com/x"
		case "email":
			return "sweep@example.com"
		}
		return "x"
	case "integer", "number":
		if m, ok := s["minimum"]; ok {
			return m
		}
		return 1
	case "boolean":
		return false
	}
	return nil
}

// stringLeaf is one string field of a request schema: its path through objects (an array's first
// element is "0"), whether it is a UUID, and whether it may not be empty — a property its object's
// schema requires, or an element of a list (iter-0232 round 4): an empty required id is a malformed
// one, an empty optional id the field left out.
type stringLeaf struct {
	path        []string
	uuid        bool
	required    bool
	format      string // the schema's format, as openapi.yaml spells it
	description string // the schema's description
}

// stringLeaves lists every string field of a request schema, each once: through every branch of an
// allOf, oneOf or anyOf, every property of an object and the items of an array, so no field of any
// shape a request may take escapes the sweep (iter-0232 round 3).
func (d oaDoc) stringLeaves(s map[string]any, prefix []string, depth int, out *[]stringLeaf) {
	seen := map[string]bool{}
	for _, l := range *out {
		seen[strings.Join(l.path, ".")] = true
	}
	// required is whether the schema s, at prefix, may not be empty: a required property of its
	// object, or an array's element.
	var walk func(s map[string]any, prefix []string, depth int, required bool)
	walk = func(s map[string]any, prefix []string, depth int, required bool) {
		if s == nil || depth > 10 {
			return
		}
		if ref, _ := s["$ref"].(string); ref != "" {
			walk(d.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")], prefix, depth+1, required)
			return
		}
		for _, k := range []string{"allOf", "oneOf", "anyOf"} {
			parts, _ := s[k].([]any)
			for _, part := range parts {
				walk(asMap(part), prefix, depth+1, required)
			}
		}
		switch s["type"] {
		case "string":
			key := strings.Join(prefix, ".")
			if !seen[key] {
				seen[key] = true
				format, _ := s["format"].(string)
				description, _ := s["description"].(string)
				*out = append(*out, stringLeaf{path: append([]string(nil), prefix...), uuid: format == "uuid", required: required,
					format: format, description: description})
			} else {
				for i := range *out {
					if strings.Join((*out)[i].path, ".") == key {
						(*out)[i].uuid = (*out)[i].uuid || s["format"] == "uuid"
						(*out)[i].required = (*out)[i].required || required
					}
				}
			}
		case "array":
			walk(asMap(s["items"]), append(append([]string(nil), prefix...), "0"), depth+1, true)
		case "object", nil:
			props := asMap(s["properties"])
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			sort.Strings(names)
			req := map[string]bool{}
			if r, ok := s["required"].([]any); ok {
				for _, k := range r {
					name, _ := k.(string)
					req[name] = true
				}
			}
			for _, k := range names {
				walk(asMap(props[k]), append(append([]string(nil), prefix...), k), depth+1, req[k])
			}
		}
	}
	walk(s, prefix, depth, false)
}

// setPath returns a copy of v with the value at path set, creating objects and one-element arrays
// on the way.
func setPath(v any, path []string, val any) any {
	if len(path) == 0 {
		return val
	}
	if path[0] == "0" {
		arr, _ := v.([]any)
		cp := append([]any(nil), arr...)
		if len(cp) == 0 {
			cp = append(cp, nil)
		}
		cp[0] = setPath(cp[0], path[1:], val)
		return cp
	}
	m, _ := v.(map[string]any)
	cp := make(map[string]any, len(m)+1)
	for k, x := range m {
		cp[k] = x
	}
	cp[path[0]] = setPath(cp[path[0]], path[1:], val)
	return cp
}

// ── the environment ─────────────────────────────────────────────────────────────────────────────

type sweepLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *sweepLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *sweepLogBuffer) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.b.String()
	s.b.Reset()
	return out
}

type sweepEnv struct {
	*boundsDB
	app    http.Handler
	logs   *sweepLogBuffer
	member authz.Principal // the organization's admin, not a global admin
	slug   string          // a public status page's slug for the public routes
	cache  map[string]string
	sink   *fakeResultSink // what the agent routes published
	probe  *sweepProbe     // the check executor of POST …/monitors/test

	compositeChildren map[string][2]string
	fingerprintSQL    string
}

// startRoute gives the next route a project of its own, so the entities its requests create or
// change touch no other route's, and forgets the previous route's entities.
func (e *sweepEnv) startRoute() {
	proj, err := e.st.CreateProject(e.ctx, e.orgID, e.uniq("proj"), "P")
	if err != nil {
		e.t.Fatal(err)
	}
	e.projID = proj.ID
	e.cache = map[string]string{}
}

func newSweepEnv(t *testing.T) *sweepEnv {
	d := newBoundsDB(t)
	logs := &sweepLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	svc := settings.New(d.st, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600}, logger)
	sink := &fakeResultSink{}
	probe := &sweepProbe{}
	// Every optional dependency is wired, so no route answers "not available here" before it reads
	// the request's values.
	h := api.New(d.st, logger, 8).WithSettings(svc).WithAgentToken(sweepAgentToken).WithSecretsEnabled(true).
		WithResultSink(sink).WithTester(probe).
		WithMailer(&fakeMailer{}).WithOIDC(&fakeOIDC{}).
		// A reconciler: a push whose status the sweep breaks is still a push, which may change its
		// monitor's status (iter-0232 round 5).
		WithPushRecorder(ingest.NewPushRecorder(d.st, ingest.NewReconciler(d.st, nil, nil, logger), nil, logger)).
		WithTelephony(&fakeProviderSource{p: telephony.NewFakeProvider()}).
		WithGate(api.GateLimits{InflightProcess: 1000, InflightPrincipal: 1000, RatePrincipalPerMinute: 100000,
			RateProcessPerMinute: 100000, TxBudget: 5 * time.Second}, nil).
		WithChange(api.ChangeLimits{RecordInflightProcess: 1000, RecordRatePrincipalPerMinute: 100000,
			RecordRateProcessPerMinute: 100000, ReadInflightProcess: 1000, MaxPast: 365 * 24 * time.Hour,
			MaxFuture: 24 * time.Hour}, nil)
	mux := http.NewServeMux()
	mux.Handle("/api/v1/public/", h.PublicRouter())
	mux.Handle("/api/v1/agent/", h.AgentRouter())
	mux.Handle("/api/v1/telephony/", h.TelephonyRouter())
	mux.Handle("/api/", h.APIRouter())
	// The sign-in routes (iter-0232 round 4), on an authenticator of the sweep's own: local sign-in
	// with no limiter, so the sweep's requests neither trip one nor spend another test's; mail, so a
	// reset request reaches its lookup; and an identity provider that answers discovery, so the
	// OIDC routes answer as configured instead of 503.
	sweepAuth(t, d, logger, svc).Routes(mux)
	e := &sweepEnv{boundsDB: d, app: mux, logs: logs, sink: sink, probe: probe, compositeChildren: map[string][2]string{}}
	d.h = mux // the fixtures are created through the same composition, so their failures are logged
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(truncate(logs.take()))
		}
	})
	u, err := d.st.CreateLocalUser(d.ctx, "org-admin@example.com", "Org Admin", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.st.CreateMembership(d.ctx, domain.Membership{OrgID: d.orgID, UserID: u.ID, Role: domain.RoleOrgAdmin}, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	e.member = authz.Principal{UserID: u.ID, Memberships: []domain.Membership{{OrgID: d.orgID, UserID: u.ID, Role: domain.RoleOrgAdmin}}}
	e.slug = d.uniq("public")
	d.createdID("create public page", d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages",
		`{"slug":`+js(e.slug)+`,"title":"Public","visibility":"public"}`))
	return e
}

// sweepAuth is the sweep's authenticator over the database's store.
func sweepAuth(t *testing.T, d *boundsDB, logger *slog.Logger, svc *settings.Service) *auth.Authenticator {
	t.Helper()
	var issuer string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys"})
	}))
	t.Cleanup(idp.Close)
	issuer = idp.URL
	cfg := &config.Config{
		Local: config.LocalAuthConfig{Enabled: true, MinPasswordLength: 8},
		OIDC: config.OIDCConfig{Issuer: issuer, ClientID: "cerbix", ClientSecret: "secret",
			RedirectURL: "http://cerbix.test/auth/callback", Scopes: []string{"openid", "email"}},
		Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour)},
	}
	a, err := auth.New(d.ctx, cfg, d.st, logger)
	if err != nil {
		t.Fatal(err)
	}
	a.WithSettings(svc).WithMailer(mailer.New("127.0.0.1", 1, "", "", "noreply@example.com", "http://cerbix.test"))
	if err := a.SyncOIDC(d.ctx); err != nil {
		t.Fatalf("sync the sweep's identity provider: %v", err)
	}
	return a
}

// documentedAuthRoutes are openapi.yaml's sign-in operations, /auth/* (iter-0232 round 4): the
// sweep holds every documented one, not only the API's routes.
func documentedAuthRoutes(t *testing.T, doc oaDoc) []sweepRoute {
	t.Helper()
	var out []sweepRoute
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, "/auth/") {
			continue
		}
		for method := range item {
			if method != "parameters" {
				out = append(out, sweepRoute{strings.ToUpper(method), path})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	if len(out) < 7 {
		t.Fatalf("read %d sign-in operations from openapi.yaml, want all of them (7 or more)", len(out))
	}
	return out
}

// serve sends one request as the principal, recovering a panic as status 599 so one route cannot
// end the sweep.
func (e *sweepEnv) serve(p authz.Principal, method, target string, body []byte) (rec *httptest.ResponseRecorder) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(target, "/api/v1/agent/") {
		req.Header.Set("Authorization", "Bearer "+sweepAgentToken)
	}
	req = req.WithContext(auth.WithPrincipal(req.Context(), p))
	rec = httptest.NewRecorder()
	defer func() {
		if v := recover(); v != nil {
			rec = httptest.NewRecorder()
			rec.Code = 599
			fmt.Fprintf(rec.Body, "panic: %v", v)
		}
	}()
	e.app.ServeHTTP(rec, req)
	return rec
}

// pathValue names an existing entity for a path parameter of a route, created once per route.
func (e *sweepEnv) pathValue(r sweepRoute, name string) string {
	if v, ok := e.cache[name]; ok {
		return v
	}
	v := e.newPathValue(r, name)
	e.cache[name] = v
	return v
}

func (e *sweepEnv) newPathValue(r sweepRoute, name string) string {
	p := r.pattern
	switch name {
	case "orgID":
		return e.orgID
	case "projectID":
		return e.projID
	case "monitorID":
		for _, composite := range []string{"/convert-to-service", "/successor", "/retire", "/reactivate"} {
			if strings.HasSuffix(p, composite) {
				return e.composite()
			}
		}
		return e.monitor()
	case "serviceID":
		return e.service()
	case "pageID":
		return e.newStatusPage()
	case "componentID":
		return e.newComponent()
	case "incidentID":
		return e.createdID("create incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents", `{"title":"t","body":"b"}`))
	case "channelID":
		if strings.Contains(p, "/verify") || strings.HasSuffix(p, "/phone-deliveries") {
			return e.newPhoneChannel()
		}
		return e.newTextChannel()
	case "policyID":
		return e.policy()
	case "scheduleID":
		return e.newSchedule()
	case "overrideID":
		if strings.HasPrefix(p, "/api/v1/oncall-overrides/") {
			s := e.newSchedule()
			return e.createdID("create on-call override", e.do(http.MethodPost, "/api/v1/oncall-schedules/"+s+"/overrides",
				`{"channel_id":"`+e.scheduleChannel(s)+`","starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-02T00:00:00Z"}`))
		}
		return "00000000-0000-4000-8000-0000000000aa" // a gate override: well-formed, absent (404)
	case "webhookID":
		return e.createdID("create webhook", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/webhooks",
			`{"url":"https://hooks.example.com/`+e.uniq("w")+`"}`))
	case "tokenID":
		if strings.HasPrefix(p, "/api/v1/agent-tokens/") {
			return e.createdID("create agent token", e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"a","region":"geo3"}`))
		}
		created := e.created("create api token", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/tokens",
			`{"name":`+js(e.uniq("ci"))+`,"role":"editor"}`))
		id, _ := asMap(created["api_token"])["id"].(string)
		return id
	case "membershipID", "userID":
		u := e.user()
		if name == "userID" {
			return u
		}
		m := domain.Membership{OrgID: e.orgID, UserID: u, Role: domain.RoleViewer}
		if strings.HasPrefix(p, "/api/v1/projects/") {
			m.ProjectID = e.projID
		}
		created, err := e.st.CreateMembership(e.ctx, m, fixtureAuditActor)
		if err != nil {
			e.t.Fatal(err)
		}
		return created.ID
	case "subscriberID":
		sub, err := e.st.CreateSubscriber(e.ctx, domain.Subscriber{StatusPageID: e.pathValue(r, "pageID"),
			Email: e.uniq("sub") + "@example.com", ConfirmToken: e.uniq("confirm-token")})
		if err != nil {
			e.t.Fatal(err)
		}
		return sub.ID
	case "maintenanceID":
		return e.createdID("create maintenance", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/maintenance",
			`{"starts_at":"2030-01-01T00:00:00Z","ends_at":"2030-01-02T00:00:00Z","reason":"r"}`))
	case "decisionID", "eventID":
		return "00000000-0000-4000-8000-0000000000cc" // well-formed, absent: 404 is the honest answer
	case "slug":
		return e.slug
	case "name":
		name := e.uniq("sweep-secret")
		e.createdID("create secret", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/secrets",
			`{"name":`+js(name)+`,"value":"v"}`))
		return name
	case "token":
		if strings.HasPrefix(p, "/api/v1/public/push/") {
			rec := e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors",
				`{"name":`+js(e.uniq("push"))+`,"type":"push","interval_seconds":60}`)
			tok, _ := e.created("create push monitor", rec)["push_token"].(string)
			if tok == "" {
				e.t.Fatalf("create push monitor: no push_token in %s", truncate(rec.Body.String()))
			}
			return tok
		}
		return "sweep-token-that-does-not-exist"
	case "ref":
		// The reference of an incident that exists, so the route's other answers are those of a
		// real incident.
		inc := e.createdID("create incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents", `{"title":"t","body":"b"}`))
		ref, err := e.st.IncidentRef(e.ctx, inc)
		if err != nil {
			e.t.Fatal(err)
		}
		return ref
	case "route_key":
		return "AbCdEfGhIjKlMnOpQrStUv"
	}
	e.t.Fatalf("no value for path parameter {%s} of %s %s", name, r.method, r.pattern)
	return ""
}

// monitor creates a monitor of its own name: a project derives a limited number of slugs from one
// name.
func (e *sweepEnv) monitor() string {
	return e.createdID("create monitor", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors", e.monitorBody(e.uniq("m"))))
}

func (e *sweepEnv) newSchedule() string {
	return e.createdID("create schedule", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/oncall-schedules",
		e.scheduleBody(ptr(e.uniq("s")), e.newTextChannel())))
}

var sweepWildcard = regexp.MustCompile(`\{([A-Za-z_]+)\}`)

// sweepPathBadValues are the malformed values a path parameter is swept with: a malformed id, a NUL
// and a byte that is not UTF-8. An incident reference is checked for its length before its letters
// (domain.NormalizeIncidentRef), so {ref} also gets each of the three at a reference's length of
// eight bytes: letters outside the alphabet, a NUL among letters, bytes that are not UTF-8.
func sweepPathBadValues(name string) []string {
	out := []string{"not-a-uuid", "a\x00b", "\xff"}
	if name == "ref" {
		out = append(out, "UUUUUUUU", "ABC\x00DEFG", "ABCDEF\xff\xfe")
	}
	return out
}

// byRefRoute answers 404 for a reference it cannot read, whatever is wrong with it: a malformed,
// unknown or invisible reference is the same answer (getIncidentByRef), never 400.
var byRefRoute = sweepRoute{"GET", "/api/v1/incidents/by-ref/{ref}"}

// sweep400Unreachable are operations whose documented 400 no request value of the sweep produces,
// each with what the 400 is for. An entry is also checked to stay true: the operation still
// documents 400 and the sweep still never sees it.
var sweep400Unreachable = map[string]string{
	"POST /api/v1/me/totp/enroll":           "enrolling while two-factor authentication is already enabled — a state, not a value",
	"PUT /api/v1/settings/monitor-defaults": "a number out of range; the body has no text or id for the sweep to break",
}

// fill builds a request path from a pattern, the parameter `bad` (if any) replaced by badValue.
func (e *sweepEnv) fill(r sweepRoute, bad, badValue string) string {
	return sweepWildcard.ReplaceAllStringFunc(r.pattern, func(m string) string {
		name := m[1 : len(m)-1]
		if name == bad {
			return url.PathEscape(badValue)
		}
		return url.PathEscape(e.pathValue(r, name))
	})
}

// sweepLeak matches the text of a database error, or of the statement that carried it.
var sweepLeak = regexp.MustCompile(`SQLSTATE|pgx|pgconn|ERROR:|failed to encode|args\[\d|invalid input syntax|invalid byte sequence|` +
	`unsupported Unicode escape|violates|duplicate key|out of range for type|relation "|column "|syntax error at`)

// sweepResult is one request of the sweep and its answer.
type sweepResult struct {
	route   sweepRoute
	variant string
	who     string
	code    int
	body    string
	log     string
	// idRule is what the request's malformed id must be answered with under the one rule (400 and
	// this sentence), "" when the request carries no malformed id; absentID marks a request whose
	// id is well formed and names nothing.
	idRule   string
	absentID bool
	// wrote marks a request with a malformed body id after which the database was not as before —
	// a row written, changed or removed: an audit record, an entity created and rolled back — or an
	// agent's result was published.
	wrote bool
	// emptyID marks an idRule request whose id is a required one sent empty (iter-0232 round 4).
	emptyID bool
	// notAnID marks an idRule request whose malformed value is a path value that is no id (a slug,
	// a token): its text is held to the NUL sentence, and PostgreSQL may be what refuses it.
	notAnID bool
	// queryText marks a request whose documented text query parameter carries a NUL or bytes that
	// are not UTF-8 (iter-0232 round 5).
	queryText bool
	// reachedExecutor marks a request after which the check executor was handed a text with a NUL
	// or bytes that are not UTF-8 (iter-0232 round 6).
	reachedExecutor bool
}

// reachedTheDatabase reports a request whose value PostgreSQL refused (serverError's
// api_request_value_refused): a malformed id that got that far was not checked before the
// request's business logic and transactions began.
func (s sweepResult) reachedTheDatabase() bool {
	return strings.Contains(s.log, "api_request_value_refused")
}

func (s sweepResult) violates() string {
	switch {
	case s.code >= 500 && s.code != http.StatusNotImplemented:
		// 500, or any other server answer to a value the client sent: a 503 tells a sender to retry
		// what will never succeed. 501 is a feature this deployment lacks, which the sweep wires.
		return fmt.Sprintf("answered %d", s.code)
	case strings.Contains(s.log, "msg=api_reference_gone ") || strings.Contains(s.log, "msg=api_deadlock "):
		// iter-0232 round 7: the store-conflict net answers a write that met another request (409 for a
		// reference deleted meanwhile). The sweep runs alone, so no request of it meets another: a
		// request value — an id naming nothing included — that reaches the net is the operation's 400
		// or 404 left unanswered.
		return fmt.Sprintf("answered the store-conflict net (%d)", s.code)
	case sweepLeak.MatchString(s.body):
		return "answered database text"
	}
	return ""
}

// sweepBaseline is a request body that is valid for the route — the schema's sample, with what the
// sample cannot know filled in — so a field's NUL or malformed id reaches the store instead of an
// earlier refusal. It may prepare the route's entities (resolve the incident a postmortem needs,
// preview the conversion a confirm needs); the second answer is false for a route without a body.
func (e *sweepEnv) sweepBaseline(doc oaDoc, r sweepRoute) (any, bool) {
	id := func(name string) string { return e.pathValue(r, name) }
	var body string
	switch r.method + " " + r.pattern {
	case "POST /api/v1/projects/{projectID}/monitors":
		body = e.monitorBody(e.uniq("m"))
	case "POST /api/v1/projects/{projectID}/monitor-sets":
		body = `{"members":[{"name":` + js(e.uniq("m")) + `,"type":"http","target":"https://example.com/health","region":"eu"},` +
			`{"name":` + js(e.uniq("m")) + `,"type":"http","target":"https://example.com/health","region":"us"}],` +
			`"composite":{"name":` + js(e.uniq("set")) + `,"type":"composite"},"quorum":1}`
	case "POST /api/v1/projects/{projectID}/monitors/test":
		body = `{"type":"http","target":"https://example.com/health"}`
	case "PATCH /api/v1/monitors/{monitorID}":
		body = `{"name":"m2"}`
	case "POST /api/v1/monitors/{monitorID}/convert-to-service":
		body = `{"sli":[` + js(e.compositeChildren[id("monitorID")][0]) + `,` + js(e.compositeChildren[id("monitorID")][1]) + `]}`
	case "PUT /api/v1/monitors/{monitorID}/successor":
		body = `{"service_id":` + js(e.service()) + `}`
	case "POST /api/v1/monitors/{monitorID}/notifications":
		body = `{"channel_id":` + js(e.newTextChannel()) + `}`
	case "POST /api/v1/projects/{projectID}/notification-channels":
		body = e.textChannelBody(e.uniq("hook"))
	case "PATCH /api/v1/notification-channels/{channelID}":
		body = `{"name":"hook2","config":{"url":"https://hooks.example.com/y"}}`
	case "POST /api/v1/organizations/{orgID}/status-pages":
		body = e.statusPageBody("Status")
	case "PATCH /api/v1/status-pages/{pageID}":
		body = `{"title":"T2"}`
	case "POST /api/v1/status-pages/{pageID}/components", "PATCH /api/v1/components/{componentID}":
		body = `{"name":"api","description":"d","group":"g"}`
	case "POST /api/v1/components/{componentID}/conversion/preview":
		body = `{"source":"monitor","monitor_id":` + js(e.monitor()) + `}`
	case "POST /api/v1/components/{componentID}/conversion":
		m := e.monitor()
		preview := e.do(http.MethodPost, "/api/v1/components/"+id("componentID")+"/conversion/preview", `{"source":"monitor","monitor_id":`+js(m)+`}`)
		var plan struct {
			Revision       int64 `json:"revision"`
			PageGeneration int64 `json:"page_generation"`
		}
		_ = json.Unmarshal(preview.Body.Bytes(), &plan)
		body = fmt.Sprintf(`{"source":"monitor","monitor_id":%s,"revision":%d,"page_generation":%d}`, js(m), plan.Revision, plan.PageGeneration)
	case "POST /api/v1/projects/{projectID}/incidents":
		body = `{"title":"t","body":"b"}`
	case "POST /api/v1/incidents/{incidentID}/updates":
		body = `{"body":"b"}`
	case "PUT /api/v1/incidents/{incidentID}/postmortem":
		e.do(http.MethodPost, "/api/v1/incidents/"+id("incidentID")+"/updates", `{"status":"resolved","body":"resolved"}`)
		body = `{"body":"pm"}`
	case "POST /api/v1/projects/{projectID}/services":
		body = `{"slug":` + js(e.uniq("svc")) + `,"name":"svc"}`
	case "PUT /api/v1/projects/{projectID}/services/{serviceID}/declaration":
		body = `{"expected_revision":0,"monitors":[],"sli":[]}`
	case "PUT /api/v1/projects/{projectID}/services/{serviceID}/escalation-policy":
		body = `{"escalation_policy_id":` + js(e.policy()) + `}`
	case "PUT /api/v1/projects/{projectID}/services/{serviceID}/sla-target/burn-alerting":
		e.do(http.MethodPut, "/api/v1/projects/"+e.projID+"/services/"+id("serviceID")+"/sla-target", `{"window":"30d","objective":99.9}`)
		body = `{"window":"30d","burn_alert_enabled":false}`
	case "PUT /api/v1/projects/{projectID}/services/{serviceID}/dependencies":
		var deps struct {
			GraphGeneration int64 `json:"graph_generation"`
		}
		_ = json.Unmarshal(e.do(http.MethodGet, "/api/v1/projects/"+e.projID+"/services/"+id("serviceID")+"/dependencies", "").Body.Bytes(), &deps)
		body = fmt.Sprintf(`{"depends_on":[%s],"graph_generation":%d}`, js(e.service()), deps.GraphGeneration)
	case "PUT /api/v1/projects/{projectID}/services/{serviceID}/gate/policy", "PUT /api/v1/projects/{projectID}/gate/policy":
		if strings.Contains(r.pattern, "{serviceID}") {
			e.do(http.MethodPut, "/api/v1/projects/"+e.projID+"/services/"+id("serviceID")+"/sla-target", `{"window":"30d","objective":99.9}`)
		}
		b := asMap(doc.sample(doc.bodySchema(r), 0))
		b["window"], b["expected_revision"] = "30d", nil
		return b, true
	case "POST /api/v1/projects/{projectID}/services/{serviceID}/gate/override":
		svc := "/api/v1/projects/" + e.projID + "/services/" + id("serviceID")
		e.do(http.MethodPut, svc+"/sla-target", `{"window":"30d","objective":99.9}`)
		e.do(http.MethodPut, svc+"/gate/policy", `{"expected_revision":null,"schema_version":1,"window":"30d","clauses":{"budget_exhausted":"block","budget_consumed":"warn","page_burn_firing":"block","ticket_burn_firing":"warn","service_incident_open":"warn"},"budget_consumed_percent":90,"max_seal_lag_seconds":900,"unknown_behavior":"warn"}`)
		body = `{"policy_revision":1,"reason":"r","expires_at":` + js(time.Now().Add(time.Hour).UTC().Format(time.RFC3339)) + `}`
	case "POST /api/v1/organizations/{orgID}/projects":
		body = `{"slug":` + js(e.uniq("proj")) + `,"name":"P"}`
	case "POST /api/v1/organizations":
		body = `{"slug":` + js(e.uniq("org")) + `,"name":"O"}`
	case "POST /api/v1/organizations/{orgID}/members", "POST /api/v1/projects/{projectID}/members":
		body = `{"user_id":` + js(e.user()) + `,"role":"viewer"}`
	case "POST /api/v1/organizations/{orgID}/webhooks":
		body = `{"url":"https://hooks.example.com/` + e.uniq("w") + `"}`
	case "POST /api/v1/organizations/{orgID}/tokens":
		body = `{"name":` + js(e.uniq("ci")) + `,"role":"editor"}`
	case "POST /api/v1/agent-tokens":
		body = `{"name":"a","region":"geo3"}`
	case "POST /api/v1/projects/{projectID}/secrets":
		body = `{"name":` + js(e.uniq("sec")) + `,"value":"v"}`
	case "PATCH /api/v1/projects/{projectID}/secrets/{name}":
		body = `{"value":"v2"}`
	case "POST /api/v1/projects/{projectID}/escalation-policies":
		body = e.policyBody(ptr(e.uniq("p")), e.newTextChannel())
	case "PUT /api/v1/escalation-policies/{policyID}":
		body = e.policyBody(ptr("p2"), e.policyChannel(id("policyID")))
	case "POST /api/v1/projects/{projectID}/oncall-schedules":
		body = e.scheduleBody(ptr(e.uniq("s")), e.newTextChannel())
	case "PUT /api/v1/oncall-schedules/{scheduleID}":
		body = e.scheduleBody(ptr("s2"), e.scheduleChannel(id("scheduleID")))
	case "POST /api/v1/oncall-schedules/{scheduleID}/overrides":
		body = `{"channel_id":` + js(e.scheduleChannel(id("scheduleID"))) + `,"starts_at":"2030-01-01T00:00:00Z","ends_at":"2030-01-02T00:00:00Z"}`
	case "POST /api/v1/projects/{projectID}/maintenance":
		body = `{"starts_at":"2030-01-01T00:00:00Z","ends_at":"2030-01-02T00:00:00Z","reason":"r"}`
	case "POST /api/v1/projects/{projectID}/maintenance/preview":
		body = `{"starts_at":"2030-01-01T00:00:00Z","ends_at":"2030-01-02T00:00:00Z"}`
	case "PUT /api/v1/settings/auth-policy":
		body = `{"min_password_len":8,"session_ttl_seconds":3600}`
	case "PUT /api/v1/settings/monitor-defaults":
		body = `{"interval_seconds":60,"timeout_seconds":10,"retries":0,"failure_threshold":1,"renotify_seconds":0}`
	case "POST /api/v1/public/status-pages/{slug}/subscribers":
		body = `{"email":"sub@example.com"}`
	case "POST /api/v1/maintenance/{maintenanceID}/annul":
		// The baseline annuls its window, so each request is given a window of its own: a body's
		// malformed id then meets a window that exists.
		delete(e.cache, "maintenanceID")
		return doc.sample(doc.bodySchema(r), 0), true
	case "POST /api/v1/agent/results":
		body = `{"results":[{"monitor_id":` + js(e.monitor()) + `,"ts":"2026-01-01T00:00:00Z","up":true,"msg":"m"}],"ack":["00000000-0000-4000-8000-0000000000dd"]}`
	case "POST /api/v1/agent/backfill":
		body = `{"results":[{"monitor_id":` + js(e.monitor()) + `,"ts":"2026-01-01T00:00:00Z","up":true,"msg":"m"}]}`
	case "POST /api/v1/agent/test-results":
		body = `{"id":"00000000-0000-4000-8000-000000000001","result":{"up":true,"msg":"m"}}`
	case "POST /api/v1/agent/heartbeat":
		body = `{"capabilities":{"workflow_kinds":["http@1"]}}`
	case "POST /auth/local/login":
		// An account that exists, so the account's own path runs (its stored hash is no hash: 401).
		body = `{"username":"ga@example.com","password":"sweep-password"}`
	case "POST /auth/local/reset/confirm":
		// A password the policy takes, so the token reaches its lookup (none: 400).
		body = `{"token":"sweep-reset-token","new_password":"sweep-password-1"}`
	default:
		if schema := doc.bodySchema(r); schema != nil {
			return doc.sample(schema, 0), true
		}
		return nil, false
	}
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		e.t.Fatalf("baseline of %s %s: %v", r.method, r.pattern, err)
	}
	return v, true
}

func (e *sweepEnv) service() string {
	return e.createdID("create service", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services",
		`{"slug":`+js(e.uniq("svc"))+`,"name":"svc"}`))
}

func (e *sweepEnv) policy() string {
	return e.createdID("create policy", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/escalation-policies",
		e.policyBody(ptr(e.uniq("p")), e.newTextChannel())))
}

func (e *sweepEnv) user() string {
	u, err := e.st.CreateLocalUser(e.ctx, e.uniq("u")+"@example.com", "U", "x", false)
	if err != nil {
		e.t.Fatal(err)
	}
	return u.ID
}

// composite creates a composite monitor of two children and remembers them.
func (e *sweepEnv) composite() string {
	a, b := e.monitor(), e.monitor()
	c := e.createdID("create composite", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/monitors",
		`{"name":`+js(e.uniq("edge"))+`,"type":"composite","config":{"children":"`+a+","+b+`","mode":"all"}}`))
	e.compositeChildren[c] = [2]string{a, b}
	return c
}

// agentStringLeaves are the string fields of the agent routes openapi.yaml does not describe: the
// JSON keys the handlers decode — a result is a domain.Heartbeat — with every id a UUID the handler
// checks (iter-0232 round 3). TestAgentStringLeavesAreTheDecodedKeys holds the list to the decoded
// types. POST /api/v1/agent/results is described there since round 4, its leaves read as any
// operation's.
var agentStringLeaves = map[string][]stringLeaf{
	"POST /api/v1/agent/backfill": heartbeatStringLeaves("results", "0"),
	// A test's result is stored as the agent sent it and read back only to show the operator, so of
	// its fields only the message is text the server keeps.
	"POST /api/v1/agent/test-results": {
		{path: []string{"id"}, uuid: true, required: true}, {path: []string{"result", "msg"}},
	},
	"POST /api/v1/agent/heartbeat": {
		{path: []string{"capabilities", "workflow_kinds", "0"}},
	},
}

// heartbeatStringLeaves are the string fields of a domain.Heartbeat under prefix. A result names its
// monitor, so its monitor_id is required (iter-0232 round 4); a job id may be left out.
func heartbeatStringLeaves(prefix ...string) []stringLeaf {
	at := func(uuid, required bool, path ...string) stringLeaf {
		return stringLeaf{path: append(append([]string(nil), prefix...), path...), uuid: uuid, required: required}
	}
	return []stringLeaf{
		at(true, true, "monitor_id"), at(false, false, "msg"), at(true, false, "job_id"), at(false, false, "canary_run_key"),
		at(false, true, "probe_error", "reason"), at(true, false, "probe_error", "job_id"),
	}
}

// agentQuery is the query every agent route reads.
const agentQuery = "region=core&agent_id=sweep"

// withAgentQuery adds to target each parameter of agentQuery its query does not carry, so a request
// that breaks one of them (the sweep's text query values) keeps its broken value.
func withAgentQuery(target string) string {
	path, raw, _ := strings.Cut(target, "?")
	have, _ := url.ParseQuery(raw)
	parts := []string{}
	if raw != "" {
		parts = append(parts, raw)
	}
	for _, kv := range strings.Split(agentQuery, "&") {
		if k, _, _ := strings.Cut(kv, "="); !have.Has(k) {
			parts = append(parts, kv)
		}
	}
	return path + "?" + strings.Join(parts, "&")
}

func (e *sweepEnv) send(r sweepRoute, who string, p authz.Principal, target string, body any) sweepResult {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	} else if r.method == http.MethodPost || r.method == http.MethodPut || r.method == http.MethodPatch {
		raw = []byte(`{}`)
	}
	if strings.HasPrefix(r.pattern, "/api/v1/agent/") {
		target = withAgentQuery(target)
	}
	e.logs.take()
	e.probe.takeUnstorable()
	rec := e.serve(p, r.method, target, raw)
	return sweepResult{route: r, who: who, code: rec.Code, body: rec.Body.String(), log: e.logs.take(),
		reachedExecutor: e.probe.takeUnstorable()}
}

// sweepProbe is the sweep's check executor: it answers every test up, and remembers whether a monitor
// it was handed carried a text with a NUL character or bytes that are not UTF-8 (iter-0232 round 6).
type sweepProbe struct {
	mu         sync.Mutex
	unstorable bool
}

func (p *sweepProbe) RunTest(_ context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	texts := append([]string{string(m.Type), m.Target, m.Method, m.Region}, m.Conditions...)
	for k, v := range m.Config {
		texts = append(texts, k, v)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range texts {
		p.unstorable = p.unstorable || unstorableTextWant(v)
	}
	return domain.Heartbeat{Up: true}, nil
}

// takeUnstorable reports whether a text that cannot be stored reached the executor since the last
// call, and forgets it.
func (p *sweepProbe) takeUnstorable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.unstorable
	p.unstorable = false
	return was
}

// TestRequestValuesAreNeverServerErrors is the sweep (iter-0230 C5). It logs one line per request
// that answered 5xx or database text, then fails with their count.
func TestRequestValuesAreNeverServerErrors(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	routes := append(mountedRoutes(t), documentedAuthRoutes(t, doc)...)
	who := []sweepWho{{"global admin", e.admin}, {"org admin", e.member}}
	var results []sweepResult
	var upper []upperCaseResult
	var empties []emptyIDResult
	whitespaceExempted := map[string]string{}
	record := func(res sweepResult, variant string) {
		res.variant = variant
		results = append(results, res)
	}
	for _, r := range routes {
		e.startRoute()
		params := sweepWildcard.FindAllStringSubmatch(r.pattern, -1)
		base, _ := e.sweepBaseline(doc, r)
		schema := doc.bodySchema(r)
		// 1. Every path parameter, malformed, the others existing.
		for _, m := range params {
			name := m[1]
			for _, bad := range sweepPathBadValues(name) {
				for _, w := range who {
					target := e.fill(r, name, bad)
					body, _ := e.sweepBaseline(doc, r)
					res := e.send(r, w.name, w.p, target, body)
					switch {
					case idPathParam(name):
						res.idRule = idRuleSentence(bad)
					case unstorableTextWant(bad) && name != "ref" && !strings.HasPrefix(r.pattern, "/api/v1/telephony/"):
						// A path value that is no id — a slug, a secret's name, a token — is text all the same: a
						// NUL or bytes that are not UTF-8 are the NUL sentence (iter-0232 round 3). Not {ref},
						// whose door answers every unreadable reference 404 (checkByRefAnswers), nor a
						// provider's callback, answered in its terms.
						res.idRule, res.notAnID = nulSentenceWant, true
					}
					record(res, fmt.Sprintf("{%s}=%q", name, bad))
				}
			}
			// The same id well formed and naming nothing: never refused as malformed.
			if idPathParam(name) {
				for _, w := range who {
					body, _ := e.sweepBaseline(doc, r)
					res := e.send(r, w.name, w.p, e.fill(r, name, sweepAbsentID), body)
					res.absentID = true
					record(res, fmt.Sprintf("{%s}=absent", name))
				}
			}
		}
		// 1b. A route with no path parameter and no body is still sent once.
		if len(params) == 0 && base == nil {
			record(e.send(r, "global admin", e.admin, r.pattern, nil), "plain")
		}
		// 2. Every UUID query parameter, malformed.
		for _, q := range doc.uuidQueryParams(r) {
			target := e.fill(r, "", "") + "?" + sweepQueryBaseline[r.String()] + q + "=not-a-uuid"
			res := e.send(r, "global admin", e.admin, target, base)
			res.idRule = malformedIDSentenceWant
			record(res, "?"+q+"=not-a-uuid")
		}
		// 2b. Every text query parameter openapi.yaml documents — a string or a list of strings, an id
		// or not — with a NUL and with bytes that are not UTF-8, the others as the route needs them
		// (iter-0232 round 5). An id is held to the rule (checkIDRule), any other text to
		// checkQueryText's.
		for _, p := range doc.queryParams(r) {
			if !p.text {
				continue
			}
			for _, bad := range queryTextBadValues(r.String() + " ?" + p.name) {
				q := e.queryBaseline(doc, r)
				q.Set(p.name, bad)
				body, _ := e.sweepBaseline(doc, r)
				res := e.send(r, "global admin", e.admin, e.fill(r, "", "")+"?"+q.Encode(), body)
				res.queryText = true
				if p.uuid {
					res.idRule = idRuleSentence(bad)
				}
				record(res, fmt.Sprintf("?%s=%q", p.name, bad))
			}
		}
		// 3. Every string field of the body: a NUL, and "not-a-uuid" for a UUID. The baseline itself is
		// sent first and recorded, so the table shows which bodies reach the store.
		if base != nil {
			record(e.send(r, "global admin", e.admin, e.fill(r, "", ""), base), "baseline")
		}
		var leaves []stringLeaf
		if schema != nil {
			doc.stringLeaves(schema, nil, 0, &leaves)
		}
		leaves = append(leaves, agentStringLeaves[r.method+" "+r.pattern]...)
		for _, leaf := range leaves {
			// "not-a-uuid" in every field, not only those openapi.yaml calls a UUID: a field that
			// is not one is answered as its own text (TestEveryRequestBodyIDIsAUUID holds every
			// id of a body to `format: uuid`). An id that may not be empty — a required one, a
			// list's element — is also sent empty (iter-0232 round 4).
			values := []string{"a\x00b", "not-a-uuid"}
			if _, none := emptyIDIsNone[r.String()+" "+strings.Join(leaf.path, ".")]; leaf.uuid && leaf.required && !none {
				values = append(values, "")
			}
			if leaf.uuid {
				// White space alone, and a UUID with white space at its ends — the baseline's own id where
				// it has one — are malformed ids under the one rule, judged before any trimming (iter-0232
				// round 6).
				values = append(values, idWhitespaceValues(getPath(base, leaf.path))...)
			}
			for _, v := range values {
				b, _ := e.sweepBaseline(doc, r)
				target := e.fill(r, "", "")
				before := e.state()
				res := e.send(r, "global admin", e.admin, target, setPath(b, leaf.path, v))
				if leaf.uuid {
					res.idRule = idRuleSentence(v)
					res.emptyID = v == ""
					res.wrote = e.state() != before
				}
				record(res, fmt.Sprintf("body %s=%q", strings.Join(leaf.path, "."), v))
			}
		}
		// 4. The body ids no baseline brings to their check.
		for _, x := range sweepIDExtras[r.String()] {
			for _, v := range append([]string{"a\x00b", "not-a-uuid"}, idWhitespaceValues(nil)...) {
				target, body := x.build(e, v)
				var b any
				if err := json.Unmarshal([]byte(body), &b); err != nil {
					t.Fatalf("%s %s: %v", r, x.field, err)
				}
				before := e.state()
				res := e.send(r, "global admin", e.admin, target, b)
				variant := fmt.Sprintf("body %s (%s)=%q", x.field, x.on, v)
				if why, ok := idWhitespaceExempt[r.String()+" body "+x.field]; ok && strings.TrimSpace(v) != v {
					whitespaceExempted[r.String()+" body "+x.field] = why
					record(res, variant)
					continue
				}
				res.idRule = idRuleSentence(v)
				res.wrote = e.state() != before
				record(res, variant)
			}
		}
		// 5. Every id of an existing entity in upper case: the same entity (iter-0232 round 4).
		upper = append(upper, e.sweepUpperCase(doc, r, params, leaves, who)...)
		// 6. Every optional id sent empty: the id left out (iter-0232 round 5).
		for _, x := range e.sweepEmptyIDs(doc, r, leaves) {
			empties = append(empties, x)
			record(x.empty, x.where+`=""`)
			record(x.omitted, x.where+" left out")
		}
		// 7. The texts of a route that writes nothing that openapi.yaml does not name as fields — a
		// config's keys and values — with a NUL (iter-0232 round 6).
		if _, ok := writeNothingRoutes[r.String()]; ok && base != nil {
			for _, x := range writeNothingTextExtras[r.String()] {
				b, _ := e.sweepBaseline(doc, r)
				record(e.send(r, "global admin", e.admin, e.fill(r, "", ""), setPath(b, x.path, x.value)), x.variant)
			}
		}
	}
	// The sweep is only as strong as its bodies: a body refused for another reason never brings its
	// NUL to the store. 72 of the 77 baselines are accepted today (the five refused are a password
	// change, a TOTP enrolment and disabling, and two verification codes, whose values never reach a
	// statement as text); fewer means a baseline broke and the sweep went blind on its route.
	accepted := 0
	for _, res := range results {
		if res.variant == "baseline" && res.code >= 200 && res.code < 300 {
			accepted++
		}
	}
	if accepted < 72 {
		t.Errorf("only %d request baselines were accepted, want at least 72: a body the route refuses hides its fields from the sweep", accepted)
	}
	bad := 0
	for _, res := range results {
		if v := res.violates(); v != "" {
			bad++
			logLine := res.log
			if i := strings.Index(logLine, "error="); i >= 0 {
				logLine = logLine[i:]
			}
			t.Errorf("%s %s [%s, %s] %s: %s | log: %s", res.route.method, res.route.pattern, res.variant, res.who, v,
				truncate(res.body), truncate(strings.TrimSpace(logLine)))
		}
	}
	t.Logf("swept %d routes with %d requests; %d answered 5xx or database text", len(routes), len(results), bad)
	checkAuthLogs(t, results)
	checkByRefAnswers(t, results)
	checkIDRule(t, results)
	whitespace := 0
	for _, res := range results {
		if res.idRule != "" && (strings.Contains(res.variant, `="   "`) || strings.Contains(res.variant, `=" `)) {
			whitespace++
		}
	}
	t.Logf("%d of them an id of white space or with white space at its ends; %d white-space requests to idWhitespaceExempt",
		whitespace, 2*len(whitespaceExempted))
	for k, why := range idWhitespaceExempt {
		if _, seen := whitespaceExempted[k]; !seen {
			t.Errorf("idWhitespaceExempt names %s, which the sweep no longer sends with white space (%s)", k, why)
		}
	}
	checkUpperCaseIDs(t, upper)
	checkEmptyIDs(t, empties)
	checkQueryText(t, results)
	checkWriteNothingRoutes(t, results)
	checkDocumented400(t, doc, routes, results)
	if out := os.Getenv("CERBIX_SWEEP_TABLE"); out != "" {
		writeSweepTable(t, out, results)
	}
}

// sweepWho is a principal the sweep sends a request as.
type sweepWho struct {
	name string
	p    authz.Principal
}

// upperCaseResult is one id of an existing entity sent as it is spelled and in upper case, each time
// to a route in a fresh project with fresh entities (iter-0232 round 4).
type upperCaseResult struct {
	where        string // the path parameter, query parameter or body field
	value        string // the id in upper case
	lower, upper sweepResult
}

// sweepUpperCase sends every id of route r — each id path parameter as each principal, each UUID
// query parameter and each UUID field of the body the baseline fills — once as the entity's id is
// spelled and once in upper case, each after startRoute. A provider's callback is answered in its
// terms and its URLs are the server's own (idRuleExempt), so it is not sent.
func (e *sweepEnv) sweepUpperCase(doc oaDoc, r sweepRoute, params [][]string, leaves []stringLeaf, who []sweepWho) []upperCaseResult {
	if strings.HasPrefix(r.pattern, "/api/v1/telephony/") {
		return nil
	}
	var out []upperCaseResult
	pair := func(where string, send func(upper bool) (sweepResult, string)) {
		e.startRoute()
		lower, _ := send(false)
		e.startRoute()
		upper, v := send(true)
		if v == "" || v == strings.ToLower(v) {
			return // nothing the case can tell apart
		}
		out = append(out, upperCaseResult{where: where, value: v, lower: lower, upper: upper})
	}
	for _, m := range params {
		name := m[1]
		if !idPathParam(name) {
			continue
		}
		for _, w := range who {
			pair(fmt.Sprintf("{%s} as %s", name, w.name), func(upper bool) (sweepResult, string) {
				if r == (sweepRoute{http.MethodDelete, "/api/v1/organizations/{orgID}"}) {
					// The sweep's organization is every route's: this delete is given one of its own.
					org, err := e.st.CreateOrganization(e.ctx, e.uniq("doomed"), "Doomed")
					if err != nil {
						e.t.Fatal(err)
					}
					e.cache["orgID"] = org.ID
				}
				v := e.pathValue(r, name)
				if upper {
					v = strings.ToUpper(v)
				}
				target := e.fill(r, name, v)
				body, _ := e.sweepBaseline(doc, r)
				return e.send(r, w.name, w.p, target, body), v
			})
		}
	}
	for _, q := range doc.uuidQueryParams(r) {
		pair("?"+q, func(upper bool) (sweepResult, string) {
			v := e.service()
			if upper {
				v = strings.ToUpper(v)
			}
			body, _ := e.sweepBaseline(doc, r)
			target := e.fill(r, "", "") + "?" + sweepQueryBaseline[r.String()] + q + "=" + url.QueryEscape(v)
			return e.send(r, "global admin", e.admin, target, body), v
		})
	}
	for _, leaf := range leaves {
		if !leaf.uuid {
			continue
		}
		pair("body "+strings.Join(leaf.path, "."), func(upper bool) (sweepResult, string) {
			b, _ := e.sweepBaseline(doc, r)
			target := e.fill(r, "", "")
			v, _ := getPath(b, leaf.path).(string)
			if !domain.IsUUID(v) {
				v = "" // the baseline names no entity there
			} else if upper {
				v = strings.ToUpper(v)
				b = setPath(b, leaf.path, v)
			}
			return e.send(r, "global admin", e.admin, target, b), v
		})
	}
	return out
}

// getPath reads the value at path of a request body (nil when there is none).
func getPath(v any, path []string) any {
	for _, p := range path {
		if p == "0" {
			arr, _ := v.([]any)
			if len(arr) == 0 {
				return nil
			}
			v = arr[0]
			continue
		}
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

// deletePath returns a copy of v without the value at path: the field left out.
func deletePath(v any, path []string) any {
	if len(path) == 0 {
		return v
	}
	if path[0] == "0" {
		arr, _ := v.([]any)
		if len(arr) == 0 {
			return v
		}
		cp := append([]any(nil), arr...)
		cp[0] = deletePath(cp[0], path[1:])
		return cp
	}
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	cp := make(map[string]any, len(m))
	for k, x := range m {
		cp[k] = x
	}
	if len(path) == 1 {
		delete(cp, path[0])
	} else {
		cp[path[0]] = deletePath(cp[path[0]], path[1:])
	}
	return cp
}

// emptyIDResult is one optional id sent empty and left out, each to a route in a fresh project with
// fresh entities (iter-0232 round 5).
type emptyIDResult struct {
	key            string   // "METHOD pattern field" or "METHOD pattern ?name": emptyIDIsNone's key
	where          string   // the variant's name: "body <field>" or "?<name>"
	field          []string // where the answer may carry the id; nil for a query parameter
	empty, omitted sweepResult
}

// sweepEmptyIDs sends every optional id of route r — each optional UUID query parameter, each UUID
// field of the body that its object does not require, and each optional id of sweepIDExtras — once
// empty and once left out. emptyIDIsNone's ids, required or not, are sent empty too: their `""` has a
// documented meaning of its own, which checkEmptyIDs holds them to instead.
func (e *sweepEnv) sweepEmptyIDs(doc oaDoc, r sweepRoute, leaves []stringLeaf) []emptyIDResult {
	if strings.HasPrefix(r.pattern, "/api/v1/telephony/") {
		return nil // a provider's callback, answered in its terms (idRuleExempt)
	}
	var out []emptyIDResult
	pair := func(key, where string, field []string, build func(empty bool) (target string, body any)) {
		e.startRoute()
		target, body := build(true)
		empty := e.send(r, "global admin", e.admin, target, body)
		e.startRoute()
		target, body = build(false)
		omitted := e.send(r, "global admin", e.admin, target, body)
		out = append(out, emptyIDResult{key: key, where: where, field: field, empty: empty, omitted: omitted})
	}
	for _, p := range doc.queryParams(r) {
		if !p.uuid || p.required {
			continue
		}
		pair(r.String()+" ?"+p.name, "?"+p.name, nil, func(empty bool) (string, any) {
			q := e.queryBaseline(doc, r)
			if empty {
				q.Set(p.name, "")
			} else {
				q.Del(p.name)
			}
			body, _ := e.sweepBaseline(doc, r)
			return e.fill(r, "", "") + "?" + q.Encode(), body
		})
	}
	for _, leaf := range leaves {
		key := r.String() + " " + strings.Join(leaf.path, ".")
		_, none := emptyIDIsNone[key]
		if !leaf.uuid || (leaf.required && !none) {
			continue
		}
		pair(key, "body "+strings.Join(leaf.path, "."), leaf.path, func(empty bool) (string, any) {
			b, _ := e.sweepBaseline(doc, r)
			b = setPath(b, leaf.path, "")
			if !empty {
				b = deletePath(b, leaf.path)
			}
			return e.fill(r, "", ""), b
		})
	}
	for _, x := range sweepIDExtras[r.String()] {
		if !x.optional {
			continue
		}
		field := strings.Split(x.field, ".")
		pair(r.String()+" "+x.field, fmt.Sprintf("body %s (%s)", x.field, x.on), field, func(empty bool) (string, any) {
			target, body := x.build(e, "")
			var b any
			if err := json.Unmarshal([]byte(body), &b); err != nil {
				e.t.Fatalf("%s %s: %v", r, x.field, err)
			}
			if !empty {
				b = deletePath(b, field)
			}
			return target, b
		})
	}
	return out
}

// refusalSentence is the sentence of a refusal: the API's {"error": …}, or the plain text a sign-in
// route answers a browser with.
func refusalSentence(body string) string {
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &got); err == nil {
		return got.Error
	}
	return strings.TrimSpace(body)
}

// checkEmptyIDs holds every optional id to one meaning of `""` (iter-0232 round 5): the id left out —
// the same status, the same sentence for a refusal, and the same value where an accepted answer
// carries the field — unless emptyIDIsNone names the meaning openapi.yaml documents for it, in which
// case `""` is accepted and the answer holds no id there.
func checkEmptyIDs(t *testing.T, results []emptyIDResult) {
	t.Helper()
	nones := map[string]bool{}
	var lines []string
	for _, x := range results {
		empty, omitted := x.empty, x.omitted
		lines = append(lines, fmt.Sprintf("%s: \"\" = %d, left out = %d", x.key, empty.code, omitted.code))
		if why, none := emptyIDIsNone[x.key]; none {
			nones[x.key] = true
			var answer any
			_ = json.Unmarshal([]byte(empty.body), &answer)
			if v := getPath(answer, x.field); empty.code/100 != 2 || (v != nil && v != "") {
				t.Errorf("%s [%s=\"\"] = %d %s, want it accepted with no id there: %s", empty.route, x.where, empty.code,
					truncate(strings.TrimSpace(empty.body)), why)
			}
			continue
		}
		var a, b any
		_ = json.Unmarshal([]byte(empty.body), &a)
		_ = json.Unmarshal([]byte(omitted.body), &b)
		switch {
		case empty.code != omitted.code,
			empty.code >= 300 && refusalSentence(empty.body) != refusalSentence(omitted.body),
			empty.code < 300 && x.field != nil && !reflect.DeepEqual(getPath(a, x.field), getPath(b, x.field)):
			t.Errorf("%s [%s=\"\"] = %d %s, but %d %s with the id left out: an optional id's \"\" is the field left out",
				empty.route, x.where, empty.code, truncate(strings.TrimSpace(empty.body)), omitted.code,
				truncate(strings.TrimSpace(omitted.body)))
		}
	}
	for k, why := range emptyIDIsNone {
		if !nones[k] {
			t.Errorf("emptyIDIsNone names %s, which the sweep no longer sends empty (%s)", k, why)
		}
	}
	if len(results) < 38 {
		t.Errorf("sent %d optional ids empty, want every one (38 or more)", len(results))
	}
	sort.Strings(lines)
	t.Logf("%d optional ids sent empty, each answered as the id left out but the %d of emptyIDIsNone:\n%s", len(results),
		len(nones), strings.Join(lines, "\n"))
}

// queryTextBadValues are the values a text query parameter is swept with: a NUL character, and bytes
// that are not UTF-8. A sign-in's redirect is read only when it is a local path, so its two are.
func queryTextBadValues(key string) []string {
	if key == "GET /auth/login ?redirect" {
		return []string{"/a\x00b", "/a\xffb"}
	}
	return []string{"a\x00b", "\xff"}
}

// queryTextAnswer is how a text query parameter answers a NUL or bytes that are not UTF-8 when that
// is not a refusal (400) of the request: the status, the sentence when it is one, and why.
type queryTextAnswer struct {
	status   int
	sentence string
	why      string
}

// queryTextAnswers are the text query parameters whose NUL or bytes that are not UTF-8 are not merely
// refused, each with its answer and why (iter-0232 round 5): the value is no text the route keeps or
// looks up, and the route answers as for any other value it does not know. Every other text query
// parameter openapi.yaml documents is refused with 400 — the NUL sentence, or the route's own for a
// value outside its form (an enum, a timestamp, a cursor) — before the database is asked.
var queryTextAnswers = map[string]queryTextAnswer{
	"GET /api/v1/admin/file-providers ?provider": {http.StatusOK, "", "a filter compared in memory with the " +
		"providers' names: a name no provider has selects none"},
	"POST /api/v1/agent/results ?region": {http.StatusForbidden, "", "the agent's region, compared in memory with each " +
		"result's monitor's: no monitor is in such a region, so the batch is outside it, as for any other region"},
	"POST /api/v1/agent/backfill ?region": {http.StatusOK, "", "the agent's region, compared in memory with each " +
		"result's monitor's: no monitor is in such a region, so each result is skipped as outside it, as for any other " +
		"region (iter-0232 round 6)"},
	"POST /api/v1/public/push/{token} ?status": {http.StatusOK, "", "compared with `down` only: any other value is an " +
		"up push, never stored"},
	"GET /api/v1/public/status-pages/{slug} ?token": {http.StatusOK, "", "a public page reads no token; an unlisted " +
		"page's is compared in memory, so a token it does not hold is its 404"},
	"GET /api/v1/public/status-pages/{slug}/feed ?token": {http.StatusOK, "", "a public page reads no token; an " +
		"unlisted page's is compared in memory"},
	"GET /api/v1/public/status-pages/{slug}/history ?token": {http.StatusOK, "", "a public page reads no token; an " +
		"unlisted page's is compared in memory"},
	"POST /api/v1/public/status-pages/{slug}/subscribers ?token": {http.StatusAccepted, "", "a public page reads no " +
		"token; an unlisted page's is compared in memory"},
	"GET /api/v1/public/status-pages/{slug}/feed ?format": {http.StatusOK, "", "a format the feed does not know is its " +
		"default, RSS"},
	"GET /api/v1/status-pages/{pageID}/feed ?format": {http.StatusOK, "", "a format the feed does not know is its " +
		"default, RSS"},
	"GET /auth/login ?redirect": {http.StatusFound, "", "a redirect that cannot be stored is `/`, as one with a " +
		"control character: the sign-in goes on to the provider"},
	"GET /auth/callback ?state": {http.StatusBadRequest, nulSentenceWant, "refused before the pending sign-in is " +
		"looked up (P1-2)"},
	"GET /auth/callback ?code": {http.StatusBadRequest, nulSentenceWant, "refused before the pending sign-in is " +
		"looked up and spent"},
	"GET /auth/callback ?error": {http.StatusBadRequest, nulSentenceWant, "refused, not echoed"},
}

// checkQueryText holds every documented text query parameter that is no id to its answer for a NUL
// and for bytes that are not UTF-8 (iter-0232 round 5): queryTextAnswers' when it names one, a
// refusal (400) otherwise; either way decided before the database is asked, and with no ERROR in the
// log. A UUID parameter is checkIDRule's.
func checkQueryText(t *testing.T, results []sweepResult) {
	t.Helper()
	n, refused, ids, owns, seen := 0, 0, 0, 0, map[string]bool{}
	answers := map[string][]string{}
	for _, res := range results {
		if !res.queryText {
			continue
		}
		n++
		key := idRuleKey(res)
		answers[key] = append(answers[key], strconv.Itoa(res.code))
		want, own := queryTextAnswers[key]
		switch {
		case own:
			seen[key] = true
			owns++
			if res.code != want.status || (want.sentence != "" && refusalSentence(res.body) != want.sentence) {
				t.Errorf("%s [%s, %s] = %d %s, want %d %q: %s", res.route, res.variant, res.who, res.code,
					truncate(strings.TrimSpace(res.body)), want.status, want.sentence, want.why)
			}
		case res.idRule != "":
			ids++
		case res.code != http.StatusBadRequest:
			t.Errorf("%s [%s, %s] = %d %s, want a refusal (400) of a text that cannot be stored, or name in "+
				"queryTextAnswers what the route does with it", res.route, res.variant, res.who, res.code,
				truncate(strings.TrimSpace(res.body)))
		default:
			refused++
		}
		if res.reachedTheDatabase() {
			t.Errorf("%s [%s, %s] was refused by PostgreSQL: a text query value is checked before the database is asked",
				res.route, res.variant, res.who)
		}
		if strings.Contains(res.log, "level=ERROR") {
			t.Errorf("%s [%s, %s] logged an ERROR for a request value: %s", res.route, res.variant, res.who,
				truncate(strings.TrimSpace(res.log)))
		}
	}
	for k, want := range queryTextAnswers {
		if !seen[k] {
			t.Errorf("queryTextAnswers names %s, which the sweep no longer sends (%s)", k, want.why)
		}
	}
	if n < 92 {
		t.Errorf("sent %d text query values with a NUL or bytes that are not UTF-8, want every documented one (92 or more)", n)
	}
	var lines []string
	for k, codes := range answers {
		lines = append(lines, k+": "+strings.Join(codes, ", "))
	}
	sort.Strings(lines)
	t.Logf("%d text query values with a NUL or bytes that are not UTF-8 in %d parameters: %d refused (400), %d of an id held "+
		"to the rule, %d to the %d parameters of queryTextAnswers, each answered as named there:\n%s", n, len(answers), refused,
		ids, owns, len(queryTextAnswers), strings.Join(lines, "\n"))
}

// queryBaseline is the query a route needs besides the parameter the sweep breaks: sweepQueryBaseline's,
// and the schema's sample for every other required parameter.
func (e *sweepEnv) queryBaseline(doc oaDoc, r sweepRoute) url.Values {
	q, err := url.ParseQuery(sweepQueryBaseline[r.String()])
	if err != nil {
		e.t.Fatalf("sweepQueryBaseline of %s: %v", r, err)
	}
	for _, p := range doc.queryParams(r) {
		if p.required && !q.Has(p.name) {
			q.Set(p.name, fmt.Sprint(p.sample))
		}
	}
	return q
}

// checkUpperCaseIDs holds every id to one spelling (iter-0232 round 4): an existing entity's id in
// upper case is answered as the id as it is spelled — the same status — and an answer never carries
// the id in upper case, since every id is turned to lower case where it enters.
func checkUpperCaseIDs(t *testing.T, results []upperCaseResult) {
	t.Helper()
	for _, u := range results {
		if u.lower.code != u.upper.code {
			t.Errorf("%s [%s in upper case] = %d %s, but %d %s as the id is spelled: an id in upper case names the same entity",
				u.upper.route, u.where, u.upper.code, truncate(strings.TrimSpace(u.upper.body)), u.lower.code,
				truncate(strings.TrimSpace(u.lower.body)))
			continue
		}
		if strings.Contains(u.upper.body, u.value) {
			t.Errorf("%s [%s in upper case] answered the id in upper case: %s", u.upper.route, u.where, truncate(u.upper.body))
		}
	}
	if len(results) < 380 {
		t.Errorf("compared %d ids in upper case, want every id of the API (380 or more)", len(results))
	}
	t.Logf("%d ids of existing entities sent in upper case, each answered as in lower case", len(results))
}

// The two sentences of the one rule for an id (iter-0230 C, iter-0232 round 2), spelled here and not
// taken from the package, so a change of either is a change of this test.
const (
	malformedIDSentenceWant = "an id in the request is not a UUID"
	nulSentenceWant         = "a text value contains a NUL character or is not valid UTF-8"
)

// sweepAbsentID is a well-formed id that names nothing.
const sweepAbsentID = "00000000-0000-4000-8000-0000000000ef"

// idPathParam reports whether a path wildcard carries an entity's id. Every such wildcard is named
// `…ID`; the others are a slug, a secret's name, a token, a short reference or a route key, none of
// which is a UUID.
func idPathParam(name string) bool { return strings.HasSuffix(name, "ID") }

// idRuleSentence is the sentence a malformed id is answered with: the NUL sentence for a value with a
// NUL character or bytes that are not UTF-8, the id's sentence for any other value.
func idRuleSentence(v string) string {
	if unstorableTextWant(v) {
		return nulSentenceWant
	}
	return malformedIDSentenceWant
}

// unstorableTextWant reports a text with a NUL character or bytes that are not UTF-8.
func unstorableTextWant(v string) bool { return strings.ContainsRune(v, 0) || !utf8.ValidString(v) }

// fingerprint is the state of the sweep's database in one line: for every table, its row count and
// the newest transaction that wrote one of its rows. A request that writes, changes or removes a row
// changes it; reads do not.
//
// A TimescaleDB hypertable (heartbeats) is read by its row count alone: the compression policy may
// compress one of its chunks during the sweep, and a compressed chunk answers no xmin (`transparent
// decompression only supports tableoid system column`) and has its rows rewritten by no request. No
// route updates a heartbeat, so a request's write there is an insert or a delete, which the count
// sees (TestTheSweepFingerprintReadsACompressedChunk).
func (e *sweepEnv) fingerprint() string {
	if e.fingerprintSQL == "" {
		var hypertables []string
		var timescale bool
		if err := e.conn.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&timescale); err != nil {
			e.t.Fatal(err)
		}
		if timescale {
			if err := e.conn.QueryRow(e.ctx, `SELECT coalesce(array_agg(hypertable_name::text), '{}')
				  FROM timescaledb_information.hypertables WHERE hypertable_schema = 'public'`).Scan(&hypertables); err != nil {
				e.t.Fatal(err)
			}
		}
		rows, err := e.conn.Query(e.ctx, `SELECT CASE WHEN c.relname = ANY($1::text[])
		       THEN format('(SELECT %L || '':'' || count(*) FROM %I.%I)', c.relname, n.nspname, c.relname)
		       ELSE format('(SELECT %L || '':'' || count(*) || '':'' || coalesce(max(xmin::text::bigint), 0) FROM %I.%I)',
		       c.relname, n.nspname, c.relname) END
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		 ORDER BY c.relname`, hypertables)
		if err != nil {
			e.t.Fatal(err)
		}
		defer rows.Close()
		var parts []string
		for rows.Next() {
			var part string
			if err := rows.Scan(&part); err != nil {
				e.t.Fatal(err)
			}
			parts = append(parts, part)
		}
		if err := rows.Err(); err != nil {
			e.t.Fatal(err)
		}
		if len(parts) < 50 {
			e.t.Fatalf("the fingerprint reads %d tables, want the whole schema", len(parts))
		}
		e.fingerprintSQL = "SELECT " + strings.Join(parts, " || ',' || ")
	}
	var out string
	if err := e.conn.QueryRow(e.ctx, e.fingerprintSQL).Scan(&out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// state is the fingerprint and the number of results the agent routes published: what a request
// refused for a malformed id must have left as it was.
func (e *sweepEnv) state() string {
	e.sink.mu.Lock()
	published := len(e.sink.hbs)
	e.sink.mu.Unlock()
	return fmt.Sprintf("%s|published:%d", e.fingerprint(), published)
}

// sweepQueryBaseline is what a route's query needs besides the id the sweep breaks, so the malformed
// id is what the route answers about.
var sweepQueryBaseline = map[string]string{
	"GET /api/v1/projects/{projectID}/gate/decisions":                          "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z&",
	"GET /api/v1/projects/{projectID}/services/{serviceID}/changes":            "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z&",
	"GET /api/v1/projects/{projectID}/monitors/{monitorID}/expected-runs":      "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z&",
	"GET /api/v1/projects/{projectID}/services/{serviceID}/reliability/series": "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z&",
	"POST /api/v1/agent/results":                                               "region=core&",
	"GET /auth/callback":                                                       "state=sweep-state&code=sweep-code&",
}

// sweepIDExtra is a request that brings one body id to its check on an entity the route's baseline
// does not use: build returns the target and the body with the id set to v.
type sweepIDExtra struct {
	field, on string
	// optional: an id the request may leave out, so it is also sent empty and held to the field left
	// out (iter-0232 round 5); a composite's children are a list, whose empty element is malformed.
	optional bool
	build    func(e *sweepEnv, v string) (target, body string)
}

// sweepIDExtras are the body ids of a phone channel: the baseline's channel is a webhook, which
// refuses a phone field for its presence before its value is read (idRuleExempt); and a composite's
// children, a list of ids in the free config map that openapi.yaml does not type (iter-0232 round 4).
var sweepIDExtras = map[string][]sweepIDExtra{
	"POST /api/v1/projects/{projectID}/monitors": {
		{"config.children", "a composite", false, func(e *sweepEnv, v string) (string, string) {
			return "/api/v1/projects/" + e.projID + "/monitors",
				`{"name":` + js(e.uniq("edge")) + `,"type":"composite","config":{"children":` + js(e.monitor()+","+v) + `,"mode":"all"}}`
		}},
	},
	"PATCH /api/v1/monitors/{monitorID}": {
		{"config.children", "a composite", false, func(e *sweepEnv, v string) (string, string) {
			return "/api/v1/monitors/" + e.composite(), `{"config":{"children":` + js(v) + `,"mode":"all"}}`
		}},
	},
	"POST /api/v1/projects/{projectID}/notification-channels": {
		{"recipient_user_id", "an sms channel of a user", true, func(e *sweepEnv, v string) (string, string) {
			return "/api/v1/projects/" + e.projID + "/notification-channels",
				`{"type":"sms","name":"pager","recipient":"user","recipient_user_id":` + js(v) + `}`
		}},
		{"fallback_channel_id", "an sms channel of a number", true, func(e *sweepEnv, v string) (string, string) {
			b := e.phoneChannelBody("pager")
			return "/api/v1/projects/" + e.projID + "/notification-channels", b[:len(b)-1] + `,"fallback_channel_id":` + js(v) + `}`
		}},
	},
	"PATCH /api/v1/notification-channels/{channelID}": {
		{"fallback_channel_id", "an sms channel of a number", true, func(e *sweepEnv, v string) (string, string) {
			return "/api/v1/notification-channels/" + e.newPhoneChannel(), `{"fallback_channel_id":` + js(v) + `}`
		}},
		{"recipient_user_id", "an sms channel of a user", true, func(e *sweepEnv, v string) (string, string) {
			ch := e.createdID("create user phone channel", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/notification-channels",
				`{"type":"sms","name":"pager","recipient":"user","recipient_user_id":`+js(e.admin.UserID)+`}`))
			return "/api/v1/notification-channels/" + ch, `{"recipient_user_id":` + js(v) + `}`
		}},
	},
}

// writeNothingRoutes are the routes that write nothing of what they are sent, each with where its texts
// go (iter-0232 round 6, the reviewer's clarification): none answers 500, and a text with a NUL that
// would reach the database or the check executor is the shared 400.
var writeNothingRoutes = map[string]string{
	"POST /api/v1/projects/{projectID}/monitors/test": "every text of the spec reaches the check executor, or the database " +
		"(a pull region's queued test, a secret named by a reference)",
	"POST /api/v1/projects/{projectID}/maintenance/preview": "the ids are held to the id rule; mutation is compared in memory " +
		"with create and annul; starts_at and ends_at are decoded as times",
	"POST /api/v1/components/{componentID}/conversion/preview": "the ids are held to the id rule; source and manual_status are " +
		"compared in memory with their closed sets (buildConversionPlanTx) before any statement",
}

// writeNothingTextExtras are the texts of a write-nothing route that stringLeaves does not reach: a
// config's values and keys are no named field of openapi.yaml.
var writeNothingTextExtras = map[string][]struct {
	variant string
	path    []string
	value   any
}{
	"POST /api/v1/projects/{projectID}/monitors/test": {
		{`body config.keyword="a\x00b"`, []string{"config"}, map[string]any{"keyword": "a\x00b"}},
		{`body config key "key\x00word"`, []string{"config"}, map[string]any{"key\x00word": "a"}},
	},
}

// checkWriteNothingRoutes holds the write-nothing routes to the reviewer's rule (iter-0232 round 6):
// every request whose body carries a NUL is 400, never 5xx; no text that cannot be stored reaches the
// check executor on any route; and one the database refused (the safety net) is the shared sentence.
func checkWriteNothingRoutes(t *testing.T, results []sweepResult) {
	t.Helper()
	var table []string
	for _, res := range results {
		if res.reachedExecutor {
			t.Errorf("%s [%s, %s] handed the check executor a text with a NUL or bytes that are not UTF-8: it is refused "+
				"with the shared 400 before the executor runs", res.route, res.variant, res.who)
		}
		if _, ok := writeNothingRoutes[res.route.String()]; !ok || !strings.Contains(res.variant, `\x00`) || res.idRule != "" {
			continue
		}
		got := refusalSentence(res.body)
		table = append(table, fmt.Sprintf("%s [%s] = %d %q", res.route, res.variant, res.code, got))
		if res.code != http.StatusBadRequest {
			t.Errorf("%s [%s] = %d %s, want 400: a text with a NUL is the request's fault", res.route, res.variant, res.code,
				truncate(strings.TrimSpace(res.body)))
		}
		if res.reachedTheDatabase() && got != nulSentenceWant {
			t.Errorf("%s [%s] reached the database and answered %q, want %q", res.route, res.variant, got, nulSentenceWant)
		}
		if res.route.String() == "POST /api/v1/projects/{projectID}/monitors/test" && got != nulSentenceWant {
			t.Errorf("%s [%s] = %q, want %q: every text of the spec reaches the executor or the database", res.route,
				res.variant, got, nulSentenceWant)
		}
	}
	sort.Strings(table)
	t.Logf("%d requests with a NUL to the %d routes that write nothing:\n%s", len(table), len(writeNothingRoutes),
		strings.Join(table, "\n"))
}

// idWhitespaceValues are the two values of an id with white space the sweep sends in every id of a
// body (iter-0232 round 6): white space alone, and a well-formed id with a space at each end — id, the
// baseline's own, when it is one, so a server that trimmed it would find the entity; otherwise one that
// names nothing. Both are malformed: the one rule judges an id as sent, before any trimming.
func idWhitespaceValues(id any) []string {
	s, _ := id.(string)
	if !uuidPattern.MatchString(s) {
		s = sweepAbsentID
	}
	return []string{"   ", " " + s + " "}
}

// uuidPattern is a UUID as the API spells it.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// idWhitespaceExempt are the body ids sent with white space that are not held to the one rule, each
// with why: a key is the route and "body <field>".
var idWhitespaceExempt = map[string]string{
	"POST /api/v1/projects/{projectID}/monitors body config.children": compositeChildrenSeparator,
	"PATCH /api/v1/monitors/{monitorID} body config.children":         compositeChildrenSeparator,
}

// compositeChildrenSeparator is why a composite's children are not held to the rule with white space.
const compositeChildrenSeparator = "config.children is one text, a list of ids separated by commas: white space around a " +
	"comma is part of the separator, cut before each child is held to the rule (compositeChildIDs), so a child of " +
	"white space alone is an empty element, malformed, and \" <id> \" is that child"

// idRuleExempt are the requests carrying a malformed id that answer otherwise, each with why. A key
// is the route and the variant's id (its path parameter, query parameter or body field).
var idRuleExempt = map[string]string{
	"POST /api/v1/projects/{projectID}/notification-channels body recipient_user_id":   "the baseline's webhook refuses a phone field for its presence; sweepIDExtras sends it to an sms channel",
	"POST /api/v1/projects/{projectID}/notification-channels body fallback_channel_id": "the baseline's webhook refuses a phone field for its presence; sweepIDExtras sends it to an sms channel",
	"PATCH /api/v1/notification-channels/{channelID} body recipient_user_id":           "the baseline's webhook refuses a phone field for its presence; sweepIDExtras sends it to an sms channel",
	"PATCH /api/v1/notification-channels/{channelID} body fallback_channel_id":         "the baseline's webhook refuses a phone field for its presence; sweepIDExtras sends it to an sms channel",
	"POST /api/v1/telephony/{route_key}/status ?d":                                     "a provider's callback: its signature is checked before any value, and its answer is the provider's (TwiML), not the API's",
	"POST /api/v1/telephony/{route_key}/voice/gather ?d":                               "a provider's callback: its signature is checked before any value, and its answer is the provider's (TwiML), not the API's",
}

// emptyIDIsNone are the ids whose `""` openapi.yaml documents as a meaning of its own — no entity, a
// clear of what is set — rather than the rule's: a required id's `""` malformed, an optional id's the
// field left out (iter-0232 rounds 4 and 5). checkEmptyIDs holds each to `""` accepted with no id in
// the answer, and TestEveryRequestBodyIDIsAUUID to a description that says so.
var emptyIDIsNone = map[string]string{
	"PUT /api/v1/projects/{projectID}/services/{serviceID}/escalation-policy escalation_policy_id": "an empty string " +
		"clears the policy: the body states the whole value (FR-023)",
	"PATCH /api/v1/monitors/{monitorID} escalation_policy_id": "an empty string clears the policy, where the field " +
		"left out keeps it: a PATCH's null is the field left out",
}

// emptyIDOwnSentence are the required ids whose route refuses an empty one with a sentence of its
// own, checked before the rule's: still 400, before anything is read or written.
var emptyIDOwnSentence = map[string]string{
	"POST /api/v1/agent/test-results body id": "id is required",
}

// idRuleKey is the exemption key of a request: "METHOD pattern id", the id being the variant's
// parameter or field without the value.
func idRuleKey(res sweepResult) string {
	id := res.variant
	if i := strings.IndexAny(id, "="); i >= 0 {
		id = id[:i]
	}
	return res.route.String() + " " + id
}

// checkIDRule holds every route to the one rule for an id: a malformed id is 400 with its sentence
// whoever asks, and a well-formed id that names nothing is never answered as malformed.
func checkIDRule(t *testing.T, results []sweepResult) {
	t.Helper()
	ids, absent, empties, exempted, ownSeen := 0, 0, 0, map[string]bool{}, map[string]bool{}
	for _, res := range results {
		// The API answers {"error": …}; a sign-in route answers a browser in plain text.
		got := struct{ Error string }{refusalSentence(res.body)}
		switch {
		case res.idRule != "":
			if _, ok := idRuleExempt[idRuleKey(res)]; ok {
				exempted[idRuleKey(res)] = true
				continue
			}
			ids++
			want := res.idRule
			if own, ok := emptyIDOwnSentence[idRuleKey(res)]; ok && res.emptyID {
				want = own
				ownSeen[idRuleKey(res)] = true
			}
			if res.emptyID {
				empties++
			}
			if res.code != http.StatusBadRequest || got.Error != want {
				t.Errorf("%s [%s, %s] = %d %s, want 400 {\"error\":%q}", res.route, res.variant, res.who, res.code,
					truncate(strings.TrimSpace(res.body)), want)
			}
			if res.wrote {
				t.Errorf("%s [%s, %s] changed the database before it refused the malformed id: an id is checked "+
					"before any business logic or transaction", res.route, res.variant, res.who)
			}
			if !res.notAnID && res.reachedTheDatabase() {
				t.Errorf("%s [%s, %s] was refused by PostgreSQL: an id is checked before any business logic or "+
					"transaction, not by the statement that casts it", res.route, res.variant, res.who)
			}
		case res.absentID:
			absent++
			if got.Error == malformedIDSentenceWant || got.Error == nulSentenceWant {
				t.Errorf("%s [%s, %s] = %d %s: a well-formed id that names nothing is not malformed", res.route, res.variant,
					res.who, res.code, truncate(strings.TrimSpace(res.body)))
			}
		}
	}
	for k, why := range idRuleExempt {
		if !exempted[k] {
			t.Errorf("idRuleExempt names %s, which the sweep no longer sends with a malformed id (%s)", k, why)
		}
	}
	for k, sentence := range emptyIDOwnSentence {
		if !ownSeen[k] {
			t.Errorf("emptyIDOwnSentence names %s (%q), which the sweep no longer sends empty", k, sentence)
		}
	}
	t.Logf("%d requests with a malformed id held to the rule (%d of them a required id sent empty), %d exempt; %d with an absent id",
		ids, empties, len(idRuleExempt), absent)
}

// checkAuthLogs holds the sign-in routes to no ERROR for a request value (iter-0232 round 4): a value
// the database cannot take is the request's, refused before the database is asked, and an ERROR in
// the log is an operator's page for nothing.
func checkAuthLogs(t *testing.T, results []sweepResult) {
	t.Helper()
	n := 0
	for _, res := range results {
		if !strings.HasPrefix(res.route.pattern, "/auth/") {
			continue
		}
		n++
		if strings.Contains(res.log, "level=ERROR") {
			t.Errorf("%s [%s, %s] = %d and logged an ERROR: %s", res.route, res.variant, res.who, res.code,
				truncate(strings.TrimSpace(res.log)))
		}
	}
	if n < 15 {
		t.Errorf("sent %d requests to the sign-in routes, want each documented one swept (15 or more)", n)
	}
	t.Logf("%d requests to the sign-in routes, none logged an ERROR", n)
}

// checkByRefAnswers holds the by-ref door to its one answer for a reference it cannot read: every
// malformed {ref} — a malformed format, a NUL, bytes that are not UTF-8, at any length — is 404.
func checkByRefAnswers(t *testing.T, results []sweepResult) {
	t.Helper()
	n := 0
	for _, res := range results {
		if res.route != byRefRoute || !strings.HasPrefix(res.variant, "{ref}=") {
			continue
		}
		n++
		if res.code != http.StatusNotFound {
			t.Errorf("%s [%s, %s] answered %d, want 404: a reference that cannot be read is not found, as an unknown one | %s",
				res.route, res.variant, res.who, res.code, truncate(res.body))
		}
	}
	if want := 2 * len(sweepPathBadValues("ref")); n != want {
		t.Errorf("the sweep sent %d malformed references to %s, want %d", n, byRefRoute, want)
	}
}

// checkDocumented400 holds openapi.yaml to the sweep in both directions: an operation the sweep
// sends that answered 400 documents 400, and one that documents 400 answered it to at least one
// request of the sweep, unless sweep400Unreachable says what its 400 is for.
func checkDocumented400(t *testing.T, doc oaDoc, routes []sweepRoute, results []sweepResult) {
	t.Helper()
	first400 := map[sweepRoute]sweepResult{}
	for _, res := range results {
		if _, ok := first400[res.route]; !ok && res.code == http.StatusBadRequest {
			first400[res.route] = res
		}
	}
	reachable := 0
	for _, r := range routes {
		op := doc.operation(r)
		if op == nil {
			continue // agent and telephony routes (TestSweepRoutesAreOpenAPIOperations)
		}
		_, documented := asMap(op["responses"])["400"]
		res, answered := first400[r]
		why, exempt := sweep400Unreachable[r.String()]
		switch {
		case answered && !documented:
			t.Errorf("%s answered 400 [%s, %s] but openapi.yaml does not document 400 for it | %s",
				r, res.variant, res.who, truncate(res.body))
		case documented && !answered && !exempt:
			t.Errorf("%s documents 400, but no request of the sweep answered 400: remove the 400 from openapi.yaml, "+
				"or name in sweep400Unreachable what it is for", r)
		case exempt && answered:
			t.Errorf("%s answered 400 [%s, %s]: remove it from sweep400Unreachable (%s)", r, res.variant, res.who, why)
		case exempt && !documented:
			t.Errorf("%s no longer documents 400: remove it from sweep400Unreachable (%s)", r, why)
		case answered:
			reachable++
		}
	}
	for k := range sweep400Unreachable {
		found := false
		for _, r := range routes {
			found = found || r.String() == k
		}
		if !found {
			t.Errorf("sweep400Unreachable names %s, which the sweep does not send", k)
		}
	}
	t.Logf("%d swept operations document 400 and answered it; %d document an unreachable 400 named in sweep400Unreachable",
		reachable, len(sweep400Unreachable))
}

// TestSweepRoutesAreOpenAPIOperations: every route the sweep sends, but for the agent routes
// documented elsewhere, is an operation of openapi.yaml, and every /api/v1 operation of openapi.yaml
// is a route the sweep sends (matched by shape, as pathItem). A pattern one handler dispatches to
// several operations is none, so it fails here until compoundRoutes lists its branches — without
// that the sweep would break one wildcard of one branch and call the pattern swept.
func TestSweepRoutesAreOpenAPIOperations(t *testing.T) {
	doc := readSweepOpenAPI(t)
	mounted := map[sweepRoute]bool{} // by shape
	for _, r := range mountedRoutes(t) {
		mounted[sweepRoute{r.method, sweepWildcard.ReplaceAllString(r.pattern, "{}")}] = true
		if !undocumentedRoute(r) && doc.operation(r) == nil {
			t.Errorf("%s is mounted but is no operation of openapi.yaml: a pattern whose handler dispatches on its "+
				"wildcards' values goes in compoundRoutes with the operations it serves", r)
		}
	}
	// The other direction: an /api/v1 operation the sweep does not send would escape checkDocumented400.
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, "/api/v1/") {
			continue
		}
		for method := range item {
			r := sweepRoute{strings.ToUpper(method), path}
			if method != "parameters" && !mounted[sweepRoute{r.method, sweepWildcard.ReplaceAllString(path, "{}")}] {
				t.Errorf("openapi.yaml describes %s, which the source does not mount, so the sweep never sends it", r)
			}
		}
	}
	for c, branches := range compoundRoutes {
		for _, b := range branches {
			if doc.operation(b) == nil {
				t.Errorf("compoundRoutes branch %s of %s is no operation of openapi.yaml", b, c)
			}
		}
	}
}

// TestEveryOperationTagIsDeclared (iter-0232 round 5, P3-1): every tag an operation of openapi.yaml
// carries is declared in the document's root `tags`, so a reader of the document finds each group.
func TestEveryOperationTagIsDeclared(t *testing.T) {
	doc := readSweepOpenAPI(t)
	declared := map[string]bool{}
	for _, tag := range doc.Tags {
		declared[tag.Name] = true
	}
	used := map[string]bool{}
	for path, item := range doc.Paths {
		for method, op := range item {
			if method == "parameters" {
				continue
			}
			tags, _ := asMap(op)["tags"].([]any)
			for _, tag := range tags {
				name, _ := tag.(string)
				used[name] = true
				if !declared[name] {
					t.Errorf("%s %s carries the tag %q, which the root tags do not declare", strings.ToUpper(method), path, name)
				}
			}
		}
	}
	for name := range declared {
		if !used[name] {
			t.Errorf("the root tags declare %q, which no operation carries", name)
		}
	}
}

// writeSweepTable writes every request's answer, one per line, for the iteration report.
func writeSweepTable(t *testing.T, path string, results []sweepResult) {
	var b strings.Builder
	for _, res := range results {
		fmt.Fprintf(&b, "%s %s\t%s\t%s\t%d", res.route.method, res.route.pattern, res.variant, res.who, res.code)
		if res.variant == "baseline" && res.code >= 300 {
			fmt.Fprintf(&b, "\t%s", truncate(strings.TrimSpace(res.body)))
		}
		b.WriteString("\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// nonCanonicalIDForms are the spellings of an existing id that PostgreSQL's uuid input takes and
// that are not the one form of a UUID the API accepts (iter-0232 round 3, D-0297): no hyphens,
// braces, and hyphens after other groups of four.
func nonCanonicalIDForms(id string) map[string]string {
	hex := strings.ReplaceAll(id, "-", "")
	var groups []string
	for i := 0; i+4 <= len(hex); i += 4 {
		groups = append(groups, hex[i:i+4])
	}
	return map[string]string{
		"no hyphens":       hex,
		"braces":           "{" + id + "}",
		"groups of four":   strings.Join(groups, "-"),
		"upper, no hyphen": strings.ToUpper(hex),
	}
}

// TestANonCanonicalIDIsOneAnswerWhoeverAsks (iter-0232 round 3, D-0297): there is one definition of
// a UUID on every route, checked right after authentication, so an id spelled in a form PostgreSQL
// would take but the API does not — an existing entity's id without its hyphens, in braces, regrouped
// — is the same 400 to a person outside the organization, to its reader and to its editor, on every
// route with an id in its path: the service itself (GET, PUT declaration, DELETE) as its subroutes.
func TestANonCanonicalIDIsOneAnswerWhoeverAsks(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	member := func(role domain.Role) authz.Principal {
		if role == "" {
			u := e.user()
			return authz.Principal{UserID: u}
		}
		u := e.user()
		m := domain.Membership{OrgID: e.orgID, UserID: u, Role: role}
		if _, err := e.st.CreateMembership(e.ctx, m, fixtureAuditActor); err != nil {
			t.Fatal(err)
		}
		return authz.Principal{UserID: u, Memberships: []domain.Membership{m}}
	}
	who := []struct {
		name string
		p    authz.Principal
	}{{"outsider", member("")}, {"reader", member(domain.RoleViewer)}, {"editor", member(domain.RoleEditor)}}
	routes, requests := 0, 0
	// ask sends one spelling of an id to each principal and holds the three answers to one 400.
	ask := func(r sweepRoute, where, form, value string, target func() string) {
		var answers []string
		same := true
		for _, w := range who {
			body, _ := e.sweepBaseline(doc, r)
			res := e.send(r, w.name, w.p, target(), body)
			requests++
			answer := fmt.Sprintf("%d %s", res.code, truncate(strings.TrimSpace(res.body)))
			same = same && (len(answers) == 0 || strings.HasSuffix(answers[0], ": "+answer))
			answers = append(answers, w.name+": "+answer)
		}
		want := fmt.Sprintf("400 {\"error\":%q}", malformedIDSentenceWant)
		if !same || !strings.HasSuffix(answers[0], ": "+want) {
			t.Errorf("%s [%s %s %q] = %s; want %s to each", r, where, form, value, strings.Join(answers, " | "), want)
		}
	}
	for _, r := range mountedRoutes(t) {
		swept := false
		for _, m := range sweepWildcard.FindAllStringSubmatch(r.pattern, -1) {
			name := m[1]
			if !idPathParam(name) {
				continue
			}
			swept = true
			e.startRoute()
			forms := nonCanonicalIDForms(e.pathValue(r, name))
			for _, form := range sortedKeys(forms) {
				ask(r, "{"+name+"}", form, forms[form], func() string { return e.fill(r, name, forms[form]) })
			}
		}
		// A UUID query parameter is held to the same definition. A provider's callback is answered in
		// the provider's terms (idRuleExempt).
		for _, q := range doc.uuidQueryParams(r) {
			if strings.HasPrefix(r.pattern, "/api/v1/telephony/") {
				continue
			}
			swept = true
			e.startRoute()
			forms := nonCanonicalIDForms(e.service())
			for _, form := range sortedKeys(forms) {
				ask(r, "?"+q, form, forms[form], func() string {
					return e.fill(r, "", "") + "?" + sweepQueryBaseline[r.String()] + q + "=" + url.QueryEscape(forms[form])
				})
			}
		}
		if swept {
			routes++
		}
	}
	if routes < 140 {
		t.Errorf("swept %d routes with an id in their path or query, want the whole API (140 or more)", routes)
	}
	t.Logf("%d routes with an id in their path or query, %d requests", routes, requests)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// bodyIDNames are the request fields that carry ids without saying so in their names.
var bodyIDNames = map[string]bool{
	"depends_on": true, "participants": true, "sli": true, "monitors": true, "ack": true, "children": true,
}

// bodyIDField reports whether a body field's path names an id: its last name (an array's items take
// the array's) is `id`, ends in `_id` or `_ids`, or is one of bodyIDNames.
func bodyIDField(path []string) bool {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == "0" {
			continue
		}
		n := path[i]
		return n == "id" || n == "ids" || strings.HasSuffix(n, "_id") || strings.HasSuffix(n, "_ids") || bodyIDNames[n]
	}
	return false
}

// bodyIDNotUUID are the body fields named as ids that are not this server's ids, each with what it is.
var bodyIDNotUUID = map[string]string{
	"POST /api/v1/projects/{projectID}/services/{serviceID}/changes external_id": "the change's id in the system that " +
		"reported it (a pipeline's run, a deploy's number): its text, bounded and normalized as such (FR-047)",
	"PUT /api/v1/settings/oidc client_id": "the identity provider's name for this client, issued there",
}

// TestEveryRequestBodyIDIsAUUID (iter-0232 round 3, D-0297): every field of every request body of
// openapi.yaml that names an id — at any depth, in an array's items, in every branch of a schema —
// is `format: uuid`, so the sweep sends it malformed and holds the route to the one rule for an id;
// a field named as an id that is not one of this server's ids is named in bodyIDNotUUID with what it
// is. The agent routes are not in openapi.yaml: agentStringLeaves lists theirs.
func TestEveryRequestBodyIDIsAUUID(t *testing.T) {
	doc := readSweepOpenAPI(t)
	var found []string
	seenExempt, seenNone, mayNotBeEmpty := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for path, item := range doc.Paths {
		for method := range item {
			if method == "parameters" {
				continue
			}
			r := sweepRoute{strings.ToUpper(method), path}
			schema := doc.bodySchema(r)
			if schema == nil {
				continue
			}
			var leaves []stringLeaf
			doc.stringLeaves(schema, nil, 0, &leaves)
			for _, l := range leaves {
				if !bodyIDField(l.path) {
					continue
				}
				key := r.String() + " " + strings.Join(l.path, ".")
				_, exempt := bodyIDNotUUID[key]
				switch {
				case l.uuid && exempt:
					t.Errorf("%s is `format: uuid`: remove it from bodyIDNotUUID", key)
				case !l.uuid && !exempt:
					t.Errorf("%s names an id and is not `format: uuid` in openapi.yaml: the sweep would not hold it to "+
						"the one rule for an id (or name in bodyIDNotUUID what it is)", key)
				}
				seenExempt[key] = exempt
				_, none := emptyIDIsNone[key]
				if none {
					seenNone[key] = true
					if !strings.Contains(strings.ToLower(l.description), "empty") {
						t.Errorf("emptyIDIsNone names %s, whose description in openapi.yaml does not say what its empty "+
							"string means: %q", key, l.description)
					}
				}
				if l.required && !none {
					mayNotBeEmpty[key] = true
				}
				verdict := "format: uuid"
				switch {
				case exempt:
					verdict = "not this server's id: " + bodyIDNotUUID[key]
				case !l.uuid:
					verdict = "NOT format: uuid"
				}
				switch {
				case exempt || !l.uuid:
				case none && l.required:
					verdict += `, required, "" is none`
				case none:
					verdict += `, optional, "" clears`
				case l.path[len(l.path)-1] == "0":
					verdict += `, a list's element: "" is malformed`
				case l.required:
					verdict += `, required: "" is malformed`
				default:
					verdict += `, optional: "" is the field left out`
				}
				found = append(found, key+" — "+verdict)
			}
		}
	}
	for k, why := range bodyIDNotUUID {
		if !seenExempt[k] {
			t.Errorf("bodyIDNotUUID names %s, which is no field of a request body (%s)", k, why)
		}
	}
	for k, why := range emptyIDIsNone {
		if !seenNone[k] {
			t.Errorf("emptyIDIsNone names %s, which is no id field of a request body (%s)", k, why)
		}
	}
	// The ids the owner named in round 4 (P1-3) may not be empty, and the sweep sends each empty.
	for _, k := range []string{
		"POST /api/v1/agent/results results.0.monitor_id",
		"POST /api/v1/agent/results ack.0",
		"POST /api/v1/monitors/{monitorID}/notifications channel_id",
		"PUT /api/v1/projects/{projectID}/services/{serviceID}/declaration monitors.0",
		"PUT /api/v1/projects/{projectID}/services/{serviceID}/declaration sli.0",
	} {
		if !mayNotBeEmpty[k] {
			t.Errorf("%s may be empty by openapi.yaml: it is a required id (required in its object, or a list's element)", k)
		}
	}
	if len(found) < 40 {
		t.Errorf("found %d id fields in the request bodies, want every one (40 or more): the walk went blind", len(found))
	}
	sort.Strings(found)
	t.Logf("%d id fields in the request bodies:\n%s", len(found), strings.Join(found, "\n"))
}

// TestAgentStringLeavesAreTheDecodedKeys: the agent routes' leaves the sweep sends are the JSON keys
// their handlers decode — every string field of a result (domain.Heartbeat), by its tag, and nothing
// else — so no leaf is refused for being an unknown field before its value is read.
func TestAgentStringLeavesAreTheDecodedKeys(t *testing.T) {
	var want []string
	var walk func(rt reflect.Type, prefix []string)
	walk = func(rt reflect.Type, prefix []string) {
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch {
			case ft.Kind() == reflect.String:
				want = append(want, strings.Join(append(append([]string(nil), prefix...), name), "."))
			case ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}):
				walk(ft, append(append([]string(nil), prefix...), name))
			}
		}
	}
	walk(reflect.TypeOf(domain.Heartbeat{}), nil)
	var got []string
	for _, l := range heartbeatStringLeaves() {
		got = append(got, strings.Join(l.path, "."))
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("heartbeatStringLeaves = %v, want the string fields of domain.Heartbeat %v", got, want)
	}
	// openapi.yaml describes POST /api/v1/agent/results since iter-0232 round 4: its result's string
	// fields are the same, with the same ids and the same required ones.
	doc := readSweepOpenAPI(t)
	var described []stringLeaf
	doc.stringLeaves(doc.Components.Schemas["AgentResult"], nil, 0, &described)
	show := func(ls []stringLeaf) string {
		var out []string
		for _, l := range ls {
			if l.format == "date-time" {
				continue // a time.Time in the decoded heartbeat
			}
			out = append(out, fmt.Sprintf("%s(uuid=%t,required=%t)", strings.Join(l.path, "."), l.uuid, l.required))
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	if show(described) != show(heartbeatStringLeaves()) {
		t.Errorf("openapi.yaml AgentResult = %s, want the decoded heartbeat's %s", show(described), show(heartbeatStringLeaves()))
	}
}

// iter-0232 round 3 (found by the first `make race-both` on 6f185e68, TimescaleDB): the fingerprint
// read every table's newest xmin, and a heartbeats chunk the compression policy compressed during the
// sweep refused it — `requestvalues_sweep_integration_test.go:1185: ERROR: transparent decompression
// only supports tableoid system column (SQLSTATE XX000)`. Compression is also no request's write, yet
// it rewrites the chunk's rows. A compressed chunk is read, its compression changes nothing, and a
// request's write to the hypertable — an insert or a delete; no route updates a heartbeat — is still
// seen.
func TestTheSweepFingerprintReadsACompressedChunk(t *testing.T) {
	e := newSweepEnv(t)
	var timescale bool
	if err := e.conn.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&timescale); err != nil {
		t.Fatal(err)
	}
	if !timescale {
		t.Skip("plain mode: heartbeats is not a hypertable and has no compressed chunk")
	}
	m := e.monitor()
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO heartbeats (monitor_id, ts, up) VALUES ($1, now() - interval '10 days', true)`, m); err != nil {
		t.Fatal(err)
	}
	before := e.fingerprint()
	var compressed int
	if err := e.conn.QueryRow(e.ctx,
		`SELECT count(compress_chunk(c, if_not_compressed => true)) FROM show_chunks('heartbeats', older_than => interval '7 days') c`).
		Scan(&compressed); err != nil || compressed == 0 {
		t.Fatalf("compress the old chunk: %d %v", compressed, err)
	}
	if after := e.fingerprint(); after != before {
		t.Errorf("compressing a chunk changed the fingerprint:\n%s\n%s", before, after)
	}
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO heartbeats (monitor_id, ts, up) VALUES ($1, now(), true)`, m); err != nil {
		t.Fatal(err)
	}
	if e.fingerprint() == before {
		t.Error("a heartbeat written to the hypertable left the fingerprint unchanged")
	}
}
