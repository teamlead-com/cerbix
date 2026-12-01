package store

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ── Holding a pooled connection in a test (iter-0229 F, D-0294) ─────────────────────────────────
//
// The store's Close (pgxpool.Pool.Close) waits until every connection it handed out is back. A
// test that stops — t.Fatal, t.FailNow, t.Skip, or a helper handed t — while it holds one never
// gives it back, so Close waits until the package timeout, and that timeout's panic names whatever
// test was running then. The helpers below register the release the moment the resource is won.
//
// They register it with t.Cleanup, which runs after the test's own defers. A test that closes its
// store with `defer st.Close()` rather than a Cleanup must release with a defer of its own instead:
// a Cleanup there would run after the Close it is meant to unblock.

// heldSession is a leader session whose release is already registered. Release is once-only, so
// the test may still release early (to prove the key contendable again); the registered release
// then does nothing.
type heldSession struct {
	*LeaderSession
	once sync.Once
}

func (h *heldSession) Release() { h.once.Do(h.LeaderSession.Release) }

// handOver: the code under test releases the session from here on (releaseProved does, proven or
// not), so the registered release must not touch it again.
func (h *heldSession) handOver() { h.once.Do(func() {}) }

// leaderSessionForTest is TryBecomeLeaderSession with the release registered in t.Cleanup when the
// session is won. On ok=false or an error nothing is held and the session is nil.
func leaderSessionForTest(t testing.TB, st *Store, ctx context.Context, key int64) (*heldSession, bool, error) {
	t.Helper()
	ls, ok, err := st.TryBecomeLeaderSession(ctx, key)
	if err != nil || !ok {
		return nil, ok, err
	}
	h := &heldSession{LeaderSession: ls}
	t.Cleanup(h.Release)
	return h, true, nil
}

// acquireForTest takes one pooled connection, released in t.Cleanup (pgxpool.Conn.Release is
// idempotent, so the test may still release it early).
func acquireForTest(t testing.TB, pool *pgxpool.Pool, ctx context.Context) *pgxpool.Conn {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(conn.Release)
	return conn
}

// beginForTest opens a transaction on db, rolled back in t.Cleanup unless the test ended it (a
// Rollback after Commit or Rollback is a no-op).
func beginForTest(t testing.TB, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, ctx context.Context) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// A test that stops (t.Fatal, t.FailNow, t.Skip, or a helper handed t) while it holds a pooled
// connection never gives that connection back: the leader session, the acquired connection, the
// open transaction or the unread rows keep it checked out, and the Cleanup that closes the store
// (pgxpool.Pool.Close) waits for it for ever. The package then dies at its timeout, and the panic
// names whichever test happened to be running, not the one that failed (iter-0227 item 16, D-0294).
//
// The rule this guard holds every test file of the module to: once a call has handed out such a
// resource, nothing that can stop the test may run before its release is registered — by a
// `defer` or a `t.Cleanup` that names it. The error check right after the call is exempt: on an
// error nothing is held. A resource handed back to the caller, or released on the next line, with
// nothing in between that can stop the test, is not a finding.
func TestNoTestHoldsAPooledConnectionAcrossAStop(t *testing.T) {
	for _, f := range scanTestFiles(t, pooledAcquisition) {
		t.Errorf("%s — register the release (defer or t.Cleanup) right after the acquisition: "+
			"a stop before it hangs the store's Close until the package timeout", f)
	}
}

// A raw connection — pgx.Connect, pgconn.Connect, sql.Open, sql.DB.Conn, a pool a test builds
// itself, a broker or socket dial — is no store's to close. A test that stops before it registered
// that Close does not hang anything, but the backend (or the broker connection) stays open until
// the test binary exits: a run that fails early leaves its sessions behind, holding locks and
// blocking the DROP DATABASE of the probe it was connected to (iter-0227 item 11, iter-0229 K,
// D-0294).
//
// The rule is the pooled one: once the call has returned a connection, nothing that can stop the
// test may run before its Close is registered by a `defer` or a `t.Cleanup` that names it (or a
// closure that does). A discarded connection (`_`) is a finding, and so is a `defer` closing a
// connection the function hands out (returned, or captured by a returned closure): the caller
// would receive it closed — such a helper registers t.Cleanup instead.
//
// TestMain and its helpers are held to the same rule (no `t` there, so only a Fatal can stop
// them; they return an exit code instead, and appmux's TestMain runs its body in a function so
// that its defers run before os.Exit).
func TestNoTestLeaksARawConnectionAcrossAStop(t *testing.T) {
	for _, f := range scanTestFiles(t, rawAcquisition) {
		t.Errorf("%s — register the Close (defer or t.Cleanup) right after the error check: "+
			"a stop before it leaves the backend open until the test binary exits", f)
	}
}

// The raw rule sees each shape it claims to, and leaves alone the ones it claims to allow: one
// function per shape, fed to the same scanner the guard runs over the module.
func TestTheRawConnectionRuleSeesEachShape(t *testing.T) {
	const src = `package x

func heldAcrossAStop(t *testing.T) {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
}

func heldAcrossAHelperGivenT(t *testing.T) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	migrate(t, db)
	defer db.Close()
}

func heldAcrossASkip(t *testing.T) {
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if short {
		t.Skip("short")
	}
	defer conn.Close()
}

func discarded(t *testing.T) {
	_, err := pgx.Connect(ctx, dsn)
	if err == nil {
		t.Error("connected")
	}
}

func deferClosedAndReturned(t *testing.T) *pgx.Conn {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	return c
}

func deferClosedAndCaptured(t *testing.T) func() {
	db := stdlib.OpenDB(cfg)
	defer db.Close()
	return func() { _, _ = db.Exec("SELECT 1") }
}

func noErrorResultHeldAcrossAStop(t *testing.T) {
	db := stdlib.OpenDB(cfg)
	if db == nil {
		t.Fatal("nil")
	}
	defer db.Close()
}

func registeredAtOnce(t *testing.T) {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
}

func helperRegistersCleanup(t *testing.T) *pgx.Conn {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	if _, err := c.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	return c
}

func closedThroughAnAlias(t *testing.T) {
	p, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	closeIt := func() { p.Close() }
	defer closeIt()
	t.Fatal("stop")
}

func closedOnSuccessInALoop(t *testing.T) {
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
			break
		}
		if i > 100 {
			t.Fatalf("no server: %v", err)
		}
	}
}

func mainWithoutT() int {
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 2
	}
	defer admin.Close(context.Background())
	return 0
}
`
	path := filepath.Join(t.TempDir(), "shapes_test.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := heldAcrossStop(path, rawAcquisition)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, []byte(src), 0)
	if err != nil {
		t.Fatal(err)
	}
	inFunc := func(finding string) string {
		for _, d := range f.Decls {
			fn := d.(*ast.FuncDecl)
			from, to := fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line
			for line := from; line <= to; line++ {
				if strings.HasPrefix(finding, fmt.Sprintf("%s:%d:", path, line)) {
					return fn.Name.Name
				}
			}
		}
		return "?"
	}
	got := map[string]int{}
	for _, fnd := range found {
		got[inFunc(fnd)]++
	}
	want := map[string]int{
		"heldAcrossAStop": 1, "heldAcrossAHelperGivenT": 1, "heldAcrossASkip": 1, "discarded": 1,
		"deferClosedAndReturned": 1, "deferClosedAndCaptured": 1, "noErrorResultHeldAcrossAStop": 1,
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
		t.Logf("findings: %s", strings.Join(found, "\n"))
	}
}

// ── TruncateAll from a second store (iter-0227 item 12, iter-0229 K, D-0294) ─────────────────────
//
// A fixture that opens a store and truncates every table, called while another store of the same
// test is open, runs TRUNCATE on a second pool while the first may hold a lock on a table it
// truncates: TruncateAll then waits on its own test (or, with the leftover rule, ends a backend the
// first store still uses). It works only while the first store happens to hold nothing.
//
// The rule, per package: a function may open at most one store before a truncating fixture runs.
// A truncating fixture is a function of the package that calls testdb.TruncateAll or
// testdb.TruncateAllDSN, or another truncating fixture; a store is opened by such a fixture or by
// Open itself. In one function (its closures included), a call to a truncating fixture after another
// store was opened is a finding. A fixture's own Open-then-TruncateAll is one store, and a
// truncation called directly for a store already held is not a second one.
func TestNoTestTruncatesFromASecondStore(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	byDir := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(path, "_test.go") {
				byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}
	if len(byDir) < 20 {
		t.Fatalf("scanned %d test packages, want the whole module", len(byDir))
	}
	for _, paths := range byDir {
		found, err := truncatesFromASecondStore(paths)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range found {
			rel, _ := filepath.Rel(root, f)
			t.Errorf("%s — truncate once through the first store, or close it before the second "+
				"fixture: TruncateAll from a second store waits on any lock the first one holds", rel)
		}
	}
}

// sequentialSubtest: `t.Run(name, func(t *testing.T) { … })` whose closure does not call
// Parallel — it ends, and its stores close, before the next statement of its parent runs.
func sequentialSubtest(c *ast.CallExpr) *ast.FuncLit {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Run" || len(c.Args) != 2 {
		return nil
	}
	lit, ok := c.Args[1].(*ast.FuncLit)
	if !ok || callsParallel(lit) {
		return nil
	}
	return lit
}

// callsParallel: the closure calls t.Parallel() — it runs alongside its siblings, after its
// parent's body, with every store they opened still open.
func callsParallel(lit *ast.FuncLit) bool {
	parallel := false
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" && len(c.Args) == 0 {
				parallel = true
			}
		}
		return !parallel
	})
	return parallel
}

// The second-store rule sees each shape it claims to, and leaves alone the ones it claims to allow.
func TestTheSecondStoreRuleSeesEachShape(t *testing.T) {
	const src = `package x

func fixture(t *testing.T) *Store {
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAll(ctx, st.pool); err != nil {
		t.Fatal(err)
	}
	return st
}

func dsnFixture(t *testing.T) *store.Store {
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	return st
}

func dsnFixtureAfterAFixture(t *testing.T) {
	a := fixture(t)
	b := dsnFixture(t)
	_, _ = a, b
}

func world(t *testing.T) *Store { return fixture(t) }

func secondFixture(t *testing.T) {
	a := fixture(t)
	b := world(t)
	_, _ = a, b
}

func fixtureAfterAPlainOpen(t *testing.T) {
	a, _ := Open(ctx, dsn)
	defer a.Close()
	b := fixture(t)
	_ = b
}

func fixtureInALoop(t *testing.T) {
	for i := 0; i < 3; i++ {
		_ = fixture(t)
	}
}

func parentStoreThenSubtest(t *testing.T) {
	a := fixture(t)
	t.Run("x", func(t *testing.T) { _ = fixture(t) })
	_ = a
}

func parallelSubtests(t *testing.T) {
	for _, n := range []string{"a", "b"} {
		t.Run(n, func(t *testing.T) {
			t.Parallel()
			_ = fixture(t)
		})
	}
}

func sequentialSubtests(t *testing.T) {
	t.Run("a", func(t *testing.T) { _ = fixture(t) })
	t.Run("b", func(t *testing.T) { _ = fixture(t) })
	for _, n := range []string{"c", "d"} {
		t.Run(n, func(t *testing.T) { _ = fixture(t) })
	}
}

func exclusiveBranches(t *testing.T, service bool, kind string) {
	if service {
		_ = fixture(t)
	} else {
		_ = world(t)
	}
	switch kind {
	case "a":
	default:
	}
}

func truncateTheHeldStoreAgain(t *testing.T) {
	st := fixture(t)
	if err := testdb.TruncateAll(ctx, st.pool); err != nil {
		t.Fatal(err)
	}
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatal(err)
	}
}

func factoryClosure(t *testing.T) {
	runCases(t, func(t *testing.T) *Store { return fixture(t) })
	_ = fixture(t)
}
`
	path := filepath.Join(t.TempDir(), "shapes_test.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := truncatesFromASecondStore([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, []byte(src), 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, fnd := range found {
		for _, d := range f.Decls {
			fn := d.(*ast.FuncDecl)
			for line := fset.Position(fn.Pos()).Line; line <= fset.Position(fn.End()).Line; line++ {
				if strings.HasPrefix(fnd, fmt.Sprintf("%s:%d:", path, line)) {
					got[fn.Name.Name]++
				}
			}
		}
	}
	want := map[string]int{
		"secondFixture": 1, "fixtureAfterAPlainOpen": 1, "fixtureInALoop": 1, "parentStoreThenSubtest": 1,
		"parallelSubtests": 1, "dsnFixtureAfterAFixture": 1,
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
		t.Logf("findings: %s", strings.Join(found, "\n"))
	}
}

// truncatesFromASecondStore applies the rule to the test files of one package.
func truncatesFromASecondStore(paths []string) ([]string, error) {
	fset := token.NewFileSet()
	funcs := map[string]*ast.FuncDecl{}
	var all []*ast.FuncDecl
	for _, path := range paths {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				all = append(all, fn)
				if fn.Recv == nil {
					funcs[fn.Name.Name] = fn
				}
			}
		}
	}
	// fixture: the function opens a store and truncates through it (Open and TruncateAll, or a
	// fixture it calls), anywhere in its body. leavesOpen: it returns with a store of its own still
	// open — Open, or a callee that leaves one open, outside a subtest (whose stores close with it).
	fixture, leavesOpen := map[string]bool{}, map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, fn := range funcs {
			opens, truncs, viaFixture, open := false, false, false, false
			var classify func(n ast.Node, inSubtest bool)
			classify = func(root ast.Node, inSubtest bool) {
				ast.Inspect(root, func(n ast.Node) bool {
					if lit, ok := n.(*ast.FuncLit); ok && !inSubtest && !callsParallel(lit) {
						classify(lit.Body, true) // a closure's store is its caller's, not this function's
						return false
					}
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if lit := sequentialSubtest(c); lit != nil && !inSubtest {
						classify(lit.Body, true)
						return false
					}
					callee, isOpen := calledStoreFunc(c)
					switch {
					case isOpen:
						opens = true
						open = open || !inSubtest
					case callee == "TruncateAll":
						truncs = true
					case callee != "" && callee != name:
						viaFixture = viaFixture || fixture[callee]
						open = open || (leavesOpen[callee] && !inSubtest)
					}
					return true
				})
			}
			classify(fn.Body, false)
			if f := viaFixture || (opens && truncs); f != fixture[name] || open != leavesOpen[name] {
				fixture[name], leavesOpen[name], changed = f, open, true
			}
		}
	}
	var out []string
	var scan func(root ast.Node, opened *bool, inLoop bool)
	scan = func(root ast.Node, opened *bool, inLoop bool) {
		if root == nil {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt: // the branches exclude each other; what either opened is open after
				scan(x.Init, opened, inLoop)
				scan(x.Cond, opened, inLoop)
				then, other := *opened, *opened
				scan(x.Body, &then, inLoop)
				scan(x.Else, &other, inLoop)
				*opened = then || other
				return false
			case *ast.SwitchStmt:
				scan(x.Init, opened, inLoop)
				scan(x.Tag, opened, inLoop)
				scanClauses(scan, x.Body, opened, inLoop)
				return false
			case *ast.TypeSwitchStmt:
				scan(x.Init, opened, inLoop)
				scan(x.Assign, opened, inLoop)
				scanClauses(scan, x.Body, opened, inLoop)
				return false
			case *ast.ForStmt: // a second pass of the loop opens a second store
				scan(x.Init, opened, inLoop)
				scan(x.Cond, opened, true)
				scan(x.Post, opened, true)
				scan(x.Body, opened, true)
				return false
			case *ast.RangeStmt:
				scan(x.X, opened, inLoop)
				scan(x.Body, opened, true)
				return false
			case *ast.FuncLit:
				if !callsParallel(x) {
					// A closure (a fixture factory, a goroutine, synctest's bubble) sees what is
					// open where it is written; what it opens is its caller's to account for.
					inner := *opened
					scan(x.Body, &inner, false)
					return false
				}
			case *ast.CallExpr:
				if lit := sequentialSubtest(x); lit != nil {
					// A subtest's stores close when it ends, before its next sibling starts; what
					// its parent opened before it is still open inside it.
					for _, a := range x.Args[:1] {
						scan(a, opened, inLoop)
					}
					inner := *opened
					scan(lit.Body, &inner, false)
					return false
				}
				callee, isOpen := calledStoreFunc(x)
				if fixture[callee] && (*opened || inLoop) {
					out = append(out, fmt.Sprintf("%s: %s truncates from a second store while one is open",
						fset.Position(x.Pos()), callee))
				}
				*opened = *opened || isOpen || leavesOpen[callee]
			}
			return true
		})
	}
	for _, fn := range all {
		opened := false
		scan(fn.Body, &opened, false)
	}
	return out, nil
}

// scanClauses scans a switch's clauses as exclusive branches.
func scanClauses(scan func(ast.Node, *bool, bool), body *ast.BlockStmt, opened *bool, inLoop bool) {
	after := *opened
	for _, cl := range body.List {
		branch := *opened
		scan(cl, &branch, inLoop)
		after = after || branch
	}
	*opened = after
}

// calledStoreFunc names the function a call reaches by a plain name (a package function, or
// "TruncateAll" for a truncation), and says whether it is Open of the store package. A truncation is
// testdb.TruncateAll (on the store's pool) or testdb.TruncateAllDSN (on a connection of its own);
// iter-0230 B moved both out of the store, where it was the method x.TruncateAll, still matched by
// its name.
func calledStoreFunc(c *ast.CallExpr) (string, bool) {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name, f.Name == "Open"
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok && pkg.Name == "store" && f.Sel.Name == "Open" {
			return "", true
		}
		if f.Sel.Name == "TruncateAll" || f.Sel.Name == "TruncateAllDSN" {
			return "TruncateAll", false
		}
	}
	return "", false
}

// scanTestFiles runs the acquisition rule over every _test.go of the module and returns its
// findings, each "path:line:col: what" relative to the module root.
func scanTestFiles(t *testing.T, acq acquirer) []string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var findings []string
	scanned := 0
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			scanned++
			found, err := heldAcrossStop(path, acq)
			if err != nil {
				return err
			}
			for _, f := range found {
				rel, _ := filepath.Rel(root, f)
				findings = append(findings, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}
	if scanned < 100 {
		t.Fatalf("scanned %d test files, want the whole module (is the tree where the guard expects it?)", scanned)
	}
	return findings
}

// acquirer reports whether a call hands out a resource the rule tracks, and names it.
type acquirer func(call *ast.CallExpr) (what string, ok bool)

// heldAcquisitions are the calls that hand out a pooled connection: a leader session, an
// acquired connection, a transaction, or rows (each keeps its connection until released). The
// arity tells the pgx method from a namesake (url.URL.Query has no arguments).
var heldAcquisitions = map[string]func(args int) bool{
	"TryBecomeLeaderSession": func(int) bool { return true },
	"TryBecomeLeader":        func(int) bool { return true },
	"Acquire":                func(n int) bool { return n == 1 },
	"Begin":                  func(n int) bool { return n == 1 },
	"BeginTx":                func(n int) bool { return n == 2 },
	"Query":                  func(n int) bool { return n >= 2 },
}

func pooledAcquisition(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if arity, ok := heldAcquisitions[sel.Sel.Name]; ok && arity(len(call.Args)) {
		return sel.Sel.Name, true
	}
	return "", false
}

// rawConnections are the package functions that open a connection (or a pool of them) of the
// test's own: nobody but the test closes it.
var rawConnections = map[string]bool{
	"pgx.Connect": true, "pgx.ConnectConfig": true,
	"pgconn.Connect": true, "pgconn.ConnectConfig": true,
	"pgxpool.New": true, "pgxpool.NewWithConfig": true,
	"sql.Open": true, "sql.OpenDB": true, "stdlib.OpenDB": true,
	"amqp.Dial": true, "amqp.DialConfig": true, "amqp.DialTLS": true,
	"net.Dial": true, "net.DialTimeout": true, "tls.Dial": true,
}

// rawConnectionMethods are the methods that do the same; the arity tells them from namesakes
// (sql.DB.Conn(ctx); net.Dialer.DialContext(ctx, network, addr)).
var rawConnectionMethods = map[string]func(args int) bool{
	"Conn":        func(n int) bool { return n == 1 },
	"DialContext": func(n int) bool { return n == 3 },
}

func rawAcquisition(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if pkg, ok := sel.X.(*ast.Ident); ok && rawConnections[pkg.Name+"."+sel.Sel.Name] {
		return pkg.Name + "." + sel.Sel.Name, true
	}
	if arity, ok := rawConnectionMethods[sel.Sel.Name]; ok && arity(len(call.Args)) {
		return sel.Sel.Name, true
	}
	return "", false
}

// heldAcrossStop returns "file:line: what" for every acquisition in path whose resource is held
// across a statement that can stop the test.
func heldAcrossStop(path string, acq acquirer) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for i, stmt := range block.List {
				if finding := heldAfter(fset, fn, stmt, block.List[i+1:], acq); finding != "" {
					out = append(out, finding)
				}
			}
			return true
		})
	}
	return out, nil
}

// heldAfter checks one statement: when it acquires, the statements that follow it while the
// resource is held must not stop the test before its release is registered.
func heldAfter(fset *token.FileSet, fn *ast.FuncDecl, stmt ast.Stmt, after []ast.Stmt, acq acquirer) string {
	as, what, rest := acquisition(stmt, after, acq)
	if as == nil {
		return ""
	}
	name := heldName(as.Lhs[0])
	if name == "_" {
		// A discarded resource can never be released: a call that unexpectedly succeeds leaks its
		// connection with no stop at all.
		return fmt.Sprintf("%s: the %s result is discarded", fset.Position(as.Pos()), what)
	}
	if as.Tok == token.ASSIGN && releasedAnywhere(fn, name) {
		// Assigned to a variable declared before, whose release the function already registered
		// (`defer func() { if conn != nil { conn.Release() } }()` around a retried attempt).
		return ""
	}
	for len(rest) > 0 && isAcquisitionGuard(rest[0], as) {
		rest = rest[1:]
	}
	var aliases []string // `release := func() { …name… }`, registered later by its own name
	for _, s := range rest {
		if _, isDefer := s.(*ast.DeferStmt); isDefer && registersRelease(s, name) && handsOut(fn, name) {
			// A defer runs when this function returns, but the function hands the resource out:
			// the caller would get a released transaction. Such a helper registers t.Cleanup.
			return fmt.Sprintf("%s: %s %s is released by a defer although the function returns it",
				fset.Position(as.Pos()), what, name)
		}
		if registersRelease(s, name) || releasesNow(s, name) {
			return ""
		}
		for _, a := range aliases {
			if registersRelease(s, a) {
				return ""
			}
		}
		if a := closureOver(s, name); a != "" {
			aliases = append(aliases, a)
			continue
		}
		if to := handedTo(s, name); to != "" && releasedAnywhere(fn, to) {
			return "" // `session = s`: a variable whose release the function registered owns it now
		}
		if releasesFirstInside(s, name) {
			if cond, ok := s.(*ast.IfStmt).Cond.(*ast.Ident); ok && isResult(as, cond.Name) {
				return "" // `if ok { release; stop }`: past it, the call handed out nothing
			}
			if isSuccessCheck(s.(*ast.IfStmt).Cond, as) {
				return "" // `if err == nil { release; break }`: past it, the call handed out nothing
			}
			continue
		}
		if canStop(s) {
			return fmt.Sprintf("%s: %s %s is held across the stop at line %d",
				fset.Position(as.Pos()), what, name, fset.Position(s.Pos()).Line)
		}
	}
	return ""
}

// acquisition reports whether stmt hands out a pooled resource, and the statements during which it
// is held. `if x, ok, err := acquire(); ok { … }` holds it inside the if only; with `=`, the
// variable outlives the if, and so does the resource.
func acquisition(stmt ast.Stmt, after []ast.Stmt, acq acquirer) (*ast.AssignStmt, string, []ast.Stmt) {
	var as *ast.AssignStmt
	rest := after
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		as = s
	case *ast.IfStmt:
		init, ok := s.Init.(*ast.AssignStmt)
		if !ok {
			return nil, "", nil
		}
		as = init
		if init.Tok == token.DEFINE {
			rest = nil
			if !isGuardCond(s.Cond, init) {
				rest = s.Body.List
			}
		}
	}
	if as == nil || len(as.Rhs) != 1 {
		return nil, "", nil
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil, "", nil
	}
	what, ok := acq(call)
	if !ok {
		return nil, "", nil
	}
	return as, what, rest
}

// isResult: name is one of the call's results other than the resource.
func isResult(as *ast.AssignStmt, name string) bool {
	for _, l := range as.Lhs[1:] {
		if heldName(l) == name {
			return true
		}
	}
	return false
}

// handsOut: a return statement of fn itself (not of a closure inside it) returns name, or a closure
// or composite value that captures it.
func handsOut(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false // a closure's own returns are not fn's
		}
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for _, r := range ret.Results {
				switch x := r.(type) {
				case *ast.Ident: // the resource itself
					found = found || x.Name == name
				case *ast.FuncLit, *ast.CompositeLit: // a closure or a value that captures it
					found = found || mentions(x, name)
				} // a call that merely uses it (tx.Commit(ctx), rows.Err()) hands nothing out
			}
		}
		return true
	})
	return found
}

// releasedAnywhere: the function registers a release (defer or t.Cleanup) that names name.
func releasedAnywhere(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if s, ok := n.(ast.Stmt); ok && registersRelease(s, name) {
			found = true
		}
		return !found
	})
	return found
}

// closureOver: `x := func() { … name … }` — x is a release written as a closure.
func closureOver(s ast.Stmt, name string) string {
	as, ok := s.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return ""
	}
	if lit, ok := as.Rhs[0].(*ast.FuncLit); ok && mentions(lit, name) {
		return heldName(as.Lhs[0])
	}
	return ""
}

// handedTo: `x = name` or `x.f = name` — the resource now lives in x.
func handedTo(s ast.Stmt, name string) string {
	as, ok := s.(*ast.AssignStmt)
	if !ok || as.Tok != token.ASSIGN || len(as.Rhs) != 1 || len(as.Lhs) != 1 {
		return ""
	}
	if id, ok := as.Rhs[0].(*ast.Ident); !ok || id.Name != name {
		return ""
	}
	return heldName(as.Lhs[0])
}

// isAcquisitionGuard: the checks right after the call, on the paths where nothing was handed out —
// `if err != nil …`, `if err != nil || !ok …`, `if !ok …`. A check on success (`if ok { … }`) is
// not one: the resource is held inside it.
func isAcquisitionGuard(s ast.Stmt, as *ast.AssignStmt) bool {
	guard, ok := s.(*ast.IfStmt)
	return ok && guard.Init == nil && isGuardCond(guard.Cond, as)
}

// isGuardCond: the condition names the call's error result (its last), or negates another of its
// results (`!ok`).
func isGuardCond(cond ast.Expr, as *ast.AssignStmt) bool {
	if len(as.Lhs) < 2 {
		return false // the resource is the only result (stdlib.OpenDB): there is no error to check
	}
	if isSuccessCheck(cond, as) {
		return false // `if err == nil { … }` runs while the resource is held
	}
	if errName := heldName(as.Lhs[len(as.Lhs)-1]); errName != "_" && mentions(cond, errName) {
		return true
	}
	if not, ok := cond.(*ast.UnaryExpr); ok && not.Op == token.NOT {
		for _, l := range as.Lhs[1:] {
			if name := heldName(l); name != "" && name != "_" && heldName(not.X) == name {
				return true
			}
		}
	}
	return false
}

// isSuccessCheck: the condition is `err == nil` on the call's error result — the path on which
// the call did hand the resource out.
func isSuccessCheck(cond ast.Expr, as *ast.AssignStmt) bool {
	if len(as.Lhs) < 2 {
		return false
	}
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	errName := heldName(as.Lhs[len(as.Lhs)-1])
	isNil := func(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == "nil" }
	return errName != "_" && ((heldName(bin.X) == errName && isNil(bin.Y)) || (isNil(bin.X) && heldName(bin.Y) == errName))
}

func heldName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func mentions(n ast.Node, name string) bool {
	if n == nil {
		return false
	}
	found := false
	ast.Inspect(n, func(k ast.Node) bool {
		if id, ok := k.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// registersRelease: `defer …name…` or `t.Cleanup(…name…)`.
func registersRelease(s ast.Stmt, name string) bool {
	switch x := s.(type) {
	case *ast.DeferStmt:
		return mentions(x.Call, name)
	case *ast.ExprStmt:
		if c, ok := x.X.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Cleanup" {
				return mentions(c, name)
			}
		}
	}
	return false
}

// releasesNow: a statement that gives the resource back on every path before anything else in it
// can stop the test — `name.Release()`, `err := name.Commit(ctx)`, `if err := name.Rollback(ctx); …`,
// or rows handed to a pgx collector, which closes them.
func releasesNow(s ast.Stmt, name string) bool {
	var call ast.Expr
	switch x := s.(type) {
	case *ast.ExprStmt:
		call = x.X
	case *ast.AssignStmt:
		if len(x.Rhs) == 1 {
			call = x.Rhs[0]
		}
	case *ast.IfStmt:
		if init, ok := x.Init.(*ast.AssignStmt); ok && len(init.Rhs) == 1 {
			call = init.Rhs[0]
		}
	}
	c, ok := call.(*ast.CallExpr)
	if !ok {
		return false
	}
	if fn, ok := c.Fun.(*ast.Ident); ok && fn.Name == name {
		return true // the resource is itself the release func (TryBecomeLeader)
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Release", "Commit", "Rollback", "Close":
		return heldName(sel.X) == name
	case "CollectRows", "CollectOneRow", "CollectExactlyOneRow", "ForEachRow", "AppendRows":
		return len(c.Args) > 0 && heldName(c.Args[0]) == name
	}
	return false
}

// releasesFirstInside: `if cond { name.Release(); t.Fatal(…) }` with no else — the branch gives the
// resource back before it stops, and the statement does not stop the test on the other path.
func releasesFirstInside(s ast.Stmt, name string) bool {
	x, ok := s.(*ast.IfStmt)
	if !ok || x.Init != nil || x.Else != nil || len(x.Body.List) == 0 || canStop(&ast.ExprStmt{X: x.Cond}) {
		return false
	}
	first := x.Body.List[0]
	return releasesNow(first, name) || registersRelease(first, name)
}

// canStop: a statement that may end the test's goroutine — a Fatal, FailNow or Skip on any
// receiver, or a call handed the test itself (a helper may stop it). Function literals are not
// entered: a goroutine or a deferred closure is not this statement stopping the test.
func canStop(s ast.Stmt) bool {
	stop := false
	ast.Inspect(s, func(n ast.Node) bool {
		if stop {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Fatal", "Fatalf", "FailNow", "Skip", "Skipf", "SkipNow":
				stop = true
				return false
			}
		}
		for _, a := range c.Args {
			if isTest(a) {
				stop = true
				return false
			}
		}
		return true
	})
	return stop
}

func isTest(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "t" || x.Name == "tb"
	case *ast.SelectorExpr:
		return x.Sel.Name == "t"
	}
	return false
}
