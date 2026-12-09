package testdb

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

// The SQL that tests send, read from the module's *_test.go sources. Each test package's string
// constants are resolved, so a query built as `someConst + "..."` is judged as the text it sends.

// testSQL is one string expression of a test file, with its constants resolved: a literal, or a
// `+` chain of literals and constants. A piece that is not a known constant (a variable, a call)
// is kept as the marker unresolvedPiece.
type testSQL struct {
	file string // relative to the module root
	line int
	fn   string // the enclosing function, or "" at package level
	text string
	// cleanup: the expression runs after the test, inside a t.Cleanup (or b.Cleanup) argument or a
	// deferred call — directly, or as a function literal assigned to the name such a call is given.
	cleanup bool
	pos     token.Pos
}

const unresolvedPiece = "\x00?\x00"

// skipDir reports whether a directory of the tree holds no Go test the guards must read.
func skipDir(name string) bool {
	switch name {
	case ".git", ".cache", "node_modules", "frontend", "vendor", "testdata", "dist":
		return true
	}
	return false
}

// testOnlyDirs are the directories, relative to the module root, whose non-test files are test code
// too: packages only tests import (internal/testdb; product_guard_test.go holds the product binary to
// that), whose SQL every rule here judges (iter-0232 round 5 item 13).
var testOnlyDirs = []string{"internal/testdb"}

// isTestOnlySource reports whether rel, a path relative to the module root, is a Go file directly in
// one of testOnlyDirs.
func isTestOnlySource(rel string) bool {
	if !strings.HasSuffix(rel, ".go") {
		return false
	}
	dir := filepath.ToSlash(filepath.Dir(rel))
	for _, d := range testOnlyDirs {
		if dir == d {
			return true
		}
	}
	return false
}

// testSQLOf parses every *_test.go under root, and every Go file of testOnlyDirs (except the files
// named in skip, by base name), and returns each maximal string expression with its text, plus the
// number of files read.
func testSQLOf(root string, skip map[string]bool) ([]testSQL, int, error) {
	type file struct {
		rel string
		ast *ast.File
	}
	byDir := map[string][]file{}
	fset := token.NewFileSet()
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if !(strings.HasSuffix(path, "_test.go") || isTestOnlySource(rel)) || skip[d.Name()] {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], file{rel, f})
		return nil
	})
	if err != nil {
		return nil, scanned, err
	}
	var out []testSQL
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		files := byDir[dir]
		// The package's string constants (tests of one directory share them: package x and x_test
		// alike, which is safe for a guard that only reads text), then each function's own on top of
		// them, so two functions' local constants of one name do not mix.
		var pkgDecls []*ast.GenDecl
		for _, f := range files {
			for _, decl := range f.ast.Decls {
				if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.CONST {
					pkgDecls = append(pkgDecls, gd)
				}
			}
		}
		pkgConsts := resolveConsts(map[string]string{}, pkgDecls)
		for _, f := range files {
			for _, decl := range f.ast.Decls {
				fn := ""
				consts := pkgConsts
				if fd, ok := decl.(*ast.FuncDecl); ok {
					fn = fd.Name.Name
					var local []*ast.GenDecl
					ast.Inspect(fd, func(n ast.Node) bool {
						if gd, ok := n.(*ast.GenDecl); ok && gd.Tok == token.CONST {
							local = append(local, gd)
						}
						return true
					})
					if len(local) > 0 {
						consts = resolveConsts(pkgConsts, local)
					}
				}
				after := afterTestRanges(decl)
				declared := map[token.Pos]bool{} // a constant's own name, where it is declared
				ast.Inspect(decl, func(n ast.Node) bool {
					if vs, ok := n.(*ast.ValueSpec); ok {
						for _, id := range vs.Names {
							declared[id.Pos()] = true
						}
					}
					return true
				})
				ast.Inspect(decl, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && (declared[id.Pos()] || consts[id.Name] == "") {
						return true
					}
					switch e := n.(type) {
					case *ast.BasicLit, *ast.BinaryExpr, *ast.Ident:
						text, ok := stringOf(e.(ast.Expr), consts)
						if !ok {
							return true
						}
						cleanup := false
						for _, r := range after {
							if n.Pos() >= r[0] && n.End() <= r[1] {
								cleanup = true
							}
						}
						out = append(out, testSQL{file: f.rel, line: fset.Position(n.Pos()).Line, fn: fn, text: text,
							cleanup: cleanup, pos: n.Pos()})
						return false // the whole chain is one expression: its pieces are not judged again
					}
					return true
				})
			}
		}
	}
	return out, scanned, nil
}

// resolveConsts returns base plus the string constants of decls, resolved to a fixed point so a
// constant built from another is known whatever the order of declaration. A constant of decls
// shadows one of base by the same name.
func resolveConsts(base map[string]string, decls []*ast.GenDecl) map[string]string {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	done := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, gd := range decls {
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) || done[name.Name] {
						continue
					}
					if text, ok := stringOf(vs.Values[i], out); ok && !strings.Contains(text, unresolvedPiece) {
						out[name.Name] = text
						done[name.Name] = true
						changed = true
					}
				}
			}
		}
	}
	return out
}

// afterTestRanges are the source ranges of decl that run after the test: the arguments of a
// `.Cleanup(...)` call and of a deferred call, and the body of a function literal assigned to a name
// that such a call is handed (`drop := func() {…}; t.Cleanup(drop)`).
func afterTestRanges(decl ast.Decl) [][2]token.Pos {
	var out [][2]token.Pos
	lits := map[string]*ast.FuncLit{}
	ast.Inspect(decl, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok {
			for i, lhs := range as.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || i >= len(as.Rhs) {
					continue
				}
				if fl, ok := as.Rhs[i].(*ast.FuncLit); ok {
					lits[id.Name] = fl
				}
			}
		}
		return true
	})
	add := func(args []ast.Expr) {
		for _, a := range args {
			out = append(out, [2]token.Pos{a.Pos(), a.End()})
			if id, ok := a.(*ast.Ident); ok && lits[id.Name] != nil {
				out = append(out, [2]token.Pos{lits[id.Name].Pos(), lits[id.Name].End()})
			}
		}
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.DeferStmt:
			out = append(out, [2]token.Pos{v.Call.Pos(), v.Call.End()})
			if id, ok := v.Call.Fun.(*ast.Ident); ok && lits[id.Name] != nil {
				out = append(out, [2]token.Pos{lits[id.Name].Pos(), lits[id.Name].End()})
			}
		case *ast.CallExpr:
			if sel, ok := v.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Cleanup" {
				add(v.Args)
			}
		}
		return true
	})
	return out
}

// stringOf is the text of a string expression: a string literal, a known constant, or a `+` chain
// of them. A chain with at least one literal piece and an unknown identifier keeps the unknown as
// unresolvedPiece; anything else is not a string expression.
func stringOf(e ast.Expr, consts map[string]string) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.ParenExpr:
		return stringOf(v.X, consts)
	case *ast.Ident:
		s, ok := consts[v.Name]
		return s, ok
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		l, lok := stringOf(v.X, consts)
		r, rok := stringOf(v.Y, consts)
		switch {
		case lok && rok:
			return l + r, true
		case lok && isPiece(v.Y):
			return l + unresolvedPiece, true
		case rok && isPiece(v.X):
			return unresolvedPiece + r, true
		}
	}
	return "", false
}

// isPiece: an operand of a string chain whose text the guard cannot know (a variable, a call).
func isPiece(e ast.Expr) bool {
	switch e.(type) {
	case *ast.Ident, *ast.CallExpr, *ast.SelectorExpr, *ast.IndexExpr:
		return true
	}
	return false
}

// ---- iter-0232 round 2 item 20 (defect 15): a lock-wait probe is bound to its blocker ----------

// A lock-wait probe is a query of the server's activity views that looks for backends WAITING on a
// heavyweight lock: it reads pg_stat_activity or pg_locks AND asks for waiters — wait_event_type
// compared with 'Lock', or an ungranted lock (NOT granted, granted = false). Such a probe sees every
// waiter of the whole server, so on its own it is satisfied by a statement of the same text that
// another test, another package's process, or another database runs. The rule: a lock-wait probe
// names the backend it is about — the test's blocker through pg_blocking_pids (lockChainSQL does,
// transitively), or an explicit pid it was handed (`pid = $n`, `pid = ANY ($n)`).
//
// Reads of the same views for other reasons are not lock-wait probes and are not judged: counting a
// pool's connections or a backend's liveness by pid, the GRANTED locks a holder keeps (leadership
// probes), the backends to terminate as leftovers, or a statement's presence by application name.
var (
	activityView = regexp.MustCompile(`(?i)\bpg_(stat_activity|locks)\b`)
	waiterAsked  = regexp.MustCompile(`(?i)\bwait_event_type\s*(=|<>|!=|IN\b)|\bNOT\s+([a-z_]+\.)?granted\b|\bgranted\s*=\s*false\b`)
	pidBound     = regexp.MustCompile(`(?i)\bpg_blocking_pids\s*\(|\bpid\s*=\s*(ANY\s*\(\s*)?\$\d`)
)

// lockWaitProbeAllowed: file base name + enclosing function → why a statement that reads waiters is
// not a probe. Each is a read for another reason the rule names, with waiters among its conditions.
var lockWaitProbeAllowed = map[string]string{
	"testdb.go endStaleLockHolders": "it ENDS leftover backends rather than waiting on one (TruncateAll): a client " +
		"backend of this database only, a test database, idle in a transaction or waiting on a lock for longer than " +
		"StaleAfter, holding a relation lock — read since iter-0232 round 5 item 13, when the guards began to read " +
		"the non-test files of internal/testdb",
}

// lockWaitProbeFindings lists each test string expression that probes for lock waiters without a
// binding to a pid.
func lockWaitProbeFindings(sqls []testSQL) []string {
	var out []string
	for _, s := range sqls {
		if !activityView.MatchString(s.text) || !waiterAsked.MatchString(s.text) || pidBound.MatchString(s.text) {
			continue
		}
		if lockWaitProbeAllowed[filepath.Base(s.file)+" "+s.fn] != "" {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%d: %s probes for lock waiters with no binding to a pid "+
			"(bind it to its blocker: pg_blocking_pids, lockChainSQL, or pid = $n)", s.file, s.line, orPackage(s.fn)))
	}
	return out
}

func orPackage(fn string) string {
	if fn == "" {
		return "a package-level constant"
	}
	return fn
}

// guardFiles are this file and nothing else: its own shape test writes probes into a temporary tree.
var guardFiles = map[string]bool{"testsql_guard_test.go": true}

func TestEveryLockWaitProbeIsBoundToItsBlocker(t *testing.T) {
	root := moduleRoot(t)
	sqls, scanned, err := testSQLOf(root, guardFiles)
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 300 {
		t.Fatalf("read %d test files, want the whole module (is the tree where the guard expects it?)", scanned)
	}
	for _, f := range lockWaitProbeFindings(sqls) {
		t.Error(f)
	}
}

// The rule sees each probe shape it claims to and leaves alone the reads it claims to allow.
func TestTheLockWaitProbeRuleSeesEachShape(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	act, locks := "pg_stat_"+"activity", "pg_"+"locks"
	blocking := "pg_blocking" + "_pids"
	write("a/text_test.go", "package a\nfunc textOnly() { q(`SELECT count(*) FROM "+act+" WHERE wait_event_type = 'Lock' AND query LIKE $1`) }\n")
	write("a/db_test.go", "package a\nfunc dbOnly() { q(`SELECT count(*) FROM "+act+"\n WHERE datname = current_database() AND wait_event_type = 'Lock'`) }\n")
	write("a/ungranted_test.go", "package a\nfunc ungranted() { q(`SELECT count(*) FROM "+locks+" l WHERE NOT l.granted AND l.locktype = 'advisory'`) }\n")
	write("a/false_test.go", "package a\nfunc grantedFalse() { q(`SELECT 1 FROM "+locks+" WHERE granted = false`) }\n")
	write("a/self_test.go", "package a\nfunc notSelf() { q(`SELECT 1 FROM "+act+" WHERE wait_event_type = 'Lock' AND pid <> pg_backend_pid()`) }\n")
	write("a/concat_test.go", "package a\nconst head = `SELECT count(*) FROM "+act+"`\nfunc concat(x string) { q(head + ` WHERE wait_event_type = 'Lock' AND query = ` + x) }\n")
	// allowed
	write("b/bound_test.go", "package b\nfunc bound() { q(`SELECT count(*) FROM "+act+" WHERE wait_event_type = 'Lock' AND $1 = ANY ("+blocking+"(pid))`) }\n")
	write("b/chain_test.go", "package b\nconst chain = `WITH RECURSIVE c AS (SELECT pid FROM "+act+" WHERE $1::int = ANY ("+blocking+"(pid)))`\n"+
		"func chained() { q(chain + `SELECT count(*) FROM "+act+" a JOIN c USING (pid) WHERE a.wait_event_type = 'Lock'`) }\n")
	write("b/pid_test.go", "package b\nfunc byPid() { q(`SELECT wait_event_type = 'Lock' FROM "+act+" WHERE pid = $1`) }\n")
	write("b/holder_test.go", "package b\nfunc holder() { q(`SELECT 1 FROM "+locks+" WHERE locktype = 'advisory' AND granted`) }\n")
	write("b/leftover_test.go", "package b\nfunc leftover() { q(`SELECT pg_terminate_backend(pid) FROM "+act+" WHERE datname = $1`) }\n")
	write("b/count_test.go", "package b\nfunc count() { q(`SELECT count(*) FROM "+act+" WHERE application_name = $1`) }\n")
	write("b/prod.go", "package b\nfunc prod() { q(`SELECT 1 FROM "+act+" WHERE wait_event_type = 'Lock'`) }\n")
	write("node_modules/x/x_test.go", "package x\nfunc x() { q(`SELECT 1 FROM "+act+" WHERE wait_event_type = 'Lock'`) }\n")

	sqls, scanned, err := testSQLOf(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if scanned != 12 {
		t.Errorf("read %d files, want 12 (product files and skipped directories are not read)", scanned)
	}
	var got []string
	for _, f := range lockWaitProbeFindings(sqls) {
		got = append(got, f[:strings.Index(f, " probes")])
	}
	sort.Strings(got)
	want := []string{
		"a/concat_test.go:3: concat",
		"a/db_test.go:2: dbOnly",
		"a/false_test.go:2: grantedFalse",
		"a/self_test.go:2: notSelf",
		"a/text_test.go:2: textOnly",
		"a/ungranted_test.go:2: ungranted",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// ---- iter-0232 round 2 item 21 (defect 16): a fixed-name object a test creates is idempotent ----

// A test that creates a trigger, function, sequence or type under a FIXED name in the shared test
// database must survive a killed earlier run, which left the object behind (TruncateAll empties
// tables; it drops nothing), and must not leave it behind itself. The rule, per CREATE of a name the
// guard can read (a name built at run time — a random suffix, a fmt verb — is not judged):
//   - idempotent: CREATE OR REPLACE (a function or a trigger), or a DROP <kind> IF EXISTS <name>
//     before it in the same function (the same statement string included);
//   - removed: a DROP <kind> … <name> that runs after the test — in a t.Cleanup argument or a
//     deferred call of the same file (a function literal handed to either by name counts).
//
// Tables are not judged: a test's fixed-name tables are partitions and staging tables of the
// store's own (dropped by TruncateAll or by the code under test) or live in a private database.
// fixedObjectAllowed lists the CREATEs that need neither, each with its reason.
var (
	// Upper case, as every statement of this repository is: prose ("a create function call") is not
	// a statement.
	createObject = regexp.MustCompile(`\bCREATE\s+(OR\s+REPLACE\s+)?(?:CONSTRAINT\s+)?(TRIGGER|FUNCTION|SEQUENCE|TYPE)\s+(IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*)\b`)
)

// fixedObjectAllowed: file base name + object name → why the CREATE is safe without a drop.
var fixedObjectAllowed = map[string]string{
	"phoneschema_internal_test.go forced_ref_seq": "created inside a transaction that is never committed, in a " +
		"private database of its own (probeDatabaseAt names it per process and clock): a killed run leaves nothing",
	"phoneschema_internal_test.go cerbix_incident_ref_candidate": "the product's own function, replaced inside a " +
		"transaction that is never committed, in a private database of its own",
	"auditretention_internal_test.go audit_retention_test_delete_guard": "created in the private database " +
		"auditRetentionTestStore makes for each run (named per process and clock): a killed run's leftover is in a " +
		"database no later run opens",
}

func dropOf(kind, name string, ifExists bool) *regexp.Regexp {
	ie := `(IF\s+EXISTS\s+)?`
	if ifExists {
		ie = `IF\s+EXISTS\s+`
	}
	return regexp.MustCompile(`(?i)\bDROP\s+` + kind + `\s+` + ie + regexp.QuoteMeta(name) + `\b`)
}

// fixedObjectFindings lists each fixed-name CREATE that is not idempotent or not removed after the
// test.
func fixedObjectFindings(sqls []testSQL) []string {
	var out []string
	for _, s := range sqls {
		for _, m := range createObject.FindAllStringSubmatchIndex(s.text, -1) {
			orReplace := m[2] >= 0
			kind := strings.ToUpper(s.text[m[4]:m[5]])
			name := s.text[m[8]:m[9]]
			if fixedObjectAllowed[filepath.Base(s.file)+" "+name] != "" {
				continue
			}
			idempotent := orReplace && (kind == "FUNCTION" || kind == "TRIGGER")
			removed := false
			pre, post := dropOf(kind, name, true), dropOf(kind, name, false)
			for _, o := range sqls {
				if o.file != s.file {
					continue
				}
				if !idempotent && o.fn == s.fn {
					switch {
					case o.pos < s.pos && pre.MatchString(o.text):
						idempotent = true
					case o.pos == s.pos:
						if loc := pre.FindStringIndex(o.text); loc != nil && loc[0] < m[0] {
							idempotent = true
						}
					}
				}
				if o.cleanup && post.MatchString(o.text) {
					removed = true
				}
			}
			if !idempotent {
				out = append(out, fmt.Sprintf("%s:%d: %s creates %s %s without OR REPLACE or a DROP %s IF EXISTS before it: "+
					"an object a killed run left behind fails it", s.file, s.line, orPackage(s.fn), kind, name, kind))
			}
			if !removed {
				out = append(out, fmt.Sprintf("%s:%d: %s creates %s %s and no t.Cleanup or deferred call drops it",
					s.file, s.line, orPackage(s.fn), kind, name))
			}
		}
	}
	return out
}

func TestEveryFixedNameTestObjectIsIdempotentAndRemoved(t *testing.T) {
	root := moduleRoot(t)
	sqls, scanned, err := testSQLOf(root, guardFiles)
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 300 {
		t.Fatalf("read %d test files, want the whole module (is the tree where the guard expects it?)", scanned)
	}
	for _, f := range fixedObjectFindings(sqls) {
		t.Error(f)
	}
}

// The rule sees each shape it claims to and leaves alone the ones it claims to allow.
func TestTheFixedObjectRuleSeesEachShape(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cr := "CRE" + "ATE "
	// findings
	write("a/plain_test.go", "package a\nfunc plain(t T) {\n\tq(`"+cr+"FUNCTION f1() RETURNS trigger AS $$ $$`)\n\tq(`"+cr+"TRIGGER g1 BEFORE INSERT ON x EXECUTE FUNCTION f1()`)\n"+
		"\tt.Cleanup(func() { q(`DROP TRIGGER IF EXISTS g1 ON x`); q(`DROP FUNCTION IF EXISTS f1()`) })\n}\n")
	write("a/nodrop_test.go", "package a\nfunc noDrop(t T) {\n\tq(`"+cr+"OR REPLACE FUNCTION f2() RETURNS trigger AS $$ $$; DROP TRIGGER IF EXISTS g2 ON x; "+cr+"TRIGGER g2 BEFORE INSERT ON x EXECUTE FUNCTION f2()`)\n"+
		"\tt.Cleanup(func() { q(`DROP TRIGGER IF EXISTS g2 ON x`) })\n}\n")
	write("a/late_test.go", "package a\nfunc dropAfter(t T) {\n\tq(`"+cr+"SEQUENCE s1; DROP SEQUENCE IF EXISTS s1`)\n\tdefer q(`DROP SEQUENCE s1`)\n}\n")
	write("a/inline_test.go", "package a\nfunc inline(t T) {\n\tq(`DROP TYPE IF EXISTS e1`)\n\tq(`"+cr+"TYPE e1 AS ENUM ('a')`)\n\tq(`DROP TYPE e1`)\n}\n")
	// allowed
	write("b/ok_test.go", "package b\nconst drop = `DROP TRIGGER IF EXISTS g3 ON x; DROP FUNCTION IF EXISTS f3()`\n"+
		"func ok(t T) {\n\tq(drop + `; "+cr+"FUNCTION f3() RETURNS trigger AS $$ $$; "+cr+"TRIGGER g3 BEFORE INSERT ON x EXECUTE FUNCTION f3()`)\n\tdefer q(drop)\n}\n")
	write("b/named_test.go", "package b\nfunc named(t T) {\n\tq(`DROP SEQUENCE IF EXISTS s2; "+cr+"SEQUENCE s2`)\n\tdrop := func() { q(`DROP SEQUENCE IF EXISTS s2`) }\n\tt.Cleanup(drop)\n}\n")
	write("b/shadow_test.go", "package b\nfunc one(t T) {\n\tconst drop = `DROP TRIGGER IF EXISTS g5 ON x`\n\tq(drop + `; "+cr+"OR REPLACE TRIGGER g5 BEFORE INSERT ON x EXECUTE FUNCTION f()`)\n\tdefer q(drop)\n}\n"+
		"func two(t T) {\n\tconst drop = `DROP SEQUENCE IF EXISTS s5`\n\tq(drop + `; "+cr+"SEQUENCE s5`)\n\tdefer q(drop)\n}\n")
	write("b/random_test.go", "package b\nfunc random(t T, name string) {\n\tq(`"+cr+"FUNCTION ` + name + `() RETURNS trigger AS $$ $$`)\n}\n")
	write("b/verb_test.go", "package b\nfunc verb(t T) {\n\tq(fmt.Sprintf(`"+cr+"TABLE %s (LIKE x)`, n))\n}\n")
	write("b/prose_test.go", "package b\n// "+cr+"FUNCTION f9 in a comment\nfunc prose(t T) { q(\"a create function call\") }\n")

	sqls, _, err := testSQLOf(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fixedObjectFindings(sqls) {
		got = append(got, f[:strings.Index(f, ": ")]+": "+strings.Join(strings.Fields(f)[1:5], " "))
	}
	sort.Strings(got)
	want := []string{
		"a/inline_test.go:4: inline creates TYPE e1",
		"a/late_test.go:3: dropAfter creates SEQUENCE s1",
		"a/nodrop_test.go:3: noDrop creates FUNCTION f2",
		"a/plain_test.go:3: plain creates FUNCTION f1",
		"a/plain_test.go:4: plain creates TRIGGER g1",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// ---- iter-0232 round 3 item 31: a test object's name is the test's own, a trigger fires on its rows

// A trigger, function, sequence or type a test creates under a FIXED name is shared by every test
// and process on the same database: a second process running the same test dropped the first one's
// live trigger (its DROP … IF EXISTS before its own CREATE, and again at its cleanup) or replaced its
// function's body with another test's. And a trigger that fires on every row of a shared table
// refuses or slows every other writer of it. The rule: no CREATE of a name the guard can read —
// a test names its objects at run time (store's testObjectName, plantTrigger, testSequence) — and a
// CREATE TRIGGER carries a WHEN, the test's own rows. fixedObjectAllowed exempts the objects of a
// private database of the run's own, by name.
var (
	createTrigger = regexp.MustCompile(`\bCREATE\s+(OR\s+REPLACE\s+)?(?:CONSTRAINT\s+)?TRIGGER\b`)
	triggerWhen   = regexp.MustCompile(`(?s)^.*?\bFOR\s+EACH\s+(ROW|STATEMENT)\s+WHEN\s*\(`)
	triggerName   = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\b`)
)

// fixedNameFindings lists each CREATE of a test object under a name the guard can read, and each
// CREATE TRIGGER without a WHEN, outside fixedObjectAllowed.
func fixedNameFindings(sqls []testSQL) []string {
	var out []string
	for _, s := range sqls {
		base := filepath.Base(s.file)
		for _, m := range createObject.FindAllStringSubmatchIndex(s.text, -1) {
			kind := strings.ToUpper(s.text[m[4]:m[5]])
			name := s.text[m[8]:m[9]]
			if fixedObjectAllowed[base+" "+name] != "" {
				continue
			}
			out = append(out, fmt.Sprintf("%s:%d: %s creates %s %s under a fixed name: a second test or process on the "+
				"same database drops or replaces it — name it at run time (testObjectName, plantTrigger, testSequence)",
				s.file, s.line, orPackage(s.fn), kind, name))
		}
		for _, m := range createTrigger.FindAllStringIndex(s.text, -1) {
			rest := s.text[m[1]:]
			if n := triggerName.FindStringSubmatch(rest); n != nil && fixedObjectAllowed[base+" "+n[1]] != "" {
				continue
			}
			if end := strings.Index(rest, "EXECUTE"); end >= 0 {
				rest = rest[:end]
			}
			if !triggerWhen.MatchString(rest) {
				out = append(out, fmt.Sprintf("%s:%d: %s creates a trigger with no WHEN: it fires on every writer of the "+
					"table — select the test's own rows (plantTrigger)", s.file, s.line, orPackage(s.fn)))
			}
		}
	}
	return out
}

func TestNoTestCreatesAnObjectUnderAFixedName(t *testing.T) {
	root := moduleRoot(t)
	sqls, scanned, err := testSQLOf(root, guardFiles)
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 300 {
		t.Fatalf("read %d test files, want the whole module (is the tree where the guard expects it?)", scanned)
	}
	for _, f := range fixedNameFindings(sqls) {
		t.Error(f)
	}
}

// The rule sees each shape it claims to and leaves alone the ones it claims to allow.
func TestTheFixedNameRuleSeesEachShape(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cr := "CRE" + "ATE "
	// findings: fixed names, however idempotent and removed, and a trigger on every row
	write("a/fixed_test.go", "package a\nconst drop = `DROP TRIGGER IF EXISTS g1 ON x; DROP FUNCTION IF EXISTS f1()`\n"+
		"func fixed(t T) {\n\tq(drop + `; "+cr+"OR REPLACE FUNCTION f1() RETURNS trigger AS $$ $$; "+cr+"TRIGGER g1 BEFORE INSERT ON x FOR EACH ROW WHEN (NEW.a = 1) EXECUTE FUNCTION f1()`)\n\tdefer q(drop)\n}\n")
	write("a/seq_test.go", "package a\nfunc seq(t T) {\n\tq(`DROP SEQUENCE IF EXISTS s1; "+cr+"SEQUENCE s1`)\n\tdefer q(`DROP SEQUENCE IF EXISTS s1`)\n}\n")
	write("a/everyrow_test.go", "package a\nfunc everyRow(t T, n string) {\n\tq(`"+cr+"TRIGGER ` + n + ` BEFORE DELETE ON x FOR EACH ROW EXECUTE FUNCTION ` + n + `()`)\n}\n")
	write("a/whenafter_test.go", "package a\nfunc whenAfter(t T, n string) {\n\tq(`"+cr+"TRIGGER ` + n + ` BEFORE DELETE ON x FOR EACH ROW EXECUTE FUNCTION ` + n + `(); SELECT 1 WHERE (true)`)\n}\n")
	// allowed: names built at run time, a trigger with a WHEN, an allowed private-database object
	write("b/runtime_test.go", "package b\nfunc runtime(t T, n, when string) {\n\tq(`"+cr+"FUNCTION ` + n + `() RETURNS trigger AS $$ $$; "+cr+
		"TRIGGER ` + n + ` BEFORE INSERT ON x FOR EACH ROW WHEN (` + when + `) EXECUTE FUNCTION ` + n + `()`)\n\tq(`"+cr+"SEQUENCE ` + n)\n}\n")
	write("b/auditretention_internal_test.go", "package b\nfunc private(t T) {\n\tq(`"+cr+"OR REPLACE FUNCTION audit_retention_test_delete_guard() RETURNS trigger AS $$ $$; "+cr+
		"TRIGGER audit_retention_test_delete_guard BEFORE DELETE ON audit_logs FOR EACH ROW EXECUTE FUNCTION audit_retention_test_delete_guard()`)\n}\n")
	write("b/prose_test.go", "package b\n// "+cr+"TRIGGER g9 in a comment\nfunc prose(t T) { q(\"a create trigger call\") }\n")

	sqls, _, err := testSQLOf(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fixedNameFindings(sqls) {
		got = append(got, f[:strings.Index(f, ": ")]+": "+strings.Join(strings.Fields(f)[1:5], " "))
	}
	sort.Strings(got)
	want := []string{
		"a/everyrow_test.go:3: everyRow creates a trigger",
		"a/fixed_test.go:4: fixed creates FUNCTION f1",
		"a/fixed_test.go:4: fixed creates TRIGGER g1",
		"a/seq_test.go:3: seq creates SEQUENCE s1",
		"a/whenafter_test.go:3: whenAfter creates a trigger",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// ---- iter-0232 round 5 item 13 (review P3-2 point 1): the guards read internal/testdb whole ------

// internal/testdb is a package only tests import (product_guard_test.go holds the product binary to
// that), so the SQL of its non-test files is test SQL too: TruncateAll, the ending of leftover
// backends, the helpers other packages' tests call. testSQLOf reads them with the *_test.go files,
// and every rule above judges them; a product file of any other directory stays unread.
func TestTheSQLGuardsReadTheNonTestFilesOfTestdb(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	act, cr := "pg_stat_"+"activity", "CRE"+"ATE "
	write("internal/testdb/helper.go", "package testdb\nconst drop = `DROP SEQUENCE IF EXISTS s1`\n"+
		"func Helper(t T) {\n\tq(drop + `; "+cr+"SEQUENCE s1`)\n\tdefer q(drop)\n"+
		"\tq(`SELECT count(*) FROM "+act+" WHERE wait_event_type = 'Lock'`)\n}\n")
	write("internal/testdb/trigger.go", "package testdb\nfunc Plant(t T, n string) {\n\tq(`"+cr+"TRIGGER ` + n + ` BEFORE DELETE ON x FOR EACH ROW EXECUTE FUNCTION ` + n + `()`)\n}\n")
	ending := "`SELECT pg_terminate_backend(a.pid) FROM " + act + " a WHERE a.datname = current_database() AND a.wait_event_type = 'Lock'`"
	write("internal/testdb/testdb.go", "package testdb\nfunc endStaleLockHolders() { q("+ending+") }\nfunc other() { q("+ending+") }\n")
	write("internal/store/prod.go", "package store\nfunc prod() { q(`SELECT 1 FROM "+act+" WHERE wait_event_type = 'Lock'`) }\n")
	write("internal/testdbx/prod.go", "package testdbx\nfunc prod() { q(`SELECT 1 FROM "+act+" WHERE wait_event_type = 'Lock'`) }\n")

	sqls, scanned, err := testSQLOf(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if scanned != 3 {
		t.Errorf("read %d files, want 3: the non-test files of internal/testdb, and no other product file", scanned)
	}
	var got []string
	for _, f := range append(append(lockWaitProbeFindings(sqls), fixedObjectFindings(sqls)...), fixedNameFindings(sqls)...) {
		got = append(got, f[:strings.Index(f, ": ")]+": "+strings.Join(strings.Fields(f)[1:3], " "))
	}
	sort.Strings(got)
	want := []string{
		"internal/testdb/helper.go:4: Helper creates",
		"internal/testdb/helper.go:6: Helper probes",
		"internal/testdb/testdb.go:3: other probes",
		"internal/testdb/trigger.go:3: Plant creates",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
