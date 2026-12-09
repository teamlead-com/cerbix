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
// code under test. A fixture — a function of this package's tests that is handed a *testing.T,
// testing.TB or *testing.B, so it can stop — may not discard the error of a store method: it stops
// at once with the cause. A function with nothing to stop with (an adapter implementing an
// interface whose method returns no error) is not a fixture.
//
// iter-0232 item 31: a test, a benchmark or a fuzz target is held to the same rule. The guard
// exempted them, and 482 discards sat in Test* bodies (`org, _ := st.CreateOrganization(…)` in 154
// of them), each one the same nil-id failure waiting to be read as a product defect. There is no
// allow-list: a discard that is deliberate is written as a check of the error the test expects.
//
// iter-0232 round 2 item 22: the tests' own helpers are held to it too. `u, _ := upsertHuman(…)` (17
// calls) and `mon, _ := st.CreateMonitor(…)` — a *Store bridge export_test.go declares, so the scan
// of the non-test files never saw it (26 calls) — handed on the same zero value; 48 discards in all.
//
// A store method is a method of *Store, declared in this package's non-test files, whose last result
// is an error. A test helper is a function or method declared in this package's test files whose last
// result is an error (testErrorHelpers says which methods count). A call discards it when it is the right side of an assignment whose last left side is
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
	helpers, err := testErrorHelpersOf(tests, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(helpers.funcs)+len(helpers.methods) < 50 {
		t.Fatalf("found %d test helpers returning an error, want the whole package's", len(helpers.funcs)+len(helpers.methods))
	}
	var found []string
	for _, path := range tests {
		f, err := fixturesDiscardingStoreErrors(path, nil, methods, helpers)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, f...)
	}
	sort.Strings(found)
	for _, f := range found {
		t.Errorf("%s — a test or fixture must stop with the cause (t.Fatalf) instead of handing a zero value on", f)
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

// testErrorHelpers are the functions and the methods declared in this package's test files whose
// last result is an error: the tests' own helpers, and the *Store bridges export_test.go declares
// for fixtures (iter-0232 round 2 item 22). A discard of their error is the same nil-id failure as
// a discarded store error, one call further away.
type testErrorHelpers struct {
	funcs   map[string]bool // plain functions, called by name
	methods map[string]bool // methods, called through a selector
}

// testErrorHelpersOf reads the test files at paths (srcs, when given, overrides reading them).
func testErrorHelpersOf(paths []string, srcs map[string][]byte) (testErrorHelpers, error) {
	h := testErrorHelpers{funcs: map[string]bool{}, methods: map[string]bool{}}
	fset := token.NewFileSet()
	for _, p := range paths {
		var src any
		if srcs != nil {
			src = srcs[p]
		}
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			return h, err
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Type.Results == nil {
				continue
			}
			res := fn.Type.Results.List
			if id, ok := res[len(res)-1].Type.(*ast.Ident); !ok || id.Name != "error" {
				continue
			}
			if fn.Recv == nil {
				h.funcs[fn.Name.Name] = true
				continue
			}
			// A method is told from another type's by its name alone (the guard reads no types): a
			// method of Store (export_test.go's bridges, CreateMonitor among them) counts, and so does
			// an unexported one, a helper of a test's own world. An exported method of any other test
			// type implements an interface — a fake's Exec, Commit, Write — and shares its name with
			// the methods of pgx, io and the rest, so it is not one.
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			if id, ok := recv.(*ast.Ident); (ok && id.Name == "Store") || !ast.IsExported(fn.Name.Name) {
				h.methods[fn.Name.Name] = true
			}
		}
	}
	return h, nil
}

// fixturesDiscardingStoreErrors reports, in one test file (src overrides reading it), each call of a
// store method or of a test helper (helpers) by a fixture or a test whose error is discarded.
func fixturesDiscardingStoreErrors(path string, src []byte, methods map[string]bool, helpers testErrorHelpers) ([]string, error) {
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
		switch fun := c.Fun.(type) {
		case *ast.Ident:
			if helpers.funcs[fun.Name] {
				return "the test helper " + fun.Name, true
			}
		case *ast.SelectorExpr:
			if methods[fun.Sel.Name] {
				return fun.Sel.Name, true
			}
			if helpers.methods[fun.Sel.Name] {
				return "the test helper " + fun.Sel.Name, true
			}
		}
		return "", false
	}
	var out []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !handedT(fn) {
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

func TestAnEntryDiscards(t *testing.T) {
	org, _ := st.CreateOrganization(ctx, "a", "A")
	_ = org
}

func TestAnEntryDiscardsInAnIfInit(t *testing.T) {
	if got, _ := st.GetUserPhone(ctx, "u"); got == nil {
		t.Fatal("none")
	}
}

func TestASubtestDiscards(t *testing.T) {
	t.Run("x", func(t *testing.T) { st.CreateOrganization(ctx, "a", "A") })
}

func BenchmarkAnEntryDiscards(b *testing.B) {
	_ = st.DeleteStatusPage(ctx, "id")
}

func TestAnEntryChecks(t *testing.T) {
	if got, err := st.GetUserPhone(ctx, "u"); err != nil {
		t.Fatal(err)
	} else if got == nil {
		t.Fatal("none")
	}
}

func ExampleHasNothingToStopWith() {
	org, _ := st.CreateOrganization(ctx, "a", "A")
	_ = org
}

func upsertPerson(ctx context.Context, st *store.Store, sub string) (domain.User, error) { return domain.User{}, nil }

func (s *Store) CreateBridge(ctx context.Context, m domain.Monitor) (domain.Monitor, error) { return m, nil }

func (w world) seedRow(t *testing.T) (string, error) { return "", nil }

func (f *fakeTx) Exec(ctx context.Context, sql string) (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }

func TestAHelperDiscards(t *testing.T) {
	u, _ := upsertPerson(ctx, st, "a")
	_ = u
}

func TestABridgeDiscards(t *testing.T) {
	m, _ := st.CreateBridge(ctx, domain.Monitor{})
	_ = m
}

func TestAWorldHelperDropsAll(t *testing.T) {
	w.seedRow(t)
}

func TestAHelperChecks(t *testing.T) {
	if _, err := upsertPerson(ctx, st, "a"); err != nil {
		t.Fatal(err)
	}
}

func TestAPgxExecIsNotAHelper(t *testing.T) {
	_, _ = pool.Exec(ctx, "SELECT 1")
}
`
	methods := map[string]bool{"CreateOrganization": true, "CreateProject": true, "DeleteStatusPage": true,
		"GetUserPhone": true, "GetTelephonySettings": true}
	helpers, err := testErrorHelpersOf([]string{"shapes_test.go"}, map[string][]byte{"shapes_test.go": []byte(src)})
	if err != nil {
		t.Fatal(err)
	}
	found, err := fixturesDiscardingStoreErrors("shapes_test.go", []byte(src), methods, helpers)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, f := range found {
		got[strings.Fields(f)[1]]++
	}
	want := map[string]int{
		"fixtureDiscards": 1, "fixtureAssignsDiscard": 1, "fixtureDropsAll": 1, "fixtureBlanksOnlyResult": 1,
		"fixtureInACleanup": 1, "methodFixture": 1, "TestAnEntryDiscards": 1, "TestAnEntryDiscardsInAnIfInit": 1,
		"TestASubtestDiscards": 1, "BenchmarkAnEntryDiscards": 1,
		"TestAHelperDiscards": 1, "TestABridgeDiscards": 1, "TestAWorldHelperDropsAll": 1,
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
