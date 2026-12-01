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

import (
	"bytes"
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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/ingest"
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

// uuidQueryParams lists the query parameters of a route whose schema is a UUID.
func (d oaDoc) uuidQueryParams(r sweepRoute) []string {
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
	var out []string
	for _, p := range params {
		pm := d.param(asMap(p))
		if pm["in"] == "query" && asMap(pm["schema"])["format"] == "uuid" {
			out = append(out, pm["name"].(string))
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
// element is "0") and whether it is a UUID.
type stringLeaf struct {
	path []string
	uuid bool
}

func (d oaDoc) stringLeaves(s map[string]any, prefix []string, depth int, out *[]stringLeaf) {
	s = d.resolve(s)
	if s == nil || depth > 6 {
		return
	}
	switch s["type"] {
	case "string":
		*out = append(*out, stringLeaf{path: append([]string(nil), prefix...), uuid: s["format"] == "uuid"})
	case "array":
		d.stringLeaves(asMap(s["items"]), append(prefix, "0"), depth+1, out)
	case "object", nil:
		props := asMap(s["properties"])
		names := make([]string, 0, len(props))
		for k := range props {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			d.stringLeaves(asMap(props[k]), append(append([]string(nil), prefix...), k), depth+1, out)
		}
	}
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

	compositeChildren map[string][2]string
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
	// Every optional dependency is wired, so no route answers "not available here" before it reads
	// the request's values.
	h := api.New(d.st, logger, 8).WithSettings(svc).WithAgentToken(sweepAgentToken).WithSecretsEnabled(true).
		WithResultSink(&fakeResultSink{}).WithTester(fakeProbe{hb: domain.Heartbeat{Up: true}}).
		WithMailer(&fakeMailer{}).WithOIDC(&fakeOIDC{}).
		// No reconciler: the sweep's only push with a real token carries a message that cannot be
		// stored, so no push of the sweep changes a monitor's status (which would need one).
		WithPushRecorder(ingest.NewPushRecorder(d.st, nil, nil, logger)).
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
	e := &sweepEnv{boundsDB: d, app: mux, logs: logs, compositeChildren: map[string][2]string{}}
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
	if _, err := d.st.CreateMembership(d.ctx, domain.Membership{OrgID: d.orgID, UserID: u.ID, Role: domain.RoleOrgAdmin}); err != nil {
		t.Fatal(err)
	}
	e.member = authz.Principal{UserID: u.ID, Memberships: []domain.Membership{{OrgID: d.orgID, UserID: u.ID, Role: domain.RoleOrgAdmin}}}
	e.slug = d.uniq("public")
	d.createdID("create public page", d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages",
		`{"slug":`+js(e.slug)+`,"title":"Public","visibility":"public"}`))
	return e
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
		created, err := e.st.CreateMembership(e.ctx, m)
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
}

func (s sweepResult) violates() string {
	switch {
	case s.code >= 500 && s.code != http.StatusNotImplemented:
		// 500, or any other server answer to a value the client sent: a 503 tells a sender to retry
		// what will never succeed. 501 is a feature this deployment lacks, which the sweep wires.
		return fmt.Sprintf("answered %d", s.code)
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
	case "POST /api/v1/agent/results":
		body = `{"results":[{"monitor_id":` + js(e.monitor()) + `,"ts":"2026-01-01T00:00:00Z","up":true,"msg":"m"}],"ack":["00000000-0000-4000-8000-0000000000dd"]}`
	case "POST /api/v1/agent/backfill":
		body = `{"results":[{"monitor_id":` + js(e.monitor()) + `,"ts":"2026-01-01T00:00:00Z","up":true,"msg":"m"}]}`
	case "POST /api/v1/agent/test-results":
		body = `{"id":"00000000-0000-4000-8000-000000000001","result":{"up":true,"msg":"m"}}`
	case "POST /api/v1/agent/heartbeat":
		body = `{"capabilities":{"workflow_kinds":["http@1"]}}`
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

// agentStringLeaves are the agent routes' string fields (they are not in openapi.yaml).
var agentStringLeaves = map[string][]stringLeaf{
	"POST /api/v1/agent/results": {
		{path: []string{"results", "0", "monitor_id"}, uuid: true}, {path: []string{"results", "0", "status"}},
		{path: []string{"results", "0", "message"}}, {path: []string{"results", "0", "region"}}, {path: []string{"ack", "0"}},
	},
	"POST /api/v1/agent/backfill": {
		{path: []string{"results", "0", "monitor_id"}, uuid: true}, {path: []string{"results", "0", "status"}},
		{path: []string{"results", "0", "message"}}, {path: []string{"results", "0", "region"}},
	},
	"POST /api/v1/agent/test-results": {
		{path: []string{"id"}, uuid: true}, {path: []string{"result", "message"}},
	},
	"POST /api/v1/agent/heartbeat": {
		{path: []string{"capabilities", "workflow_kinds", "0"}},
	},
}

// agentQuery is the query every agent route reads.
const agentQuery = "region=core&agent_id=sweep"

func (e *sweepEnv) send(r sweepRoute, who string, p authz.Principal, target string, body any) sweepResult {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	} else if r.method == http.MethodPost || r.method == http.MethodPut || r.method == http.MethodPatch {
		raw = []byte(`{}`)
	}
	if strings.HasPrefix(r.pattern, "/api/v1/agent/") {
		target += "?" + agentQuery
	}
	e.logs.take()
	rec := e.serve(p, r.method, target, raw)
	return sweepResult{route: r, who: who, code: rec.Code, body: rec.Body.String(), log: e.logs.take()}
}

// TestRequestValuesAreNeverServerErrors is the sweep (iter-0230 C5). It logs one line per request
// that answered 5xx or database text, then fails with their count.
func TestRequestValuesAreNeverServerErrors(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	routes := mountedRoutes(t)
	who := []struct {
		name string
		p    authz.Principal
	}{{"global admin", e.admin}, {"org admin", e.member}}
	var results []sweepResult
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
					record(e.send(r, w.name, w.p, target, body), fmt.Sprintf("{%s}=%q", name, bad))
				}
			}
		}
		// 1b. A route with no path parameter and no body is still sent once.
		if len(params) == 0 && base == nil {
			record(e.send(r, "global admin", e.admin, r.pattern, nil), "plain")
		}
		// The push's message is a query value stored with the heartbeat.
		if r.pattern == "/api/v1/public/push/{token}" {
			record(e.send(r, "anonymous", authz.Principal{}, e.fill(r, "", "")+"?msg=a%00b", nil), `?msg="a\x00b"`)
		}
		// 2. Every UUID query parameter, malformed.
		for _, q := range doc.uuidQueryParams(r) {
			target := e.fill(r, "", "") + "?" + q + "=not-a-uuid"
			record(e.send(r, "global admin", e.admin, target, base), "?"+q+"=not-a-uuid")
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
			// "not-a-uuid" in every field, not only those openapi.yaml calls a UUID: an id the
			// schema does not mark (a participant, a policy) is an id all the same.
			values := []string{"a\x00b", "not-a-uuid"}
			for _, v := range values {
				b, _ := e.sweepBaseline(doc, r)
				target := e.fill(r, "", "")
				record(e.send(r, "global admin", e.admin, target, setPath(b, leaf.path, v)),
					fmt.Sprintf("body %s=%q", strings.Join(leaf.path, "."), v))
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
	checkByRefAnswers(t, results)
	checkDocumented400(t, doc, routes, results)
	if out := os.Getenv("CERBIX_SWEEP_TABLE"); out != "" {
		writeSweepTable(t, out, results)
	}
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
