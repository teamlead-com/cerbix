package store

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

// iter-0230 F22 (iter-0229 item 22, D-0295): auditIncidentFixture created its organization and
// project with `org, _ := st.CreateOrganization(…)`, so a failed fixture surfaced later as a
// nil-id failure somewhere else — a foreign-key error naming an empty uuid, read as a defect of the
// code under test. A fixture — a function of this package's tests that is not itself a test and is
// handed a *testing.T, testing.TB or *testing.B, so it can stop — may not discard the error of a
// store method: it stops at once with the cause. A function with nothing to stop with (an adapter
// implementing an interface whose method returns no error) is not a fixture.
//
// A store method is a method of *Store, declared in this package's non-test files, whose last result
// is an error. A call discards it when it is the right side of an assignment whose last left side is
// `_`, or a statement of its own whose results are dropped. A call in a deferred or cleanup closure
// is still a call of the fixture: it is reported too.

func TestNoFixtureDiscardsAStoreError(t *testing.T) {
	methods, err := storeErrorMethods(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(methods) < 200 {
		t.Fatalf("found %d store methods returning an error, want the whole package (is the tree where the guard expects it?)", len(methods))
	}
	tests, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, path := range tests {
		f, err := fixturesDiscardingStoreErrors(path, nil, methods)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, f...)
	}
	sort.Strings(found)
	for _, f := range found {
		t.Errorf("%s — a fixture must stop with the cause (t.Fatalf) instead of handing a zero value on", f)
	}
}

// storeErrorMethods names the methods of *Store (or Store) declared in dir's non-test files whose
// last result is an error.
func storeErrorMethods(dir string) (map[string]bool, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	fset := token.NewFileSet()
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 || fn.Type.Results == nil {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			if id, ok := recv.(*ast.Ident); !ok || id.Name != "Store" {
				continue
			}
			res := fn.Type.Results.List
			if id, ok := res[len(res)-1].Type.(*ast.Ident); ok && id.Name == "error" {
				out[fn.Name.Name] = true
			}
		}
	}
	return out, nil
}

// fixturesDiscardingStoreErrors reports, in one test file (src overrides reading it), each store
// method call of a fixture whose error is discarded.
func fixturesDiscardingStoreErrors(path string, src []byte, methods map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	var f *ast.File
	var err error
	if src != nil {
		f, err = parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	} else {
		f, err = parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	}
	if err != nil {
		return nil, err
	}
	storeCall := func(e ast.Expr) (string, bool) {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return "", false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || !methods[sel.Sel.Name] {
			return "", false
		}
		return sel.Sel.Name, true
	}
	var out []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || isTestEntry(fn) || !handedT(fn) {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				if len(s.Rhs) != 1 {
					return true
				}
				name, ok := storeCall(s.Rhs[0])
				if !ok {
					return true
				}
				if last, ok := s.Lhs[len(s.Lhs)-1].(*ast.Ident); ok && last.Name == "_" {
					out = append(out, fmt.Sprintf("%s: %s discards the error of %s",
						fset.Position(s.Pos()), fn.Name.Name, name))
				}
			case *ast.ExprStmt:
				if name, ok := storeCall(s.X); ok {
					out = append(out, fmt.Sprintf("%s: %s drops the error of %s",
						fset.Position(s.Pos()), fn.Name.Name, name))
				}
			}
			return true
		})
	}
	return out, nil
}

// isTestEntry: a function the test runner calls itself — a test, a benchmark, a fuzz target, an
// example or TestMain. Everything else in a test file is a fixture or a helper.
func isTestEntry(fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return false
	}
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if strings.HasPrefix(fn.Name.Name, prefix) {
			return true
		}
	}
	return false
}

// handedT: one of fn's parameters is a *testing.T, a testing.TB or a *testing.B.
func handedT(fn *ast.FuncDecl) bool {
	for _, field := range fn.Type.Params.List {
		typ := field.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		sel, ok := typ.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "testing" &&
			(sel.Sel.Name == "T" || sel.Sel.Name == "TB" || sel.Sel.Name == "B") {
			return true
		}
	}
	return false
}

// The guard sees each shape it claims to, and leaves alone the ones it claims to allow.
func TestTheFixtureErrorRuleSeesEachShape(t *testing.T) {
	const src = `package x

func fixtureDiscards(t *testing.T) {
	org, _ := st.CreateOrganization(ctx, "a", "A")
	_ = org
}

func fixtureAssignsDiscard(t *testing.T) {
	var p domain.Project
	p, _ = st.CreateProject(ctx, "o", "p", "P")
	_ = p
}

func fixtureDropsAll(t *testing.T) {
	st.CreateOrganization(ctx, "a", "A")
}

func fixtureBlanksOnlyResult(t *testing.T) {
	_ = st.DeleteStatusPage(ctx, "id")
}

func fixtureInACleanup(t *testing.T) {
	t.Cleanup(func() { _ = st.DeleteStatusPage(ctx, "id") })
}

func fixtureChecks(t *testing.T) {
	org, err := st.CreateOrganization(ctx, "a", "A")
	if err != nil {
		t.Fatal(err)
	}
	_ = org
}

func fixtureCallsSomethingElse(t *testing.T) {
	_ = tx.Rollback(ctx)
	rows.Close()
}

func (w world) methodFixture(tb testing.TB) {
	if got, _ := w.st.GetUserPhone(ctx, "u"); got == nil {
		tb.Fatal("none")
	}
}

func adapterWithNothingToStopWith() domain.TelephonySettings {
	ts, _ := st.GetTelephonySettings(context.Background())
	return ts
}

func TestAnEntryIsNotAFixture(t *testing.T) {
	org, _ := st.CreateOrganization(ctx, "a", "A")
	_ = org
}
`
	methods := map[string]bool{"CreateOrganization": true, "CreateProject": true, "DeleteStatusPage": true,
		"GetUserPhone": true, "GetTelephonySettings": true}
	found, err := fixturesDiscardingStoreErrors("shapes_test.go", []byte(src), methods)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, f := range found {
		got[strings.Fields(f)[1]]++
	}
	want := map[string]int{
		"fixtureDiscards": 1, "fixtureAssignsDiscard": 1, "fixtureDropsAll": 1, "fixtureBlanksOnlyResult": 1,
		"fixtureInACleanup": 1, "methodFixture": 1,
	}
	for name, n := range want {
		if got[name] != n {
			t.Errorf("%s: %d findings, want %d", name, got[name], n)
		}
	}
	for name, n := range got {
		if want[name] == 0 {
			t.Errorf("%s: %d findings, want none", name, n)
		}
	}
	if t.Failed() {
		t.Logf("findings:\n%s", strings.Join(found, "\n"))
	}
	if _, err := os.Stat("store.go"); err != nil {
		t.Fatalf("the guard reads this package's sources from its directory: %v", err)
	}
}
