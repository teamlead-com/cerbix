package web

// The audit panels label what they show; an action the server writes with no label reaches a reader as
// its raw name (iter-0229 J). This guard derives the server's action vocabulary from the Go SOURCE — not
// from a hand-copied list — and fails when the SPA's shared label map lacks one of them.
//
// How the vocabulary is derived, so that a new writer cannot slip past:
//
//  1. Every string literal in non-test Go code under internal/ and cmd/ that says INSERT INTO audit_logs
//     is a seed. Its column list names the `action` column; the matching VALUES/SELECT item is either a
//     quoted literal (an action) or a placeholder `$N`, which is the Exec call's argument N.
//  2. An argument is resolved to string literals: a literal, a package constant (also through
//     `string(...)` and across packages), a local variable (EVERY assignment to it in the function), a
//     concatenation of resolvable parts, or a struct literal's field (`domain.AuditEntry{Action: …}`).
//     A parameter of the enclosing function or closure makes THAT function a sink in turn, and all of its
//     call sites are resolved the same way, to a fixed point.
//  3. Anything else — a fmt.Sprintf, a range variable, a map lookup, a sink passed around as a value, a
//     SQL text the guard cannot read — fails the test by file:line. Nothing is skipped silently.
//
// An action chosen at run time among several values (a local variable assigned more than once, or a
// concatenation) is also listed in composedAuditActions below. That table is asserted to equal what the
// source produces, so a new composed action makes the test name it and a reviewer look at it.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// composedAuditActions: function (package dir + name) → the actions it chooses between at run time.
var composedAuditActions = map[string][]string{
	"internal/store.addIncidentUpdate":       {"incident.note", "incident.status"},
	"internal/store.setMonitorSuccessorOnce": {"monitor.successor.cleared", "monitor.successor.set"},
	"internal/store.PutProjectGatePolicy":    {"gate.project_policy.create", "gate.project_policy.update"},
}

const auditLabelsFile = "frontend/src/lib/auditActions.ts"

func TestEveryAuditActionTheServerWritesHasASPALabel(t *testing.T) {
	root := filepath.Join("..", "..")
	a := newAuditAnalyzer(t, root)
	actions := a.run()
	if len(a.errs) > 0 {
		sort.Strings(a.errs)
		t.Fatalf("the guard cannot resolve %d audit action source(s); teach it the construct or write the action as a literal or constant:\n  %s",
			len(a.errs), strings.Join(a.errs, "\n  "))
	}
	if len(actions) < 40 { // the derivation finds 70 on iter-0229; a collapse means the guard went blind
		t.Fatalf("derived only %d audit actions from the Go source; the derivation is broken", len(actions))
	}

	gotComposed := map[string][]string{}
	for fn, set := range a.composed {
		gotComposed[fn] = sortedKeys(set)
	}
	if !equalSetMaps(gotComposed, composedAuditActions) {
		t.Errorf("runtime-composed audit actions changed; review each and update composedAuditActions:\n got  %v\n want %v",
			gotComposed, composedAuditActions)
	}

	labels := readAuditLabels(t, filepath.Join(root, auditLabelsFile))
	var missing []string
	for _, act := range sortedKeys(actions) {
		if _, ok := labels[act]; !ok {
			missing = append(missing, act+" ("+strings.Join(actions[act], ", ")+")")
		}
	}
	if len(missing) > 0 {
		t.Errorf("%d audit action(s) the server writes have no label in %s:\n  %s",
			len(missing), auditLabelsFile, strings.Join(missing, "\n  "))
	}
	var unwritten []string
	for _, act := range sortedKeys(labels) {
		if _, ok := actions[act]; !ok {
			unwritten = append(unwritten, act)
		}
	}
	// iter-0232 (D-0297) item 21: a label is for an act the server records. A label with no writer names
	// an act that does not exist — as provider.reload and provider.disable did: no Go file in the
	// repository's history ever wrote either — so it is an error, not a note.
	if len(unwritten) > 0 {
		t.Errorf("%d label(s) in %s name an action no server path writes; remove them:\n  %s",
			len(unwritten), auditLabelsFile, strings.Join(unwritten, "\n  "))
	}
	if testing.Verbose() {
		for _, act := range sortedKeys(actions) {
			t.Logf("%-40s %s", act, strings.Join(actions[act], ", "))
		}
	}

	// The map checked above must be the one the panels render with.
	checkPanelsUseSharedLabels(t, root)
}

// readAuditLabels reads the keys of AUDIT_ACTION_LABELS. Every line of the object must be a comment, a
// blank line or one `"key": "label",` entry — a form this reader does not know fails instead of being
// skipped.
func readAuditLabels(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the SPA audit labels: %v", err)
	}
	src := string(raw)
	start := strings.Index(src, "export const AUDIT_ACTION_LABELS")
	if start < 0 {
		t.Fatalf("%s has no `export const AUDIT_ACTION_LABELS`", path)
	}
	open := strings.Index(src[start:], "{\n")
	end := strings.Index(src[start:], "\n};")
	if open < 0 || end < 0 || end < open {
		t.Fatalf("%s: AUDIT_ACTION_LABELS is not a `{ … };` object literal", path)
	}
	entry := regexp.MustCompile(`^\s*"([a-z0-9_.]+)":\s*"([^"]+)",\s*(//.*)?$`)
	labels := map[string]string{}
	for i, line := range strings.Split(src[start+open+2:start+end], "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		m := entry.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("%s: AUDIT_ACTION_LABELS line %d is not `\"action\": \"label\",`: %q", path, i+1, line)
		}
		if _, dup := labels[m[1]]; dup {
			t.Fatalf("%s: action %q is labelled twice", path, m[1])
		}
		labels[m[1]] = m[2]
	}
	if len(labels) == 0 {
		t.Fatalf("%s: AUDIT_ACTION_LABELS is empty", path)
	}
	return labels
}

// checkPanelsUseSharedLabels: every component that renders <AuditRows> passes the shared map.
func checkPanelsUseSharedLabels(t *testing.T, root string) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(root, "frontend", "src"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".vue") {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(raw)
		if !strings.Contains(s, "<AuditRows") {
			return nil
		}
		n++
		rel, _ := filepath.Rel(root, p)
		if !strings.Contains(s, `from "@/lib/auditActions"`) || !strings.Contains(s, `:labels="AUDIT_ACTION_LABELS"`) {
			t.Errorf("%s renders <AuditRows> without :labels=\"AUDIT_ACTION_LABELS\" from @/lib/auditActions", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk frontend/src: %v", err)
	}
	if n == 0 {
		t.Fatalf("no component under frontend/src renders <AuditRows>; the panel check went blind")
	}
}

// ── The derivation ────────────────────────────────────────────────────────────────────────────

type auditPkg struct {
	dir    string // relative to the repo root, slash-separated
	name   string
	files  []*ast.File
	consts map[string]ast.Expr
}

// callSite is a call with the chain of functions that enclose it (outermost FuncDecl first).
type callSite struct {
	call  *ast.CallExpr
	stack []ast.Node
	pkg   *auditPkg
}

type auditSink struct {
	fn    ast.Node // *ast.FuncDecl or *ast.FuncLit
	param int      // index among the call's arguments
	field string   // non-empty: the action is this field of the struct argument
	pkg   *auditPkg
	decl  *ast.FuncDecl // the top-level function; for a closure, the one that binds it
	bind  string        // a closure's variable name
}

type auditValue struct {
	s   string
	pos token.Pos
}

type auditAnalyzer struct {
	t        *testing.T
	root     string
	fset     *token.FileSet
	pkgs     []*auditPkg
	calls    []callSite
	sinks    []auditSink
	seen     map[string]bool
	errs     []string
	actions  map[string][]string
	composed map[string]map[string]bool
}

var auditInsertRe = regexp.MustCompile(`(?is)insert\s+into\s+audit_logs\b`)

func newAuditAnalyzer(t *testing.T, root string) *auditAnalyzer {
	a := &auditAnalyzer{t: t, root: root, fset: token.NewFileSet(), seen: map[string]bool{},
		actions: map[string][]string{}, composed: map[string]map[string]bool{}}
	byDir := map[string]*auditPkg{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(a.fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			rel = filepath.ToSlash(rel)
			pk := byDir[rel]
			if pk == nil {
				pk = &auditPkg{dir: rel, name: f.Name.Name, consts: map[string]ast.Expr{}}
				byDir[rel] = pk
				a.pkgs = append(a.pkgs, pk)
			}
			pk.files = append(pk.files, f)
			for _, d := range f.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, s := range g.Specs {
					vs := s.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							pk.consts[n.Name] = vs.Values[i]
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("parse %s: %v", top, err)
		}
	}
	for _, pk := range a.pkgs {
		for _, f := range pk.files {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				a.walk(pk, fd)
			}
		}
	}
	return a
}

// walk records every call with its enclosing-function chain.
func (a *auditAnalyzer) walk(pk *auditPkg, fd *ast.FuncDecl) {
	var nodes []ast.Node
	ast.Inspect(fd, func(n ast.Node) bool {
		if n == nil {
			nodes = nodes[:len(nodes)-1]
			return true
		}
		nodes = append(nodes, n)
		if c, ok := n.(*ast.CallExpr); ok {
			var stack []ast.Node
			for _, x := range nodes[:len(nodes)-1] {
				switch x.(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					stack = append(stack, x)
				}
			}
			a.calls = append(a.calls, callSite{call: c, stack: stack, pkg: pk})
		}
		return true
	})
}

func (a *auditAnalyzer) where(p token.Pos) string {
	pos := a.fset.Position(p)
	rel, err := filepath.Rel(a.root, pos.Filename)
	if err != nil {
		rel = pos.Filename
	}
	return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), pos.Line)
}

func (a *auditAnalyzer) fail(p token.Pos, format string, args ...any) {
	a.errs = append(a.errs, a.where(p)+": "+fmt.Sprintf(format, args...))
}

func (a *auditAnalyzer) record(v auditValue) {
	w := a.where(v.pos)
	for _, x := range a.actions[v.s] {
		if x == w {
			return
		}
	}
	a.actions[v.s] = append(a.actions[v.s], w)
}

func (a *auditAnalyzer) run() map[string][]string {
	a.seed()
	for i := 0; i < len(a.sinks); i++ { // the slice grows while it is walked: a fixed point
		a.expand(a.sinks[i])
	}
	return a.actions
}

// seed finds every audit INSERT and resolves its action column.
func (a *auditAnalyzer) seed() {
	found := map[*ast.BasicLit]bool{}
	for _, cs := range a.calls {
		for i, arg := range cs.call.Args {
			sql, lit, ok := sqlText(arg)
			if !ok || !auditInsertRe.MatchString(sql) {
				continue
			}
			found[lit] = true
			a.seedInsert(cs, i, sql, lit)
		}
	}
	// An audit INSERT that is not a direct argument of a call is one the guard cannot follow.
	for _, pk := range a.pkgs {
		for _, f := range pk.files {
			ast.Inspect(f, func(n ast.Node) bool {
				bl, ok := n.(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(bl.Value)
				if err == nil && auditInsertRe.MatchString(s) && !found[bl] {
					a.fail(bl.Pos(), "an audit INSERT that is not an argument of the call that runs it")
				}
				return true
			})
		}
	}
}

// sqlText returns the text of a string-literal argument (a literal or a concatenation of literals).
func sqlText(e ast.Expr) (string, *ast.BasicLit, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", nil, false
		}
		s, err := strconv.Unquote(x.Value)
		return s, x, err == nil
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", nil, false
		}
		l, ll, ok1 := sqlText(x.X)
		r, rl, ok2 := sqlText(x.Y)
		if !ok1 || !ok2 {
			return "", nil, false
		}
		if auditInsertRe.MatchString(r) {
			ll = rl
		}
		return l + r, ll, true
	}
	return "", nil, false
}

var (
	auditColsRe   = regexp.MustCompile(`(?is)insert\s+into\s+audit_logs\s*\(([^)]*)\)`)
	auditValuesRe = regexp.MustCompile(`(?is)\)\s*values\s*\(([^)]*)\)`)
	auditSelectRe = regexp.MustCompile(`(?is)\)\s*select\s+(.*?)\s+from\s`)
	placeholderRe = regexp.MustCompile(`^\$([0-9]+)$`)
)

func (a *auditAnalyzer) seedInsert(cs callSite, sqlArg int, sql string, lit *ast.BasicLit) {
	cols := auditColsRe.FindStringSubmatch(sql)
	if cols == nil {
		a.fail(lit.Pos(), "an audit INSERT without a column list")
		return
	}
	idx := -1
	for i, c := range strings.Split(cols[1], ",") {
		if strings.TrimSpace(c) == "action" {
			idx = i
		}
	}
	rest := sql[strings.Index(sql, cols[0]):]
	var items string
	if m := auditValuesRe.FindStringSubmatch(rest); m != nil {
		items = m[1]
	} else if m := auditSelectRe.FindStringSubmatch(rest); m != nil {
		items = m[1]
	}
	vals := strings.Split(items, ",")
	if idx < 0 || items == "" || idx >= len(vals) {
		a.fail(lit.Pos(), "an audit INSERT whose action value the guard cannot read")
		return
	}
	v := strings.TrimSpace(vals[idx])
	if len(v) > 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		a.record(auditValue{s: v[1 : len(v)-1], pos: lit.Pos()})
		return
	}
	m := placeholderRe.FindStringSubmatch(v)
	if m == nil {
		a.fail(lit.Pos(), "an audit INSERT whose action is %q, neither a literal nor a placeholder", v)
		return
	}
	n, _ := strconv.Atoi(m[1])
	if cs.call.Ellipsis.IsValid() || sqlArg+n >= len(cs.call.Args) {
		a.fail(cs.call.Pos(), "an audit INSERT whose $%d argument the guard cannot see", n)
		return
	}
	a.resolveInto(cs.call.Args[sqlArg+n], cs.stack, cs.pkg)
}

// resolveInto resolves an action expression and records its values.
func (a *auditAnalyzer) resolveInto(e ast.Expr, stack []ast.Node, pk *auditPkg) {
	vals, ok := a.resolve(e, stack, pk)
	if !ok {
		return
	}
	for _, v := range vals {
		a.record(v)
	}
}

func (a *auditAnalyzer) resolve(e ast.Expr, stack []ast.Node, pk *auditPkg) ([]auditValue, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(x.Value)
		if x.Kind != token.STRING || err != nil {
			a.fail(x.Pos(), "an audit action that is not a string literal: %s", x.Value)
			return nil, false
		}
		return []auditValue{{s, x.Pos()}}, true
	case *ast.ParenExpr:
		return a.resolve(x.X, stack, pk)
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "string" && len(x.Args) == 1 {
			return a.resolve(x.Args[0], stack, pk)
		}
		a.fail(x.Pos(), "an audit action computed by a call")
		return nil, false
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			break
		}
		l, ok1 := a.resolve(x.X, stack, pk)
		r, ok2 := a.resolve(x.Y, stack, pk)
		if !ok1 || !ok2 {
			return nil, false
		}
		var out []auditValue
		for _, lv := range l {
			for _, rv := range r {
				out = append(out, auditValue{lv.s + rv.s, x.Pos()})
			}
		}
		a.markComposed(stack, pk, out)
		return out, true
	case *ast.SelectorExpr:
		// A struct parameter's field (RecordAudit's e.Action) makes the function a sink on that field.
		if id, ok := x.X.(*ast.Ident); ok {
			for i := len(stack) - 1; i >= 0; i-- {
				if p := paramIndex(stack[i], id.Name); p >= 0 {
					a.addSink(stack, i, p, x.Sel.Name, pk)
					return nil, true
				}
			}
			// pkg.Const from another package.
			var hits []auditValue
			n := 0
			for _, other := range a.pkgs {
				if other.name != id.Name {
					continue
				}
				if c, ok := other.consts[x.Sel.Name]; ok {
					n++
					vals, ok := a.resolve(c, nil, other)
					if !ok {
						return nil, false
					}
					for _, v := range vals {
						hits = append(hits, auditValue{v.s, x.Pos()})
					}
				}
			}
			if n == 1 {
				return hits, true
			}
		}
		a.fail(x.Pos(), "an audit action read from a selector the guard cannot resolve")
		return nil, false
	case *ast.Ident:
		for i := len(stack) - 1; i >= 0; i-- {
			assigns := assignmentsTo(stack[i], x.Name)
			p := paramIndex(stack[i], x.Name)
			if len(assigns) == 0 && p < 0 {
				continue
			}
			var out []auditValue
			for _, rhs := range assigns {
				if rhs == nil {
					a.fail(x.Pos(), "an audit action variable %q assigned from a multi-value expression", x.Name)
					return nil, false
				}
				vals, ok := a.resolve(rhs, stack, pk)
				if !ok {
					return nil, false
				}
				out = append(out, vals...)
			}
			if p >= 0 {
				a.addSink(stack, i, p, "", pk)
			}
			if len(assigns) > 1 {
				a.markComposed(stack, pk, out)
			}
			return out, true
		}
		if c, ok := pk.consts[x.Name]; ok {
			vals, ok := a.resolve(c, nil, pk)
			if !ok {
				return nil, false
			}
			out := make([]auditValue, len(vals))
			for i, v := range vals {
				out[i] = auditValue{v.s, x.Pos()}
			}
			return out, true
		}
		a.fail(x.Pos(), "an audit action %q that is neither a constant, a local assignment nor a parameter", x.Name)
		return nil, false
	}
	a.fail(e.Pos(), "an audit action expression of type %T the guard cannot resolve", e)
	return nil, false
}

func (a *auditAnalyzer) markComposed(stack []ast.Node, pk *auditPkg, vals []auditValue) {
	if len(stack) == 0 {
		return
	}
	key := pk.dir + "." + stack[0].(*ast.FuncDecl).Name.Name
	if a.composed[key] == nil {
		a.composed[key] = map[string]bool{}
	}
	for _, v := range vals {
		a.composed[key][v.s] = true
	}
}

// assignmentsTo returns the right-hand sides assigned to name in fn's own body (nil for an assignment
// whose value cannot be paired with the name, such as a multi-value call or a range clause).
func assignmentsTo(fn ast.Node, name string) []ast.Expr {
	var body *ast.BlockStmt
	switch f := fn.(type) {
	case *ast.FuncDecl:
		body = f.Body
	case *ast.FuncLit:
		body = f.Body
	}
	if body == nil {
		return nil
	}
	var out []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.FuncLit:
			return false // a nested closure's assignments are its own
		case *ast.AssignStmt:
			for i, l := range s.Lhs {
				if id, ok := l.(*ast.Ident); ok && id.Name == name {
					if len(s.Lhs) == len(s.Rhs) {
						out = append(out, s.Rhs[i])
					} else {
						out = append(out, nil)
					}
				}
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				if id.Name == name {
					if i < len(s.Values) {
						out = append(out, s.Values[i])
					} else {
						out = append(out, nil)
					}
				}
			}
		case *ast.RangeStmt:
			for _, k := range []ast.Expr{s.Key, s.Value} {
				if id, ok := k.(*ast.Ident); ok && id.Name == name {
					out = append(out, nil)
				}
			}
		}
		return true
	})
	return out
}

func paramIndex(fn ast.Node, name string) int {
	var ft *ast.FuncType
	switch f := fn.(type) {
	case *ast.FuncDecl:
		ft = f.Type
	case *ast.FuncLit:
		ft = f.Type
	}
	i := 0
	for _, fld := range ft.Params.List {
		if len(fld.Names) == 0 {
			i++
			continue
		}
		for _, n := range fld.Names {
			if n.Name == name {
				return i
			}
			i++
		}
	}
	return -1
}

func (a *auditAnalyzer) addSink(stack []ast.Node, i, param int, field string, pk *auditPkg) {
	decl := stack[0].(*ast.FuncDecl)
	s := auditSink{fn: stack[i], param: param, field: field, pkg: pk, decl: decl}
	if lit, ok := stack[i].(*ast.FuncLit); ok {
		s.bind = closureName(decl, lit)
		if s.bind == "" {
			a.fail(lit.Pos(), "an audit action is a parameter of a closure that is not bound to a variable")
			return
		}
	}
	key := fmt.Sprintf("%p/%d/%s", stack[i], param, field)
	if a.seen[key] {
		return
	}
	a.seen[key] = true
	a.sinks = append(a.sinks, s)
}

func closureName(decl *ast.FuncDecl, lit *ast.FuncLit) string {
	name := ""
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if s, ok := n.(*ast.AssignStmt); ok && len(s.Lhs) == len(s.Rhs) {
			for i, r := range s.Rhs {
				if r == lit {
					if id, ok := s.Lhs[i].(*ast.Ident); ok {
						name = id.Name
					}
				}
			}
		}
		return name == ""
	})
	return name
}

// expand resolves the action argument at every call site of a sink, and refuses a sink used as a value.
func (a *auditAnalyzer) expand(s auditSink) {
	matches := func(cs callSite, fun ast.Expr) bool {
		switch fn := s.fn.(type) {
		case *ast.FuncLit:
			id, ok := fun.(*ast.Ident)
			return ok && id.Name == s.bind && len(cs.stack) > 0 && cs.stack[0] == s.decl
		case *ast.FuncDecl:
			name := fn.Name.Name
			if fn.Recv != nil { // a method: any call of that method name, in any package
				sel, ok := fun.(*ast.SelectorExpr)
				return ok && sel.Sel.Name == name
			}
			if id, ok := fun.(*ast.Ident); ok {
				return id.Name == name && cs.pkg == s.pkg
			}
			if sel, ok := fun.(*ast.SelectorExpr); ok {
				x, ok := sel.X.(*ast.Ident)
				return ok && sel.Sel.Name == name && x.Name == s.pkg.name && cs.pkg != s.pkg
			}
		}
		return false
	}
	name := s.bind
	if fd, ok := s.fn.(*ast.FuncDecl); ok {
		name = fd.Name.Name
	}
	n := 0
	callFuns := map[ast.Expr]bool{}
	for _, cs := range a.calls {
		if !matches(cs, cs.call.Fun) {
			continue
		}
		callFuns[cs.call.Fun] = true
		n++
		if s.param >= len(cs.call.Args) || cs.call.Ellipsis.IsValid() {
			a.fail(cs.call.Pos(), "a call of audit sink %s whose action argument the guard cannot see", name)
			continue
		}
		arg := cs.call.Args[s.param]
		if s.field == "" {
			a.resolveInto(arg, cs.stack, cs.pkg)
			continue
		}
		if u, ok := arg.(*ast.UnaryExpr); ok && u.Op == token.AND {
			arg = u.X
		}
		cl, ok := arg.(*ast.CompositeLit)
		if !ok {
			a.fail(arg.Pos(), "a call of audit sink %s whose argument is not a struct literal", name)
			continue
		}
		var val ast.Expr
		for _, el := range cl.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == s.field {
					val = kv.Value
				}
			}
		}
		if val == nil {
			a.fail(cl.Pos(), "a call of audit sink %s without its %s field", name, s.field)
			continue
		}
		a.resolveInto(val, cs.stack, cs.pkg)
	}
	if n == 0 {
		a.fail(s.fn.Pos(), "audit sink %s has no call site the guard can find", name)
	}
	// The same name in a non-call position (a method value, a function passed along) is a door the
	// guard does not follow.
	for _, pk := range a.pkgs {
		for _, f := range pk.files {
			ast.Inspect(f, func(node ast.Node) bool {
				var expr ast.Expr
				switch x := node.(type) {
				case *ast.SelectorExpr:
					if x.Sel.Name == name {
						expr = x
					}
				case *ast.Ident:
					if x.Name == name {
						expr = x
					}
				default:
					return true
				}
				if expr == nil || callFuns[expr] {
					return true
				}
				if !a.isValueUse(pk, f, expr, s) {
					return true
				}
				a.fail(expr.Pos(), "audit sink %s used as a value", name)
				return true
			})
		}
	}
}

// isValueUse reports whether expr names the sink outside a call: the declaration's own name, the
// closure's binding, a selector's Sel half and unrelated identifiers of the same spelling are not.
func (a *auditAnalyzer) isValueUse(pk *auditPkg, f *ast.File, expr ast.Expr, s auditSink) bool {
	switch fn := s.fn.(type) {
	case *ast.FuncDecl:
		if fn.Recv != nil { // a method: any selector of its name outside a call is a method value
			_, ok := expr.(*ast.SelectorExpr)
			return ok
		}
		id, ok := expr.(*ast.Ident)
		if ok {
			return pk == s.pkg && id != fn.Name && !isSelectorSel(f, id) && !isKeyOrField(f, id)
		}
		sel := expr.(*ast.SelectorExpr)
		x, ok := sel.X.(*ast.Ident)
		return ok && x.Name == s.pkg.name && pk != s.pkg
	case *ast.FuncLit:
		id, ok := expr.(*ast.Ident)
		if !ok || pk != s.pkg {
			return false
		}
		if !(s.decl.Pos() <= id.Pos() && id.End() <= s.decl.End()) {
			return false
		}
		if isSelectorSel(f, id) || isKeyOrField(f, id) {
			return false
		}
		// The binding itself (`audit := func…`) is not a use.
		bound := false
		ast.Inspect(s.decl.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok {
				for _, l := range as.Lhs {
					if l == id {
						bound = true
					}
				}
			}
			return !bound
		})
		return !bound
	}
	return false
}

func isSelectorSel(f *ast.File, id *ast.Ident) bool {
	hit := false
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel == id {
			hit = true
		}
		return !hit
	})
	return hit
}

func isKeyOrField(f *ast.File, id *ast.Ident) bool {
	hit := false
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if x.Key == id {
				hit = true
			}
		case *ast.Field:
			for _, nm := range x.Names {
				if nm == id {
					hit = true
				}
			}
		}
		return !hit
	})
	return hit
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func equalSetMaps(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		bs := append([]string(nil), bv...)
		sort.Strings(bs)
		for i := range av {
			if av[i] != bs[i] {
				return false
			}
		}
	}
	return true
}
