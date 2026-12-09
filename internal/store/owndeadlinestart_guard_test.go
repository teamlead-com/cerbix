package store

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// iter-0232 round 3 (D-0297), P2-7: a transaction start or connection acquisition under a context
// whose deadline the store set itself must pass its error through cutByOwnDeadline — through
// beginUnder, beginTxUnder or acquireUnder (deadlinetx.go) — or a BEGIN whose write that deadline cut
// at the socket answers `write failed: … i/o timeout`, which no budget check recognises.
//
// The guard reads the package's non-test sources. An OWN-deadline context is:
//   - one assigned from context.WithDeadline*/WithTimeout* in the package;
//   - one derived from an own one by another context.With* (not WithoutCancel, which drops the
//     deadline);
//   - one assigned, at a context.Context result, from a package function whose body makes a
//     deadline context (evaluationOpening);
//   - a context.Context parameter of a package function or method that some call passes an own one
//     to, at that position — callees are matched by name, so a method shares the verdict of every
//     package function of its name: the guard errs towards more sites, never fewer.
//
// A raw Begin, BeginTx, Acquire, BeginFunc or BeginTxFunc call whose first argument is an own
// context fails the guard, except inside the three helpers. Not followed: a function literal's
// parameters (a closure handed an own context by the function it is passed to), a context carried in
// a struct field, and a deadline set outside the package — a caller's deadline is the caller's, and
// the leader's steps tell it from a stop by its context's cause, not by the error's text.
func TestEveryStartUnderAnOwnDeadlineIsCut(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	srcs := map[string][]byte{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		srcs[f] = b
	}
	if len(srcs) < 50 {
		t.Fatalf("read %d source files; the guard is not reading the package", len(srcs))
	}
	raw, wrapped := ownDeadlineStarts(t, srcs)
	for _, w := range wrapped {
		t.Logf("wrapped: %s", w)
	}
	if len(wrapped) < 10 {
		t.Errorf("found %d wrapped starts under an own deadline; the guard has stopped finding them", len(wrapped))
	}
	for _, r := range raw {
		t.Errorf("%s: a start under an own deadline is not cut by it — use beginUnder, beginTxUnder or acquireUnder", r)
	}
}

// The guard against planted sources: every form it claims to follow is found, and a start under a
// caller's context, or through a helper, is not.
func TestTheOwnDeadlineStartGuardReadsEveryForm(t *testing.T) {
	src := `package store

import "context"

func direct(ctx context.Context, s *Store) {
	ctx, cancel := context.WithTimeout(ctx, 1)
	defer cancel()
	s.pool.Begin(ctx) // FLAG direct
}

func derived(ctx context.Context, s *Store) {
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	cctx, cancel2 := context.WithCancel(dctx)
	defer cancel2()
	s.pool.BeginTx(cctx, opts) // FLAG derived
}

func detached(ctx context.Context, s *Store) {
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	free := context.WithoutCancel(dctx)
	s.pool.Begin(free)
}

func caller(ctx context.Context, s *Store) {
	ctx, cancel := context.WithTimeout(ctx, 1)
	defer cancel()
	callee(s, ctx)
	s.helped(ctx)
}

func callee(s *Store, inner context.Context) {
	s.pool.Acquire(inner) // FLAG param
}

func (s *Store) helped(ctx context.Context) {
	beginUnder(ctx, s.pool)
	acquireUnder(ctx, s.pool)
}

func opening(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 1)
}

func returned(ctx context.Context, s *Store) {
	octx, cancel := opening(ctx)
	defer cancel()
	pgx.BeginFunc(octx, s.pool, nil) // FLAG returned
}

func callers(ctx context.Context, s *Store) {
	s.pool.Begin(ctx)
}

func beginUnder(ctx context.Context, db any) { db.Begin(ctx) }
func acquireUnder(ctx context.Context, pool any) { pool.Acquire(ctx) }
`
	raw, wrapped := ownDeadlineStarts(t, map[string][]byte{"planted.go": []byte(src)})
	var got []string
	for _, r := range raw {
		got = append(got, r[strings.Index(r, "FLAG")+len("FLAG "):])
	}
	sort.Strings(got)
	if want := []string{"derived", "direct", "param", "returned"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the guard flagged %q; want %q (all: %q)", got, want, raw)
	}
	if len(wrapped) != 2 {
		t.Fatalf("the guard saw %d wrapped starts %q; want the two in helped", len(wrapped), wrapped)
	}
}

// ownDeadlineStarts answers each raw start under an own-deadline context (file:line, function, the
// call and its source line's comment), and each start made through a helper under one.
func ownDeadlineStarts(t *testing.T, srcs map[string][]byte) (raw, wrapped []string) {
	t.Helper()
	fset := token.NewFileSet()
	type fn struct {
		decl *ast.FuncDecl
		file string
	}
	str := func(n ast.Node) string {
		var b bytes.Buffer
		_ = printer.Fprint(&b, fset, n)
		return b.String()
	}
	isCtxType := func(e ast.Expr) bool { return str(e) == "context.Context" }
	makesDeadline := func(s string) bool {
		return strings.HasPrefix(s, "context.WithDeadline") || strings.HasPrefix(s, "context.WithTimeout")
	}
	byName := map[string][]*fn{}
	var all []*fn
	lines := map[string][]string{}
	names := make([]string, 0, len(srcs))
	for name := range srcs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		af, err := parser.ParseFile(fset, name, srcs[name], parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		lines[name] = strings.Split(string(srcs[name]), "\n")
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				f := &fn{decl: fd, file: name}
				byName[fd.Name.Name] = append(byName[fd.Name.Name], f)
				all = append(all, f)
			}
		}
	}
	// returnsOwn: a package function whose body makes a deadline context and whose results include a
	// context.Context, by name → the indexes of those results.
	returnsOwn := map[string][]int{}
	for _, f := range all {
		if f.decl.Type.Results == nil {
			continue
		}
		deadline := false
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok && makesDeadline(str(ce.Fun)) {
				deadline = true
			}
			return true
		})
		if !deadline {
			continue
		}
		i := 0
		for _, r := range f.decl.Type.Results.List {
			n := len(r.Names)
			if n == 0 {
				n = 1
			}
			for k := 0; k < n; k++ {
				if isCtxType(r.Type) {
					returnsOwn[f.decl.Name.Name] = append(returnsOwn[f.decl.Name.Name], i)
				}
				i++
			}
		}
	}
	own := map[*fn]map[string]bool{}
	mark := func(f *fn, v string) bool {
		if v == "_" || v == "" {
			return false
		}
		if own[f] == nil {
			own[f] = map[string]bool{}
		}
		if own[f][v] {
			return false
		}
		own[f][v] = true
		return true
	}
	calleeName := func(ce *ast.CallExpr) string {
		switch fe := ce.Fun.(type) {
		case *ast.Ident:
			return fe.Name
		case *ast.SelectorExpr:
			return fe.Sel.Name
		}
		return ""
	}
	for changed := true; changed; {
		changed = false
		for _, f := range all {
			ast.Inspect(f.decl.Body, func(n ast.Node) bool {
				if as, ok := n.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
					if ce, ok := as.Rhs[0].(*ast.CallExpr); ok {
						fun := str(ce.Fun)
						lhs := func(i int) string {
							if i < len(as.Lhs) {
								if id, ok := as.Lhs[i].(*ast.Ident); ok {
									return id.Name
								}
							}
							return ""
						}
						switch {
						case makesDeadline(fun):
							changed = mark(f, lhs(0)) || changed
						case strings.HasPrefix(fun, "context.With") && fun != "context.WithoutCancel" && len(ce.Args) > 0:
							if a, ok := ce.Args[0].(*ast.Ident); ok && own[f][a.Name] {
								changed = mark(f, lhs(0)) || changed
							}
						default:
							for _, i := range returnsOwn[calleeName(ce)] {
								changed = mark(f, lhs(i)) || changed
							}
						}
					}
				}
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				for ai, arg := range ce.Args {
					a, ok := arg.(*ast.Ident)
					if !ok || !own[f][a.Name] {
						continue
					}
					for _, g := range byName[calleeName(ce)] {
						pos := 0
						for _, p := range g.decl.Type.Params.List {
							if len(p.Names) == 0 {
								pos++
								continue
							}
							for _, pn := range p.Names {
								if pos == ai && isCtxType(p.Type) {
									changed = mark(g, pn.Name) || changed
								}
								pos++
							}
						}
					}
				}
				return true
			})
		}
	}
	helpers := map[string]bool{"beginUnder": true, "beginTxUnder": true, "acquireUnder": true}
	starts := map[string]bool{"Begin": true, "BeginTx": true, "Acquire": true, "BeginFunc": true, "BeginTxFunc": true}
	for _, f := range all {
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || len(ce.Args) == 0 {
				return true
			}
			a, ok := ce.Args[0].(*ast.Ident)
			if !ok || !own[f][a.Name] {
				return true
			}
			pos := fset.Position(ce.Pos())
			at := fmt.Sprintf("%s:%d %s: %s", pos.Filename, pos.Line, f.decl.Name.Name,
				strings.TrimSpace(lines[f.file][pos.Line-1]))
			name := calleeName(ce)
			if _, sel := ce.Fun.(*ast.SelectorExpr); sel && starts[name] && !helpers[f.decl.Name.Name] {
				raw = append(raw, at)
			} else if helpers[name] {
				wrapped = append(wrapped, at)
			}
			return true
		})
	}
	sort.Strings(raw)
	sort.Strings(wrapped)
	return raw, wrapped
}
