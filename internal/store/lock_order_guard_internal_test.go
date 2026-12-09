package store

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// iter-0232 round 6, item 7: every statement of internal/store that locks rows — FOR UPDATE, FOR NO
// KEY UPDATE, FOR SHARE, FOR KEY SHARE — either locks one row, or takes its rows in the order
// lock_order.go declares for their table, or carries the reason it needs none (lock_order.go, "Every
// locking statement"). The guard reads the source: each string expression with its constants, its
// function's local fragments (lock := " FOR UPDATE") and the literal arguments of its string
// parameters resolved; each locking clause is judged on the SELECT it belongs to.

// lockSite is one locking clause of the source, judged.
type lockSite struct {
	pos     string // file:line of the clause
	fn      string // the enclosing function, or the constant that holds it
	mode    string // FOR UPDATE, FOR NO KEY UPDATE, FOR SHARE, FOR KEY SHARE
	tables  []string
	rows    string // "one row (…)", "several rows", "rows of N tables"
	order   string // how the order is settled: "ORDER BY id", "SKIP LOCKED", "NOWAIT", "lock-order: …", or ""
	finding string // non-empty: what the guard refuses
}

func (s lockSite) String() string {
	order := s.order
	if order == "" {
		order = "-"
	}
	return fmt.Sprintf("%s %s: %s of %s; %s; %s", s.pos, s.fn, s.mode, strings.Join(s.tables, ", "), s.rows, order)
}

// lockGuardUniqueKeys are the keys that make a locking statement a one-row lock: a WHERE that pins
// every column of one of them with `=` to one value. TestTheLockGuardsKeysAreUniqueInTheSchema checks
// each against the database's unique indexes.
var lockGuardUniqueKeys = map[string][][]string{
	"components":             {{"id"}},
	"escalation_policies":    {{"id"}},
	"incidents":              {{"id"}},
	"instance_settings":      {{"id"}},
	"leader_epochs":          {{"lock_key"}},
	"maintenance_previews":   {{"id"}},
	"maintenance_windows":    {{"id"}},
	"memberships":            {{"id"}},
	"monitors":               {{"id"}},
	"notification_channels":  {{"id"}},
	"oncall_schedules":       {{"id"}},
	"organizations":          {{"id"}},
	"phone_deliveries":       {{"id"}, {"outbox_event_id", "channel_id"}},
	"phone_quota_usage":      {{"scope_kind", "scope_id", "month", "kind"}},
	"project_gate_policies":  {{"project_id"}},
	"project_secrets":        {{"id"}, {"project_id", "name"}},
	"project_telephony":      {{"project_id"}},
	"projects":               {{"id"}},
	"service_gate_policies":  {{"service_id"}},
	"service_gate_overrides": {{"id"}},
	"services":               {{"id"}, {"project_id", "slug"}},
	"sla_targets":            {{"id"}, {"monitor_id", "window_name"}, {"service_id", "window_name"}},
	"status_pages":           {{"id"}},
	"user_phones":            {{"user_id"}},
	"users":                  {{"id"}, {"oidc_issuer", "oidc_sub"}},
}

var (
	lockClauseRe   = regexp.MustCompile(`(?i)\bFOR\s+(NO\s+KEY\s+UPDATE|KEY\s+SHARE|UPDATE|SHARE)\b`)
	selectWordRe   = regexp.MustCompile(`(?i)\bSELECT\b`)
	clauseEnd      = `(?:\bWHERE\b|\bGROUP\s+BY\b|\bHAVING\b|\bWINDOW\b|\bORDER\s+BY\b|\bLIMIT\b|\bOFFSET\b|\bFOR\s+(?:UPDATE|NO\s+KEY|SHARE|KEY)\b|$)`
	fromRe         = regexp.MustCompile(`(?is)\bFROM\b(.*?)` + clauseEnd)
	whereRe        = regexp.MustCompile(`(?is)\bWHERE\b(.*?)(?:\bGROUP\s+BY\b|\bHAVING\b|\bWINDOW\b|\bORDER\s+BY\b|\bLIMIT\b|\bOFFSET\b|\bFOR\s+(?:UPDATE|NO\s+KEY|SHARE|KEY)\b|$)`)
	orderByRe      = regexp.MustCompile(`(?is)\bORDER\s+BY\b(.*?)(?:\bLIMIT\b|\bOFFSET\b|\bFOR\s+(?:UPDATE|NO\s+KEY|SHARE|KEY)\b|$)`)
	limitOneRe     = regexp.MustCompile(`(?is)\bLIMIT\s+1\b`)
	joinSplitRe    = regexp.MustCompile(`(?is)\s*,\s*|\b(?:NATURAL\s+)?(?:LEFT\s+|RIGHT\s+|FULL\s+|INNER\s+|CROSS\s+)?(?:OUTER\s+)?JOIN\b`)
	onUsingRe      = regexp.MustCompile(`(?is)\s\b(?:ON|USING)\b.*$`)
	andSplitRe     = regexp.MustCompile(`(?is)\bAND\b`)
	orWordRe       = regexp.MustCompile(`(?is)\bOR\b`)
	eqTermRe       = regexp.MustCompile(`(?is)^\s*(?:(\w+)\.)?(\w+)\s*=\s*(.+?)\s*$`)
	reasonRe       = regexp.MustCompile(`(?ms)^\s*lock-order:\s*(\S.*)`)
	orderKeyRe     = regexp.MustCompile(`^//\t(\w+): (\w+)$`)
	distinctFromRe = regexp.MustCompile(`(?i)\bDISTINCT\s+FROM\b`)
)

// lockOrderKeys reads, from lock_order.go, the key each table's rows are locked in: the code-block
// lines "<table>: <column>" of its comment "The order of a table's rows".
func lockOrderKeys(t *testing.T, src string) map[string]string {
	t.Helper()
	keys := map[string]string{}
	in := false
	for _, line := range strings.Split(src, "\n") {
		if strings.Contains(line, "The order of a table's rows") {
			in = true
			continue
		}
		if !in {
			continue
		}
		if !strings.HasPrefix(line, "//") {
			break
		}
		if m := orderKeyRe.FindStringSubmatch(line); m != nil {
			keys[m[1]] = m[2]
		}
	}
	return keys
}

// sqlText is one variant of a string expression: its text, the source line of each byte, and the
// fragment expressions (a local's or a parameter's literal) expanded into it.
type sqlText struct {
	s     string
	lines []int
	used  []ast.Expr
}

const maxSQLVariants = 64

// lockGuard holds one package's declarations for the evaluation.
type lockGuard struct {
	fset      *token.FileSet
	consts    map[string]ast.Expr // package-level string constants and variables
	constMemo map[string][]sqlText
	resolving map[string]bool
	params    map[string][]string     // function → its parameter names, in order
	callArgs  map[string][][]ast.Expr // function → the argument lists of its call sites
	orderKey  map[string]string
	keys      map[string][][]string
}

// funcScope is the function an expression is evaluated in: its locals' assigned expressions and its
// string parameters.
type funcScope struct {
	name      string
	locals    map[string][]ast.Expr
	params    map[string]int
	resolving map[string]bool
}

func placeholder(name string, line int) []sqlText {
	s := "‹" + name + "›"
	lines := make([]int, len(s))
	for i := range lines {
		lines[i] = line
	}
	return []sqlText{{s: s, lines: lines}}
}

func (g *lockGuard) eval(e ast.Expr, sc *funcScope) []sqlText {
	line := g.fset.Position(e.Pos()).Line
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return placeholder("?", line)
		}
		v, err := strconv.Unquote(x.Value)
		if err != nil {
			return placeholder("?", line)
		}
		lines := make([]int, len(v))
		l := line
		raw := strings.HasPrefix(x.Value, "`")
		for i := 0; i < len(v); i++ {
			lines[i] = l
			if raw && v[i] == '\n' {
				l++
			}
		}
		return []sqlText{{s: v, lines: lines}}
	case *ast.ParenExpr:
		return g.eval(x.X, sc)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return placeholder("?", line)
		}
		left, right := g.eval(x.X, sc), g.eval(x.Y, sc)
		var out []sqlText
		for _, l := range left {
			for _, r := range right {
				if len(out) == maxSQLVariants {
					return out
				}
				out = append(out, sqlText{s: l.s + r.s, lines: append(append([]int(nil), l.lines...), r.lines...),
					used: append(append([]ast.Expr(nil), l.used...), r.used...)})
			}
		}
		return out
	case *ast.Ident:
		if sc != nil {
			if alts, ok := sc.locals[x.Name]; ok {
				if sc.resolving[x.Name] {
					return placeholder(x.Name, line)
				}
				sc.resolving[x.Name] = true
				defer delete(sc.resolving, x.Name)
				return g.alternatives(x.Name, alts, sc, line)
			}
			if i, ok := sc.params[x.Name]; ok {
				var alts []ast.Expr
				for _, args := range g.callArgs[sc.name] {
					if i < len(args) {
						alts = append(alts, args[i])
					}
				}
				if len(alts) > 0 {
					return g.alternatives(x.Name, alts, nil, line)
				}
				return placeholder(x.Name, line)
			}
		}
		if v, ok := g.constText(x.Name); ok {
			out := make([]sqlText, 0, len(v))
			for _, t := range v {
				// A constant is judged where it is declared; its text is the constant's, placed here.
				lines := make([]int, len(t.s))
				for i := range lines {
					lines[i] = line
				}
				out = append(out, sqlText{s: t.s, lines: lines})
			}
			return out
		}
		return placeholder(x.Name, line)
	}
	return placeholder("?", line)
}

// alternatives evaluates every expression assigned to a local, or passed for a parameter; an
// expression that is a string literal is a fragment, recorded as used by the variant it makes.
func (g *lockGuard) alternatives(name string, alts []ast.Expr, sc *funcScope, line int) []sqlText {
	var out []sqlText
	for _, a := range alts {
		for _, v := range g.eval(a, sc) {
			v.used = append(append([]ast.Expr(nil), v.used...), a)
			out = append(out, v)
			if len(out) == maxSQLVariants {
				return out
			}
		}
	}
	if len(out) == 0 {
		return placeholder(name, line)
	}
	return out
}

// constText is a package-level string constant's text; a constant whose text locks is a site of its
// own and is placed as its name, so its clause is judged once, where it is declared.
func (g *lockGuard) constText(name string) ([]sqlText, bool) {
	if v, ok := g.constMemo[name]; ok {
		return v, true
	}
	e, ok := g.consts[name]
	if !ok || g.resolving[name] {
		return nil, false
	}
	g.resolving[name] = true
	v := g.eval(e, nil)
	delete(g.resolving, name)
	for _, t := range v {
		if lockClauseRe.MatchString(cleanSQL(t).s) {
			v = placeholder(name, 0)
			break
		}
	}
	g.constMemo[name] = v
	return v, true
}

// cleanSQL drops SQL comments and blanks quoted literals, keeping one line entry per byte.
func cleanSQL(t sqlText) sqlText {
	var b strings.Builder
	var lines []int
	s := t.s
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
			if i < len(s) {
				b.WriteByte('\n')
				lines = append(lines, t.lines[i])
			}
		case s[i] == '\'':
			b.WriteByte('\'')
			lines = append(lines, t.lines[i])
			i++
			for i < len(s) && s[i] != '\'' {
				b.WriteByte('x')
				lines = append(lines, t.lines[i])
				i++
			}
			if i < len(s) {
				b.WriteByte('\'')
				lines = append(lines, t.lines[i])
			}
		default:
			b.WriteByte(s[i])
			lines = append(lines, t.lines[i])
		}
	}
	return sqlText{s: b.String(), lines: lines, used: t.used}
}

// flatten replaces everything inside parentheses with "(…)": what is left is one level of a SELECT.
func flatten(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '(':
			if depth == 0 {
				b.WriteString("(…")
			}
			depth++
		case r == ')':
			depth--
			if depth == 0 {
				b.WriteRune(')')
			}
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

var clauseTailRe = regexp.MustCompile(`(?is)^\s*(?:OF\s+(\w+(?:\s*,\s*\w+)*))?\s*(SKIP\s+LOCKED|NOWAIT)?`)

// judge classifies the clause at [at, end) of the cleaned statement s.
func (g *lockGuard) judge(s string, at, end int, mode, reason string) lockSite {
	// The clause's own SELECT: back to the parenthesis that opens it, or the statement's start.
	start, depth := 0, 0
	for j := at - 1; j >= 0; j-- {
		if s[j] == ')' {
			depth++
		} else if s[j] == '(' {
			if depth == 0 {
				start = j + 1
				break
			}
			depth--
		}
	}
	tail := clauseTailRe.FindStringSubmatch(s[end:])
	var of []string
	if tail[1] != "" {
		for _, a := range strings.Split(tail[1], ",") {
			of = append(of, strings.TrimSpace(a))
		}
	}
	noWait := strings.ToUpper(strings.Join(strings.Fields(tail[2]), " "))
	// "IS [NOT] DISTINCT FROM" is no FROM clause.
	flat := distinctFromRe.ReplaceAllString(flatten(s[start:at]), "DISTINCT_FROM")

	site := lockSite{mode: strings.ToUpper(strings.Join(strings.Fields(mode), " "))}
	alias := map[string]string{} // alias → table
	var tables []string
	if m := fromRe.FindStringSubmatch(flat); m != nil {
		for _, item := range joinSplitRe.Split(m[1], -1) {
			item = strings.TrimSpace(onUsingRe.ReplaceAllString(" "+item, ""))
			f := strings.Fields(item)
			if len(f) == 0 || strings.HasPrefix(f[0], "(") || strings.EqualFold(f[0], "LATERAL") || strings.HasPrefix(f[0], "‹") {
				continue
			}
			table := f[0]
			if i := strings.LastIndex(table, "."); i >= 0 {
				table = table[i+1:]
			}
			a := table
			if len(f) > 1 && !strings.EqualFold(f[1], "AS") {
				a = f[1]
			} else if len(f) > 2 {
				a = f[2]
			}
			alias[a] = table
			tables = append(tables, a)
		}
	}
	locked := tables
	if len(of) > 0 {
		locked = of
	}
	for _, a := range locked {
		if t, ok := alias[a]; ok {
			site.tables = append(site.tables, t)
		} else {
			site.tables = append(site.tables, a)
		}
	}
	switch {
	case len(site.tables) == 0:
		site.rows = "rows of a table the guard cannot name"
	case len(site.tables) > 1:
		site.rows = fmt.Sprintf("rows of %d tables", len(site.tables))
	case limitOneRe.MatchString(flat):
		site.rows = "one row (LIMIT 1)"
	default:
		site.rows = "several rows"
		table := site.tables[0]
		a := locked[0]
		if key := g.pinnedKey(flat, table, a, len(tables) == 1); key != "" {
			site.rows = "one row (" + key + ")"
		}
	}
	switch {
	case reason != "":
		site.order = "lock-order: " + reason
	case noWait != "":
		site.order = noWait
	case strings.HasPrefix(site.rows, "one row"):
	case len(site.tables) != 1:
		site.finding = "locks " + site.rows + " with no reason (// lock-order: …)"
	default:
		table := site.tables[0]
		m := orderByRe.FindStringSubmatch(flat)
		if m == nil {
			site.finding = "locks several rows of " + table + " without ORDER BY and with no reason (// lock-order: …)"
			break
		}
		first := strings.Fields(strings.Split(m[1], ",")[0])
		col := ""
		if len(first) > 0 {
			col = first[0]
		}
		if i := strings.Index(col, "."); i >= 0 {
			if q := col[:i]; q != locked[0] && q != table {
				site.finding = "locks several rows of " + table + " ordered by " + col + ", a column of another table"
				break
			}
			col = col[i+1:]
		}
		want, ok := g.orderKey[table]
		switch {
		case !ok:
			site.finding = "locks several rows of " + table + ", whose order lock_order.go does not declare"
		case col != want:
			site.finding = "locks several rows of " + table + " ordered by " + col + "; lock_order.go orders them by " + want
		case len(first) > 1 && strings.EqualFold(first[1], "DESC"):
			site.finding = "locks several rows of " + table + " in descending order; lock_order.go orders them ascending"
		default:
			site.order = "ORDER BY " + want
		}
	}
	return site
}

// pinnedKey: the unique key of table whose every column the top level of the WHERE pins with `=` to
// one value, or "". An OR at the top level pins nothing; a column may name the table's alias, or no
// table when the FROM has one.
func (g *lockGuard) pinnedKey(flat, table, a string, alone bool) string {
	m := whereRe.FindStringSubmatch(flat)
	if m == nil || orWordRe.MatchString(m[1]) {
		return ""
	}
	pinned := map[string]bool{}
	for _, term := range andSplitRe.Split(m[1], -1) {
		t := eqTermRe.FindStringSubmatch(term)
		if t == nil {
			continue
		}
		q, col, val := t[1], t[2], t[3]
		if strings.ContainsAny(col, "<>!") || strings.HasSuffix(strings.TrimSpace(term[:strings.Index(term, "=")]), "<") {
			continue
		}
		before := strings.TrimSpace(term[:strings.Index(term, "=")])
		if strings.HasSuffix(before, "!") || strings.HasSuffix(before, "<") || strings.HasSuffix(before, ">") {
			continue
		}
		uv := strings.ToUpper(val)
		if strings.HasPrefix(uv, "ANY") || strings.HasPrefix(uv, "ALL") || strings.HasPrefix(uv, "SOME") {
			continue
		}
		if q == "" && !alone {
			continue
		}
		if q != "" && q != a && q != table {
			continue
		}
		pinned[col] = true
	}
	for _, key := range g.keys[table] {
		all := true
		for _, c := range key {
			if !pinned[c] {
				all = false
			}
		}
		if all {
			return strings.Join(key, ", ")
		}
	}
	return ""
}

// lockSitesOf judges every locking clause of the files. fragments are the lock clauses outside any
// SELECT the guard could place in a statement: each is a finding of its own.
func lockSitesOf(fset *token.FileSet, files map[string]*ast.File, orderKey map[string]string, keys map[string][][]string) []lockSite {
	g := &lockGuard{fset: fset, consts: map[string]ast.Expr{}, constMemo: map[string][]sqlText{}, resolving: map[string]bool{},
		params: map[string][]string{}, callArgs: map[string][][]ast.Expr{}, orderKey: orderKey, keys: keys}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f := files[n]
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					if vs, ok := sp.(*ast.ValueSpec); ok {
						for i, id := range vs.Names {
							if i < len(vs.Values) {
								g.consts[id.Name] = vs.Values[i]
							}
						}
					}
				}
			case *ast.FuncDecl:
				var ps []string
				for _, field := range d.Type.Params.List {
					for _, id := range field.Names {
						ps = append(ps, id.Name)
					}
					if len(field.Names) == 0 {
						ps = append(ps, "_")
					}
				}
				g.params[d.Name.Name] = ps
			}
		}
		ast.Inspect(f, func(nd ast.Node) bool {
			if c, ok := nd.(*ast.CallExpr); ok {
				if name := calleeName(c); name != "" {
					g.callArgs[name] = append(g.callArgs[name], c.Args)
				}
			}
			return true
		})
	}

	var sites []lockSite
	type fragment struct {
		e   ast.Expr
		pos string
		fn  string
	}
	var fragments []fragment
	usedFragments := map[ast.Expr]bool{}
	seen := map[string]bool{}

	check := func(e ast.Expr, sc *funcScope, owner string, reason string) {
		for _, v := range g.eval(e, sc) {
			c := cleanSQL(v)
			// A write whose foreign key takes a services row (iter-0232 round 7), an escalation policy or an
			// on-call rotation (round 8) FOR KEY SHARE at the end of its statement: a lock no FOR clause
			// shows. It needs its reason, always.
			for _, w := range foreignKeyWritesOf(c.s) {
				p := fset.Position(e.Pos())
				line := p.Line
				if w.at < len(c.lines) && c.lines[w.at] > 0 {
					line = c.lines[w.at]
				}
				site := lockSite{pos: fmt.Sprintf("%s:%d", filepath.Base(p.Filename), line), fn: owner,
					mode: "FOR KEY SHARE (foreign key)", tables: []string{w.parent},
					rows: "the " + w.parent + " " + w.table + "." + w.column + " names"}
				if reason != "" {
					site.order = "lock-order: " + reason
				} else {
					article := "a"
					if strings.ContainsRune("aeiou", rune(w.parent[0])) {
						article = "an"
					}
					site.finding = "writes " + w.table + "." + w.column + ", whose foreign key key-shares " + article + " " + w.parent +
						" row, with no reason (// lock-order: …)"
				}
				key := site.pos + "|" + site.mode + "|" + site.rows
				if !seen[key] {
					seen[key] = true
					sites = append(sites, site)
				}
			}
			locs := lockClauseRe.FindAllStringSubmatchIndex(c.s, -1)
			if len(locs) == 0 {
				continue
			}
			if !selectWordRe.MatchString(c.s) {
				if lit, ok := e.(*ast.BasicLit); ok {
					fragments = append(fragments, fragment{e: lit, pos: shortPos(fset, e.Pos()), fn: owner})
				}
				continue
			}
			for _, u := range v.used {
				usedFragments[u] = true
			}
			for _, l := range locs {
				site := g.judge(c.s, l[0], l[1], c.s[l[0]:l[1]], reason)
				p := fset.Position(e.Pos())
				line := p.Line
				if l[0] < len(c.lines) && c.lines[l[0]] > 0 {
					line = c.lines[l[0]]
				}
				site.pos = fmt.Sprintf("%s:%d", filepath.Base(p.Filename), line)
				site.fn = owner
				key := site.pos + "|" + site.mode + "|" + strings.Join(site.tables, ",") + "|" + site.rows
				if seen[key] {
					continue
				}
				seen[key] = true
				sites = append(sites, site)
			}
		}
	}

	for _, n := range names {
		f := files[n]
		reasonAt := func(stmt ast.Node) string {
			sl := fset.Position(stmt.Pos()).Line
			for _, cg := range f.Comments {
				end := fset.Position(cg.End()).Line
				if end == sl-1 || (cg.Pos() >= stmt.Pos() && cg.End() <= stmt.End()) {
					if m := reasonRe.FindStringSubmatch(cg.Text()); m != nil {
						return strings.Join(strings.Fields(m[1]), " ")
					}
				}
			}
			return ""
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, id := range vs.Names {
						if i >= len(vs.Values) {
							continue
						}
						var anchor ast.Node = vs
						if len(d.Specs) == 1 {
							anchor = d
						}
						r := reasonAt(anchor)
						if r == "" && vs.Doc != nil {
							if m := reasonRe.FindStringSubmatch(vs.Doc.Text()); m != nil {
								r = strings.Join(strings.Fields(m[1]), " ")
							}
						}
						// The constant's own text, its lock clause included.
						check(vs.Values[i], nil, id.Name, r)
					}
				}
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				sc := &funcScope{name: d.Name.Name, locals: map[string][]ast.Expr{}, params: map[string]int{}, resolving: map[string]bool{}}
				i := 0
				for _, field := range d.Type.Params.List {
					for _, id := range field.Names {
						if t, ok := field.Type.(*ast.Ident); ok && t.Name == "string" {
							sc.params[id.Name] = i
						}
						i++
					}
					if len(field.Names) == 0 {
						i++
					}
				}
				ast.Inspect(d.Body, func(nd ast.Node) bool {
					switch x := nd.(type) {
					case *ast.AssignStmt:
						if len(x.Lhs) == len(x.Rhs) && (x.Tok == token.DEFINE || x.Tok == token.ASSIGN) {
							for k, l := range x.Lhs {
								if id, ok := l.(*ast.Ident); ok {
									sc.locals[id.Name] = append(sc.locals[id.Name], x.Rhs[k])
								}
							}
						}
					case *ast.ValueSpec:
						for k, id := range x.Names {
							if k < len(x.Values) {
								sc.locals[id.Name] = append(sc.locals[id.Name], x.Values[k])
							}
						}
					}
					return true
				})
				// A local any assignment of which is not a string expression is not a fragment.
				for name, alts := range sc.locals {
					for _, a := range alts {
						if !isStringExpr(a) {
							delete(sc.locals, name)
							break
						}
					}
				}
				var stack []ast.Node
				done := map[ast.Node]bool{}
				ast.Inspect(d.Body, func(nd ast.Node) bool {
					if nd == nil {
						stack = stack[:len(stack)-1]
						return true
					}
					stack = append(stack, nd)
					var e ast.Expr
					switch x := nd.(type) {
					case *ast.BasicLit:
						if x.Kind == token.STRING && !done[x] {
							e = x
						}
					case *ast.BinaryExpr:
						if x.Op == token.ADD && !done[x] {
							e = x
							ast.Inspect(x, func(c ast.Node) bool {
								switch c.(type) {
								case *ast.BasicLit, *ast.BinaryExpr, *ast.ParenExpr:
									done[c] = true
									return true
								}
								return false
							})
						}
					}
					if e == nil {
						return true
					}
					var stmt ast.Node = d
					for k := len(stack) - 1; k >= 0; k-- {
						if s, ok := stack[k].(ast.Stmt); ok {
							if _, block := s.(*ast.BlockStmt); !block {
								stmt = s
								break
							}
						}
					}
					check(e, sc, d.Name.Name, reasonAt(stmt))
					return true
				})
			}
		}
	}
	for _, fr := range fragments {
		if !usedFragments[fr.e] {
			sites = append(sites, lockSite{pos: fr.pos, fn: fr.fn, mode: "?", rows: "a lock clause outside any statement",
				finding: "a lock clause the guard cannot place in a statement"})
		}
	}
	sort.SliceStable(sites, func(i, j int) bool { return lessPos(sites[i].pos, sites[j].pos) })
	return sites
}

// serviceForeignKeys are the columns whose foreign key references services, by table (iter-0232 round
// 7). An INSERT that names such a column, or an UPDATE that sets one, takes the services row it names
// FOR KEY SHARE when its statement ends — a lock no FOR clause shows, so the guard asks every such write
// for its reason: one row, which, or the pass of "Rows of services" (lock_order.go) that holds the rows
// already. TestTheGuardsServiceForeignKeysAreTheSchemas checks the map against the database.
var serviceForeignKeys = map[string][]string{
	"alert_suppressions":           {"service_id"},
	"components":                   {"service_id"},
	"incident_service_impacts":     {"service_id"},
	"incidents":                    {"service_id"},
	"managed_services":             {"service_id"},
	"monitors":                     {"superseded_by_service_id"},
	"service_alert_episodes":       {"service_id"},
	"service_alert_state":          {"service_id"},
	"service_bucket_ingest":        {"service_id"},
	"service_burn_alert_state":     {"service_id"},
	"service_changes":              {"service_id"},
	"service_definition_revisions": {"service_id"},
	"service_dependencies":         {"depends_on_id", "service_id"},
	"service_evaluation_epochs":    {"service_id"},
	"service_gate_decisions":       {"service_id"},
	"service_gate_overrides":       {"service_id"},
	"service_gate_policies":        {"service_id"},
	"service_late_arrivals":        {"service_id"},
	"service_materialization":      {"service_id"},
	"service_member_refs":          {"service_id"},
	"service_reliability_buckets":  {"service_id"},
	"service_repair_ranges":        {"service_id"},
	"sla_targets":                  {"service_id"},
}

// routingForeignKeys are the columns whose foreign key references an escalation policy or an on-call
// rotation, by table, each with the table it references (iter-0232 round 8, step 3). Such a write
// key-shares the policy or the rotation at the end of its statement, and a deletion of the policy or
// the rotation takes it FOR UPDATE after every monitors and services row its SET NULL writes
// (lock_order.go, "Rows of escalation policies and on-call rotations"): the guard asks every such
// write for its reason. TestTheGuardsRoutingForeignKeysAreTheSchemas checks the map against the
// database. A row written a second time in its transaction is checked again too, whatever columns the
// second write sets: no statement shows that one, and the order makes it harmless (lock_order.go).
var routingForeignKeys = map[string]map[string]string{
	"monitors":         {"escalation_policy_id": "escalation_policies"},
	"oncall_overrides": {"schedule_id": "oncall_schedules"},
	"services":         {"escalation_policy_id": "escalation_policies", "oncall_schedule_id": "oncall_schedules"},
}

// foreignKeyWrite is one write of a column the guard counts a foreign key's lock for: its offset in
// the statement, the table and the column written, and the table the key references.
type foreignKeyWrite struct {
	at                    int
	table, column, parent string
}

var (
	insertIntoRe = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+(\w+)(?:\s+AS\s+\w+)?\s*\(([^)]*)\)`)
	updateSetRe  = regexp.MustCompile(`(?is)\bUPDATE\s+(\w+)(?:\s+(?:AS\s+)?\w+)?\s+SET\b(.*?)(?:\bWHERE\b|\bFROM\b|\bRETURNING\b|$)`)
)

// guardedForeignKeys is, for a table, every column the guard counts a foreign key's lock for, with the
// table each references: serviceForeignKeys' (services) and routingForeignKeys', in column order.
func guardedForeignKeys(table string) [][2]string {
	var out [][2]string
	for _, col := range serviceForeignKeys[table] {
		out = append(out, [2]string{col, "services"})
	}
	for col, parent := range routingForeignKeys[table] {
		out = append(out, [2]string{col, parent})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// foreignKeyWritesOf finds the writes of s whose foreign key the guard counts: an INSERT whose column
// list names a column of serviceForeignKeys or routingForeignKeys, an UPDATE that sets one.
func foreignKeyWritesOf(s string) []foreignKeyWrite {
	var out []foreignKeyWrite
	for _, m := range insertIntoRe.FindAllStringSubmatchIndex(s, -1) {
		table := strings.ToLower(s[m[2]:m[3]])
		cols := map[string]bool{}
		for _, c := range strings.Split(s[m[4]:m[5]], ",") {
			cols[strings.ToLower(strings.TrimSpace(c))] = true
		}
		for _, k := range guardedForeignKeys(table) {
			if cols[k[0]] {
				out = append(out, foreignKeyWrite{at: m[0], table: table, column: k[0], parent: k[1]})
			}
		}
	}
	for _, m := range updateSetRe.FindAllStringSubmatchIndex(s, -1) {
		table := strings.ToLower(s[m[2]:m[3]])
		set := s[m[4]:m[5]]
		for _, k := range guardedForeignKeys(table) {
			if regexp.MustCompile(`(?i)\b` + k[0] + `\s*=`).MatchString(set) {
				out = append(out, foreignKeyWrite{at: m[0], table: table, column: k[0], parent: k[1]})
			}
		}
	}
	return out
}

func isStringExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		return x.Kind == token.STRING
	case *ast.BinaryExpr:
		return x.Op == token.ADD && (isStringExpr(x.X) || isStringExpr(x.Y))
	case *ast.ParenExpr:
		return isStringExpr(x.X)
	}
	return false
}

func shortPos(fset *token.FileSet, p token.Pos) string {
	pos := fset.Position(p)
	return fmt.Sprintf("%s:%d", filepath.Base(pos.Filename), pos.Line)
}

func lessPos(a, b string) bool {
	af, al, _ := strings.Cut(a, ":")
	bf, bl, _ := strings.Cut(b, ":")
	if af != bf {
		return af < bf
	}
	ai, _ := strconv.Atoi(al)
	bi, _ := strconv.Atoi(bl)
	return ai < bi
}

func parseStoreSources(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files[p] = f
	}
	return fset, files
}

func TestEveryMultiRowLockIsOrderedOrExplained(t *testing.T) {
	src, err := os.ReadFile("lock_order.go")
	if err != nil {
		t.Fatal(err)
	}
	fset, files := parseStoreSources(t)
	sites := lockSitesOf(fset, files, lockOrderKeys(t, string(src)), lockGuardUniqueKeys)
	counts := map[string]int{}
	for _, s := range sites {
		class := "one row"
		switch {
		case strings.HasPrefix(s.rows, "rows of"):
			class = "rows of several tables"
		case s.rows == "several rows":
			class = "several rows of one table"
		}
		counts[class]++
		t.Log(s.String())
	}
	t.Logf("%d locking clauses: %d one row, %d several rows of one table, %d rows of several tables",
		len(sites), counts["one row"], counts["several rows of one table"], counts["rows of several tables"])
	for _, s := range sites {
		if s.finding != "" {
			t.Errorf("%s %s: %s", s.pos, s.fn, s.finding)
		}
	}
}

// lockGuardFixture is a planted source: each function is one shape, and lockGuardFlags names the ones
// the guard must refuse.
const lockGuardFixture = `package fixture

const cols = "id, name"

const lockedConst = ` + "`SELECT 1 FROM monitors WHERE project_id = $1 FOR UPDATE`" + `

func manyNoOrder(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1 FOR UPDATE`" + `) }

func manyOrdered(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1 ORDER BY id FOR UPDATE`" + `) }

func manyOrderedQualified(tx T) {
	tx.Exec(ctx, ` + "`SELECT 1 FROM monitors m JOIN projects p ON p.id = m.project_id WHERE p.org_id = $1 ORDER BY m.id FOR UPDATE OF m`" + `)
}

func manyWrongKey(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1 ORDER BY name FOR UPDATE`" + `) }

func manyDescending(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1 ORDER BY id DESC FOR UPDATE`" + `) }

func manyUndeclared(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM widgets WHERE kind = $1 ORDER BY id FOR UPDATE`" + `) }

func anyIDs(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id = ANY($1) FOR UPDATE`" + `) }

func inIDs(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id IN ($1, $2) FOR UPDATE`" + `) }

func orIDs(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id = $1 OR id = $2 FOR UPDATE`" + `) }

func notEqual(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id <> $1 FOR UPDATE`" + `) }

func onePrimaryKey(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id = $1 AND enabled FOR UPDATE`" + `) }

func oneUniqueKey(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM services WHERE project_id = $1 AND slug = $2 FOR UPDATE`" + `) }

func halfAUniqueKey(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM services WHERE slug = $1 FOR UPDATE`" + `) }

func limitOne(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1 ORDER BY created_at LIMIT 1 FOR UPDATE`" + `) }

func skipLocked(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE status = 'down' FOR UPDATE SKIP LOCKED`" + `) }

func noWait(tx T) { tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE status = 'down' FOR UPDATE NOWAIT`" + `) }

func twoTables(tx T) {
	tx.Exec(ctx, ` + "`SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id WHERE p.id = $1 FOR KEY SHARE OF o, p`" + `)
}

func twoTablesWithReason(tx T) {
	// lock-order: one row of each, in the order of the OF list.
	tx.Exec(ctx, ` + "`SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id WHERE p.id = $1 FOR KEY SHARE OF o, p`" + `)
}

func joinWithoutOf(tx T) {
	tx.Exec(ctx, ` + "`SELECT 1 FROM monitors m JOIN projects p ON p.id = m.project_id WHERE m.id = $1 FOR UPDATE`" + `)
}

func oneThroughAJoin(tx T) {
	tx.Exec(ctx, ` + "`SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id WHERE p.id = $1 FOR KEY SHARE OF o`" + `)
}

func localFragment(tx T, update bool) {
	lock := ""
	if update {
		lock = " FOR UPDATE"
	}
	tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE project_id = $1`" + `+lock)
}

func localFragmentOneRow(tx T, update bool) {
	lock := ""
	if update {
		lock = " FOR UPDATE"
	}
	tx.Exec(ctx, ` + "`SELECT 1 FROM monitors WHERE id = $1`" + `+lock)
}

func parameterFragment(tx T, lock string) { tx.Exec(ctx, ` + "`SELECT 1 FROM incidents WHERE project_id = $1`" + `+lock) }

func callsParameterFragment(tx T) { parameterFragment(tx, " FOR SHARE") }

func strayFragment() string { return " FOR UPDATE" }

func builtFromConstants(tx T) {
	tx.Exec(ctx, ` + "`SELECT `" + `+cols+` + "` FROM monitors WHERE project_id = $1 FOR NO KEY UPDATE`" + `)
}

func inASubquery(tx T) {
	tx.Exec(ctx, ` + "`UPDATE monitors SET enabled = false WHERE id IN (SELECT id FROM monitors WHERE project_id = $1 FOR UPDATE)`" + `)
}

func inASubqueryOrdered(tx T) {
	tx.Exec(ctx, ` + "`UPDATE monitors SET enabled = false WHERE id IN (SELECT id FROM monitors WHERE project_id = $1 ORDER BY id FOR UPDATE)`" + `)
}

func inASQLComment(tx T) {
	tx.Exec(ctx, ` + "`SELECT 1 FROM monitors -- not FOR UPDATE here, (a parenthesis\n WHERE project_id = $1`" + `)
}

func distinctFrom(tx T) {
	tx.Exec(ctx, ` + "`SELECT d.id FROM phone_deliveries d WHERE d.status IS NOT DISTINCT FROM 'x' ORDER BY d.id FOR UPDATE OF d`" + `)
}

func edgeInsert(tx T) {
	tx.Exec(ctx, ` + "`INSERT INTO service_dependencies (service_id, depends_on_id, project_id) VALUES ($1, $2, $3)`" + `)
}

func edgeInsertWithReason(tx T) {
	// lock-order: the service and its parent, held by the caller's pass.
	tx.Exec(ctx, ` + "`INSERT INTO service_dependencies (service_id, depends_on_id, project_id) VALUES ($1, $2, $3)`" + `)
}

func successorUpdate(tx T) {
	tx.Exec(ctx, ` + "`UPDATE monitors SET superseded_by_service_id = $2, updated_at = now() WHERE id = $1`" + `)
}

func monitorTargetInsert(tx T) {
	tx.Exec(ctx, ` + "`INSERT INTO sla_targets (monitor_id, window_name, objective) VALUES ($1, $2, $3)`" + `)
}

func policyAttach(tx T) {
	tx.Exec(ctx, ` + "`UPDATE monitors SET escalation_policy_id = $2, updated_at = now() WHERE id = $1`" + `)
}

func ownerInsertWithReason(tx T) {
	// lock-order: the service's own new row; its policy and its rotation after every monitors and services row.
	tx.Exec(ctx, ` + "`INSERT INTO services (project_id, slug, escalation_policy_id, oncall_schedule_id) VALUES ($1, $2, $3, $4)`" + `)
}

func overrideInsert(tx T) {
	tx.Exec(ctx, ` + "`INSERT INTO oncall_overrides (schedule_id, channel_id, starts_at, ends_at) VALUES ($1, $2, $3, $4)`" + `)
}
`

var lockGuardFlags = []string{
	"anyIDs", "builtFromConstants", "inASubquery", "inIDs", "joinWithoutOf", "localFragment", "lockedConst",
	"manyDescending", "manyNoOrder", "manyUndeclared", "manyWrongKey", "notEqual", "oneThroughAJoin", "orIDs",
	"halfAUniqueKey", "parameterFragment", "strayFragment", "twoTables", "edgeInsert", "successorUpdate",
	"policyAttach", "overrideInsert",
}

func TestTheLockOrderGuardSeesEachShape(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", lockGuardFixture, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	sites := lockSitesOf(fset, map[string]*ast.File{"fixture.go": f},
		map[string]string{"monitors": "id", "incidents": "id", "phone_deliveries": "id"}, lockGuardUniqueKeys)
	flagged := map[string]bool{}
	seen := map[string]bool{}
	for _, s := range sites {
		seen[s.fn] = true
		if s.finding != "" {
			flagged[s.fn] = true
			t.Logf("flagged %s", s.String()+": "+s.finding)
		} else {
			t.Logf("passed  %s", s.String())
		}
	}
	want := map[string]bool{}
	for _, fn := range lockGuardFlags {
		want[fn] = true
		if !flagged[fn] {
			t.Errorf("%s: the guard does not refuse it", fn)
		}
	}
	for fn := range flagged {
		if !want[fn] {
			t.Errorf("%s: the guard refuses it, and it is in order", fn)
		}
	}
	for _, fn := range []string{"manyOrdered", "manyOrderedQualified", "onePrimaryKey", "oneUniqueKey", "limitOne",
		"skipLocked", "noWait", "twoTablesWithReason", "localFragmentOneRow", "inASubqueryOrdered", "distinctFrom",
		"edgeInsertWithReason", "ownerInsertWithReason"} {
		if !seen[fn] {
			t.Errorf("%s: the guard does not see its lock", fn)
		}
	}
	if seen["inASQLComment"] {
		t.Error("inASQLComment: the guard read a lock clause in an SQL comment")
	}
	if seen["monitorTargetInsert"] {
		t.Error("monitorTargetInsert: the guard read a foreign key to services in a write that names none")
	}
}

// The guard's map of the columns whose foreign key references services is the schema's
// (iter-0232 round 7): a table that gains such a foreign key fails here until the guard knows it.
func TestTheGuardsServiceForeignKeysAreTheSchemas(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	got, err := foreignKeysOfSchema(ctx, st, "services")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for table, cols := range serviceForeignKeys {
		for _, col := range cols {
			want[table+"."+col] = true
			if !got[table+"."+col] {
				t.Errorf("%s.%s: the guard counts a foreign key to services the schema does not have", table, col)
			}
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("%s: a foreign key to services the guard does not know (serviceForeignKeys)", k)
		}
	}
}

// The guard's map of the columns whose foreign key references an escalation policy or an on-call
// rotation is the schema's (iter-0232 round 8, step 3): a table that gains such a foreign key fails
// here until the guard knows it.
func TestTheGuardsRoutingForeignKeysAreTheSchemas(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	for _, parent := range []string{"escalation_policies", "oncall_schedules"} {
		got, err := foreignKeysOfSchema(ctx, st, parent)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{}
		for table, cols := range routingForeignKeys {
			for col, p := range cols {
				if p != parent {
					continue
				}
				want[table+"."+col] = true
				if !got[table+"."+col] {
					t.Errorf("%s.%s: the guard counts a foreign key to %s the schema does not have", table, col, parent)
				}
			}
		}
		for k := range got {
			if !want[k] {
				t.Errorf("%s: a foreign key to %s the guard does not know (routingForeignKeys)", k, parent)
			}
		}
		if len(got) == 0 {
			t.Errorf("the schema has no foreign key to %s: the query reads nothing", parent)
		}
	}
}

// stagingTableRe is the name of a partition the store makes for a partitioned table, attached or still
// staged: the parent's name, then "_" and digits (a month, a day) or "default".
var stagingTableRe = regexp.MustCompile(`^(\w+?)_(?:[0-9]+|default)$`)

// foreignKeysOfSchema is every "table.column" of the schema whose foreign key references parent's id
// (services.id, escalation_policies.id, oncall_schedules.id). A partition's constraint — one a partitioned table's partition inherited, or one the
// store put on a month or a day it stages before attaching it (retention.go, gatemaintenance.go) — is
// its parent's: the source writes the parent. The parent is the partition's own (pg_inherits) or, for a
// table not attached yet, the partitioned table its name extends; any other table is itself.
func foreignKeysOfSchema(ctx context.Context, st *Store, parent string) (map[string]bool, error) {
	rows, err := st.pool.Query(ctx, `SELECT t.relname::text, COALESCE(p.relname::text, ''), a.attname::text
		  FROM pg_constraint c
		  JOIN unnest(c.conkey, c.confkey) AS k(col, refcol) ON true
		  JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.col
		  JOIN pg_attribute r ON r.attrelid = c.confrelid AND r.attnum = k.refcol
		  JOIN pg_class t ON t.oid = c.conrelid
		  LEFT JOIN pg_inherits i ON t.relispartition AND i.inhrelid = t.oid
		  LEFT JOIN pg_class p ON p.oid = i.inhparent
		 WHERE c.contype = 'f' AND c.confrelid = $1::regclass AND r.attname = 'id'
		   AND t.relnamespace = 'public'::regnamespace`, parent)
	if err != nil {
		return nil, err
	}
	type fk struct{ table, parent, col string }
	var fks []fk
	for rows.Next() {
		var f fk
		if err := rows.Scan(&f.table, &f.parent, &f.col); err != nil {
			rows.Close()
			return nil, err
		}
		fks = append(fks, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	partitioned := map[string]bool{}
	prows, err := st.pool.Query(ctx, `SELECT relname::text FROM pg_class
		 WHERE relkind = 'p' AND relnamespace = 'public'::regnamespace`)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var name string
		if err := prows.Scan(&name); err != nil {
			prows.Close()
			return nil, err
		}
		partitioned[name] = true
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return nil, err
	}
	got := map[string]bool{}
	for _, f := range fks {
		table := f.table
		switch {
		case f.parent != "":
			table = f.parent
		default:
			if m := stagingTableRe.FindStringSubmatch(f.table); m != nil && partitioned[m[1]] {
				table = m[1]
			}
		}
		got[table+"."+f.col] = true
	}
	return got, nil
}

// Each key the guard counts as one row is a unique key of its table, in the schema the migrations
// build (a partial index qualifies only by "column IS NOT NULL" on one of its own columns, which `=`
// implies), and each table's declared order key is one of its unique keys — phone_quota_usage
// excepted, whose statements pin the rest of its key (lock_order.go).
func TestTheLockGuardsKeysAreUniqueInTheSchema(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	rows, err := st.pool.Query(ctx, `SELECT c.relname,
		       (SELECT array_agg(a.attname::text ORDER BY a.attname) FROM pg_attribute a
		         WHERE a.attrelid = c.oid AND a.attnum = ANY(i.indkey)),
		       COALESCE(pg_get_expr(i.indpred, i.indrelid), '')
		  FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid
		 WHERE i.indisunique AND c.relnamespace = 'public'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	unique := map[string]bool{}
	for rows.Next() {
		var table, pred string
		var cols []string
		if err := rows.Scan(&table, &cols, &pred); err != nil {
			t.Fatal(err)
		}
		ok := pred == ""
		for _, c := range cols {
			if pred == "("+c+" IS NOT NULL)" {
				ok = true
			}
		}
		if ok {
			unique[table+"|"+strings.Join(cols, ",")] = true
		}
	}
	rows.Close()
	for table, keys := range lockGuardUniqueKeys {
		for _, key := range keys {
			sorted := append([]string(nil), key...)
			sort.Strings(sorted)
			if !unique[table+"|"+strings.Join(sorted, ",")] {
				t.Errorf("%s (%s) is not a unique key of the schema", table, strings.Join(key, ", "))
			}
		}
	}
	src, err := os.ReadFile("lock_order.go")
	if err != nil {
		t.Fatal(err)
	}
	for table, col := range lockOrderKeys(t, string(src)) {
		if table == "phone_quota_usage" {
			continue
		}
		if !unique[table+"|"+col] {
			t.Errorf("lock_order.go orders %s by %s, which is not a unique key of the table", table, col)
		}
	}
}
