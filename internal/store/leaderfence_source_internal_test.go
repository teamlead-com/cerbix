package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// FR-049 I2, I3, from the source (func-leader-epoch-fence §6): outside the fenced method no code in
// internal/store begins a transaction or sends a statement on a work connection, and no budgeted
// function receives the lock connection. Round 2 (P3-1): only the fenced opening takes a work
// connection, and the bookkeeping that takes, hands back and closes one sends no statement. The
// recorder test proves the same at run time for the paths it drives; this one holds every path,
// including those no test reaches.

// budgetedFuncs are the functions that run work under a budget: none of them may be handed a lock
// connection.
var budgetedFuncs = map[string]bool{
	"claimRepairRangeBounded": true, "claimRepairRangeOn": true, "runRepairRangeOn": true,
	"runRepairBatch": true, "AdvanceServiceMaterializationOn": true, "evaluateServiceAlertsOn": true,
	"evaluateServiceBurnAlertsOn": true, "beginAlertSnapshot": true, "boundedLifecycleExec": true,
	"releaseRepairRange": true, "completeRepairRange": true, "failRepairRange": true,
	"markRepairRangeUnrecomputable": true, "applyBundleTx": true, "recordBundleAttempt": true,
	"recordBundleAttemptByPath": true, "beginEnvelope": true,
}

// workConnFuncs may touch a session's work connections (the fields work and inUse): the fenced
// opening and the bookkeeping that takes, returns and closes them.
var workConnFuncs = map[string]bool{
	"openFenced": true, "takeWork": true, "endWork": true, "closeWork": true, "Release": true,
}

// lockConnFuncs may use a long-lived session's lock connection (the fields conn and lockConn):
// acquisition, Check, Lost, Release. The pass-scoped holders' own files use their one connection.
var lockConnFuncs = map[string]bool{
	"TryBecomeLeaderSession": true, "TryBecomeLongLivedLeader": true, "prepareLockConn": true,
	"abandonAcquisition": true, "Check": true, "Lost": true, "Release": true, "releaseLockConn": true,
}

var passScopedFiles = map[string]bool{"gatemaintenance.go": true, "auditretention.go": true}

// workBookkeepingFuncs take, hand back and close work connections. They send no statement: every
// statement on a work connection is the fenced opening's or its caller's, inside the transaction the
// opening began (D-0296 round 2, P3-1).
var workBookkeepingFuncs = map[string]bool{"takeWork": true, "endWork": true, "closeWork": true}

// statementCalls are the calls that send a statement or begin a transaction on a connection.
var statementCalls = map[string]bool{
	"Exec": true, "Query": true, "QueryRow": true, "Begin": true, "BeginTx": true, "SendBatch": true, "CopyFrom": true,
}

func TestFencedWorkHasOneDoorInTheSource(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var findings []string
	fenceSQLUses := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					switch x.Sel.Name {
					case "work", "inUse":
						if !workConnFuncs[name] {
							findings = append(findings, fset.Position(x.Pos()).String()+": "+name+" touches a work connection ("+x.Sel.Name+") outside the fenced opening")
						}
					case "conn", "lockConn":
						if isSessionSelector(x) && !lockConnFuncs[name] && !passScopedFiles[filepath.Base(path)] {
							findings = append(findings, fset.Position(x.Pos()).String()+": "+name+" uses the lock connection")
						}
					case "takeWork":
						// A call or a method value: a work connection taken anywhere but in the fenced
						// opening would carry statements that no fence statement precedes.
						if name != "openFenced" {
							findings = append(findings, fset.Position(x.Pos()).String()+": "+name+" takes a work connection (takeWork) outside the fenced opening")
						}
					}
				case *ast.CallExpr:
					callee := calleeName(x)
					if budgetedFuncs[callee] {
						for _, a := range x.Args {
							if sel, ok := a.(*ast.SelectorExpr); ok && (sel.Sel.Name == "conn" || sel.Sel.Name == "lockConn") {
								findings = append(findings, fset.Position(a.Pos()).String()+": "+callee+" receives a lock connection")
							}
						}
					}
					if (callee == "Begin" || callee == "BeginTx") && name != "openFenced" && receiverMentionsWork(x) {
						findings = append(findings, fset.Position(x.Pos()).String()+": "+name+" begins a transaction on a work connection")
					}
					if workBookkeepingFuncs[name] && statementCalls[callee] {
						findings = append(findings, fset.Position(x.Pos()).String()+": "+name+" sends a statement ("+callee+") while it takes, hands back or closes a work connection")
					}
				case *ast.BasicLit:
					if x.Kind == token.STRING && strings.Contains(x.Value, "AND epoch = $2 FOR SHARE") {
						fenceSQLUses++
					}
				}
				return true
			})
			if isFencedAdapterMethod(fn) {
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok && statementCalls[calleeName(c)] {
						findings = append(findings, fset.Position(c.Pos()).String()+": the fenced adapter's "+fn.Name.Name+" sends a statement itself")
					}
					return true
				})
			}
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			ast.Inspect(gd, func(n ast.Node) bool {
				if x, ok := n.(*ast.BasicLit); ok && x.Kind == token.STRING && strings.Contains(x.Value, "AND epoch = $2 FOR SHARE") {
					fenceSQLUses++
				}
				return true
			})
		}
	}
	if fenceSQLUses != 1 {
		findings = append(findings, "the fence statement is written in "+strconv.Itoa(fenceSQLUses)+" places, want exactly one")
	}
	sort.Strings(findings)
	for _, f := range findings {
		t.Error(f)
	}
}

func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// isSessionSelector: x.conn or x.lockConn where x is a session-looking receiver (ls, p.ls, session…).
func isSessionSelector(x *ast.SelectorExpr) bool {
	switch r := x.X.(type) {
	case *ast.Ident:
		return r.Name == "ls" || r.Name == "session" || r.Name == "s"
	case *ast.SelectorExpr:
		return r.Sel.Name == "ls"
	}
	return false
}

func receiverMentionsWork(c *ast.CallExpr) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	found := false
	ast.Inspect(sel.X, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && (s.Sel.Name == "work" || s.Sel.Name == "inUse") {
			found = true
		}
		if id, ok := n.(*ast.Ident); ok && (id.Name == "work" || id.Name == "wc") {
			found = true
		}
		return true
	})
	return found
}

// isFencedAdapterMethod: a method of fencedDB, the stand-in a session hands its budgeted functions
// in place of a connection. It must send nothing itself.
func isFencedAdapterMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	t := fn.Recv.List[0].Type
	if st, ok := t.(*ast.StarExpr); ok {
		t = st.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == "fencedDB"
}
