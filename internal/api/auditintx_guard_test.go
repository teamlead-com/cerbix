package api_test

import (
	"go/ast"
	"go/constant"
	"go/types"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// iter-0232 round 7, step 13: no handler writes an audit row after its act committed.
//
// Before, every audited act of internal/api wrote its row from the handler once the act's store method
// had returned (h.audit → store.RecordAudit), in a transaction of its own: the act could stand without
// its row. Now each act's store method writes the row in the act's transaction. The guard keeps a new
// door from going back: it reads internal/store by its TYPES (typeCheckStore) and refuses an exported
// entry that internal/api — or internal/settings, which the API saves the instance's settings through —
// can call, and whose reach (calls, method values, closures, at any depth: guard 2's call graph)
// inserts into audit_logs while writing nothing else. Such an entry can only be called beside an act,
// never inside its transaction. A handler-side audit helper (a method named audit) is refused too.
// Its limit: an entry that writes an act AND an audit row is not proved to write them in one
// transaction — the per-path tests do that (internal/store, TestEveryAuditedActWritesItsRowInItsTransaction).

var (
	auditLogsInsert = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+(?:public\.)?"?audit_logs\b`)
	// anyWrite names the table of each write a statement makes: an INSERT, a DELETE, or an UPDATE whose
	// table (and alias) is followed by SET — not a row lock's FOR UPDATE, not ON CONFLICT DO UPDATE SET.
	anyWrite = regexp.MustCompile(`(?is)\b(?:INSERT\s+INTO|DELETE\s+FROM)\s+(?:ONLY\s+)?(?:public\.)?"?([a-z_][a-z0-9_]*)` +
		`|\bUPDATE\s+(?:ONLY\s+)?(?:public\.)?"?([a-z_][a-z0-9_]*)"?\s+(?:(?:AS\s+)?[a-z_][a-z0-9_]*\s+)?SET\b`)
)

// auditWrites classifies each function of the checked package: does its body hold a constant statement
// inserting into audit_logs, and one writing any other table.
func auditWrites(c *checkedPackage) (audits, others map[*types.Func]bool) {
	audits, others = map[*types.Func]bool{}, map[*types.Func]bool{}
	for _, file := range c.files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			obj, ok := c.info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				tv, ok := c.info.Types[e]
				if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
					return true
				}
				s := constant.StringVal(tv.Value)
				if auditLogsInsert.MatchString(s) {
					audits[obj] = true
				}
				for _, m := range anyWrite.FindAllStringSubmatch(s, -1) {
					if table := strings.ToLower(m[1] + m[2]); table != "audit_logs" {
						others[obj] = true
					}
				}
				return false
			})
		}
	}
	return audits, others
}

// auditOnlyEntries is the guard's answer: each exported entry named in called whose reach inserts an
// audit row and writes nothing else.
func auditOnlyEntries(c *checkedPackage, called map[string]bool) []string {
	a := analyzeStore(c)
	audits, others := auditWrites(c)
	var out []string
	for _, sf := range a.order {
		if !sf.obj.Exported() || !called[sf.obj.Name()] {
			continue
		}
		seen := map[*types.Func]bool{sf.obj: true}
		queue := []*types.Func{sf.obj}
		audit, other := false, false
		for len(queue) > 0 {
			f := queue[0]
			queue = queue[1:]
			audit = audit || audits[f]
			other = other || others[f]
			if g := a.funcs[f]; g != nil {
				for _, e := range g.edges {
					if !seen[e] {
						seen[e] = true
						queue = append(queue, e)
					}
				}
			}
		}
		if audit && !other {
			out = append(out, sf.obj.Name())
		}
	}
	sort.Strings(out)
	return out
}

func TestNoHandlerWritesAnAuditRowAfterItsAct(t *testing.T) {
	var files []*ast.File
	for _, dir := range []string{"../api", "../settings"} {
		for _, f := range parseNonTestGoFiles(t, dir, 0) {
			files = append(files, f)
		}
	}
	c := typeCheckStore(t)
	audits, _ := auditWrites(c)
	if len(audits) < 10 {
		t.Fatalf("the guard found %d functions inserting into audit_logs in internal/store — the pattern no longer reads the statements", len(audits))
	}
	for _, name := range auditOnlyEntries(c, selectorNamesIn(files)) {
		t.Errorf("internal/api can call store.%s, which writes an audit row and no act: the row would be written beside its "+
			"act, after it committed — write it in the act's own transaction (iter-0232 round 7, step 13)", name)
	}
	for _, f := range parseNonTestGoFiles(t, "../api", 0) {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == "audit" {
				t.Errorf("internal/api declares a handler-side audit helper (%s.audit): an act's audit row is the store's, "+
					"in the act's transaction", recvName(fd))
			}
		}
	}
}

func recvName(fd *ast.FuncDecl) string {
	switch x := fd.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return "*" + id.Name
		}
	case *ast.Ident:
		return x.Name
	}
	return "?"
}

const auditOnlyFixture = `package store

type Context interface{}
type Tx interface {
	Exec(ctx Context, sql string, args ...any) error
}
type Store struct{ pool Tx }

const auditSQL = "INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target) VALUES ($1, $2, $3, $4, $5)"

func (s *Store) RecordThing(ctx Context) error { return s.insertAudit(ctx) }

func (s *Store) insertAudit(ctx Context) error { return s.pool.Exec(ctx, auditSQL) }

func (s *Store) DeleteThing(ctx Context, id string) error {
	if err := s.pool.Exec(ctx, "DELETE FROM things WHERE id = $1", id); err != nil {
		return err
	}
	return s.insertAudit(ctx)
}

func (s *Store) RenameThing(ctx Context) error {
	run := func() error { return s.pool.Exec(ctx, "UPDATE things SET name = $2 WHERE id = $1") }
	if err := run(); err != nil {
		return err
	}
	return s.insertAudit(ctx)
}

func (s *Store) NoteThing(ctx Context) error {
	write := func() error { return s.pool.Exec(ctx, "insert into audit_logs (org_id, action) values (NULL, 'thing.noted')") }
	return write()
}

func (s *Store) MachineAudit(ctx Context) error { return s.insertAudit(ctx) }
`

// The guard on a fixture: an entry the API calls that reaches an audit insert and no other write —
// through a helper and a named constant, or in a closure — is reported; one that also writes its act is
// not, through a closure either; and an audit-only entry the API does not call is not.
func TestTheAuditAfterTheActGuardFailsOnAFixtureThatViolatesIt(t *testing.T) {
	c := typeCheckFixture(t, auditOnlyFixture)
	called := map[string]bool{"RecordThing": true, "DeleteThing": true, "RenameThing": true, "NoteThing": true}
	got := auditOnlyEntries(c, called)
	want := []string{"NoteThing", "RecordThing"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the guard reported %v, want %v", got, want)
	}
}
