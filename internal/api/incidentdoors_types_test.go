package api_test

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// iter-0232 round 5 item 11 (review P2-3): guard 2 reads internal/store by its TYPES.
//
// Round 4's guard 2 found a door by a literal `nil` handed to an incident writer that takes a
// *AuditActor, and matched calls by name. It was blind to every other way an exported entry of the
// store writes an incident with nobody to audit: a method that runs the statement itself and takes no
// actor at all (AppendSuppressionNote), one that runs it on the caller's transaction
// (OpenServiceIncidentTx, ResolveServiceIncidentTx), one whose statement is a named constant, and one
// that hands the writer a nil actor held in a variable. Here a door is defined by what it does and what
// it demands, both read with go/types:
//
//   - it WRITES an incident: some statement in its body, or in a function of the store it reaches
//     (call or method value, any depth), is a constant string — a literal, a named constant, a constant
//     expression — or a package variable whose initializer holds one, that INSERTs into or UPDATEs
//     `incidents` or `incident_updates`;
//   - and it does not REQUIRE an actor: no parameter of type AuditActor — a *AuditActor can be nil —
//     or it reaches a call that hands an actor-taking writer anything other than its own caller's actor
//     (a nil literal, a nil in a variable, a local).
//
// Every exported function or method of an exported type that is such a door is a system door, whatever
// its name. The set the tree yields must equal `systemDoors` exactly.

// incidentWrite is a statement that inserts or updates an incident or a line of its timeline.
var incidentWrite = regexp.MustCompile(`(?is)\b(INSERT\s+INTO|UPDATE)\s+(ONLY\s+)?(public\.)?"?(incidents|incident_updates)\b`)

// checkedPackage is one package parsed and type-checked from source.
type checkedPackage struct {
	fset  *token.FileSet
	files []*ast.File
	pkg   *types.Package
	info  *types.Info
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
}

// typeCheckStore type-checks the non-test files of internal/store against the export data
// `go list -export` gives for its dependencies.
func typeCheckStore(t *testing.T) *checkedPackage {
	t.Helper()
	const storePath = "github.com/teamlead-com/cerbix/internal/store"
	fset := token.NewFileSet()
	parsed := parseNonTestGoFilesInto(t, fset, filepath.Join("..", "store"))
	cmd := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}} {{.Export}}", "./internal/store")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "GOFLAGS=-buildvcs=false")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -export: %v\n%s", err, stderr.String())
	}
	exports := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		path, file, _ := strings.Cut(sc.Text(), " ")
		exports[path] = file
	}
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		f, ok := exports[path]
		if !ok || f == "" {
			return nil, os.ErrNotExist
		}
		return os.Open(f)
	})
	info := newTypesInfo()
	conf := types.Config{Importer: imp}
	pkg, err := conf.Check(storePath, fset, parsed, info)
	if err != nil {
		t.Fatalf("type-check internal/store: %v", err)
	}
	return &checkedPackage{fset: fset, files: parsed, pkg: pkg, info: info}
}

// typeCheckFixture type-checks one self-contained fixture file (no imports).
func typeCheckFixture(t *testing.T, src string) *checkedPackage {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	info := newTypesInfo()
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("fixture/store", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("type-check fixture: %v", err)
	}
	return &checkedPackage{fset: fset, files: []*ast.File{file}, pkg: pkg, info: info}
}

func parseNonTestGoFilesInto(t *testing.T, fset *token.FileSet, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("the guard parsed no files in %s — it would pass over an empty package", dir)
	}
	return files
}

// storeFunc is one function or method of the checked package, as guard 2 sees it.
type storeFunc struct {
	obj      *types.Func
	decl     *ast.FuncDecl
	writeSQL string        // a write statement of its own body, "" if none
	edges    []*types.Func // the package's functions it calls or takes the value of
	calls    []*ast.CallExpr
	// edgeCalls are the calls behind each edge; an edge that is not a call of its function — a method
	// value, a call through an interface — is in edgeBare instead. A call can have its constant
	// arguments followed into the callee's branches (callMayWrite); a bare edge cannot.
	edgeCalls map[*types.Func][]*ast.CallExpr
	edgeBare  map[*types.Func]bool
	// writesVia is the callee through which it writes (nil if it writes itself or not at all).
	writesVia *types.Func
	// unaudited says how it hands an actor-taking writer something other than its caller's actor.
	unaudited    string
	unauditedVia *types.Func
}

// incidentDoor is one exported entry found writing an incident without demanding an actor.
type incidentDoor struct {
	name string
	why  string
}

// declaredSystemDoorsIn is guard 2's answer for one checked package: the names of its doors.
func declaredSystemDoorsIn(c *checkedPackage) []string {
	var out []string
	for _, d := range incidentDoorsOf(c) {
		out = append(out, d.name)
	}
	return out
}

// storeAnalysis is guard 2's reading of one checked package: its functions with their edges, and the
// doors among its exported entries.
type storeAnalysis struct {
	funcs map[*types.Func]*storeFunc
	order []*storeFunc
	doors []incidentDoor
}

// incidentDoorsOf is guard 2's analysis over one checked package.
func incidentDoorsOf(c *checkedPackage) []incidentDoor { return analyzeStore(c).doors }

// reachedFrom is every function of the package reached, through calls and method values at any
// depth, from an exported entry named in from — the entries themselves included.
func (a *storeAnalysis) reachedFrom(from map[string]bool) map[*types.Func]bool {
	reached := map[*types.Func]bool{}
	var walk func(f *types.Func)
	walk = func(f *types.Func) {
		if reached[f] {
			return
		}
		reached[f] = true
		if sf := a.funcs[f]; sf != nil {
			for _, e := range sf.edges {
				walk(e)
			}
		}
	}
	for _, sf := range a.order {
		if sf.obj.Exported() && from[sf.obj.Name()] {
			walk(sf.obj)
		}
	}
	return reached
}

func analyzeStore(c *checkedPackage) *storeAnalysis {
	info, pkg := c.info, c.pkg
	actorObj, _ := pkg.Scope().Lookup("AuditActor").(*types.TypeName)
	var actorType, actorPtr types.Type
	if actorObj != nil {
		actorType = actorObj.Type()
		actorPtr = types.NewPointer(actorType)
	}
	isWriteConst := func(e ast.Expr) string {
		tv, ok := info.Types[e]
		if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
			return ""
		}
		s := constant.StringVal(tv.Value)
		if loc := incidentWrite.FindStringIndex(s); loc != nil {
			return strings.Join(strings.Fields(s[loc[0]:min(len(s), loc[1]+24)]), " ")
		}
		return ""
	}
	// A package variable whose initializer holds a write statement writes wherever it is read.
	varWrites := map[*types.Var]string{}
	for _, file := range c.files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				sql := ""
				for _, v := range vs.Values {
					ast.Inspect(v, func(n ast.Node) bool {
						if e, ok := n.(ast.Expr); ok && sql == "" {
							sql = isWriteConst(e)
						}
						return sql == ""
					})
				}
				if sql == "" {
					continue
				}
				for _, name := range vs.Names {
					if v, ok := info.Defs[name].(*types.Var); ok {
						varWrites[v] = sql
					}
				}
			}
		}
	}
	// Methods by name, so a call through an interface of the package reaches every method of that name.
	methodsByName := map[string][]*types.Func{}
	funcs := map[*types.Func]*storeFunc{}
	var order []*storeFunc
	for _, file := range c.files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			obj, ok := info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			sf := &storeFunc{obj: obj, decl: fd}
			funcs[obj] = sf
			order = append(order, sf)
			if fd.Recv != nil {
				methodsByName[obj.Name()] = append(methodsByName[obj.Name()], obj)
			}
		}
	}
	for _, sf := range order {
		sf.edgeCalls, sf.edgeBare = map[*types.Func][]*ast.CallExpr{}, map[*types.Func]bool{}
		// The call each function name is the callee of, so an edge knows the call it came from.
		callOf := map[*ast.Ident]*ast.CallExpr{}
		ast.Inspect(sf.decl.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch fun := ast.Unparen(call.Fun).(type) {
				case *ast.Ident:
					callOf[fun] = call
				case *ast.SelectorExpr:
					if sel := info.Selections[fun]; sel == nil || sel.Kind() == types.MethodVal {
						callOf[fun.Sel] = call
					}
				}
			}
			return true
		})
		ast.Inspect(sf.decl.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				sf.calls = append(sf.calls, n)
			case *ast.Ident:
				switch o := info.Uses[n].(type) {
				case *types.Func:
					if o.Pkg() != pkg {
						break
					}
					o = o.Origin()
					if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil && types.IsInterface(sig.Recv().Type()) {
						sf.edges = append(sf.edges, methodsByName[o.Name()]...)
						for _, m := range methodsByName[o.Name()] {
							sf.edgeBare[m] = true
						}
						break
					}
					sf.edges = append(sf.edges, o)
					if call := callOf[n]; call != nil {
						sf.edgeCalls[o] = append(sf.edgeCalls[o], call)
					} else {
						sf.edgeBare[o] = true
					}
				case *types.Var:
					if sql := varWrites[o]; sql != "" && sf.writeSQL == "" {
						sf.writeSQL = sql
					}
				}
			}
			if e, ok := n.(ast.Expr); ok && sf.writeSQL == "" {
				sf.writeSQL = isWriteConst(e)
			}
			return true
		})
	}
	writes := func(f *types.Func) bool {
		sf := funcs[f]
		return sf != nil && (sf.writeSQL != "" || sf.writesVia != nil)
	}
	callMayWrite := branchPruner(info, pkg, funcs, methodsByName, varWrites, isWriteConst, writes)
	// reachesWrite: sf writes through e when e writes and some use of e in sf can reach that write —
	// a bare use always can; a call can unless its constant arguments close every branch that writes.
	reachesWrite := func(sf *storeFunc, e *types.Func) bool {
		if !writes(e) {
			return false
		}
		if sf.edgeBare[e] {
			return true
		}
		for _, call := range sf.edgeCalls[e] {
			if callMayWrite(call, e) {
				return true
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, sf := range order {
			if writes(sf.obj) {
				continue
			}
			for _, e := range sf.edges {
				if e != sf.obj && reachesWrite(sf, e) {
					sf.writesVia, changed = e, true
					break
				}
			}
		}
	}
	paramIndex := func(f *types.Func, want types.Type) int {
		if want == nil {
			return -1
		}
		params := f.Type().(*types.Signature).Params()
		for i := 0; i < params.Len(); i++ {
			if types.Identical(params.At(i).Type(), want) {
				return i
			}
		}
		return -1
	}
	// An actor handed on is the caller's own: its *AuditActor parameter, or the address of its
	// AuditActor parameter. Anything else — nil, a nil kept in a variable, a local — is no actor.
	isOwnActor := func(sf *storeFunc, arg ast.Expr) bool {
		params := sf.obj.Type().(*types.Signature).Params()
		isParam := func(id *ast.Ident, want types.Type) bool {
			v, ok := info.Uses[id].(*types.Var)
			if !ok {
				return false
			}
			for i := 0; i < params.Len(); i++ {
				if params.At(i) == v && types.Identical(v.Type(), want) {
					return true
				}
			}
			return false
		}
		switch a := ast.Unparen(arg).(type) {
		case *ast.Ident:
			return isParam(a, actorPtr)
		case *ast.UnaryExpr:
			if id, ok := ast.Unparen(a.X).(*ast.Ident); ok && a.Op == token.AND {
				return isParam(id, actorType)
			}
		}
		return false
	}
	for _, sf := range order {
		for _, call := range sf.calls {
			var callee *types.Func
			switch fun := ast.Unparen(call.Fun).(type) {
			case *ast.Ident:
				callee, _ = info.Uses[fun].(*types.Func)
			case *ast.SelectorExpr:
				callee, _ = info.Uses[fun.Sel].(*types.Func)
			}
			if callee == nil || callee.Pkg() != pkg {
				continue
			}
			callee = callee.Origin()
			at := paramIndex(callee, actorPtr)
			if at < 0 || at >= len(call.Args) || !callMayWrite(call, callee) || isOwnActor(sf, call.Args[at]) {
				continue
			}
			if sf.unaudited == "" {
				sf.unaudited = fmt.Sprintf("hands %s %s for its actor", callee.Name(), types.ExprString(call.Args[at]))
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, sf := range order {
			if sf.unaudited != "" || sf.unauditedVia != nil {
				continue
			}
			for _, e := range sf.edges {
				if e2 := funcs[e]; e2 != nil && e != sf.obj && (e2.unaudited != "" || e2.unauditedVia != nil) {
					sf.unauditedVia, changed = e, true
					break
				}
			}
		}
	}
	chain := func(f *types.Func, next func(*storeFunc) *types.Func, end func(*storeFunc) string) string {
		var parts []string
		seen := map[*types.Func]bool{}
		for f != nil && !seen[f] {
			seen[f] = true
			parts = append(parts, f.Name())
			sf := funcs[f]
			if n := next(sf); n != nil {
				f = n
				continue
			}
			parts = append(parts, end(sf))
			break
		}
		return strings.Join(parts, " → ")
	}
	var out []incidentDoor
	for _, sf := range order {
		if !sf.obj.Exported() {
			continue
		}
		if recv := sf.obj.Type().(*types.Signature).Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if named, ok := t.(*types.Named); !ok || !named.Obj().Exported() {
				continue
			}
		}
		var why []string
		if strings.HasSuffix(sf.obj.Name(), "BySystem") {
			why = append(why, "named …BySystem")
		}
		if writes(sf.obj) && paramIndex(sf.obj, actorType) < 0 {
			why = append(why, "writes with no AuditActor parameter: "+chain(sf.obj,
				func(s *storeFunc) *types.Func { return s.writesVia },
				func(s *storeFunc) string { return fmt.Sprintf("%q", s.writeSQL) }))
		}
		if sf.unaudited != "" || sf.unauditedVia != nil {
			why = append(why, "reaches a writer with no actor: "+chain(sf.obj,
				func(s *storeFunc) *types.Func { return s.unauditedVia },
				func(s *storeFunc) string { return s.unaudited }))
		}
		if len(why) > 0 {
			out = append(out, incidentDoor{name: sf.obj.Name(), why: strings.Join(why, "; ")})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return &storeAnalysis{funcs: funcs, order: order, doors: out}
}

// branchPruner returns callMayWrite: whether a call of g at call can reach g's incident write.
//
// It is false only when g writes and every place in g's body that writes — a write statement, a
// package variable holding one, a use of a function that writes — sits in a branch that the call's
// CONSTANT arguments close: an `if` whose condition is false under them (for its body) or true (for
// its else). An argument is followed when it is a constant, or a composite literal of a struct whose
// fields are constants or omitted (an omitted field is its zero value); the condition is read with
// ==, !=, <, <=, >, >=, &&, || and ! over those values, the callee's other constants and type
// conversions. Anything else is unknown, and an unknown branch is open: the rule may only take away a
// write that cannot happen. A parameter the callee assigns, or whose address it takes, is not followed.
// One level only: the constants must be in the call itself, and the branch in the function it calls.
func branchPruner(info *types.Info, pkg *types.Package, funcs map[*types.Func]*storeFunc,
	methodsByName map[string][]*types.Func, varWrites map[*types.Var]string,
	isWriteConst func(ast.Expr) string, writes func(*types.Func) bool) func(*ast.CallExpr, *types.Func) bool {

	zeroOf := func(t types.Type) constant.Value {
		b, ok := t.Underlying().(*types.Basic)
		if !ok {
			return nil
		}
		switch {
		case b.Info()&types.IsString != 0:
			return constant.MakeString("")
		case b.Info()&types.IsBoolean != 0:
			return constant.MakeBool(false)
		case b.Info()&types.IsInteger != 0:
			return constant.MakeInt64(0)
		}
		return nil
	}
	isBool := func(v constant.Value, want bool) bool {
		return v != nil && v.Kind() == constant.Bool && constant.BoolVal(v) == want
	}
	return func(call *ast.CallExpr, g *types.Func) bool {
		gsf := funcs[g]
		if gsf == nil || !writes(g) {
			return false
		}
		sig := g.Type().(*types.Signature)
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if s := info.Selections[sel]; s != nil && s.Kind() != types.MethodVal {
				return true // a method expression: the receiver is an argument, not followed
			}
		}
		scalar := map[*types.Var]constant.Value{}
		fields := map[*types.Var]map[string]constant.Value{}
		for i, arg := range call.Args {
			if i >= sig.Params().Len() || (sig.Variadic() && i >= sig.Params().Len()-1) {
				break
			}
			param := sig.Params().At(i)
			if tv, ok := info.Types[arg]; ok && tv.Value != nil {
				scalar[param] = tv.Value
				continue
			}
			lit, ok := ast.Unparen(arg).(*ast.CompositeLit)
			if !ok {
				continue
			}
			st, ok := info.Types[lit].Type.Underlying().(*types.Struct)
			if !ok {
				continue
			}
			vals := map[string]constant.Value{}
			given := map[string]bool{}
			for k, elt := range lit.Elts {
				name, value := "", elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					key, _ := kv.Key.(*ast.Ident)
					if key == nil {
						continue
					}
					name, value = key.Name, kv.Value
				} else if k < st.NumFields() {
					name = st.Field(k).Name()
				}
				given[name] = true
				if tv, ok := info.Types[value]; ok && tv.Value != nil {
					vals[name] = tv.Value
				}
			}
			for k := 0; k < st.NumFields(); k++ {
				if f := st.Field(k); !given[f.Name()] {
					if z := zeroOf(f.Type()); z != nil {
						vals[f.Name()] = z
					}
				}
			}
			fields[param] = vals
		}
		// A parameter the callee writes to, or lends out by address, is not the value the call passed.
		root := func(e ast.Expr) *types.Var {
			for {
				switch x := ast.Unparen(e).(type) {
				case *ast.SelectorExpr:
					e = x.X
				case *ast.IndexExpr:
					e = x.X
				case *ast.StarExpr:
					e = x.X
				case *ast.Ident:
					v, _ := info.Uses[x].(*types.Var)
					return v
				default:
					return nil
				}
			}
		}
		forget := func(e ast.Expr) {
			if v := root(e); v != nil {
				delete(scalar, v)
				delete(fields, v)
			}
		}
		ast.Inspect(gsf.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					forget(l)
				}
			case *ast.IncDecStmt:
				forget(x.X)
			case *ast.RangeStmt:
				if x.Key != nil {
					forget(x.Key)
				}
				if x.Value != nil {
					forget(x.Value)
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND {
					forget(x.X)
				}
			}
			return true
		})
		if len(scalar) == 0 && len(fields) == 0 {
			return true
		}
		var eval func(e ast.Expr) constant.Value
		eval = func(e ast.Expr) constant.Value {
			if tv, ok := info.Types[e]; ok && tv.Value != nil {
				return tv.Value
			}
			switch x := ast.Unparen(e).(type) {
			case *ast.Ident:
				if v, ok := info.Uses[x].(*types.Var); ok {
					return scalar[v]
				}
			case *ast.SelectorExpr:
				if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok && fields[v] != nil {
						return fields[v][x.Sel.Name]
					}
				}
			case *ast.CallExpr:
				if tv, ok := info.Types[x.Fun]; ok && tv.IsType() && len(x.Args) == 1 {
					return eval(x.Args[0])
				}
			case *ast.UnaryExpr:
				if v := eval(x.X); x.Op == token.NOT && v != nil && v.Kind() == constant.Bool {
					return constant.MakeBool(!constant.BoolVal(v))
				}
			case *ast.BinaryExpr:
				l, r := eval(x.X), eval(x.Y)
				switch x.Op {
				case token.LAND:
					if isBool(l, false) || isBool(r, false) {
						return constant.MakeBool(false)
					}
					if isBool(l, true) && isBool(r, true) {
						return constant.MakeBool(true)
					}
				case token.LOR:
					if isBool(l, true) || isBool(r, true) {
						return constant.MakeBool(true)
					}
					if isBool(l, false) && isBool(r, false) {
						return constant.MakeBool(false)
					}
				case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
					if l != nil && r != nil && l.Kind() == r.Kind() {
						return constant.MakeBool(constant.Compare(l, x.Op, r))
					}
				}
			}
			return nil
		}
		isWriteSite := func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok && isWriteConst(e) != "" {
				return true
			}
			id, ok := n.(*ast.Ident)
			if !ok {
				return false
			}
			switch o := info.Uses[id].(type) {
			case *types.Var:
				return varWrites[o] != ""
			case *types.Func:
				if o.Pkg() != pkg {
					return false
				}
				o = o.Origin()
				if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil && types.IsInterface(sig.Recv().Type()) {
					for _, m := range methodsByName[o.Name()] {
						if writes(m) {
							return true
						}
					}
					return false
				}
				return o != g && writes(o)
			}
			return false
		}
		found := false
		var visit func(n ast.Node, closed bool)
		visit = func(n ast.Node, closed bool) {
			ast.Inspect(n, func(m ast.Node) bool {
				if found {
					return false
				}
				if ifs, ok := m.(*ast.IfStmt); ok {
					if ifs.Init != nil {
						visit(ifs.Init, closed)
					}
					visit(ifs.Cond, closed)
					cond := eval(ifs.Cond)
					visit(ifs.Body, closed || isBool(cond, false))
					if ifs.Else != nil {
						visit(ifs.Else, closed || isBool(cond, true))
					}
					return false
				}
				if !closed && isWriteSite(m) {
					found = true
					return false
				}
				return true
			})
		}
		visit(gsf.decl.Body, false)
		return found
	}
}

// storeFixturePrelude is a store in miniature: the actor, a transaction, one incident writer that
// takes the actor as a pointer, its principal door, and a read.
const storeFixturePrelude = `package store

type Context interface{}
type AuditActor struct{ Label string }
type Incident struct{ ID string }
type Tx interface {
	Exec(ctx Context, sql string, args ...any) error
}
type Store struct{ pool Tx }

const insertUpdateSQL = ` + "`INSERT INTO incident_updates (incident_id, body) VALUES ($1, $2)`" + `

var resolveSQL = "UPDATE incidents SET status = 'resolved' " + "WHERE id = $1"

func (s *Store) createIncident(ctx Context, inc Incident, actor *AuditActor) error {
	return s.pool.Exec(ctx, ` + "`INSERT INTO incidents (id) VALUES ($1)`" + `, inc.ID)
}

func (s *Store) note(ctx Context, id string) error {
	return s.pool.Exec(ctx, ` + "`INSERT INTO incident_updates (incident_id) VALUES ($1)`" + `, id)
}

func (s *Store) CreateIncidentByPrincipal(ctx Context, inc Incident, actor AuditActor) error {
	return s.createIncident(ctx, inc, &actor)
}

func (s *Store) GetIncident(ctx Context, id string) error {
	return s.pool.Exec(ctx, ` + "`SELECT 1 FROM incidents WHERE id = $1`" + `, id)
}

func (s *Store) DeleteIncident(ctx Context, id string) error {
	return s.pool.Exec(ctx, ` + "`DELETE FROM incidents WHERE id = $1`" + `, id)
}

func (s *Store) ArchiveIncident(ctx Context, id string) error {
	return s.pool.Exec(ctx, ` + "`UPDATE incidents_archive SET kept = true WHERE id = $1`" + `, id)
}

type quiet struct{ s *Store }

func (q *quiet) Note(ctx Context, id string) error { return q.s.note(ctx, id) }

var _ = (&quiet{}).Note
`

// incidentDoorCases are the ways an exported entry of the store writes an incident with nobody to
// audit. Each must be found by guard 2, and the prelude alone must yield no door.
var incidentDoorCases = []struct{ name, door, src string }{
	{"its own statement", "NoteDirect", `
func (s *Store) NoteDirect(ctx Context, id string) error {
	return s.pool.Exec(ctx, "INSERT INTO incident_updates (incident_id) VALUES ($1)", id)
}`},
	{"through a helper", "NoteViaHelper", `
func (s *Store) NoteViaHelper(ctx Context, id string) error { return s.note(ctx, id) }`},
	{"through a named constant", "NoteViaConstant", `
func (s *Store) NoteViaConstant(ctx Context, id string) error { return s.pool.Exec(ctx, insertUpdateSQL, id, "") }`},
	{"through a package variable", "ResolveViaVariable", `
func (s *Store) ResolveViaVariable(ctx Context, id string) error { return s.pool.Exec(ctx, resolveSQL, id) }`},
	{"on the caller's transaction", "ResolveTx", `
func (s *Store) ResolveTx(ctx Context, tx Tx, id string) error {
	return tx.Exec(ctx, "UPDATE incidents SET status = 'resolved' WHERE id = $1", id)
}`},
	{"a nil actor in a variable, from an entry that takes one", "OpenQuietly", `
func (s *Store) OpenQuietly(ctx Context, inc Incident, actor AuditActor) error {
	var none *AuditActor
	return s.createIncident(ctx, inc, none)
}`},
	{"a literal nil actor", "OpenWithNil", `
func (s *Store) OpenWithNil(ctx Context, inc Incident) error { return s.createIncident(ctx, inc, nil) }`},
	{"an actor the entry made itself", "OpenAsSomebody", `
func (s *Store) OpenAsSomebody(ctx Context, inc Incident, actor AuditActor) error {
	other := AuditActor{Label: "somebody"}
	return s.createIncident(ctx, inc, &other)
}`},
	{"an optional actor", "OpenMaybeAudited", `
func (s *Store) OpenMaybeAudited(ctx Context, inc Incident, actor *AuditActor) error {
	return s.createIncident(ctx, inc, actor)
}`},
	{"a method value", "NoteViaMethodValue", `
func (s *Store) NoteViaMethodValue(ctx Context, id string) error { f := s.note; return f(ctx, id) }`},
	{"a closure", "ResolveViaClosure", `
func (s *Store) ResolveViaClosure(ctx Context, id string) error {
	run := func() error { return s.pool.Exec(ctx, "update only incidents set status = 'resolved' where id = $1", id) }
	return run()
}`},
	{"an interface of the package", "NoteViaInterface", `
type noter interface{ note(ctx Context, id string) error }

func (s *Store) NoteViaInterface(ctx Context, id string) error { var n noter = s; return n.note(ctx, id) }`},
	{"a function, not a method", "ResolveAll", `
func ResolveAll(ctx Context, tx Tx) error { return tx.Exec(ctx, "UPDATE public.incidents SET status = 'resolved'") }`},
	{"a door two exported entries deep", "Outer", `
func (s *Store) Outer(ctx Context, inc Incident) error { return s.Inner(ctx, inc) }
func (s *Store) Inner(ctx Context, inc Incident) error { return s.createIncident(ctx, inc, nil) }`},
}

// GUARD 2 finds a door by what it DOES and what it DEMANDS, never by its name or by the spelling of a
// nil: every case above is a door, and the prelude's principal door, read, delete, unrelated table
// and method of an unexported type are not.
func TestGuardTwoFindsEveryWayAnEntryWritesAnIncidentUnaudited(t *testing.T) {
	if got := declaredSystemDoorsIn(typeCheckFixture(t, storeFixturePrelude)); len(got) != 0 {
		t.Fatalf("guard 2 found %v in the prelude, which declares no door", got)
	}
	for _, tc := range incidentDoorCases {
		got := declaredSystemDoorsIn(typeCheckFixture(t, storeFixturePrelude+tc.src))
		want := []string{tc.door}
		if tc.door == "Outer" {
			want = []string{"Inner", "Outer"}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("guard 2 found %v where an entry writes an incident unaudited (%s); want %v", got, tc.name, want)
		}
	}
}

// Round 4's case (item 6), kept: an exported method that reaches an incident writer with no actor —
// directly or through an unexported helper — is a system door whatever it is called.
func TestGuardTwoFindsASystemDoorWithoutTheSuffix(t *testing.T) {
	got := declaredSystemDoorsIn(typeCheckFixture(t, storeFixturePrelude+`
func (s *Store) OpenIncidentQuietly(ctx Context, inc Incident) error { return s.createIncident(ctx, inc, nil) }
func (s *Store) NoteQuietly(ctx Context, inc Incident) error { return s.noteQuietly(ctx, inc) }
func (s *Store) noteQuietly(ctx Context, inc Incident) error {
	var none *AuditActor
	return s.createIncident(ctx, inc, none)
}`))
	if strings.Join(got, ",") != "NoteQuietly,OpenIncidentQuietly" {
		t.Fatalf("guard 2 found %v; want the two doors that write with no actor, NoteQuietly and OpenIncidentQuietly", got)
	}
}

// reviewNamedDoors are the three doors the review found outside every guard (P2-3). They are written
// out here, not drawn from systemDoors, so that a door dropped from the list is still planted below.
var reviewNamedDoors = []string{"OpenServiceIncidentTx", "ResolveServiceIncidentTx", "AppendSuppressionNote"}

// A call of any system door planted in a file of internal/api is seen by guard 1, and the door planted
// on the API's Store interface by guard 3 — the three the review named, and every listed door.
func TestAPlantedSystemDoorInTheAPIIsSeen(t *testing.T) {
	names := append([]string(nil), reviewNamedDoors...)
	for name := range systemDoors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		call := "package api\nfunc (h *Handler) planted() error {\n\t_, err := h.store." + name + "(ctx, id)\n\treturn err\n}\n"
		file, err := parser.ParseFile(token.NewFileSet(), "planted.go", call, 0)
		if err != nil {
			t.Fatalf("parse the planted call: %v", err)
		}
		if hits := systemDoorCallsIn(file); len(hits) != 1 || hits[0] != name {
			t.Errorf("guard 1 saw %v in a handler calling the system door %s; want it", hits, name)
		}
		iface := "package api\ntype Store interface {\n\tGetIncident(ctx context.Context, id string) error\n\t" + name +
			"(ctx context.Context, id string) error\n}\n"
		file, err = parser.ParseFile(token.NewFileSet(), "planted.go", iface, 0)
		if err != nil {
			t.Fatalf("parse the planted interface: %v", err)
		}
		if got, _ := systemDoorMethodsOf([]*ast.File{file}, "Store"); len(got) != 1 || got[0] != name {
			t.Errorf("guard 3 saw %v on a Store offering the system door %s; want it", got, name)
		}
	}
}

// iter-0232 round 6 item 13 (round 5's open defect 2): guard 2 follows a CONSTANT argument into the
// branch that writes. Round 5's rule read reachability alone, so an entry that hands a shared closing
// helper a filter under which the helper's incident write cannot run — SetServiceBurnAlerting, whose
// closes are burn-only while the resolve runs only for a health close — was reported as a door, and
// the tree pinned it as the rule's over-report. The fixture is that shape: the helper resolves under
// `if ended && filter.signal != "burn"`, and an entry passing the constant "burn" is not a door; one
// passing the zero filter, a signal it was handed, or a filter the helper overwrites still is.
const branchFixture = `
type episodeFilter struct {
	signal string
	target string
}

func (s *Store) closeEpisodes(ctx Context, tx Tx, filter episodeFilter, actor *AuditActor) error {
	ended := tx.Exec(ctx, "UPDATE service_alert_episodes SET closed = true") == nil
	if ended && filter.signal != "burn" {
		return s.resolveServiceIncident(ctx, tx, actor)
	}
	return nil
}

func (s *Store) closeEpisodesOverwritten(ctx Context, tx Tx, filter episodeFilter) error {
	filter.signal = "health"
	if filter.signal != "burn" {
		return s.resolveServiceIncident(ctx, tx, nil)
	}
	return nil
}

func (s *Store) resolveServiceIncident(ctx Context, tx Tx, actor *AuditActor) error {
	return tx.Exec(ctx, "UPDATE incidents SET status = 'resolved'")
}

func (s *Store) SetBurnAlerting(ctx Context, tx Tx, target string) error {
	if err := s.closeEpisodes(ctx, tx, episodeFilter{signal: "burn", target: target}, nil); err != nil {
		return err
	}
	return s.closeEpisodes(ctx, tx, episodeFilter{target: target, signal: "burn"}, nil)
}

func (s *Store) DeleteWithActor(ctx Context, tx Tx, actor AuditActor) error {
	return s.closeEpisodes(ctx, tx, episodeFilter{}, &actor)
}

func (s *Store) DisownAll(ctx Context, tx Tx) error {
	return s.closeEpisodes(ctx, tx, episodeFilter{}, nil)
}

func (s *Store) CloseSignal(ctx Context, tx Tx, signal string) error {
	return s.closeEpisodes(ctx, tx, episodeFilter{signal: signal}, nil)
}

func (s *Store) CloseOverwritten(ctx Context, tx Tx) error {
	return s.closeEpisodesOverwritten(ctx, tx, episodeFilter{signal: "burn"})
}
`

func TestGuardTwoFollowsAConstantArgumentIntoTheBranchThatWrites(t *testing.T) {
	got := declaredSystemDoorsIn(typeCheckFixture(t, storeFixturePrelude+branchFixture))
	if want := "CloseOverwritten,CloseSignal,DisownAll"; strings.Join(got, ",") != want {
		t.Fatalf("guard 2 found %v; want [%s]: SetBurnAlerting hands the helper a filter under which its "+
			"incident write cannot run, and DeleteWithActor hands it its own actor", got, strings.ReplaceAll(want, ",", " "))
	}
}
