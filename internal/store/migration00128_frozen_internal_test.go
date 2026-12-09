package store

import (
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 8 (review finding P2-1). Migration 00128 runs once, on a database at version 127,
// and it runs with the code of whatever release upgrades that database — a release that may have
// added columns since. Round 7's 00128 called the store's own helpers (the fence, the timeline, the
// schedule, the epoch, monitorColumns and scanMonitor), which follow the CURRENT schema: once a later
// migration adds a column to monitors and monitorColumns names it, an upgrade from 127 runs 00128
// before that column exists and fails. So 00128 is frozen at schema 128: its own statements, with
// explicit column lists, and no reference to code of this package that changes with the schema.

// migration00128File is the migration's source, the only file the freeze is about.
const migration00128File = "migration00128.go"

// schemaFollowingNames are the store's helpers round 7's 00128 called, each of which changes with the
// schema: named here so the refusal says which one came back, whatever else the general rule finds.
var schemaFollowingNames = []string{
	"revisionFenceSetSQL", "writeRevisionTimeline", "syncMonitorScheduleTx", "BumpEpochsForMonitor",
	"loadEpochMembers", "monitorColumns", "scanMonitor",
}

// frozenMigrationViolations parses src as migration00128.go and names every reference, by line, to
// (1) any of schemaFollowingNames — as an identifier or as a selector's name, so s.BumpEpochsForMonitor
// counts — and (2) any top-level declaration of the package's other files (other: name → file), so
// keyShareTenantsTx, dedupe or a *Store come back too. A name the file declares itself, at top level
// or locally, is resolved by the parser and is not a reference; a selector's name and a composite
// literal's key name a field, not a declaration of this package.
func frozenMigrationViolations(t *testing.T, src string, other map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, migration00128File, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", migration00128File, err)
	}
	listed := map[string]bool{}
	for _, n := range schemaFollowingNames {
		listed[n] = true
	}
	fields := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			fields[x.Sel] = true
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok {
				fields[id] = true
			}
		}
		return true
	})
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		line := fset.Position(id.Pos()).Line
		switch {
		case listed[id.Name]:
			out = append(out, fmt.Sprintf("%s:%d: %s, a helper that follows the current schema", migration00128File, line, id.Name))
		case id.Obj == nil && !fields[id] && other[id.Name] != "":
			out = append(out, fmt.Sprintf("%s:%d: %s, declared in %s", migration00128File, line, id.Name, other[id.Name]))
		}
		return true
	})
	return out
}

// packageDeclarations names every top-level declaration of the package's non-test files other than
// migration00128.go (methods excluded: without a value of the package's types, which the general
// rule refuses by their type's name, the file cannot reach one), with the file declaring it.
func packageDeclarations(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/store: %v", err)
	}
	fset := token.NewFileSet()
	out := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == migration00128File {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					out[d.Name.Name] = name
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, n := range s.Names {
							out[n.Name] = name
						}
					case *ast.TypeSpec:
						out[s.Name.Name] = name
					}
				}
			}
		}
	}
	if len(out) < 100 {
		t.Fatalf("found %d declarations in internal/store; the guard would pass on a package it cannot see", len(out))
	}
	return out
}

// TestMigration00128IsFrozenAtSchema128: the migration's file references none of the helpers round 7
// called and nothing else the package declares outside it.
func TestMigration00128IsFrozenAtSchema128(t *testing.T) {
	src, err := os.ReadFile(migration00128File)
	if err != nil {
		t.Fatal(err)
	}
	if got := frozenMigrationViolations(t, string(src), packageDeclarations(t)); len(got) != 0 {
		t.Fatalf("migration 00128 must run on a database at version 127 with the code of any later release, "+
			"so it uses its own statements with the columns of schema 128 and none of the package's code, "+
			"which follows the current schema; it references:\n  %s", strings.Join(got, "\n  "))
	}
}

// TestTheFrozenMigrationGuardSeesEachShape: the guard finds a listed name as an identifier and as a
// selector's name, and a package declaration, and leaves alone a local name, a field and a key.
func TestTheFrozenMigrationGuardSeesEachShape(t *testing.T) {
	other := map[string]string{"keyShareTenantsTx": "lock_order.go", "Store": "store.go", "dedupe": "dependencies.go", "rows": "x.go"}
	const src = `package store

func a(s *Store) {
	_ = monitorColumns
	s.BumpEpochsForMonitor()
	_ = keyShareTenantsTx
	_ = dedupe(nil)
}

func b() {
	rows := 1
	_ = rows
	_ = struct{ dedupe int }{dedupe: 1}
	var x struct{ keyShareTenantsTx int }
	_ = x.keyShareTenantsTx
}
`
	got := frozenMigrationViolations(t, src, other)
	want := []string{
		"migration00128.go:3: Store, declared in store.go",
		"migration00128.go:4: monitorColumns, a helper that follows the current schema",
		"migration00128.go:5: BumpEpochsForMonitor, a helper that follows the current schema",
		"migration00128.go:6: keyShareTenantsTx, declared in lock_order.go",
		"migration00128.go:7: dedupe, declared in dependencies.go",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the guard found:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// v127 is a database of its own at schema version 127, the last before 00128: rows are written into it
// with explicit column lists, as a release of that version stored them, never through the store's
// code, which follows the current schema. upgrade then runs Migrate, as the new release's start does,
// and opens the store on the result.
type v127 struct {
	t    *testing.T
	ctx  context.Context
	dsn  string
	pool *pgxpool.Pool
	st   *Store // the store on the upgraded database; nil before upgrade
}

func newV127(t *testing.T) *v127 {
	t.Helper()
	gate := os.Getenv(testdb.DSNEnv)
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the migration 00128 tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(admin.Close)
	name := fmt.Sprintf("cerbix_test_m128_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	t.Cleanup(func() { dropProbeDatabase(t, admin, name) })
	u, err := url.Parse(gate)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	v := &v127{t: t, ctx: ctx, dsn: u.String()}
	db, err := sql.Open("pgx", v.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 127); err != nil {
		t.Fatalf("migrate to 127: %v", err)
	}
	if v.pool, err = pgxpool.New(ctx, v.dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.pool.Close)
	return v
}

// upgrade brings the database to the head of the tree, 00128 included unless it is recorded as
// applied, and opens the store on it.
func (v *v127) upgrade() *Store {
	v.t.Helper()
	if err := Migrate(v.ctx, v.dsn); err != nil {
		v.t.Fatalf("upgrade from version 127: %v", err)
	}
	if v.st == nil {
		st, err := Open(v.ctx, v.dsn)
		if err != nil {
			v.t.Fatalf("open: %v", err)
		}
		v.t.Cleanup(st.Close)
		v.st = st
	}
	return v.st
}

// rerun00128 runs 00128 once more over the upgraded database, as goose runs it again when a process
// died between the migration's commit and its version row: the migration's own Up, on a database/sql
// handle. Not through goose — once a later migration exists, goose refuses a version row removed
// below the newest applied one ("found 1 missing migrations"). Only to show that a second run writes
// nothing.
func (v *v127) rerun00128() {
	v.t.Helper()
	db, err := sql.Open("pgx", v.dsn)
	if err != nil {
		v.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := migrate00128Up(v.ctx, db); err != nil {
		v.t.Fatalf("run 00128 again: %v", err)
	}
}

// seedTenant writes an organization and its project as version 127 stores them.
func (v *v127) seedTenant(slug string) (orgID, projectID string) {
	v.t.Helper()
	if err := v.pool.QueryRow(v.ctx, `INSERT INTO organizations (slug, name) VALUES ($1, $1) RETURNING id::text`, slug).Scan(&orgID); err != nil {
		v.t.Fatalf("organization: %v", err)
	}
	if err := v.pool.QueryRow(v.ctx, `INSERT INTO projects (org_id, slug, name) VALUES ($1, $2, $2) RETURNING id::text`, orgID, slug).Scan(&projectID); err != nil {
		v.t.Fatalf("project: %v", err)
	}
	return orgID, projectID
}
