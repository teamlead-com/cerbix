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

// iter-0232 round 6 item 14 (round 5's open defect 3): no audit row a principal causes names nobody.
//
// An audit row whose actor_user_id is NULL and whose via_token is false reads as an act by nobody:
// right for a machine (a file provider's apply, a repair's restatement), a defect on a path a user or
// a token calls — `service.deleted` was written that way for every deletion. The guard reads the
// store by its TYPES (typeCheckStore): a function of internal/store that holds a constant statement
// inserting into audit_logs with the literal actor `NULL, false` writes an anonymous row, and no
// exported entry that internal/api calls may reach one — through calls, method values or closures, at
// any depth (the call graph of guard 2). A machine writer stays legal for exactly as long as nothing
// the API calls can reach it.

// anonymousAuditInsert matches an INSERT INTO audit_logs whose values name no actor: the literal NULL
// user followed by the literal false token flag.
var anonymousAuditInsert = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+(public\.)?"?audit_logs\b.*?\bNULL\s*,\s*false\b`)

// auditActionOf names the action of an anonymous insert, for the report: the first quoted word after
// `false,`, or "?" when the action is a parameter.
var auditActionOf = regexp.MustCompile(`(?is)\bNULL\s*,\s*false\s*,\s*'([^']+)'`)

// anonymousAuditWriters maps each function of the checked package whose body holds an anonymous audit
// insert to the action it writes.
func anonymousAuditWriters(c *checkedPackage) map[*types.Func]string {
	out := map[*types.Func]string{}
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
				if !anonymousAuditInsert.MatchString(s) {
					return true
				}
				action := "?"
				if m := auditActionOf.FindStringSubmatch(s); m != nil {
					action = m[1]
				}
				out[obj] = action
				return false
			})
		}
	}
	return out
}

// selectorNamesIn is every name selected (`x.Name`) in the files: the store methods the API can call
// are among them, under whichever interface the handler holds the store.
func selectorNamesIn(files []*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				out[sel.Sel.Name] = true
			}
			return true
		})
	}
	return out
}

// principalAnonymousAudits is the guard's answer: for each exported entry of the store named in
// called that reaches an anonymous audit insert, one line naming the entry, the chain and the action.
func principalAnonymousAudits(c *checkedPackage, called map[string]bool) []string {
	a := analyzeStore(c)
	writers := anonymousAuditWriters(c)
	var out []string
	for _, sf := range a.order {
		if !sf.obj.Exported() || !called[sf.obj.Name()] {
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
		// Breadth first from the entry, so the chain reported is a shortest one.
		prev := map[*types.Func]*types.Func{sf.obj: nil}
		queue := []*types.Func{sf.obj}
		for len(queue) > 0 {
			f := queue[0]
			queue = queue[1:]
			if action, ok := writers[f]; ok {
				var chain []string
				for at := f; at != nil; at = prev[at] {
					chain = append([]string{at.Name()}, chain...)
				}
				out = append(out, sf.obj.Name()+": "+strings.Join(chain, " → ")+" writes "+action+" with actor NULL, via_token false")
				break
			}
			if g := a.funcs[f]; g != nil {
				for _, e := range g.edges {
					if _, seen := prev[e]; !seen {
						prev[e] = f
						queue = append(queue, e)
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestNoPrincipalPathWritesAnAuditRowNamingNobody(t *testing.T) {
	parsed := parseNonTestGoFiles(t, "../api", 0)
	files := make([]*ast.File, 0, len(parsed))
	for _, f := range parsed {
		files = append(files, f)
	}
	c := typeCheckStore(t)
	writers := anonymousAuditWriters(c)
	if len(writers) == 0 {
		t.Fatal("the guard found no anonymous audit insert in internal/store at all — the file provider's " +
			"apply writes one, so the pattern no longer reads the statements")
	}
	for f, action := range writers {
		t.Logf("anonymous audit writer %s: %s", f.Name(), action)
	}
	for _, hit := range principalAnonymousAudits(c, selectorNamesIn(files)) {
		t.Errorf("an entry internal/api calls writes an audit row naming nobody — %s; take the principal "+
			"(AuditActor) and write it (FR-026 §2)", hit)
	}
}

const auditFixture = `package store

type Context interface{}
type Tx interface {
	Exec(ctx Context, sql string, args ...any) error
}
type Store struct{ pool Tx }

const deletedSQL = ` + "`INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target)\n\tSELECT p.org_id, NULL, false, 'thing.deleted', $2 FROM projects p WHERE p.id = $1`" + `

func (s *Store) DeleteThing(ctx Context, id string) error { return s.audit(ctx, id) }

func (s *Store) audit(ctx Context, id string) error { return s.pool.Exec(ctx, deletedSQL, id) }

func (s *Store) ApplyBundle(ctx Context) error {
	return s.pool.Exec(ctx, "INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target) VALUES ($1, NULL, false, 'bundle.apply', $2)")
}

func (s *Store) RenameThing(ctx Context, actor *string, via bool) error {
	return s.pool.Exec(ctx, "INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target) VALUES ($1, $2, $3, 'thing.renamed', $4)", actor, via)
}

func (s *Store) PurgeThing(ctx Context) error {
	run := func() error { return s.pool.Exec(ctx, "insert into audit_logs (org_id, actor_user_id, via_token, action, target) values (NULL, NULL, FALSE, 'thing.purged', 'x')") }
	return run()
}
`

// The guard on a fixture: an entry the API calls that reaches an anonymous insert through a helper
// and a named constant, or runs one in a closure, is reported; the same insert under an entry only a
// machine calls is not; and an insert whose actor is a parameter is not anonymous.
func TestTheAnonymousAuditGuardFailsOnAFixtureThatViolatesIt(t *testing.T) {
	c := typeCheckFixture(t, auditFixture)
	called := map[string]bool{"DeleteThing": true, "RenameThing": true, "PurgeThing": true}
	got := principalAnonymousAudits(c, called)
	want := []string{
		"DeleteThing: DeleteThing → audit writes thing.deleted with actor NULL, via_token false",
		"PurgeThing: PurgeThing writes thing.purged with actor NULL, via_token false",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the guard reported\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
