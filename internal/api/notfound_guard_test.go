package api_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// iter-0232 round 7 (step 14): a store's ErrNotFound for the row a door acts on — deleted after the
// handler's access check, before or during the store call — is answered as that check answers a row
// it does not find (404; 401 for the person acting), never 500. The walk
// below finds every h.serverError(w, op, err) of the package, the call that produced err, and whether
// ErrNotFound was answered on the way (an errors.Is(err, store.ErrNotFound) or a writer of the package
// that answers it). A call that may return ErrNotFound — read from internal/store: the method, or a
// function it reaches, names ErrNotFound — and reaches serverError unanswered must be named in
// serverErrorNotFoundExempt with the reason it is not the door's own target. A door added later cannot
// pass a store's ErrNotFound to a 500 without saying why.

// nfSite is one h.serverError call, or one call of a writer that hands its error on to serverError.
type nfSite struct {
	pos    string // file:line
	fn     string // the enclosing function
	origin string // "store.M", "h.m" (a helper of the package), "param" (an error writer's argument), or the call's text
	via    string // serverError, or the writer that hands the error on to it
	kind   string // nfStore, nfHelper, nfParam, nfOther
	mapped bool   // ErrNotFound answered between the origin and the call
	// paramIndex is the position of a writer's error argument (kind nfParam).
	paramIndex int
	// reaches are the store methods the origin may reach (a helper's, transitively); notFound says
	// whether any of them may return ErrNotFound.
	reaches  []string
	notFound bool
}

func (s nfSite) key() string { return s.fn + "|" + s.origin }

// storeNotFoundFuncs reads internal/store and answers, for every function and method name of it,
// whether its body — or a function of the package it calls, transitively — names ErrNotFound. A
// callee is matched by name, whatever its receiver, so the answer errs towards "may": a call the walk
// cannot see by name (an interface method of another package, a function value held in a variable)
// is not followed.
func storeNotFoundFuncs(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "store", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var decls []*ast.FuncDecl
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, d := range file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				decls = append(decls, fd)
			}
		}
	}
	funcs := map[string]bool{} // the package's functions (no receiver): a value of one may be passed along
	for _, fd := range decls {
		if fd.Recv == nil {
			funcs[fd.Name.Name] = true
		}
	}
	refs := map[string]bool{}
	calls := map[string]map[string]bool{}
	for _, fd := range decls {
		name := fd.Name.Name
		recv := ""
		if fd.Recv != nil && len(fd.Recv.List) == 1 && len(fd.Recv.List[0].Names) == 1 {
			recv = fd.Recv.List[0].Names[0].Name
		}
		if calls[name] == nil {
			calls[name] = map[string]bool{}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				if n.Name == "ErrNotFound" {
					refs[name] = true
				}
				if funcs[n.Name] {
					calls[name][n.Name] = true
				}
			case *ast.CallExpr:
				if fun, ok := n.Fun.(*ast.SelectorExpr); ok {
					calls[name][fun.Sel.Name] = true
				}
			case *ast.SelectorExpr:
				// A method value of the receiver passed along (s.fooOnce as a func argument) is
				// reached too. A field (v.IncidentRef) is not a call.
				if x, ok := n.X.(*ast.Ident); ok && recv != "" && x.Name == recv {
					calls[name][n.Sel.Name] = true
				}
			}
			return true
		})
	}
	for changed := true; changed; {
		changed = false
		for name, cs := range calls {
			if refs[name] {
				continue
			}
			for c := range cs {
				if refs[c] {
					refs[name] = true
					changed = true
					break
				}
			}
		}
	}
	if len(decls) < 500 || !refs["GetMonitor"] {
		t.Fatalf("the walk of internal/store went blind: %d functions, GetMonitor may return ErrNotFound = %t", len(decls), refs["GetMonitor"])
	}
	return refs
}

// isHStore reports the expression h.store.
func isHStore(x ast.Expr) bool {
	sel, ok := x.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "store" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "h"
}

// isErrorsIsNotFound reports errors.Is(<ident>, store.ErrNotFound) and returns the ident's name.
func isErrorsIsNotFound(n ast.Node) (string, bool) {
	c, ok := n.(*ast.CallExpr)
	if !ok || len(c.Args) != 2 {
		return "", false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Is" {
		return "", false
	}
	if p, ok := sel.X.(*ast.Ident); !ok || p.Name != "errors" {
		return "", false
	}
	target, ok := c.Args[1].(*ast.SelectorExpr)
	if !ok || target.Sel.Name != "ErrNotFound" {
		return "", false
	}
	if p, ok := target.X.(*ast.Ident); !ok || p.Name != "store" {
		return "", false
	}
	id, ok := c.Args[0].(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

// calleeName is the name a call of the package is known by: a function's, or a method's on any
// receiver of the package (h.audit, s.write, …); "" for a call of another package or of h.store.
func calleeName(c *ast.CallExpr, apiFuncs map[string]bool) string {
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		if apiFuncs[fun.Name] {
			return fun.Name
		}
	case *ast.SelectorExpr:
		if isHStore(fun.X) {
			return ""
		}
		if id, ok := fun.X.(*ast.Ident); ok && apiFuncs[fun.Sel.Name] && id.Name != "store" && id.Name != "errors" {
			return fun.Sel.Name
		}
	}
	return ""
}

// nfDecls parses the package's own files.
func nfDecls(t *testing.T) (*token.FileSet, []*ast.FuncDecl) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	fset := token.NewFileSet()
	var decls []*ast.FuncDecl
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, d := range file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				decls = append(decls, fd)
			}
		}
	}
	return fset, decls
}

// serverErrorSites walks the package: every call of serverError, and of every writer that hands its
// error argument on to serverError unanswered (routingReferenceError, writeMonitorCreateError, …) —
// a writer's call is a site of its own, its origin the caller's.
func serverErrorSites(t *testing.T, storeNotFound map[string]bool) []nfSite {
	t.Helper()
	fset, decls := nfDecls(t)
	apiFuncs := map[string]bool{}
	for _, fd := range decls {
		apiFuncs[fd.Name.Name] = true
	}
	// The functions that answer ErrNotFound somewhere, and the store methods each function reaches.
	answers := map[string]bool{}
	direct := map[string]map[string]bool{}
	helpers := map[string]map[string]bool{}
	for _, fd := range decls {
		name := fd.Name.Name
		if direct[name] == nil {
			direct[name], helpers[name] = map[string]bool{}, map[string]bool{}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if _, ok := isErrorsIsNotFound(n); ok {
				answers[name] = true
			}
			switch n := n.(type) {
			case *ast.SelectorExpr:
				// h.store.M, called or taken as a method value.
				if isHStore(n.X) {
					direct[name][n.Sel.Name] = true
				}
			case *ast.CallExpr:
				if callee := calleeName(n, apiFuncs); callee != "" {
					helpers[name][callee] = true
				}
			}
			return true
		})
	}
	var reach func(name string, seen map[string]bool, out map[string]bool)
	reach = func(name string, seen map[string]bool, out map[string]bool) {
		if seen[name] {
			return
		}
		seen[name] = true
		for m := range direct[name] {
			out[m] = true
		}
		for h := range helpers[name] {
			reach(h, seen, out)
		}
	}

	targets := map[string]int{"serverError": 2}
	for {
		sites := nfWalk(t, fset, decls, targets, apiFuncs, answers, reach, storeNotFound)
		added := false
		for _, s := range sites {
			if s.kind == nfParam && !s.mapped {
				if _, ok := targets[s.fn]; !ok {
					targets[s.fn] = s.paramIndex
					added = true
				}
			}
		}
		if !added {
			return sites
		}
	}
}

const (
	nfStore  = "store"  // a method of h.store, called or through a local method value
	nfHelper = "helper" // a function or method of the package
	nfParam  = "param"  // a writer's error argument
	nfOther  = "other"  // a call of another package (settings, telephony, encoding/json, …)
)

func nfWalk(t *testing.T, fset *token.FileSet, decls []*ast.FuncDecl, targets map[string]int, apiFuncs, answers map[string]bool,
	reach func(string, map[string]bool, map[string]bool), storeNotFound map[string]bool) []nfSite {
	t.Helper()
	var sites []nfSite
	for _, fd := range decls {
		params := map[string]int{}
		i := 0
		for _, fl := range fd.Type.Params.List {
			for _, n := range fl.Names {
				params[n.Name] = i
				i++
			}
			if len(fl.Names) == 0 {
				i++
			}
		}
		type assign struct {
			pos  token.Pos
			call *ast.CallExpr
		}
		assigns := map[string][]assign{}
		methodValues := map[string][]string{} // claim := h.store.ClaimPullJobs
		type answer struct {
			pos token.Pos
			v   string
		}
		var answered []answer
		unwrapped := map[string]string{} // errors.As(err, &refused): refused.Err is err's
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if len(n.Rhs) != 1 {
					return true
				}
				switch rhs := n.Rhs[0].(type) {
				case *ast.CallExpr:
					for _, l := range n.Lhs {
						if id, ok := l.(*ast.Ident); ok {
							assigns[id.Name] = append(assigns[id.Name], assign{n.Pos(), rhs})
						}
					}
				case *ast.SelectorExpr:
					if id, ok := n.Lhs[0].(*ast.Ident); ok && len(n.Lhs) == 1 && isHStore(rhs.X) {
						methodValues[id.Name] = append(methodValues[id.Name], rhs.Sel.Name)
					}
				}
			case *ast.CallExpr:
				if v, ok := isErrorsIsNotFound(n); ok {
					answered = append(answered, answer{n.Pos(), v})
					return true
				}
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "As" && len(n.Args) == 2 {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "errors" {
						src, ok1 := n.Args[0].(*ast.Ident)
						ref, ok2 := n.Args[1].(*ast.UnaryExpr)
						if ok1 && ok2 {
							if dst, ok := ref.X.(*ast.Ident); ok {
								unwrapped[dst.Name] = src.Name
							}
						}
					}
				}
				// A function of the package that answers ErrNotFound, handed the error.
				if callee := calleeName(n, apiFuncs); callee != "" && answers[callee] {
					for _, a := range n.Args {
						if id, ok := a.(*ast.Ident); ok {
							answered = append(answered, answer{n.Pos(), id.Name})
						}
					}
				}
			}
			return true
		})
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var name string
			switch fun := c.Fun.(type) {
			case *ast.SelectorExpr:
				name = fun.Sel.Name
			case *ast.Ident:
				name = fun.Name
			}
			idx, ok := targets[name]
			if !ok || len(c.Args) <= idx {
				return true
			}
			if name != "serverError" && calleeName(c, apiFuncs) != name {
				return true
			}
			p := fset.Position(c.Pos())
			site := nfSite{pos: fmt.Sprintf("%s:%d", p.Filename, p.Line), fn: fd.Name.Name, via: name}
			errID, ok := c.Args[idx].(*ast.Ident)
			if sel, isSel := c.Args[idx].(*ast.SelectorExpr); isSel {
				// refused.Err, where errors.As(err, &refused) filled refused: err's origin.
				if x, isID := sel.X.(*ast.Ident); isID && unwrapped[x.Name] != "" {
					errID, ok = &ast.Ident{Name: unwrapped[x.Name]}, true
				}
			}
			if !ok {
				t.Errorf("%s: %s is handed %T, not a variable: the walk cannot follow it", site.pos, name, c.Args[idx])
				return true
			}
			var from assign
			for _, a := range assigns[errID.Name] {
				if a.pos < c.Pos() && a.pos > from.pos {
					from = a
				}
			}
			reached := map[string]bool{}
			if from.call == nil {
				pi, isParam := params[errID.Name]
				if !isParam {
					t.Errorf("%s: the error handed to %s has no origin the walk can see", site.pos, name)
					return true
				}
				site.kind, site.origin, site.paramIndex = nfParam, "param", pi
			} else {
				switch fun := from.call.Fun.(type) {
				case *ast.SelectorExpr:
					if isHStore(fun.X) {
						site.kind, site.origin = nfStore, "store."+fun.Sel.Name
						reached[fun.Sel.Name] = true
					} else if callee := calleeName(from.call, apiFuncs); callee != "" {
						site.kind, site.origin = nfHelper, "h."+callee
						reach(callee, map[string]bool{}, reached)
					} else {
						site.kind, site.origin = nfOther, nfSpell(fun)
					}
				case *ast.Ident:
					switch {
					case len(methodValues[fun.Name]) > 0:
						site.kind, site.origin = nfStore, "store.("+fun.Name+")"
						for _, m := range methodValues[fun.Name] {
							reached[m] = true
						}
					case apiFuncs[fun.Name]:
						site.kind, site.origin = nfHelper, fun.Name
						reach(fun.Name, map[string]bool{}, reached)
					default:
						site.kind, site.origin = nfOther, fun.Name
					}
				default:
					site.kind, site.origin = nfOther, fmt.Sprintf("%T", fun)
				}
			}
			for _, a := range answered {
				if a.v == errID.Name && a.pos > from.pos && a.pos < c.Pos() {
					site.mapped = true
				}
			}
			for m := range reached {
				site.reaches = append(site.reaches, m)
				if storeNotFound[m] {
					site.notFound = true
				}
			}
			sort.Strings(site.reaches)
			sites = append(sites, site)
			return true
		})
	}
	return sites
}

// nfSpell spells a call's selector: h.settings.SaveBranding, json.Marshal.
func nfSpell(x ast.Expr) string {
	switch x := x.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return nfSpell(x.X) + "." + x.Sel.Name
	case *ast.CallExpr:
		return nfSpell(x.Fun) + "()"
	}
	return fmt.Sprintf("%T", x)
}

// needsReason reports a site that reaches serverError (or a writer that does) with an error that may
// be ErrNotFound and is not answered on the way: a store method or a helper of the package that may
// return it, or a call of another package the walk does not read.
func (s nfSite) needsReason() bool {
	if s.mapped {
		return false
	}
	switch s.kind {
	case nfStore, nfHelper:
		return s.notFound
	case nfOther:
		return true
	}
	return false // a writer's argument: its callers are sites of their own
}

func TestAStoreNotFoundOnADoorsOwnTargetIsNever500(t *testing.T) {
	storeNotFound := storeNotFoundFuncs(t)
	sites := serverErrorSites(t, storeNotFound)
	serverErrors := 0
	for _, s := range sites {
		if s.via == "serverError" {
			serverErrors++
		}
	}
	if serverErrors < 200 {
		t.Fatalf("found %d serverError calls, want the package's (200 or more): the walk went blind", serverErrors)
	}
	dump := os.Getenv("CERBIX_NOTFOUND_INVENTORY") != ""
	used := map[string]bool{}
	for _, s := range sites {
		if dump {
			t.Logf("%s\t%s\t%s\t%s\tkind=%s\tmapped=%t\tnotFound=%t\t%v", s.pos, s.via, s.fn, s.origin, s.kind, s.mapped, s.notFound, s.reaches)
		}
		if !s.needsReason() {
			continue
		}
		reason, listed := serverErrorNotFoundExempt[s.key()]
		if !listed {
			t.Errorf("%s: %s hands the error of %s to %s without answering store.ErrNotFound (%v may return it): "+
				"answer the door's own target 404, or name %q in serverErrorNotFoundExempt with the reason it is not",
				s.pos, s.fn, s.origin, s.via, s.reaches, s.key())
			continue
		}
		used[s.key()] = true
		if reason == "" {
			t.Errorf("%s: serverErrorNotFoundExempt[%q] gives no reason", s.pos, s.key())
		}
	}
	for k := range serverErrorNotFoundExempt {
		if !used[k] {
			t.Errorf("serverErrorNotFoundExempt[%q] names no unanswered serverError of the package: remove it", k)
		}
	}
}

// serverErrorNotFoundExempt are the calls that reach serverError without answering ErrNotFound, each
// with the reason the ErrNotFound it may return is not the door's own target deleted meanwhile.
// The calls of another package are named here because the walk reads internal/store only.
var serverErrorNotFoundExempt = map[string]string{
	"changePassword|auth.HashPassword":     "hashing a password reads no row",
	"agentResults|h.results.PublishResult": "the result sink is the dispatcher (a queue, or an in-process channel); it reads no row",
	"writeFeed|f.RSS":                      "encodes the feed already read; reads no row",
	"testMonitor|h.tester.RunTest": "the tester materializes the job (MaterializeTestExecutionConfig names no ErrNotFound) " +
		"and runs it on a prober; writeTestConnectionError answers its refusals",
	"phoneProvider|h.phones.CurrentProvider": "the instance's telephony settings, a singleton row; internal/telephony and " +
		"internal/settings name no ErrNotFound",
	"putBranding|h.settings.SaveBranding": "internal/settings upserts the instance_settings singleton (UpsertBranding names no " +
		"ErrNotFound)",
	"putAuthPolicy|h.settings.SaveAuthPolicy":           "internal/settings upserts the singleton (UpsertAuthPolicy names no ErrNotFound)",
	"putAlerting|h.settings.SaveAlerting":               "internal/settings upserts the singleton (UpsertAlerting names no ErrNotFound)",
	"putMonitorDefaults|h.settings.SaveMonitorDefaults": "internal/settings upserts the singleton (UpsertMonitorDefaults names no ErrNotFound)",
	"putMail|h.settings.SaveMail":                       "internal/settings upserts the singleton (UpsertMail names no ErrNotFound)",
	"putTelephonySettings|h.settings.SaveTelephony":     "internal/settings writes the singleton (SaveTelephonySettings names no ErrNotFound)",
	"settingsBounded|h.settings.InForce":                "internal/settings reads the singleton (GetInstanceSettings names no ErrNotFound)",
	"incidentHistoryPublic|h.renderCache.do": "the render answers its own errors inside writeIncidentHistory; the cache returns " +
		"only errHistoryBusy, answered 429 before this call",
	"renderStatusPagePublic|h.renderCache.do":               "the render answers its own errors inside writeStatusPageRender and returns no error",
	"subscribe|json.Marshal":                                "encodes the confirmation mail; reads no row",
	"putProjectTelephony|telephony.ValidateProjectSettings": "validates the request's block; reads no row",
	"projectPhoneProvider|h.phones.CurrentProjectProvider": "GetProjectTelephony answers a project that is gone as one without " +
		"a block (false, nil): no ErrNotFound reaches here",
	"totpEnroll|totp.GenerateSecret": "generates a random secret; reads no row",
}
