package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/totp"
)

// iter-0232 round 3, API 5a (D-0297): a list is never a JSON null. Go encodes a nil slice as null,
// and the SPA reads a null as no data at all (data = null), not as an empty list.

// sharedResponses are openapi.yaml's components/responses, which oaDoc does not read.
func sharedResponses(t *testing.T) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Responses map[string]map[string]any `yaml:"responses"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Components.Responses
}

// successSchema is the JSON schema of a route's first documented 2xx answer, or nil. A 2xx given as
// a $ref to components/responses is read from shared.
func (d oaDoc) successSchema(r sweepRoute, shared map[string]map[string]any) map[string]any {
	op := d.operation(r)
	if op == nil {
		return nil
	}
	responses := asMap(op["responses"])
	codes := make([]string, 0, len(responses))
	for code := range responses {
		if strings.HasPrefix(code, "2") {
			codes = append(codes, code)
		}
	}
	sort.Strings(codes)
	for _, code := range codes {
		resp := asMap(responses[code])
		if ref, _ := resp["$ref"].(string); ref != "" {
			resp = shared[strings.TrimPrefix(ref, "#/components/responses/")]
		}
		if s := asMap(asMap(asMap(resp["content"])["application/json"])["schema"]); s != nil {
			return s
		}
	}
	return nil
}

// isArray reports whether a resolved schema is an array.
func (d oaDoc) isArray(s map[string]any) bool {
	return s["type"] == "array" || s["items"] != nil
}

// nullable reports whether a schema admits null: `nullable: true` or a type list naming "null".
func nullable(s map[string]any) bool {
	if n, _ := s["nullable"].(bool); n {
		return true
	}
	if types, ok := s["type"].([]any); ok {
		for _, t := range types {
			if t == "null" {
				return true
			}
		}
	}
	return false
}

// describesArray reports whether an array appears anywhere in the schema: the answer itself, an
// object's property, an array's items or a map's values, to a depth of eight.
func (d oaDoc) describesArray(s map[string]any, depth int) bool {
	s = d.resolve(s)
	if s == nil || depth > 8 {
		return false
	}
	if d.isArray(s) {
		return true
	}
	for _, p := range asMap(s["properties"]) {
		if d.describesArray(asMap(p), depth+1) {
			return true
		}
	}
	if ap := asMap(s["additionalProperties"]); ap != nil && d.describesArray(ap, depth+1) {
		return true
	}
	return false
}

// arrayFinding is what the walk of one answer saw: every JSON null where an array is described, every
// array openapi.yaml marks required that the answer left out, how many described arrays were present
// and empty or present with elements, and — by the array's place in the schema, an element's index
// written [] and a map's key * — whether each was seen empty and seen with elements.
type arrayFinding struct {
	nulls           []string
	missing         []string
	required        int             // required arrays checked
	requiredAt      map[string]bool // the places of the required arrays checked
	empty, nonEmpty int
	seen            map[string]arraySeen
	// branchAt are the oneOf/anyOf branches an answer's value matched, by place (iter-0232 round 5
	// item 6); unmatched the paths of values that matched none of their branches.
	branchAt  map[string]bool
	unmatched []string
}

// oneOfBranches are the branches of a oneOf or anyOf schema, each named by its $ref (or its index),
// seen through $refs and an allOf of one part — the way openapi.yaml wraps a nullable reference.
// resolve takes the first branch only, so the walk asks this first.
func (d oaDoc) oneOfBranches(s map[string]any) (names []string, branches []map[string]any) {
	for i := 0; i < 8 && s != nil; i++ {
		if ref, _ := s["$ref"].(string); ref != "" {
			s = d.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
			continue
		}
		if all, ok := s["allOf"].([]any); ok && len(all) == 1 {
			s = asMap(all[0])
			continue
		}
		break
	}
	list, ok := s["oneOf"].([]any)
	if !ok {
		list, _ = s["anyOf"].([]any)
	}
	for i, b := range list {
		name := fmt.Sprint(i)
		if ref, _ := asMap(b)["$ref"].(string); ref != "" {
			name = ref[strings.LastIndex(ref, "/")+1:]
		}
		names, branches = append(names, name), append(branches, asMap(b))
	}
	return names, branches
}

// matchesBranch reports whether a value can be an instance of a branch: an object with every
// property the branch requires, none it does not declare when it allows no others, and each of its
// enumerated properties one of the values listed.
func (d oaDoc) matchesBranch(b map[string]any, v any) bool {
	b = d.resolve(b)
	obj, ok := v.(map[string]any)
	if b == nil || !ok {
		return false
	}
	props := asMap(b["properties"])
	required, _ := b["required"].([]any)
	for _, r := range required {
		if _, present := obj[fmt.Sprint(r)]; !present {
			return false
		}
	}
	if extra, ok := b["additionalProperties"].(bool); ok && !extra {
		for k := range obj {
			if _, declared := props[k]; !declared {
				return false
			}
		}
	}
	for k, x := range obj {
		enum, ok := d.resolve(asMap(props[k]))["enum"].([]any)
		if !ok {
			continue
		}
		found := false
		for _, e := range enum {
			if fmt.Sprint(e) == fmt.Sprint(x) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// arraySeen: how an array at one place of a route's answer was seen, over all its calls.
type arraySeen struct{ empty, full bool }

func (f *arrayFinding) saw(place string, empty bool) {
	if f.seen == nil {
		f.seen = map[string]arraySeen{}
	}
	a := f.seen[place]
	if empty {
		a.empty = true
	} else {
		a.full = true
	}
	f.seen[place] = a
}

// walkArrays walks a decoded answer along its schema. place is path with each element's index written
// [] and each map key *, so one array of a route's answer has one place however many times it occurs.
func (d oaDoc) walkArrays(s map[string]any, v any, path string, depth int, f *arrayFinding) {
	d.walkArraysAt(s, v, path, path, depth, f)
}

func (d oaDoc) walkArraysAt(s map[string]any, v any, path, place string, depth int, f *arrayFinding) {
	if v == nil && (nullable(s) || nullable(d.resolve(s))) && nullMeans[path[strings.LastIndexAny(path, ".]")+1:]] != "" {
		return
	}
	if names, branches := d.oneOfBranches(s); branches != nil {
		if v == nil || depth > 8 {
			return
		}
		matched := false
		for i, b := range branches {
			if !d.matchesBranch(b, v) {
				continue
			}
			matched = true
			if f.branchAt == nil {
				f.branchAt = map[string]bool{}
			}
			at := place + "<" + names[i] + ">"
			f.branchAt[at] = true
			d.walkArraysAt(b, v, path, at, depth+1, f)
		}
		if !matched {
			f.unmatched = append(f.unmatched, path)
		}
		return
	}
	s = d.resolve(s)
	if s == nil || depth > 8 {
		return
	}
	if d.isArray(s) {
		arr, ok := v.([]any)
		switch {
		case v == nil:
			f.nulls = append(f.nulls, path)
		case ok && len(arr) == 0:
			f.empty++
			f.saw(place, true)
		case ok:
			f.nonEmpty++
			f.saw(place, false)
			for i, x := range arr {
				d.walkArraysAt(asMap(s["items"]), x, fmt.Sprintf("%s[%d]", path, i), place+"[]", depth+1, f)
			}
		}
		return
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return
	}
	props := asMap(s["properties"])
	// iter-0232 round 4 item 25: an array openapi.yaml marks required is in the answer. A missing
	// one reads as undefined in the SPA, which the generated type promises it never is.
	required, _ := s["required"].([]any)
	for _, r := range required {
		name, _ := r.(string)
		ps := d.resolve(asMap(props[name]))
		if ps == nil || !d.isArray(ps) {
			continue
		}
		f.required++
		if f.requiredAt == nil {
			f.requiredAt = map[string]bool{}
		}
		f.requiredAt[place+"."+name] = true
		if _, present := obj[name]; !present {
			f.missing = append(f.missing, path+"."+name)
		}
	}
	for name, ps := range props {
		if x, present := obj[name]; present {
			d.walkArraysAt(asMap(ps), x, path+"."+name, place+"."+name, depth+1, f)
		}
	}
	if ap := asMap(s["additionalProperties"]); ap != nil {
		for name, x := range obj {
			if _, declared := props[name]; !declared {
				d.walkArraysAt(ap, x, path+"."+name, place+".*", depth+1, f)
			}
		}
	}
}

// requiredArrayPlaces lists the places, in walkArrays' notation, of every array a schema marks
// required — the answer's own properties and those of the objects inside it, to a depth of eight.
// Each branch of a oneOf or anyOf is walked as a place of its own, `<Name>` after its parent's, and
// listed in branches.
func (d oaDoc) requiredArrayPlaces(s map[string]any, place string, depth int, out, branches map[string]bool) {
	if depth > 8 {
		return
	}
	if names, bs := d.oneOfBranches(s); bs != nil {
		for i, b := range bs {
			at := place + "<" + names[i] + ">"
			branches[at] = true
			d.requiredArrayPlaces(b, at, depth+1, out, branches)
		}
		return
	}
	s = d.resolve(s)
	if s == nil {
		return
	}
	if d.isArray(s) {
		d.requiredArrayPlaces(asMap(s["items"]), place+"[]", depth+1, out, branches)
		return
	}
	props := asMap(s["properties"])
	required, _ := s["required"].([]any)
	for _, r := range required {
		name, _ := r.(string)
		if ps := d.resolve(asMap(props[name])); ps != nil && d.isArray(ps) {
			out[place+"."+name] = true
		}
	}
	for name, ps := range props {
		d.requiredArrayPlaces(asMap(ps), place+"."+name, depth+1, out, branches)
	}
	if ap := asMap(s["additionalProperties"]); ap != nil {
		d.requiredArrayPlaces(ap, place+".*", depth+1, out, branches)
	}
}

// listQuery is the query a route needs to answer 2xx at all: a range of the last hour.
func listQuery(r sweepRoute) string {
	to := time.Now().UTC().Truncate(time.Minute)
	from := to.Add(-time.Hour)
	rng := "from=" + url.QueryEscape(from.Format(time.RFC3339)) + "&to=" + url.QueryEscape(to.Format(time.RFC3339))
	switch r.String() {
	case "GET /api/v1/projects/{projectID}/gate/decisions",
		"GET /api/v1/projects/{projectID}/monitors/{monitorID}/expected-runs",
		"GET /api/v1/projects/{projectID}/services/{serviceID}/changes":
		return rng
	case "GET /api/v1/projects/{projectID}/services/{serviceID}/reliability/series":
		return rng + "&step=hour"
	}
	return ""
}

// rangeUntilNow is a range of the last hour that holds this minute: what listQuery's range, which
// ends at the start of it, leaves out.
func rangeUntilNow() string {
	to := time.Now().UTC().Truncate(time.Minute).Add(2 * time.Minute)
	from := to.Add(-time.Hour)
	return "from=" + url.QueryEscape(from.Format(time.RFC3339)) + "&to=" + url.QueryEscape(to.Format(time.RFC3339))
}

// listPrepare brings a route's entity to the state its 2xx needs, before the request.
var listPrepare = map[string]func(t *testing.T, e *sweepEnv, r sweepRoute){
	// A decision of the route's own project: a gate evaluation of one of its services.
	"GET /api/v1/projects/{projectID}/gate/decisions/{decisionID}": func(t *testing.T, e *sweepEnv, r sweepRoute) {
		rec := e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services/"+e.service()+"/gate", `{}`)
		id, _ := e.created("evaluate the gate", rec)["decision_id"].(string)
		if id == "" {
			t.Fatalf("the gate evaluation answered no decision_id: %s", truncate(rec.Body.String()))
		}
		e.cache["decisionID"] = id
	},
	// A target of the project's own.
	"GET /api/v1/projects/{projectID}/sla-target": func(t *testing.T, e *sweepEnv, r sweepRoute) {
		e.created("set the project's target", e.do(http.MethodPut, "/api/v1/projects/"+e.projID+"/sla-target",
			`{"objective":99.9,"window":"30d"}`))
	},
	// A retired composite.
	"POST /api/v1/monitors/{monitorID}/reactivate": func(t *testing.T, e *sweepEnv, r sweepRoute) {
		e.created("retire", e.do(http.MethodPost, "/api/v1/monitors/"+e.pathValue(r, "monitorID")+"/retire", ""))
	},
}

// listBody is a route's body when the sweep's baseline does not bring it to a 2xx.
var listBody = map[string]func(t *testing.T, e *sweepEnv) any{
	// The current code of a secret enrolled now.
	"POST /api/v1/me/totp/enable": func(t *testing.T, e *sweepEnv) any {
		var enroll struct {
			Secret string `json:"secret"`
		}
		_ = json.Unmarshal(e.do(http.MethodPost, "/api/v1/me/totp/enroll", "").Body.Bytes(), &enroll)
		code, err := totp.Code(enroll.Secret, time.Now())
		if err != nil {
			t.Fatalf("totp code: %v", err)
		}
		return map[string]any{"code": code}
	},
}

// listUnreachable are the routes describing an array that the guard cannot bring to a 2xx, each
// with the reason. An entry is checked to stay true: the route still answers something else.
var listUnreachable = map[string]string{
	"POST /api/v1/notification-channels/{channelID}/verify": "it needs the code a phone received; it answers a " +
		"NotificationChannel, the schema of GET and PATCH /notification-channels/{channelID}, which are walked",
}

// nullMeans are the arrays whose null openapi.yaml gives a meaning of its own, by field name: the
// guard skips a null there only when openapi.yaml also declares the array nullable.
var nullMeans = map[string]string{
	"actions": "a token's allow-list: null means the role decides (FR-025 D12)",
	"impacts": "an incident's impact links: null with impacts_unavailable means the read failed",
}

// emptyCall is one more request of a route: made on an empty selection (listEmpty), or on one that
// holds what the answer's required arrays and oneOf branches live in (listFull).
type emptyCall struct {
	label  string
	who    authz.Principal
	target string
	body   any // nil: the route's baseline
}

// listEmpty are the routes whose first call cannot see an empty selection — the organization and
// project made for the route hold an entity the answer lists, or the answer reaches past them — each
// with the requests that do (iter-0232 round 4 item 16). Each runs after the route's first request.
var listEmpty = map[string]func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall{
	// A global admin is answered every organization; a user who belongs to none, none.
	"GET /api/v1/organizations": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		return []emptyCall{{"a user of no organization", authz.Principal{UserID: e.user()}, "/api/v1/organizations", nil}}
	},
	// An instance with no instance-level audit row. Since iter-0232 round 7 (step 13) the fixtures' own
	// acts write their rows (the telephony settings newBoundsDB saves among them), so the guard plants an
	// instance trail with none, as a fresh instance has.
	"GET /api/v1/admin/audit": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		if _, err := e.conn.Exec(e.ctx, `DELETE FROM audit_logs WHERE org_id IS NULL`); err != nil {
			t.Fatal(err)
		}
		return []emptyCall{{"an instance with no instance-level row", e.admin, "/api/v1/admin/audit", nil}}
	},
	// A search nobody matches.
	"GET /api/v1/admin/users": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		return []emptyCall{{"a search nobody matches", e.admin, "/api/v1/admin/users?q=" + url.QueryEscape(e.uniq("nobody")), nil}}
	},
	// An incident whose timeline is empty. Every incident is written with its opening update and no
	// update is deleted, so the product does not make one today; the guard plants it, as a row of an
	// older version or of a manual repair would be.
	"GET /api/v1/incidents/{incidentID}/updates": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		inc := e.timelessIncident(false)
		return []emptyCall{{"an incident with no update", e.admin, "/api/v1/incidents/" + inc + "/updates", nil}}
	},
	// A page of the route's project showing an open and a resolved incident with no update: each
	// incident's `updates`.
	"GET /api/v1/status-pages/{pageID}/render": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		page, _ := e.timelessPage()
		return []emptyCall{{"incidents with no update", e.admin, "/api/v1/status-pages/" + page + "/render", nil}}
	},
	"GET /api/v1/status-pages/{pageID}/history": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		page, _ := e.timelessPage()
		return []emptyCall{{"incidents with no update", e.admin, "/api/v1/status-pages/" + page + "/history", nil}}
	},
	"GET /api/v1/public/status-pages/{slug}": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		_, slug := e.timelessPage()
		return []emptyCall{{"incidents with no update", e.admin, "/api/v1/public/status-pages/" + slug, nil}}
	},
	"GET /api/v1/public/status-pages/{slug}/history": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		_, slug := e.timelessPage()
		return []emptyCall{{"incidents with no update", e.admin, "/api/v1/public/status-pages/" + slug + "/history", nil}}
	},
	// An organization with no project.
	"GET /api/v1/organizations/{orgID}/projects": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		org, err := e.st.CreateOrganization(e.ctx, e.uniq("bare"), "Bare")
		if err != nil {
			t.Fatal(err)
		}
		return []emptyCall{{"an organization with no project", e.admin, "/api/v1/organizations/" + org.ID + "/projects", nil}}
	},
	// A token that may write the project holds no person's number: it may manage only channels with
	// a number of their own (phoneChannelAuthority), so no member is offered to it.
	"GET /api/v1/projects/{projectID}/phone-recipients": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		token := authz.Principal{ViaToken: true, Memberships: []domain.Membership{{OrgID: e.orgID, Role: domain.RoleEditor}}}
		return []emptyCall{{"a token of the project's editor role", token, "/api/v1/projects/" + e.projID + "/phone-recipients", nil}}
	},
	// A service that pages on nothing: `page_on: []` is a legal declaration.
	"GET /api/v1/projects/{projectID}/services/{serviceID}": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.pagingOnNothing(r)
		return []emptyCall{{"a service paging on nothing", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc, nil}}
	},
	"GET /api/v1/projects/{projectID}/services/{serviceID}/alerting": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.pagingOnNothing(r)
		return []emptyCall{{"a service paging on nothing", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc + "/alerting", nil}}
	},
	"PATCH /api/v1/projects/{projectID}/services/{serviceID}/alerting": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.pathValue(r, "serviceID")
		return []emptyCall{{"page on nothing", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc + "/alerting",
			map[string]any{"page_on": []any{}}}}
	},
	// A service that depends on nothing.
	"PUT /api/v1/projects/{projectID}/services/{serviceID}/dependencies": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.pathValue(r, "serviceID")
		path := "/api/v1/projects/" + e.projID + "/services/" + svc + "/dependencies"
		var deps struct {
			GraphGeneration int64 `json:"graph_generation"`
		}
		if err := json.Unmarshal(e.do(http.MethodGet, path, "").Body.Bytes(), &deps); err != nil {
			t.Fatal(err)
		}
		return []emptyCall{{"no dependency", e.admin, path,
			map[string]any{"depends_on": []any{}, "graph_generation": deps.GraphGeneration}}}
	},
	// A conversion that has nothing to say: a component rendering from one monitor moved to another
	// monitor that is up — the same source, so nothing to revert to, and a measured status.
	"POST /api/v1/components/{componentID}/conversion/preview": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		comp := e.pathValue(r, "componentID")
		e.convertToMonitor(comp, e.monitor())
		up := e.monitor()
		if _, err := e.conn.Exec(e.ctx, `UPDATE monitors SET status = 'up' WHERE id = $1`, up); err != nil {
			t.Fatal(err)
		}
		return []emptyCall{{"to another monitor, up", e.admin, "/api/v1/components/" + comp + "/conversion/preview",
			map[string]any{"source": "monitor", "monitor_id": up}}}
	},
}

// listFull are the routes whose first call, on a fresh organization and project, holds no element a
// required array or a oneOf branch of the answer lives in, each with the requests that do (iter-0232
// round 5 item 6). Each runs after the route's first request and its listEmpty calls.
var listFull = map[string]func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall{
	// A service incident opened by the evaluator's door, with the member snapshot of its declaration,
	// the service-mapping basis, and an impact link to the open incident of the service it depends on.
	"GET /api/v1/incidents/{incidentID}": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		upstream, downstream := e.service(), e.service()
		e.dependsOn(downstream, upstream)
		e.openServiceIncident(upstream, "")
		inc := e.openServiceIncident(downstream, e.declare(downstream, true))
		if links, _, err := e.st.CorrelateIncident(e.ctx, inc); err != nil || len(links) == 0 {
			t.Fatalf("correlate the service incident: %d links, %v", len(links), err)
		}
		bare := e.service()
		none := e.openServiceIncident(bare, e.declare(bare, false))
		return []emptyCall{
			{"a service incident with members and an impact link", e.admin, "/api/v1/incidents/" + inc, nil},
			{"a service incident of a declaration with no member", e.admin, "/api/v1/incidents/" + none, nil},
		}
	},
	// A phone delivery of the route's incident, and of the route's phone channel.
	"GET /api/v1/incidents/{incidentID}/phone-activity": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		inc := e.pathValue(r, "incidentID")
		e.phoneDelivery(e.newPhoneChannel(), inc)
		return []emptyCall{{"an incident with a phone delivery", e.admin, "/api/v1/incidents/" + inc + "/phone-activity", nil}}
	},
	"GET /api/v1/notification-channels/{channelID}/phone-deliveries": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		ch := e.pathValue(r, "channelID")
		e.phoneDelivery(ch, e.createdID("create incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents",
			`{"title":"t","body":"b"}`)))
		return []emptyCall{{"a channel with a delivery", e.admin, "/api/v1/notification-channels/" + ch + "/phone-deliveries", nil}}
	},
	// A token of the organization.
	"GET /api/v1/organizations/{orgID}/tokens": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		e.created("create api token", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/tokens",
			`{"name":`+js(e.uniq("ci"))+`,"role":"editor"}`))
		return []emptyCall{{"an organization with a token", e.admin, "/api/v1/organizations/" + e.orgID + "/tokens", nil}}
	},
	// A policy of the project.
	"GET /api/v1/projects/{projectID}/escalation-policies": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		e.policy()
		return []emptyCall{{"a project with a policy", e.admin, "/api/v1/projects/" + e.projID + "/escalation-policies", nil}}
	},
	// A decision of the project's service.
	"GET /api/v1/projects/{projectID}/gate/decisions": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		e.created("evaluate the gate", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services/"+e.service()+"/gate", `{}`))
		return []emptyCall{{"a project with a decision", e.admin, "/api/v1/projects/" + e.projID + "/gate/decisions?" + rangeUntilNow(), nil}}
	},
	// A decision of a service whose policy evaluates every window of its targets, and one of a service
	// with no target, whose evaluated_windows is [] (iter-0232 round 6).
	"GET /api/v1/projects/{projectID}/gate/decisions/{decisionID}": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		var calls []emptyCall
		for _, c := range []struct {
			name   string
			target bool
		}{{"a decision of every window", true}, {"a decision of every window of a service with no target", false}} {
			svc := e.gatingEveryWindow(c.target)
			id, _ := e.created("evaluate the gate", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services/"+svc+"/gate", `{}`))["decision_id"].(string)
			calls = append(calls, emptyCall{c.name, e.admin, "/api/v1/projects/" + e.projID + "/gate/decisions/" + id, nil})
		}
		return calls
	},
	"POST /api/v1/projects/{projectID}/services/{serviceID}/gate": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc, bare := e.gatingEveryWindow(true), e.gatingEveryWindow(false)
		return []emptyCall{
			{"a service gated on every window", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc + "/gate", map[string]any{}},
			{"a service with no target gated on every window", e.admin, "/api/v1/projects/" + e.projID + "/services/" + bare + "/gate", map[string]any{}},
		}
	},
	// A change linked to the service incident it preceded.
	"GET /api/v1/projects/{projectID}/incidents/{incidentID}/changes": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.service()
		e.recordChange(svc)
		inc := e.openServiceIncident(svc, "")
		if res, err := e.st.LinkPrecedingChanges(e.ctx, inc, time.Hour, 5); err != nil || len(res.Links) == 0 {
			t.Fatalf("link the preceding change: %+v, %v", res, err)
		}
		return []emptyCall{{"an incident with a preceding change", e.admin, "/api/v1/projects/" + e.projID + "/incidents/" + inc + "/changes", nil}}
	},
	// A change of the route's service.
	"GET /api/v1/projects/{projectID}/services/{serviceID}/changes": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc := e.pathValue(r, "serviceID")
		e.recordChange(svc)
		return []emptyCall{{"a service with a change", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc + "/changes?" + rangeUntilNow(), nil}}
	},
	// A service with a declaration.
	"GET /api/v1/projects/{projectID}/services/{serviceID}": func(t *testing.T, e *sweepEnv, r sweepRoute) []emptyCall {
		svc, bare := e.service(), e.service()
		e.declare(svc, true)
		e.declare(bare, false)
		return []emptyCall{
			{"a declared service", e.admin, "/api/v1/projects/" + e.projID + "/services/" + svc, nil},
			{"a service declared of no monitor", e.admin, "/api/v1/projects/" + e.projID + "/services/" + bare, nil},
		}
	},
}

// declare gives a service a declaration — of one monitor, its context and its SLI, or of none — and
// answers the revision's id.
func (e *sweepEnv) declare(svc string, member bool) string {
	members := ""
	if member {
		members = js(e.monitor())
	}
	e.created("declare", e.do(http.MethodPut, "/api/v1/projects/"+e.projID+"/services/"+svc+"/declaration",
		`{"expected_revision":0,"monitors":[`+members+`],"sli":[`+members+`]}`))
	var id string
	if err := e.conn.QueryRow(e.ctx, `SELECT id::text FROM service_definition_revisions WHERE service_id = $1
		ORDER BY revision DESC LIMIT 1`, svc).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// dependsOn makes downstream depend on upstream.
func (e *sweepEnv) dependsOn(downstream, upstream string) {
	path := "/api/v1/projects/" + e.projID + "/services/" + downstream + "/dependencies"
	var deps struct {
		GraphGeneration int64 `json:"graph_generation"`
	}
	if err := json.Unmarshal(e.do(http.MethodGet, path, "").Body.Bytes(), &deps); err != nil {
		e.t.Fatal(err)
	}
	e.created("depend", e.do(http.MethodPut, path, fmt.Sprintf(`{"depends_on":[%s],"graph_generation":%d}`, js(upstream), deps.GraphGeneration)))
}

// openServiceIncident opens a service's automatic incident through the evaluator's door, with the
// member snapshot of revision (none when empty), and answers its id.
func (e *sweepEnv) openServiceIncident(svc, revision string) string {
	tx, err := e.conn.Begin(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer tx.Rollback(e.ctx) //nolint:errcheck // no-op after commit
	var rev *string
	if revision != "" {
		rev = &revision
	}
	inc, created, err := e.st.OpenServiceIncidentTx(e.ctx, tx, svc, e.projID, "svc — service down",
		domain.ServiceAlertDown, domain.ImpactMapping{}, 1, rev)
	if err != nil || !created {
		e.t.Fatalf("open the service incident: created %v, %v", created, err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		e.t.Fatal(err)
	}
	return inc.ID
}

// recordChange records a succeeded deploy of a service, now.
func (e *sweepEnv) recordChange(svc string) {
	e.created("record a change", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services/"+svc+"/changes",
		`{"kind":"deploy","phase":"succeeded","source":"ci","external_id":`+js(e.uniq("run"))+`}`))
}

// gatingEveryWindow is a new service with a policy that evaluates every window — of its one target,
// or of none.
func (e *sweepEnv) gatingEveryWindow(target bool) string {
	svc := e.service()
	path := "/api/v1/projects/" + e.projID + "/services/" + svc
	if target {
		e.created("set the service's target", e.do(http.MethodPut, path+"/sla-target", `{"window":"30d","objective":99.9}`))
	}
	e.created("gate every window", e.do(http.MethodPut, path+"/gate/policy", `{"expected_revision":null,"schema_version":2,`+
		`"window_mode":"all","clauses":{"budget_exhausted":"block","budget_consumed":"warn","page_burn_firing":"block",`+
		`"ticket_burn_firing":"warn","service_incident_open":"warn"},"budget_consumed_percent":90,"max_seal_lag_seconds":900,`+
		`"unknown_behavior":"warn"}`))
	return svc
}

// phoneDelivery writes a delivery of a channel about an incident that was not sent: telephony is
// off.
func (e *sweepEnv) phoneDelivery(channel, incident string) {
	if _, _, err := e.st.RecordUnsentPhoneDelivery(e.ctx, domain.PhoneReserveInput{ProjectID: e.projID, ChannelID: channel,
		Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertEscalationStep, IncidentID: incident, EscalationStep: 1},
		domain.PhoneReasonTelephonyDisabled); err != nil {
		e.t.Fatal(err)
	}
}

// pagingOnNothing is the route's service, set to page on nothing.
func (e *sweepEnv) pagingOnNothing(r sweepRoute) string {
	svc := e.pathValue(r, "serviceID")
	e.created("page on nothing", e.do(http.MethodPatch, "/api/v1/projects/"+e.projID+"/services/"+svc+"/alerting", `{"page_on":[]}`))
	return svc
}

// convertToMonitor binds a component to a monitor: the preview, then its confirmation.
func (e *sweepEnv) convertToMonitor(component, monitor string) {
	target := `"source":"monitor","monitor_id":` + js(monitor)
	plan := e.created("preview a conversion", e.do(http.MethodPost, "/api/v1/components/"+component+"/conversion/preview", `{`+target+`}`))
	e.created("convert", e.do(http.MethodPost, "/api/v1/components/"+component+"/conversion",
		fmt.Sprintf(`{%s,"revision":%v,"page_generation":%v}`, target, plan["revision"], plan["page_generation"])))
}

// timelessIncident creates an incident of the route's project — resolved when asked — and deletes
// its timeline.
func (e *sweepEnv) timelessIncident(resolved bool) string {
	inc := e.createdID("create incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents",
		`{"title":"t","body":"b","impact":"minor"}`))
	if resolved {
		e.created("resolve incident", e.do(http.MethodPost, "/api/v1/incidents/"+inc+"/updates",
			`{"status":"resolved","body":"fixed"}`))
	}
	if _, err := e.conn.Exec(e.ctx, `DELETE FROM incident_updates WHERE incident_id = $1`, inc); err != nil {
		e.t.Fatal(err)
	}
	// A minute in the past: a page reads its past incidents up to the API's clock, and an incident
	// the database clock resolved a moment "after" it is on no list of the page — the guard is about
	// the arrays, not that race (iter-0232 round 5: it left $.recent_incidents empty once under load).
	if resolved {
		if _, err := e.conn.Exec(e.ctx, `UPDATE incidents SET started_at = started_at - interval '1 minute',
			resolved_at = resolved_at - interval '1 minute' WHERE id = $1`, inc); err != nil {
			e.t.Fatal(err)
		}
	}
	return inc
}

// timelessPage is a public page of the route's project with an open and a resolved incident whose
// timelines are empty, made once per route.
func (e *sweepEnv) timelessPage() (pageID, slug string) {
	if id, ok := e.cache["timelessPage"]; ok {
		return id, e.cache["timelessSlug"]
	}
	slug = e.uniq("timeless")
	pageID = e.createdID("create project page", e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/status-pages",
		`{"slug":`+js(slug)+`,"title":"T","visibility":"public","project_id":`+js(e.projID)+`}`))
	e.timelessIncident(false)
	e.timelessIncident(true)
	e.cache["timelessPage"], e.cache["timelessSlug"] = pageID, slug
	return pageID, slug
}

// listNeverEmpty are the arrays, by route and place, that no selection the guard can make leaves
// empty, each with the reason. An entry is checked to stay true: the array is still seen with
// elements only.
var listNeverEmpty = map[string]string{
	"POST /api/v1/projects/{projectID}/escalation-policies $.steps":           stepsNeverEmpty,
	"POST /api/v1/projects/{projectID}/escalation-policies $.steps[].targets": stepsNeverEmpty,
	"PUT /api/v1/escalation-policies/{policyID} $.steps":                      stepsNeverEmpty,
	"PUT /api/v1/escalation-policies/{policyID} $.steps[].targets":            stepsNeverEmpty,
	"POST /api/v1/projects/{projectID}/oncall-schedules $.participants":       participantsNeverEmpty,
	"PUT /api/v1/oncall-schedules/{scheduleID} $.participants":                participantsNeverEmpty,
	"POST /api/v1/me/totp/enable $.recovery_codes": "enabling two-factor authentication is what hands out the recovery codes; " +
		"there is no enabling without them",
	"GET /api/v1/monitors/{monitorID}/sla $.windows":                         windowsNeverEmpty,
	"GET /api/v1/projects/{projectID}/sla $.windows":                         windowsNeverEmpty,
	"GET /api/v1/regions $.regions":                                          "core is always a region (listRegions)",
	"GET /api/v1/status-pages/{pageID}/history $.months":                     monthsNeverEmpty,
	"GET /api/v1/public/status-pages/{slug}/history $.months":                monthsNeverEmpty,
	"GET /api/v1/projects/{projectID}/gate/decisions/{decisionID} $.reasons": gateReasonsNotEmptied,
	"POST /api/v1/projects/{projectID}/services/{serviceID}/gate $.reasons":  gateReasonsNotEmptied,
	// iter-0232 round 5 item 6: the places listFull reaches.
	"GET /api/v1/projects/{projectID}/escalation-policies $[].steps":                             stepsNeverEmpty,
	"GET /api/v1/projects/{projectID}/escalation-policies $[].steps[].targets":                   stepsNeverEmpty,
	"GET /api/v1/incidents/{incidentID} $.impacts[].path":                                        "an impact link's path names both services it joins, root first (minItems 2)",
	"GET /api/v1/incidents/{incidentID} $.members[].roles":                                       "a member of a declaration holds at least one role: a row per (monitor, role) is what makes it a member",
	"GET /api/v1/projects/{projectID}/incidents/{incidentID}/changes $.items[].phases":           "a link anchors one phase row of its change (LinkPrecedingChanges), which the change answers with",
	"GET /api/v1/projects/{projectID}/gate/decisions/{decisionID} $.evaluated_windows[].reasons": gateReasonsNotEmptied,
	"POST /api/v1/projects/{projectID}/services/{serviceID}/gate $.evaluated_windows[].reasons":  gateReasonsNotEmptied,
	"GET /api/v1/projects/{projectID}/gate/decisions $.items[].reasons":                          gateReasonsNotEmptied,
	"GET /api/v1/projects/{projectID}/services/{serviceID}/changes $.items[].phases":             "a change is the group of its phases: recording one records its first phase (POST …/changes)",
	"POST /api/v1/projects/{projectID}/monitor-sets $.members":                                   "a multi-region set has 2 to 32 members; one with fewer is refused (iter-0232 round 5)",
}

const (
	stepsNeverEmpty        = "a policy has at least one step, and a step at least one target (domain.EscalationPolicy.Validate)"
	participantsNeverEmpty = "a schedule has at least one participant (domain.OnCallSchedule.Validate)"
	windowsNeverEmpty      = "the windows asked for: all four standard ones, or those named; a name that is none is refused (requestedSLAWindows)"
	monthsNeverEmpty       = "the months the 90-day history intersects, at least three (historyMonthsOffered)"
	gateReasonsNotEmptied  = "no reason is a passing decision, which needs a service with a governing declaration and fresh " +
		"evaluated facts the guard does not build; both answers and the ledger read turn a nil list into [] " +
		"(handlers_gate.go, gateledger.go)"
)

// requiredArrayUnreachable are the required arrays of a walked answer, by route and place, that no
// answer of the walk can hold, each with the reason. Every other place is reached — listFull gives a
// route the data that holds it — and an entry is checked to stay true: the place is still declared
// and still not reached (iter-0232 round 5 item 6).
var requiredArrayUnreachable = map[string]string{}

// oneOfBranchUnreachable are the oneOf/anyOf branches of a walked answer that no answer of the walk can
// take, each with the reason, held exactly as requiredArrayUnreachable.
var oneOfBranchUnreachable = map[string]string{}

// pinnedFindings are the failures of a pinned list against what the walk declared and reached: every
// declared place neither reached nor pinned, every pinned place that is reached, and every pinned
// place no walked answer declares any more.
func pinnedFindings(what string, declared, reached map[string]bool, pinned map[string]string) []string {
	var out []string
	for key := range declared {
		why, isPinned := pinned[key]
		switch {
		case reached[key] && isPinned:
			out = append(out, fmt.Sprintf("the %s %s is reached now, yet pinned as unreachable (%s): remove the pin", what, key, why))
		case !reached[key] && !isPinned:
			out = append(out, fmt.Sprintf("the %s %s was not reached by any answer of the walk: give the route the data "+
				"that holds it (listFull), or pin it with the reason none can", what, key))
		}
	}
	for key, why := range pinned {
		if !declared[key] {
			out = append(out, fmt.Sprintf("the %s %s is pinned (%s), but no walked answer declares it: remove the pin", what, key, why))
		}
	}
	sort.Strings(out)
	return out
}

func checkPinned(t *testing.T, what string, declared, reached map[string]bool, pinned map[string]string) {
	t.Helper()
	for _, f := range pinnedFindings(what, declared, reached, pinned) {
		t.Error(f)
	}
}

// The pinned list is held exactly: a place neither reached nor pinned fails, and so does a pin on a
// place that is reached or no longer declared.
func TestThePinnedListOfUnreachedPlacesIsExact(t *testing.T) {
	declared := map[string]bool{"R $.a": true, "R $.b": true, "R $.c": true}
	reached := map[string]bool{"R $.a": true}
	pinned := map[string]string{"R $.a": "why a", "R $.b": "why b", "R $.d": "why d"}
	got := pinnedFindings("required array", declared, reached, pinned)
	want := []string{
		"the required array R $.a is reached now, yet pinned as unreachable (why a): remove the pin",
		"the required array R $.c was not reached by any answer of the walk: give the route the data that holds it " +
			"(listFull), or pin it with the reason none can",
		"the required array R $.d is pinned (why d), but no walked answer declares it: remove the pin",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The walk takes each oneOf branch a value matches, names it as a place of its own, checks the
// required arrays inside it, and reports a value no branch describes; the places it declares include
// every branch's (iter-0232 round 5 item 6).
func TestTheListWalkTakesEveryOneOfBranch(t *testing.T) {
	var doc oaDoc
	doc.Components.Schemas = map[string]map[string]any{
		"Left": {"type": "object", "required": []any{"kind", "items"}, "additionalProperties": false, "properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []any{"left"}}, "items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"Right": {"type": "object", "required": []any{"kind", "rows"}, "additionalProperties": false, "properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []any{"right"}}, "rows": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"Either": {"oneOf": []any{map[string]any{"$ref": "#/components/schemas/Left"}, map[string]any{"$ref": "#/components/schemas/Right"}}},
	}
	answer := map[string]any{"type": "object", "properties": map[string]any{
		"basis": map[string]any{"allOf": []any{map[string]any{"$ref": "#/components/schemas/Either"}}, "nullable": true}}}
	declared, branches := map[string]bool{}, map[string]bool{}
	doc.requiredArrayPlaces(answer, "$", 0, declared, branches)
	if got := strings.Join(sortedSet(declared), ","); got != "$.basis<Left>.items,$.basis<Right>.rows" {
		t.Errorf("required places = %s; want both branches' arrays", got)
	}
	if got := strings.Join(sortedSet(branches), ","); got != "$.basis<Left>,$.basis<Right>" {
		t.Errorf("branches = %s; want both", got)
	}
	// A value that leaves out a branch's required array, or names a kind no branch has, is described by
	// no branch: the walk says so rather than pass over it.
	var f arrayFinding
	doc.walkArrays(answer, map[string]any{"basis": map[string]any{"kind": "right"}}, "$", 0, &f)
	doc.walkArrays(answer, map[string]any{"basis": map[string]any{"kind": "up", "rows": []any{}}}, "$", 0, &f)
	if len(f.branchAt) != 0 || strings.Join(f.unmatched, ",") != "$.basis,$.basis" {
		t.Errorf("a right without rows and an unknown kind: branches %v, unmatched %v; want no branch and both unmatched",
			f.branchAt, f.unmatched)
	}
	f = arrayFinding{}
	doc.walkArrays(answer, map[string]any{"basis": map[string]any{"kind": "right", "rows": []any{}}}, "$", 0, &f)
	doc.walkArrays(answer, map[string]any{"basis": map[string]any{"kind": "left", "items": []any{"x"}}}, "$", 0, &f)
	doc.walkArrays(answer, map[string]any{"basis": nil}, "$", 0, &f)
	if strings.Join(sortedSet(f.branchAt), ",") != "$.basis<Left>,$.basis<Right>" ||
		strings.Join(sortedSet(f.requiredAt), ",") != "$.basis<Left>.items,$.basis<Right>.rows" || len(f.unmatched) != 0 {
		t.Errorf("a right, a left and a null: branches %v, required %v, unmatched %v; want both branches and their arrays",
			f.branchAt, f.requiredAt, f.unmatched)
	}
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Every oneOf and anyOf of openapi.yaml stands where the walk looks for one — a whole schema, or the
// one part of an allOf — and never beside other parts of an allOf, where resolve would merge only its
// first branch and the walk would never see the others.
func TestEveryOneOfStandsWhereTheListWalkSeesIt(t *testing.T) {
	doc := readSweepOpenAPI(t)
	var hidden []string
	var visit func(s map[string]any, at string, depth int)
	visit = func(s map[string]any, at string, depth int) {
		if s == nil || depth > 30 {
			return
		}
		if all, ok := s["allOf"].([]any); ok && len(all) > 1 {
			for i, part := range all {
				p := asMap(part)
				if ref, _ := p["$ref"].(string); ref != "" {
					p = doc.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
				}
				if names, _ := doc.oneOfBranches(p); names != nil {
					hidden = append(hidden, fmt.Sprintf("%s.allOf[%d]", at, i))
				}
			}
		}
		for k, v := range s {
			switch v := v.(type) {
			case map[string]any:
				visit(v, at+"."+k, depth+1)
			case []any:
				for i, x := range v {
					visit(asMap(x), fmt.Sprintf("%s.%s[%d]", at, k, i), depth+1)
				}
			}
		}
	}
	for name, s := range doc.Components.Schemas {
		visit(s, name, 0)
	}
	for path, item := range doc.Paths {
		visit(asMap(any(item)), path, 0)
	}
	sort.Strings(hidden)
	if len(hidden) > 0 {
		t.Fatalf("a oneOf/anyOf stands beside other parts of an allOf, where the list walk sees only its first branch: %v", hidden)
	}
}

// TestEveryListAnswersAnEmptyArrayNotNull walks every mounted route whose documented 2xx answer
// describes an array anywhere — the answer itself, an object's property, an array's items or a
// map's values — taken from the source and openapi.yaml as the request-value sweep takes them, so a
// route added later is walked too. Each route gets an organization and a project of its own, freshly
// made, so its lists start empty; its path ids name entities made for it, and a body is the sweep's
// valid baseline. Called as a global admin, no answer may carry a JSON null where openapi.yaml
// describes an array that is not nullable, nor leave out an array openapi.yaml marks required.
//
// Every array seen with elements is also seen empty (iter-0232 round 4 item 16): a route whose
// first request cannot select nothing — a global admin's organizations, an incident's timeline —
// is asked again on an empty selection (listEmpty), and an array no selection leaves empty is named
// with its reason (listNeverEmpty).
//
// Every required array of a walked answer, and every branch of its oneOfs, is reached by some answer
// (iter-0232 round 5 item 6): a route whose fresh project holds nothing they live in is asked again
// on data that does (listFull), and a place no answer can hold is pinned with its reason
// (requiredArrayUnreachable, oneOfBranchUnreachable); a place neither reached nor pinned, and a pin on
// a place that is reached, fail.
func TestEveryListAnswersAnEmptyArrayNotNull(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	shared := sharedResponses(t)
	type walkedRoute struct {
		route           string
		code            int
		empty, nonEmpty int
		calls           int
	}
	var walked []walkedRoute
	var unreached, reachedEmpty, neverEmpty []string
	usedNeverEmpty := map[string]bool{}
	nulls, missing, required := 0, 0, 0
	var requiredUnreached []string
	requiredPlaces, requiredReached := 0, 0
	// Every required array and every oneOf branch of a walked answer is reached, or pinned with its
	// reason (iter-0232 round 5 item 6): the sets are compared whole after the walk.
	declaredRequired, reachedRequired := map[string]bool{}, map[string]bool{}
	declaredBranches, reachedBranches := map[string]bool{}, map[string]bool{}
	for _, r := range mountedRoutes(t) {
		schema := doc.successSchema(r, shared)
		if schema == nil || !doc.describesArray(schema, 0) {
			continue
		}
		// An organization and a project of the route's own: every list under them starts empty.
		org, err := e.st.CreateOrganization(e.ctx, e.uniq("org"), "O")
		if err != nil {
			t.Fatal(err)
		}
		e.orgID = org.ID
		e.startRoute()
		if prepare := listPrepare[r.String()]; prepare != nil {
			prepare(t, e, r)
		}
		body, _ := e.sweepBaseline(doc, r)
		if b := listBody[r.String()]; b != nil {
			body = b(t, e)
		}
		target := e.fill(r, "", "")
		if q := listQuery(r); q != "" {
			target += "?" + q
		}
		res := e.send(r, "global admin", e.admin, target, body)
		if why, ok := listUnreachable[r.String()]; ok {
			if res.code >= 200 && res.code < 300 {
				t.Errorf("%s answered %d: it is no longer unreachable (%s); walk it", r, res.code, why)
			}
			unreached = append(unreached, fmt.Sprintf("%s (%d: %s)", r, res.code, why))
			continue
		}
		var f arrayFinding
		judge := func(label string, res sweepResult) bool {
			if res.code < 200 || res.code > 299 {
				t.Errorf("%s (%s) = %d %s: the guard could not bring it to a 2xx; give it a baseline or list it in listUnreachable",
					r, label, res.code, truncate(strings.TrimSpace(res.body)))
				return false
			}
			var v any
			if err := json.Unmarshal([]byte(res.body), &v); err != nil {
				t.Errorf("%s (%s): decode %s: %v", r, label, truncate(res.body), err)
				return false
			}
			before := len(f.nulls)
			beforeMissing := len(f.missing)
			beforeUnmatched := len(f.unmatched)
			doc.walkArrays(schema, v, "$", 0, &f)
			for _, p := range f.unmatched[beforeUnmatched:] {
				t.Errorf("%s (%s) answered at %s a value no branch of its oneOf describes: %s", r, label, p, truncate(strings.TrimSpace(res.body)))
			}
			for _, p := range f.nulls[before:] {
				nulls++
				t.Errorf("%s (%s) answered null at %s, where openapi.yaml describes an array: %s", r, label, p, truncate(strings.TrimSpace(res.body)))
			}
			for _, p := range f.missing[beforeMissing:] {
				missing++
				t.Errorf("%s (%s) left out %s, an array openapi.yaml marks required: %s", r, label, p, truncate(strings.TrimSpace(res.body)))
			}
			return true
		}
		if !judge("global admin", res) {
			continue
		}
		calls := 1
		var more []emptyCall
		if empty := listEmpty[r.String()]; empty != nil {
			more = append(more, empty(t, e, r)...)
		}
		if full := listFull[r.String()]; full != nil {
			more = append(more, full(t, e, r)...)
		}
		if len(more) > 0 {
			for _, c := range more {
				calls++
				b := body
				if c.body != nil {
					b = c.body
				}
				judge(c.label, e.send(r, c.label, c.who, c.target, b))
			}
		}
		required += f.required
		declared, branches := map[string]bool{}, map[string]bool{}
		doc.requiredArrayPlaces(schema, "$", 0, declared, branches)
		for place := range declared {
			requiredPlaces++
			declaredRequired[r.String()+" "+place] = true
			if f.requiredAt[place] {
				requiredReached++
				reachedRequired[r.String()+" "+place] = true
			} else {
				requiredUnreached = append(requiredUnreached, r.String()+" "+place)
			}
		}
		for place := range branches {
			declaredBranches[r.String()+" "+place] = true
			if f.branchAt[place] {
				reachedBranches[r.String()+" "+place] = true
			}
		}
		var fullOnly []string
		for place, a := range f.seen {
			if a.full && !a.empty {
				fullOnly = append(fullOnly, place)
			}
		}
		sort.Strings(fullOnly)
		for _, place := range fullOnly {
			key := r.String() + " " + place
			if why, ok := listNeverEmpty[key]; ok {
				usedNeverEmpty[key] = true
				neverEmpty = append(neverEmpty, key+": "+why)
				continue
			}
			t.Errorf("%s: the array at %s was seen only with elements; ask the route on an empty selection (listEmpty) "+
				"or name why none exists (listNeverEmpty)", r, place)
		}
		if len(fullOnly) == 0 {
			reachedEmpty = append(reachedEmpty, fmt.Sprintf("%s (%d calls, %d arrays seen empty)", r, calls, len(f.seen)))
		}
		walked = append(walked, walkedRoute{r.String(), res.code, f.empty, f.nonEmpty, calls})
	}
	checkPinned(t, "required array", declaredRequired, reachedRequired, requiredArrayUnreachable)
	checkPinned(t, "oneOf branch", declaredBranches, reachedBranches, oneOfBranchUnreachable)
	var branchLines []string
	for key := range declaredBranches {
		state := "reached"
		if why, ok := oneOfBranchUnreachable[key]; ok {
			state = "pinned: " + why
		} else if !reachedBranches[key] {
			state = "NOT REACHED"
		}
		branchLines = append(branchLines, key+" — "+state)
	}
	sort.Strings(branchLines)
	t.Logf("oneOf branches: %d in the answers, %d reached:\n%s", len(declaredBranches), len(reachedBranches),
		strings.Join(branchLines, "\n"))
	for key, why := range listNeverEmpty {
		if !usedNeverEmpty[key] {
			t.Errorf("listNeverEmpty names %s (%s), which is now seen empty or not at all; remove it", key, why)
		}
	}
	lines := make([]string, 0, len(walked))
	for _, w := range walked {
		lines = append(lines, fmt.Sprintf("%s → %d (%d calls; arrays empty %d, with elements %d)", w.route, w.code, w.calls, w.empty, w.nonEmpty))
	}
	t.Logf("walked %d routes describing an array; %d nulls, %d required arrays missing of %d checked:\n%s",
		len(walked), nulls, missing, required, strings.Join(lines, "\n"))
	sort.Strings(requiredUnreached)
	t.Logf("required arrays: %d places in the answers, %d reached and checked; not reached (each pinned in "+
		"requiredArrayUnreachable with its reason):\n%s", requiredPlaces, requiredReached, strings.Join(requiredUnreached, "\n"))
	t.Logf("every array seen, seen empty too (%d routes):\n%s", len(reachedEmpty), strings.Join(reachedEmpty, "\n"))
	if len(neverEmpty) > 0 {
		t.Logf("arrays no selection leaves empty (%d):\n%s", len(neverEmpty), strings.Join(neverEmpty, "\n"))
	}
	if len(unreached) > 0 {
		t.Logf("not walked (%d):\n%s", len(unreached), strings.Join(unreached, "\n"))
	}
	if len(walked) < 60 {
		t.Errorf("walked %d routes, want every route describing an array (60 or more)", len(walked))
	}
	if required < 40 {
		t.Errorf("checked %d required arrays, want the answers' required arrays (40 or more): the check went blind", required)
	}
}
