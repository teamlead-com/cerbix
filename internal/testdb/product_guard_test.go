package testdb

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// iter-0230 B (iter-0229 review P3-2, D-0295): emptying every table and ending other backends is
// test support, and the product binary carries none of it. This package is where it lives, and
// the two halves of the rule are checked here:
//   - no non-test Go file under internal/ or cmd/, outside this package, holds a TRUNCATE
//     statement or a pg_terminate_backend call in a string literal;
//   - nothing the product builds from imports this package, so the one exclusion above cannot be
//     used to carry either into the binary.

const selfImportPath = "github.com/teamlead-com/cerbix/internal/testdb"

// truncateStatement: TRUNCATE (any case) followed by a table name, an optional TABLE or ONLY
// first. Prose such as "truncated" or "truncate all: %w" is not a statement and is not matched.
var (
	truncateStatement = regexp.MustCompile(`(?i)\btruncate\s+(?:table\s+)?(?:only\s+)?"?[a-z_][a-z0-9_."]*"?\s*(?:,|restart\b|continue\b|cascade\b|restrict\b|;|$)`)
	terminateBackend  = regexp.MustCompile(`(?i)\bpg_terminate_backend\b`)
)

// moduleRoot is the repository root, two levels above this package.
func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !bytes.Contains(mod, []byte("module github.com/teamlead-com/cerbix\n")) {
		t.Fatalf("%s is not the module root (go.mod: %v)", root, err)
	}
	return root
}

// productSQLFindings scans every non-test .go file under root/dirs, except under root/exclude, and
// reports each string literal that holds a TRUNCATE statement or a pg_terminate_backend call.
// Comments are not literals, so a comment that names either is not a finding. It returns the
// number of files it scanned too, so a caller can tell an empty result from a blind scan.
func productSQLFindings(root string, dirs []string, exclude string) ([]string, int, error) {
	var out []string
	scanned := 0
	excluded := filepath.Join(root, exclude) + string(filepath.Separator)
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if exclude != "" && strings.HasPrefix(path, excluded) {
				return nil
			}
			scanned++
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					text = lit.Value
				}
				pos := fset.Position(lit.Pos())
				if truncateStatement.MatchString(text) {
					out = append(out, fmt.Sprintf("%s:%d: a TRUNCATE statement in product code", rel, pos.Line))
				}
				if terminateBackend.MatchString(text) {
					out = append(out, fmt.Sprintf("%s:%d: pg_terminate_backend in product code", rel, pos.Line))
				}
				return true
			})
			return nil
		})
		if err != nil {
			return nil, scanned, err
		}
	}
	return out, scanned, nil
}

func TestNoProductCodeTruncatesOrEndsBackends(t *testing.T) {
	root := moduleRoot(t)
	found, scanned, err := productSQLFindings(root, []string{"internal", "cmd"}, filepath.Join("internal", "testdb"))
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 300 {
		t.Fatalf("scanned %d product files, want the whole module (is the tree where the guard expects it?)", scanned)
	}
	for _, f := range found {
		t.Errorf("%s — emptying tables and ending backends are test support: they belong in internal/testdb, "+
			"which the product never imports", f)
	}
}

// The exclusion above is safe only while no product code reaches this package: neither the binary's
// dependency graph nor any package's own (non-test) imports name it.
func TestTheProductBinaryDoesNotContainTheTestDatabaseHelper(t *testing.T) {
	root := moduleRoot(t)
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go tool is needed to list the binary's dependencies: %v", err)
	}
	list := func(args ...string) []string {
		t.Helper()
		cmd := exec.Command(goTool, append([]string{"list"}, args...)...)
		cmd.Dir = root
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}
	deps := list("-deps", "./cmd/cerbix")
	if len(deps) < 30 {
		t.Fatalf("go list -deps ./cmd/cerbix listed %d packages, want the whole graph", len(deps))
	}
	for _, p := range deps {
		if p == selfImportPath {
			t.Errorf("cmd/cerbix depends on %s: the product binary would carry the test-database helper", selfImportPath)
		}
	}
	for _, line := range list("-f", `{{.ImportPath}}{{range .Imports}} {{.}}{{end}}`, "./...") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == selfImportPath {
			continue
		}
		for _, imp := range fields[1:] {
			if imp == selfImportPath {
				t.Errorf("%s imports %s from a non-test file: only tests may", fields[0], selfImportPath)
			}
		}
	}
}

// The scan sees each shape it claims to, and leaves alone the ones it claims to allow.
func TestTheProductSQLScanSeesEachShape(t *testing.T) {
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
	write("internal/a/raw.go", "package a\nconst q = `TRUNCATE monitors RESTART IDENTITY CASCADE`\n")
	write("internal/a/interp.go", "package a\nvar q = \"truncate table only pull_jobs;\"\n")
	write("internal/a/list.go", "package a\nvar q = \"TRUNCATE users, organizations\"\n")
	write("cmd/b/kill.go", "package main\nvar q = `SELECT pg_terminate_backend(pid) FROM pg_stat_activity`\n")
	write("internal/a/prose.go", "package a\n// TRUNCATE monitors and pg_terminate_backend in a comment.\n"+
		"var m = \"store: truncate all: %w\"\nvar o = \"store: truncate all (db check): %w\"\nvar n = \"a value truncated to 2000\"\n")
	write("internal/a/a_test.go", "package a\nconst q = `TRUNCATE monitors`\n")
	write("internal/testdb/x.go", "package testdb\nconst q = `TRUNCATE monitors`\nconst k = `pg_terminate_backend`\n")
	found, scanned, err := productSQLFindings(root, []string{"internal", "cmd"}, filepath.Join("internal", "testdb"))
	if err != nil {
		t.Fatal(err)
	}
	if scanned != 5 {
		t.Errorf("scanned %d files, want 5 (tests and the excluded package are not scanned)", scanned)
	}
	want := []string{
		"cmd/b/kill.go:2: pg_terminate_backend in product code",
		"internal/a/interp.go:2: a TRUNCATE statement in product code",
		"internal/a/list.go:2: a TRUNCATE statement in product code",
		"internal/a/raw.go:2: a TRUNCATE statement in product code",
	}
	sort.Strings(found)
	if strings.Join(found, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(found, "\n"), strings.Join(want, "\n"))
	}
}
