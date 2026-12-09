package logging

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// iter-0232 round 2 (defect 12): slog writes its own `time`, `level` and `msg` first, and a
// logging call that passes one of those names as an attribute key writes a second copy of it into
// the same JSON object — a reader keeps one or the other, a log pipeline that indexes by key loses
// the record's own level or message. No logging call in the product may pass one.

// reservedKeys are slog's built-in keys (slog.TimeKey, slog.LevelKey, slog.MessageKey).
var reservedKeys = map[string]bool{"time": true, "level": true, "msg": true}

// slogKeyStart is, for each logging function or method name, the index of its first key/value
// argument: Info(msg, args...), InfoContext(ctx, msg, args...), Log(ctx, level, msg, args...),
// LogAttrs(ctx, level, msg, attrs...), With(args...).
var slogKeyStart = map[string]int{
	"Debug": 1, "Info": 1, "Warn": 1, "Error": 1,
	"DebugContext": 2, "InfoContext": 2, "WarnContext": 2, "ErrorContext": 2,
	"Log": 3, "LogAttrs": 3, "With": 0,
}

// slogAttrConstructors are slog's Attr constructors: their first argument is the attribute's key.
var slogAttrConstructors = map[string]bool{
	"String": true, "Int": true, "Int64": true, "Uint64": true, "Float64": true, "Bool": true,
	"Time": true, "Duration": true, "Any": true, "Group": true,
}

type parsedFile struct {
	rel  string
	fset *token.FileSet
	file *ast.File
}

// importedNames maps each name a file binds to an imported package to that package's path.
func importedNames(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = path
	}
	return out
}

// wrapperKey names a logging wrapper: a package-level function by its name, a method by ".name".
type wrapperKey string

// loggingCall reports whether call is a logging call and the index of its first key/value
// argument: slog's own functions, the methods of those names on any value (a *slog.Logger, a
// field or variable holding one), and the module's wrappers. A call on another imported package
// (http.Error, t.Error is a test and not scanned) is not one.
func loggingCall(call *ast.CallExpr, imports map[string]string, wrappers map[wrapperKey]int) (int, bool) {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		name := fn.Sel.Name
		if x, ok := fn.X.(*ast.Ident); ok {
			if path, isPkg := imports[x.Name]; isPkg {
				if path == "log/slog" {
					i, ok := slogKeyStart[name]
					return i, ok
				}
				if i, ok := wrappers[wrapperKey(name)]; ok && strings.HasSuffix(path, "/internal/logging") {
					return i, true
				}
				return 0, false
			}
		}
		if i, ok := wrappers[wrapperKey("."+name)]; ok {
			return i, true
		}
		i, ok := slogKeyStart[name]
		return i, ok
	case *ast.Ident:
		i, ok := wrappers[wrapperKey(fn.Name)]
		return i, ok
	}
	return 0, false
}

// findWrappers finds every function or method that forwards its final `...any` parameter into a
// logging call (directly, or inside an append), to a fixed point: a wrapper of a wrapper is one.
// The value is the index of that variadic parameter, where the wrapper's keys start.
func findWrappers(files []parsedFile) map[wrapperKey]int {
	wrappers := map[wrapperKey]int{}
	for changed := true; changed; {
		changed = false
		for _, pf := range files {
			imports := importedNames(pf.file)
			for _, decl := range pf.file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				key := wrapperKey(fd.Name.Name)
				if fd.Recv != nil {
					key = wrapperKey("." + fd.Name.Name)
				}
				if _, done := wrappers[key]; done {
					continue
				}
				params := fd.Type.Params.List
				if len(params) == 0 {
					continue
				}
				last := params[len(params)-1]
				ell, ok := last.Type.(*ast.Ellipsis)
				if !ok || len(last.Names) != 1 {
					continue
				}
				if id, ok := ell.Elt.(*ast.Ident); !ok || (id.Name != "any") {
					if it, ok := ell.Elt.(*ast.InterfaceType); !ok || len(it.Methods.List) != 0 {
						continue
					}
				}
				variadic := last.Names[0].Name
				index := 0
				for _, p := range params[:len(params)-1] {
					index += max(len(p.Names), 1)
				}
				forwards := false
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || forwards {
						return !forwards
					}
					if _, ok := loggingCall(call, imports, wrappers); !ok || !call.Ellipsis.IsValid() {
						return true
					}
					ast.Inspect(call.Args[len(call.Args)-1], func(m ast.Node) bool {
						if id, ok := m.(*ast.Ident); ok && id.Name == variadic {
							forwards = true
						}
						return !forwards
					})
					return !forwards
				})
				if forwards {
					wrappers[key] = index
					changed = true
				}
			}
		}
	}
	return wrappers
}

// stringKey is the value of a string literal, or ok=false.
func stringKey(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// attrKey is the key of an slog Attr built in place — slog.String("k", …) and the other
// constructors, or slog.Attr{Key: "k"} — or ok=false.
func attrKey(e ast.Expr, imports map[string]string) (string, bool, bool) {
	switch v := e.(type) {
	case *ast.CallExpr:
		sel, ok := v.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", false, false
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok || imports[x.Name] != "log/slog" || !slogAttrConstructors[sel.Sel.Name] || len(v.Args) == 0 {
			return "", false, false
		}
		k, lit := stringKey(v.Args[0])
		return k, lit, true
	case *ast.CompositeLit:
		sel, ok := v.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Attr" {
			return "", false, false
		}
		if x, ok := sel.X.(*ast.Ident); !ok || imports[x.Name] != "log/slog" {
			return "", false, false
		}
		for _, el := range v.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Key" {
					k, lit := stringKey(kv.Value)
					return k, lit, true
				}
			}
		}
		return "", false, true
	}
	return "", false, false
}

// keysOf walks a logging call's key/value arguments the way slog reads them — a string is a key
// and the next argument its value, an Attr stands alone — and reports every key it can read. A
// trailing `append([]any{…}, more...)...` and an `[]any{…}...` literal are read the same way.
func keysOf(args []ast.Expr, ellipsis bool, imports map[string]string, report func(key string, at ast.Node)) {
	if ellipsis && len(args) > 0 {
		last := args[len(args)-1]
		args = args[:len(args)-1]
		defer func() {
			switch v := last.(type) {
			case *ast.CompositeLit:
				keysOf(v.Elts, false, imports, report)
			case *ast.CallExpr:
				if id, ok := v.Fun.(*ast.Ident); ok && id.Name == "append" && len(v.Args) > 0 {
					if lit, ok := v.Args[0].(*ast.CompositeLit); ok {
						keysOf(lit.Elts, false, imports, report)
					}
					keysOf(v.Args[1:], v.Ellipsis.IsValid(), imports, report)
				}
			}
		}()
	}
	for i := 0; i < len(args); i++ {
		if k, lit, isAttr := attrKey(args[i], imports); isAttr {
			if lit {
				report(k, args[i])
			}
			continue
		}
		if k, ok := stringKey(args[i]); ok {
			report(k, args[i])
		}
		i++ // a key (literal or not) is followed by its value
	}
}

// reservedKeyFindings scans every file and returns each logging call that passes a reserved key,
// as "file:line: call key".
func reservedKeyFindings(files []parsedFile) []string {
	wrappers := findWrappers(files)
	var out []string
	for _, pf := range files {
		imports := importedNames(pf.file)
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			start, ok := loggingCall(call, imports, wrappers)
			if !ok || start > len(call.Args) {
				return true
			}
			name := types.ExprString(call.Fun)
			msg := ""
			if start > 0 {
				if s, ok := stringKey(call.Args[start-1]); ok {
					msg = " " + s
				}
			}
			keysOf(call.Args[start:], call.Ellipsis.IsValid(), imports, func(key string, at ast.Node) {
				if reservedKeys[key] {
					out = append(out, fmt.Sprintf("%s:%d: %s%s key %q", pf.rel, pf.fset.Position(at.Pos()).Line,
						name, msg, key))
				}
			})
			return true
		})
	}
	sort.Strings(out)
	return out
}

func parseSource(t *testing.T, name, src string) parsedFile {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	return parsedFile{rel: name, fset: fset, file: f}
}

// productFiles parses every non-test .go file under the module's cmd/ and internal/.
func productFiles(t *testing.T) []parsedFile {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if mod, err := os.ReadFile(filepath.Join(root, "go.mod")); err != nil ||
		!bytes.Contains(mod, []byte("module github.com/teamlead-com/cerbix\n")) {
		t.Fatalf("%s is not the module root (go.mod: %v)", root, err)
	}
	var files []parsedFile
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			files = append(files, parsedFile{rel: filepath.ToSlash(rel), fset: fset, file: f})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) < 300 {
		t.Fatalf("scanned %d product files; the walk is blind", len(files))
	}
	return files
}

// No logging call in the product passes `time`, `level` or `msg` as an attribute key.
func TestNoLoggingCallPassesAReservedSlogKey(t *testing.T) {
	files := productFiles(t)
	wrappers := findWrappers(files)
	for _, want := range []wrapperKey{".stepFailed", ".logEvent", ".warnThrottled", "Critical"} {
		if _, ok := wrappers[want]; !ok {
			t.Errorf("the guard does not see %s as a logging wrapper; it found %v", want, wrappers)
		}
	}
	for _, f := range reservedKeyFindings(files) {
		t.Errorf("%s: slog writes its own; this call writes a second one into the same line", f)
	}
}

// The guard reads every form a reserved key can take: slog's functions, a Logger's methods, With,
// LogAttrs, the Attr constructors and literal, an append into the variadic part, and a wrapper of
// a wrapper. A form it cannot read would make TestNoLoggingCallPassesAReservedSlogKey blind to it.
func TestTheReservedKeyGuardReadsEveryForm(t *testing.T) {
	src := `package p

import (
	"context"
	"log/slog"
	"net/http"

	lg "github.com/teamlead-com/cerbix/internal/logging"
)

type S struct{ logger *slog.Logger }

func (s *S) failed(ctx context.Context, level slog.Level, msg string, args ...any) {
	s.logger.Log(ctx, level, msg, args...)
}

func (s *S) outer(msg string, kv ...any) { s.failed(nil, 0, msg, append([]any{"a", 1}, kv...)...) }

func f(s *S, l *slog.Logger, w http.ResponseWriter) {
	slog.Info("m1", "level", 80)                                  // 1
	l.Warn("m2", "kind", "sms", "msg", "x")                        // 2
	s.logger.ErrorContext(context.Background(), "m3", "time", 1)   // 3
	l.With("level", 1).Info("m4")                                  // 4
	l.LogAttrs(nil, 0, "m5", slog.Int("level", 1))                 // 5
	l.Info("m6", slog.Attr{Key: "time"})                           // 6
	l.Info("m7", append([]any{"msg", 1}, "b", 2)...)               // 7
	s.failed(nil, 0, "m8", "level", 1)                             // 8
	s.outer("m9", "time", 1)                                       // 9
	lg.Critical(l, "m10", "level", 1)                              // 10
	l.Info("ok", "kind", "level", "threshold", 80, slog.String("a", "level"))
	http.Error(w, "level", 400)
}
`
	files := []parsedFile{parseSource(t, "fixture.go", src),
		parseSource(t, "internal/logging/logger.go", `package logging

import (
	"context"
	"log/slog"
)

func Critical(logger *slog.Logger, msg string, args ...any) { logger.Log(context.Background(), 0, msg, args...) }
`)}
	got := reservedKeyFindings(files)
	if len(got) != 10 {
		t.Fatalf("the guard found %d of the fixture's 10 reserved keys:\n%s", len(got), strings.Join(got, "\n"))
	}
	for i := 1; i <= 10; i++ {
		want := fmt.Sprintf(" m%d key", i)
		if i == 4 {
			want = "l.With key" // With carries no message
		}
		found := false
		for _, g := range got {
			if strings.Contains(g, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("the guard missed the fixture's case %d (%q):\n%s", i, want, strings.Join(got, "\n"))
		}
	}
}
