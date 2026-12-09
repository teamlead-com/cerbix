package api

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
	"sort"
	"strconv"
	"strings"
	"testing"
)

// iter-0232 round 3 (D-0297), the guard item 19 of round 2 described and did not write: refusalText
// answers a typed refusal with the named error's sentence followed by the detail its maker attached
// right after it — so every place in the product that wraps one of those named errors must attach
// values only. After the named error a wrap may carry no error value (an `err`, an error's .Error()
// text), no second %w, and no errors.Join may hold the named error at all: any of them would put a
// layer's text — the database's, a broker's — into a 400's body.
//
// The named errors are read from the source, as every argument after the first of a refusalText
// call in this package, so one added later is guarded without touching this file. The wraps are
// found in every non-test file of the module and judged by their types (go/types, with the export
// data `go list -export` gives), not by the names of their variables.

const modulePath = "github.com/teamlead-com/cerbix"

// guardedNamedErrors reads the named errors refusalText renders: "<package path>.<name>" of every
// argument after the first of each refusalText call in this package.
func guardedNamedErrors(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		imports := map[string]string{}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			alias := p[strings.LastIndex(p, "/")+1:]
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			imports[alias] = p
		}
		full, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(full, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "refusalText" {
				return true
			}
			for _, a := range call.Args[1:] {
				switch a := a.(type) {
				case *ast.SelectorExpr:
					x, _ := a.X.(*ast.Ident)
					if x == nil || imports[x.Name] == "" {
						t.Fatalf("%s: refusalText is passed %s, which this guard cannot place", fset.Position(a.Pos()), types.ExprString(a))
					}
					out[imports[x.Name]+"."+a.Sel.Name] = true
				case *ast.Ident:
					out[modulePath+"/internal/api."+a.Name] = true
				default:
					t.Fatalf("%s: refusalText is passed %s, which is not a named error", fset.Position(a.Pos()), types.ExprString(a))
				}
			}
			return true
		})
	}
	if len(out) < 10 {
		t.Fatalf("read %d named errors from the refusalText calls, want every one (10 or more)", len(out))
	}
	return out
}

// exportImporter imports a package from the export data `go list -export` names for it.
type exportImporter struct {
	fset    *token.FileSet
	exports map[string]string
	gc      types.ImporterFrom
}

func newExportImporter(t *testing.T, fset *token.FileSet, pkgs []string) *exportImporter {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-export", "-deps", "-f", "{{.ImportPath}} {{.Export}}"}, pkgs...)...)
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
	imp := &exportImporter{fset: fset, exports: exports}
	imp.gc = importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		f, ok := imp.exports[path]
		if !ok || f == "" {
			return nil, os.ErrNotExist
		}
		return os.Open(f)
	}).(types.ImporterFrom)
	return imp
}

func (i *exportImporter) Import(path string) (*types.Package, error) { return i.gc.Import(path) }

// wrapViolation is one place a named error is wrapped with something that is not a value.
type wrapViolation struct{ pos, what string }

// namedErrorOf reports the named error ("<package path>.<name>") an expression denotes, if any.
func namedErrorOf(info *types.Info, e ast.Expr) string {
	var id *ast.Ident
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	default:
		return ""
	}
	v, ok := info.Uses[id].(*types.Var)
	if !ok || v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
		return ""
	}
	return v.Pkg().Path() + "." + v.Name()
}

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// carriesAnError reports what in an argument is an error or an error's text: a value whose type
// is an error, a call of an error's Error method anywhere inside it, or a variable an error's text
// was saved in before (saved, from savedErrorTexts).
func carriesAnError(info *types.Info, e ast.Expr, saved map[*types.Var]bool) string {
	found := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		x, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		if id, ok := x.(*ast.Ident); ok {
			if v, ok := info.Uses[id].(*types.Var); ok && saved[v] {
				found = "an error's text saved in " + id.Name
				return false
			}
		}
		if tv, ok := info.Types[x]; ok && tv.IsValue() && tv.Type != nil && !types.Identical(tv.Type, types.Typ[types.UntypedNil]) &&
			types.Implements(tv.Type, errorType) {
			found = "an error value " + types.ExprString(x)
			return false
		}
		if call, ok := x.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(call.Args) == 0 {
				found = "an error's text " + types.ExprString(x)
				return false
			}
		}
		return true
	})
	return found
}

// savedErrorTexts are the variables of a file an error's text is saved in (iter-0232 round 4 item
// 22): one assigned or declared with an expression that carries an error (carriesAnError) — an
// err.Error(), a string built from one, another such variable — and is not itself an error, which
// carriesAnError sees by its type. A fixed point, so a text copied through several variables is
// followed to the last.
func savedErrorTexts(info *types.Info, file *ast.File) map[*types.Var]bool {
	saved := map[*types.Var]bool{}
	varOf := func(e ast.Expr) *types.Var {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return nil
		}
		if v, ok := info.Defs[id].(*types.Var); ok {
			return v
		}
		v, _ := info.Uses[id].(*types.Var)
		return v
	}
	mark := func(lhs, rhs ast.Expr, changed *bool) {
		v := varOf(lhs)
		if v == nil || saved[v] || types.Implements(v.Type(), errorType) {
			return
		}
		if carriesAnError(info, rhs, saved) != "" {
			saved[v], *changed = true, true
		}
	}
	for changed := true; changed; {
		changed = false
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i := range n.Lhs {
						mark(n.Lhs[i], n.Rhs[i], &changed)
					}
				}
			case *ast.ValueSpec:
				if len(n.Names) == len(n.Values) {
					for i := range n.Names {
						mark(n.Names[i], n.Values[i], &changed)
					}
				}
			}
			return true
		})
	}
	return saved
}

// handedErrors are the parameters a named error is handed to (iter-0232 round 4 item 22): a helper
// that wraps its parameter wraps whatever its callers pass, so a parameter some call passes a named
// error to — directly or through another such parameter — is that named error inside the helper.
// And the variables one is saved in (iter-0232 round 5): `e := store.ErrConflict` makes e that named
// error wherever it is wrapped — a local variable, declared or assigned (in any branch), copied on, or
// one at package level.
type handedErrors struct {
	byVar map[*types.Var]handedError
	// byName holds the variables at package level by "<package path>.<name>": another package sees
	// such a variable through export data, as an object of its own.
	byName map[string]handedError
}

// packageLevel is "<package path>.<name>" of a variable declared at package level, "" otherwise.
func packageLevel(v *types.Var) string {
	if v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
		return ""
	}
	return v.Pkg().Path() + "." + v.Name()
}

type handedError struct{ named, via string }

// namedErrorIn is namedErrorOf, and a parameter a named error is handed to or a variable it is saved
// in.
func (h handedErrors) namedErrorIn(info *types.Info, e ast.Expr) (named, via string) {
	var id *ast.Ident
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	}
	if v, ok := info.Uses[id].(*types.Var); ok && id != nil {
		if got, ok := h.byVar[v]; ok {
			return got.named, got.via
		}
		if got, ok := h.byName[packageLevel(v)]; ok {
			return got.named, got.via
		}
	}
	return namedErrorOf(info, e), ""
}

// typedFile is one parsed file and the type information of its package.
type typedFile struct {
	file *ast.File
	info *types.Info
}

// findHandedErrors follows every named error into the parameters it is passed to, across the
// packages checked: a call's callee is named by its full name, which is the same whether the caller
// saw it from source or from export data.
func findHandedErrors(files []typedFile, named map[string]bool) handedErrors {
	type param struct {
		v   *types.Var
		via string
	}
	params := map[string]param{} // "<callee full name>#<index>"
	for _, tf := range files {
		for _, decl := range tf.file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			fn, ok := tf.info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			sig := fn.Type().(*types.Signature)
			for i := 0; i < sig.Params().Len(); i++ {
				pv := sig.Params().At(i)
				params[fn.FullName()+"#"+strconv.Itoa(i)] = param{pv, "handed to " + fd.Name.Name + " as " + pv.Name()}
			}
		}
	}
	h := handedErrors{byVar: map[*types.Var]handedError{}, byName: map[string]handedError{}}
	for changed := true; changed; {
		changed = false
		for _, tf := range files {
			// save marks the variable lhs as the named error rhs is, if it is one.
			save := func(lhs, rhs ast.Expr) {
				id, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					return
				}
				v, ok := tf.info.Defs[id].(*types.Var)
				if !ok {
					v, ok = tf.info.Uses[id].(*types.Var)
				}
				if !ok || named[packageLevel(v)] {
					return // a named error defined as another is one of its own
				}
				if ne, _ := h.namedErrorIn(tf.info, rhs); named[ne] {
					if _, seen := h.byVar[v]; !seen {
						h.byVar[v] = handedError{ne, "saved in " + id.Name}
						if pl := packageLevel(v); pl != "" {
							h.byName[pl] = h.byVar[v]
						}
						changed = true
					}
				}
			}
			ast.Inspect(tf.file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					if len(n.Lhs) == len(n.Rhs) {
						for i := range n.Lhs {
							save(n.Lhs[i], n.Rhs[i])
						}
					}
					return true
				case *ast.ValueSpec:
					if len(n.Names) == len(n.Values) {
						for i := range n.Names {
							save(n.Names[i], n.Values[i])
						}
					}
					return true
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var id *ast.Ident
				switch f := ast.Unparen(call.Fun).(type) {
				case *ast.Ident:
					id = f
				case *ast.SelectorExpr:
					id = f.Sel
				}
				fn, ok := tf.info.Uses[id].(*types.Func)
				if id == nil || !ok {
					return true
				}
				sig := fn.Type().(*types.Signature)
				for i, a := range call.Args {
					ne, _ := h.namedErrorIn(tf.info, a)
					if !named[ne] {
						continue
					}
					at := i
					if sig.Variadic() && at >= sig.Params().Len()-1 {
						at = sig.Params().Len() - 1
					}
					p, ok := params[fn.FullName()+"#"+strconv.Itoa(at)]
					if !ok {
						continue
					}
					if _, seen := h.byVar[p.v]; !seen {
						h.byVar[p.v] = handedError{ne, p.via}
						changed = true
					}
				}
				return true
			})
		}
	}
	return h
}

// isPkgFunc reports whether call calls the function name of the package path.
func isPkgFunc(info *types.Info, call *ast.CallExpr, path, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == path
}

// checkNamedErrorWraps judges every fmt.Errorf and errors.Join of a file that holds a named error —
// itself, or through a parameter it was handed to (handed).
func checkNamedErrorWraps(fset *token.FileSet, info *types.Info, file *ast.File, named map[string]bool,
	handed handedErrors) []wrapViolation {
	var out []wrapViolation
	saved := savedErrorTexts(info, file)
	label := func(ne, via string) string {
		if via != "" {
			return ne + " (" + via + ")"
		}
		return ne
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pos := fset.Position(call.Pos())
		rel := pos.String()
		if i := strings.Index(rel, "internal/"); i >= 0 {
			rel = rel[i:]
		} else if i := strings.Index(rel, "cmd/"); i >= 0 {
			rel = rel[i:]
		}
		switch {
		case isPkgFunc(info, call, "errors", "Join"):
			for _, a := range call.Args {
				if ne, via := handed.namedErrorIn(info, a); named[ne] {
					out = append(out, wrapViolation{rel, "errors.Join holds " + label(ne, via)})
				}
			}
		case isPkgFunc(info, call, "fmt", "Errorf"):
			at := -1
			for i, a := range call.Args[1:] {
				if ne, _ := handed.namedErrorIn(info, a); named[ne] {
					at = i + 1
					break
				}
			}
			if at < 0 {
				return true
			}
			ne := label(handed.namedErrorIn(info, call.Args[at]))
			tv := info.Types[call.Args[0]]
			if tv.Value == nil || tv.Value.Kind() != constant.String {
				out = append(out, wrapViolation{rel, "wraps " + ne + " with a format that is not a constant"})
				return true
			}
			format := constant.StringVal(tv.Value)
			if c := strings.Count(format, "%w"); c != 1 {
				out = append(out, wrapViolation{rel, "wraps " + ne + " with " + strconv.Itoa(c) + " %w verbs"})
			}
			for _, a := range call.Args[at+1:] {
				if what := carriesAnError(info, a, saved); what != "" {
					out = append(out, wrapViolation{rel, "wraps " + ne + " followed by " + what})
				}
			}
		}
		return true
	})
	return out
}

// TestNamedErrorsRefusalTextRendersAreWrappedWithValuesOnly is the guard.
func TestNamedErrorsRefusalTextRendersAreWrappedWithValuesOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the module's packages")
	}
	named := guardedNamedErrors(t)
	violations, wraps := scanNamedErrorWraps(t, named, nil)
	for _, v := range violations {
		t.Errorf("%s: %s — only values may follow the named error a refusal's body is made of", v.pos, v.what)
	}
	if len(wraps) < 10 {
		t.Errorf("found %d wraps of the named errors, want every one (10 or more): the scan went blind", len(wraps))
	}
	t.Logf("%d named errors; %d wraps of them, %d violations:\n%s", len(named), len(wraps), len(violations), strings.Join(wraps, "\n"))
}

// TestTheWrapGuardCatchesEachKindOfViolation plants each forbidden wrap in a package of its own and
// holds the guard to finding it.
func TestTheWrapGuardCatchesEachKindOfViolation(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the module's packages")
	}
	named := guardedNamedErrors(t)
	planted := `package planted

import (
	"errors"
	"fmt"

	"github.com/teamlead-com/cerbix/internal/store"
)

func values(id string, n int) error { return fmt.Errorf("%w: %s (%d)", store.ErrStatusRegression, id, n) }

func anErr(err error) error { return fmt.Errorf("%w: %v", store.ErrStatusRegression, err) }

func itsText(err error) error { return fmt.Errorf("%w: %s", store.ErrConflict, "x: "+err.Error()) }

func twoW(err error) error { return fmt.Errorf("%w: %w", store.ErrConflict, err) }

func joined(err error) error { return errors.Join(store.ErrConflict, err) }

func notLiteral(f string) error { return fmt.Errorf(f, store.ErrConflict) }
`
	violations, wraps := scanNamedErrorWraps(t, named, map[string]string{"planted.go": planted})
	var got []string
	for _, v := range violations {
		if strings.HasPrefix(v.pos, "planted.go:") {
			got = append(got, v.pos[:strings.Index(v.pos[len("planted.go:"):], ":")+len("planted.go:")]+" "+v.what)
		}
	}
	sort.Strings(got)
	want := []string{
		"planted.go:12 wraps github.com/teamlead-com/cerbix/internal/store.ErrStatusRegression followed by an error value err",
		"planted.go:14 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict followed by an error's text err.Error()",
		"planted.go:16 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict followed by an error value err",
		"planted.go:16 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict with 2 %w verbs",
		"planted.go:18 errors.Join holds github.com/teamlead-com/cerbix/internal/store.ErrConflict",
		"planted.go:20 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict with a format that is not a constant",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the guard found in the planted package:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(wraps) == 0 {
		t.Error("the planted package's wraps were not seen")
	}
}

// scanNamedErrorWraps type-checks every package of the module that wraps a named error — plus, when
// planted is given, one package of those files — and returns the violations and where each wrap is.
func scanNamedErrorWraps(t *testing.T, named map[string]bool, planted map[string]string) ([]wrapViolation, []string) {
	t.Helper()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	names := map[string]bool{}
	for ne := range named {
		names[ne[strings.LastIndex(ne, ".")+1:]] = true
	}
	// The packages to check: those with a non-test file that names one of the errors.
	dirs := map[string][]*ast.File{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			dirs[filepath.Dir(path)] = append(dirs[filepath.Dir(path)], f)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	mentions := func(files []*ast.File) bool {
		hit := false
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && names[id.Name] {
					hit = true
				}
				return !hit
			})
		}
		return hit
	}
	type pkg struct {
		path  string
		files []*ast.File
	}
	var pkgs []pkg
	for dir, files := range dirs {
		if !mentions(files) {
			continue
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			t.Fatal(err)
		}
		// One directory may hold a main package's files beside its build-tagged ones: keep the
		// package the directory is named by, whose files share a package clause.
		byName := map[string][]*ast.File{}
		for _, f := range files {
			byName[f.Name.Name] = append(byName[f.Name.Name], f)
		}
		for _, fs := range byName {
			pkgs = append(pkgs, pkg{modulePath + "/" + filepath.ToSlash(rel), fs})
		}
	}
	if planted != nil {
		var fs []*ast.File
		for name, src := range planted {
			f, err := parser.ParseFile(fset, name, src, 0)
			if err != nil {
				t.Fatal(err)
			}
			fs = append(fs, f)
		}
		pkgs = append(pkgs, pkg{"planted", fs})
	}
	var list []string
	for _, p := range pkgs {
		if p.path != "planted" {
			list = append(list, p.path)
		}
	}
	list = append(list, modulePath+"/internal/store")
	imp := newExportImporter(t, fset, list)
	var out []wrapViolation
	var wraps []string
	var typed []typedFile
	for _, p := range pkgs {
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{},
			Defs: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: imp, Error: func(error) {}}
		if _, err := conf.Check(p.path, fset, p.files, info); err != nil {
			// A wrap the checker could not type would go unseen: a package that does not check is the
			// guard gone blind, not a pass.
			t.Fatalf("type-check %s: %v", p.path, err)
		}
		for _, f := range p.files {
			typed = append(typed, typedFile{f, info})
		}
	}
	handed := findHandedErrors(typed, named)
	if planted == nil {
		var through []string
		for v, h := range handed.byVar {
			pos := fset.Position(v.Pos())
			rel, _ := filepath.Rel(root, pos.Filename)
			through = append(through, fmt.Sprintf("%s:%d %s ← %s", filepath.ToSlash(rel), pos.Line, h.via, h.named[strings.LastIndex(h.named, "/")+1:]))
		}
		sort.Strings(through)
		t.Logf("parameters a named error is handed to and variables it is saved in (%d):\n%s", len(through), strings.Join(through, "\n"))
	}
	for _, tf := range typed {
		info := tf.info
		for _, f := range []*ast.File{tf.file} {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if isPkgFunc(info, call, "fmt", "Errorf") || isPkgFunc(info, call, "errors", "Join") {
					for _, a := range call.Args {
						if ne := namedErrorOf(info, a); named[ne] {
							pos := fset.Position(call.Pos())
							rel, _ := filepath.Rel(root, pos.Filename)
							wraps = append(wraps, fmt.Sprintf("%s:%d %s", filepath.ToSlash(rel), pos.Line, ne[strings.LastIndex(ne, "/")+1:]))
							break
						}
					}
				}
				return true
			})
			out = append(out, checkNamedErrorWraps(fset, info, f, named, handed)...)
		}
	}
	return out, wraps
}

// iter-0232 round 4 item 22 (review P3-3): the guard sees a named error wrapped by a helper function
// it was handed to, and an error's text saved in a variable before the wrap.
func TestTheWrapGuardSeesThroughAHelperAndASavedText(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the module's packages")
	}
	named := guardedNamedErrors(t)
	planted := `package planted

import (
	"fmt"

	"github.com/teamlead-com/cerbix/internal/store"
)

func wrapWith(sentinel error, err error) error { return fmt.Errorf("%w: %v", sentinel, err) }

func viaHelper(err error) error { return wrapWith(store.ErrConflict, err) }

func wrapValue(sentinel error, id string) error { return fmt.Errorf("%w: %s", sentinel, id) }

func viaHelperWithAValue(id string) error { return wrapValue(store.ErrConflict, id) }

func savedText(err error) error {
	msg := err.Error()
	return fmt.Errorf("%w: %s", store.ErrConflict, msg)
}

func savedThenCopied(err error) error {
	var cause string
	cause = "cause: " + err.Error()
	detail := cause
	return fmt.Errorf("%w: %s", store.ErrStatusRegression, detail)
}

func savedValue(id string) error {
	detail := "id " + id
	return fmt.Errorf("%w: %s", store.ErrStatusRegression, detail)
}
`
	violations, _ := scanNamedErrorWraps(t, named, map[string]string{"planted.go": planted})
	var got []string
	for _, v := range violations {
		if strings.HasPrefix(v.pos, "planted.go:") {
			got = append(got, v.pos[:strings.Index(v.pos[len("planted.go:"):], ":")+len("planted.go:")]+" "+v.what)
		}
	}
	sort.Strings(got)
	want := []string{
		"planted.go:9 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict (handed to wrapWith as sentinel) followed by an error value err",
		"planted.go:19 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict followed by an error's text saved in msg",
		"planted.go:26 wraps github.com/teamlead-com/cerbix/internal/store.ErrStatusRegression followed by an error's text saved in detail",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the guard found in the planted package:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// iter-0232 round 5 (P3-2 point 3): the guard sees a named error through a variable it was saved in
// — a local one, declared or assigned, copied on, or one at package level — as it sees one handed to
// a helper's parameter.
func TestTheWrapGuardSeesThroughALocalAlias(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the module's packages")
	}
	named := guardedNamedErrors(t)
	planted := `package planted

import (
	"errors"
	"fmt"

	"github.com/teamlead-com/cerbix/internal/store"
)

func alias(err error) error {
	e := store.ErrConflict
	return fmt.Errorf("%w: %v", e, err)
}

func declaredThenCopied(err error) error {
	var sentinel = store.ErrStatusRegression
	copied := sentinel
	return fmt.Errorf("%w: %s", copied, err.Error())
}

func assignedInABranch(err error, conflict bool) error {
	var e error = errors.New("other")
	if conflict {
		e = store.ErrConflict
	}
	return fmt.Errorf("%w: %v", e, err)
}

func joined(err error) error {
	e := store.ErrConflict
	return errors.Join(e, err)
}

var packageAlias = store.ErrStatusRegression

func viaPackageAlias(err error) error { return fmt.Errorf("%w: %v", packageAlias, err) }

func aliasWithAValue(id string) error {
	e := store.ErrConflict
	return fmt.Errorf("%w: %s", e, id)
}
`
	violations, _ := scanNamedErrorWraps(t, named, map[string]string{"planted.go": planted})
	var got []string
	for _, v := range violations {
		if strings.HasPrefix(v.pos, "planted.go:") {
			got = append(got, v.pos[:strings.Index(v.pos[len("planted.go:"):], ":")+len("planted.go:")]+" "+v.what)
		}
	}
	sort.Strings(got)
	want := []string{
		"planted.go:12 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict (saved in e) followed by an error value err",
		"planted.go:18 wraps github.com/teamlead-com/cerbix/internal/store.ErrStatusRegression (saved in copied) followed by an error's text err.Error()",
		"planted.go:26 wraps github.com/teamlead-com/cerbix/internal/store.ErrConflict (saved in e) followed by an error value err",
		"planted.go:31 errors.Join holds github.com/teamlead-com/cerbix/internal/store.ErrConflict (saved in e)",
		"planted.go:36 wraps github.com/teamlead-com/cerbix/internal/store.ErrStatusRegression (saved in packageAlias) followed by an error value err",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the guard found in the planted package:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
