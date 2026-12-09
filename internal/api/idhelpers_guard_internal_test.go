package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// iter-0232 round 4: an id reaches a handler only through the helpers of requestvalues.go, each of
// which holds it to the rule for ids and spells it in lower case — idCheckedMux and
// pathIDsWellFormed for the path, queryID for the query, optionalIDs / requiredIDs / idList for the
// body. A route added later cannot check an id another way and keep the spelling it was sent in:
//
//   - idValueRefused, which judges an id by value and leaves its spelling as sent, is requestvalues.go's
//     own: every other helper takes the id by pointer and rewrites it (idRefusal answers a route
//     whose refusal has a body of its own, a change record's);
//   - a query parameter named as an id is read by queryID, or its value wrapped in canonicalID where
//     the route answers in a provider's terms; agentIDQueryNotUUID lists the ones that are no id of
//     this server.
func TestIDsReachAHandlerOnlyThroughTheHelpers(t *testing.T) {
	primitives := map[string]bool{"idValueRefused": true}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	queries := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		// The arguments of canonicalID calls: a query value read there is spelled canonically.
		wrapped := map[ast.Node]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "canonicalID" && len(c.Args) == 1 {
					wrapped[c.Args[0]] = true
				}
			}
			return true
		})
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if primitives[n.Sel.Name] && f != "requestvalues.go" {
					t.Errorf("%s: %s is requestvalues.go's own; take an id through optionalIDs, requiredIDs, idList, queryID "+
						"or idRefusal, which spell it canonically", fset.Position(n.Pos()), n.Sel.Name)
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Get" && sel.Sel.Name != "Has") || len(n.Args) != 1 || !isQueryValues(sel.X) {
					return true
				}
				lit, ok := n.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				name, _ := strconv.Unquote(lit.Value)
				if !queryNamesAnID(name) {
					return true
				}
				queries++
				if _, ok := agentIDQueryNotUUID[name]; ok || wrapped[n] || f == "requestvalues.go" {
					return true
				}
				t.Errorf("%s: the query's %q is read past queryID: an id is held to the rule and spelled in lower case "+
					"where it enters (or name in agentIDQueryNotUUID what it is)", fset.Position(n.Pos()), name)
			}
			return true
		})
	}
	if queries < 3 {
		t.Errorf("found %d reads of a query parameter named as an id, want the API's (3 or more): the walk went blind", queries)
	}
}

// agentIDQueryNotUUID are the query parameters named as ids that are no id of this server.
var agentIDQueryNotUUID = map[string]string{
	"agent_id":    "the name an agent gives itself (`<host name>/<region>` by default), bounded as text",
	"external_id": "a change's id in the system that reported it, normalized as text (FR-047)",
}

// queryNamesAnID reports a query parameter named as an id: `d` (a telephony callback's delivery),
// `id`, or a name ending in `_id`.
func queryNamesAnID(name string) bool {
	return name == "d" || name == "id" || strings.HasSuffix(name, "_id")
}

// isQueryValues reports an expression that reads the request's query: `r.URL.Query()`, or a variable
// named q or query holding it.
func isQueryValues(x ast.Expr) bool {
	switch x := x.(type) {
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "Query"
	case *ast.Ident:
		return x.Name == "q" || x.Name == "query"
	}
	return false
}

// The helpers spell an accepted id in lower case where it is: a path value (the handler's
// r.PathValue), a body's field, a list's element, a query's value.
func TestTheIDHelpersSpellAnIDInLowerCase(t *testing.T) {
	h := &Handler{wellFormedID: uuidIDText}
	const upper = "0F1E2D3C-4B5A-4978-8695-A4B3C2D1E0F9"
	const lower = "0f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9"

	var seen string
	mux := http.NewServeMux()
	idCheckedMux{mux, h}.HandleFunc("GET /x/{thingID}", func(_ http.ResponseWriter, r *http.Request) { seen = r.PathValue("thingID") })
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x/"+upper, nil))
	if seen != lower {
		t.Errorf("path value = %q, want %q", seen, lower)
	}

	opt, req := upper, upper
	var none string
	list := []string{upper, upper}
	if !h.optionalIDs(httptest.NewRecorder(), &opt, &none, nil) || !h.requiredIDs(httptest.NewRecorder(), &req) ||
		!h.idList(httptest.NewRecorder(), list) {
		t.Fatal("a well-formed id was refused")
	}
	if opt != lower || req != lower || list[0] != lower || list[1] != lower || none != "" {
		t.Errorf("body ids = %q %q %v %q, want each in lower case and the absent one empty", opt, req, list, none)
	}
	q, present, ok := h.queryID(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x?service_id="+upper, nil), "service_id")
	if !ok || !present || q != lower {
		t.Errorf("query id = %q %t %t, want %q", q, present, ok, lower)
	}

	// An empty required id and an empty list element are malformed; an empty optional one is left out.
	for name, refused := range map[string]bool{
		"required": !h.requiredIDs(httptest.NewRecorder(), new(string)),
		"element":  !h.idList(httptest.NewRecorder(), []string{lower, ""}),
		"optional": !h.optionalIDs(httptest.NewRecorder(), new(string)),
	} {
		if want := name != "optional"; refused != want {
			t.Errorf("an empty %s id refused = %t, want %t", name, refused, want)
		}
	}
}
