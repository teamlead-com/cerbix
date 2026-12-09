package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// FR-026 D3 needs TWO guards, because they are two different mistakes and one test cannot see both.
//
// The compiler already catches a forgotten actor: the principal door takes one as a parameter. What
// it cannot catch is a handler reaching for the SYSTEM door, or a system door existing for a writer
// that has no machine caller — so the next handler that wants one finds an unaudited door already
// built.
//
// Both guards are driven by a FIXTURE that contains the violation as well as by the tree, because a
// guard nobody has watched fail is a guard nobody knows works. This one earned that rule the hard way:
// its first version exempted `handlers_alertmanager.go` by name, on the reasoning that the receiver is
// "a machine writer that happens to arrive over HTTP" — and the exemption hid a real defect, because
// D1 audits the receiver's create and resolve. Alertmanager posts with a project-write token, and that
// token is a principal. There is no exemption now.

// systemDoors are the writers that legitimately have one. The set is written out HERE so widening it
// is an edit a reviewer sees, rather than a method that quietly appears in `internal/store`.
//
// A door is found two ways, and a guard that knew only one was blind to the other: by NAME — listed
// here, or ending in `BySystem` — and, in internal/store, by what it DOES and DEMANDS (guard 2,
// incidentDoorsOf): an exported entry that writes an incident or a line of its timeline and takes no
// AuditActor is a door whatever it is called. The reconciler's two doors end in no suffix (iter-0232
// round 4 item 6); the service evaluator's two and the machine notes take no actor at all and were
// invisible to all three guards until round 5 (item 11, review P2-3).
//
// Each has a machine caller (guard 2b): the reconciler (internal/ingest), the outbox worker, the
// scheduler, a file provider's leader — or, for the service evaluator's two, the evaluator inside
// internal/store that the scheduler drives.
var systemDoors = map[string]bool{
	"AdvanceEscalations":              true, // the scheduler's escalation tick
	"AppendIncidentContext":           true, // the outbox worker: the ⚡ Context: note
	"AppendSuppressionNote":           true, // the outbox worker: the ⏸ Suppressed: note, dependency flavour
	"ApplyFileManagedBundle":          true, // a file provider's leader; may resolve a service incident (§16.4a)
	"CorrelateIncident":               true, // the outbox worker: the impact links and the 🕸 Impact: note
	"EvaluateServiceAlerts":           true, // the scheduler: opens and resolves service incidents
	"LinkPrecedingChanges":            true, // the outbox worker: the 🚀 Changes: note
	"OpenAutoIncidentOfTransition":    true, // the reconciler
	"OpenServiceIncidentTx":           true, // EvaluateServiceAlerts, in internal/store
	"RecordSuppression":               true, // the outbox worker: the ⏸ Suppressed: note, delegation flavour
	"ResolveAutoIncidentOfTransition": true, // the reconciler
	"ResolveServiceIncidentTx":        true, // EvaluateServiceAlerts, in internal/store
}

// There is no third kind. Round 5 pinned three entries a principal calls that resolved a service's
// auto-incident with nobody audited (DeleteService, UpdateServiceAlertPolicy, and SetServiceBurnAlerting
// as the rule's over-report); round 6 (item 13) gave the first two the principal, whose incident.status
// row they now write (closeServiceEpisodesTx hands it to the resolve), and taught guard 2 to follow a
// constant argument into the branch that writes, which a burn-only close cannot reach. An entry a
// principal calls that writes an incident takes an AuditActor; guard 2 admits nothing else.

// isSystemDoor reports whether a method of that name is a system door by its name: listed, or
// named `…BySystem`.
func isSystemDoor(name string) bool {
	return systemDoors[name] || strings.HasSuffix(name, "BySystem")
}

func parseNonTestGoFiles(t *testing.T, dir string, mode parser.Mode) map[string]*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, path, nil, mode)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files[path] = file
	}
	if len(files) == 0 {
		t.Fatalf("the guard parsed no files in %s — it would pass over an empty package", dir)
	}
	return files
}

// systemDoorCallsIn reports every system-door call site in one parsed file. Guard 1 is this function;
// the test runs it over the tree and over a fixture that must fail it.
func systemDoorCallsIn(file *ast.File) []string {
	var hits []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if isSystemDoor(sel.Sel.Name) {
			hits = append(hits, sel.Sel.Name)
		}
		return true
	})
	return hits
}

// GUARD 1 — what is REACHED. No file in internal/api may call a system door, receiver included.
func TestTheAPINeverCallsASystemDoor(t *testing.T) {
	files := parseNonTestGoFiles(t, "../api", 0)
	for path, file := range files {
		for _, hit := range systemDoorCallsIn(file) {
			t.Errorf("%s calls the SYSTEM door %s: a principal write must be audited (FR-026 D3)",
				filepath.Base(path), hit)
		}
	}
}

func TestGuardOneFailsOnAFixtureThatViolatesIt(t *testing.T) {
	const violation = `package api
func (h *Handler) openSomething() error {
	_, err := h.store.CreateIncidentBySystem(ctx, inc, "body", "author")
	return err
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if hits := systemDoorCallsIn(file); len(hits) != 1 || hits[0] != "CreateIncidentBySystem" {
		t.Fatalf("the guard did not see the violation it exists to catch: %v", hits)
	}
}

// GUARD 2 — what EXISTS. Guard 1 is blind to a system door nobody calls yet: `AcknowledgeIncidentBySystem`
// declared in internal/store and called by nobody passes an internal/api scan cleanly, and the next
// handler to want it finds an unaudited door already built. The doors are found by what they do and
// what they demand (incidentDoorsOf, go/types over the store's source); the set must be exactly the
// listed system doors, and no two may share a name — guards 1, 2b and 3 match a door by its name.
func TestTheStoreDeclaresExactlyTheSystemDoorsThatHaveMachineCallers(t *testing.T) {
	doors := incidentDoorsOf(typeCheckStore(t))
	seen := map[string]int{}
	var got []string
	for _, d := range doors {
		if seen[d.name]++; seen[d.name] == 1 {
			got = append(got, d.name)
		}
		t.Logf("door %s: %s", d.name, d.why)
	}
	for name, n := range seen {
		if n > 1 {
			t.Errorf("%d exported entries named %s are doors: guards 1, 2b and 3 match a door by its name, so "+
				"one of them would pass under the other's caller — keep one door per name", n, name)
		}
	}
	sort.Strings(got)

	var want []string
	for name := range systemDoors {
		want = append(want, name)
	}
	sort.Strings(want)

	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("incident doors declared in internal/store = %v, want exactly %v.\n"+
			"A new one writes an incident with nobody to audit: give it an AuditActor, or add it to `systemDoors` "+
			"in the same change that adds its machine caller.", got, want)
	}
}

// interfaceMethodsNamed returns the methods an interface declares whose names end in `suffix`.
// interfaceIndex maps every interface type declared in `files` to its AST.
func interfaceIndex(files []*ast.File) map[string]*ast.InterfaceType {
	out := map[string]*ast.InterfaceType{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if it, ok := spec.Type.(*ast.InterfaceType); ok {
				out[spec.Name.Name] = it
			}
			return true
		})
	}
	return out
}

// interfaceMethodsNamed reports the methods of `iface` whose names end in `suffix`, INCLUDING the
// methods it gains by EMBEDDING another interface, and separately reports every embedded type it
// could not resolve.
//
// The embedded half is a reviewer P2 (party [322]) on the first version, and it is the guard-idiom
// hole in its purest form: the walk read `m.Names`, which is empty for an embedded entry, so
//
//	type SystemStore interface{ CreateIncidentBySystem(...) ... }
//	type Store interface { SystemStore; GetIncident(...) ... }
//
// put a system door on `Store` — reachable through it, forced onto every fake — while the guard
// returned nothing and stayed green. The guard was reading the SPELLING of the contract instead of
// the contract.
//
// `unresolved` is not a convenience: an embedded name this package cannot see (another package's
// interface, a generic instantiation) means the guard cannot know what the contract offers, and a
// guard that cannot know must SAY so rather than answer "nothing found". The caller fails on it.
// The visited set is the cycle guard — an interface graph may be malformed or mutually recursive,
// and this must report a hole rather than hang while doing it.
func interfaceMethodsNamed(files []*ast.File, iface, suffix string) (got []string, unresolved []string) {
	index := interfaceIndex(files)
	visited := map[string]bool{}

	// ONE walk over interface ELEMENTS, and both kinds of embed re-enter it. The first version had a
	// second, hand-written expansion for the inline case that read one level and stopped — so
	//
	//	type Store interface { interface{ interface{ CreateIncidentBySystem() } }; GetIncident() }
	//
	// which the compiler accepts, put the door on `Store` while the guard returned nothing (reviewer
	// P2, party [324]). A special case that duplicates the general one is a place for the general
	// one's rules to stop applying, and here they stopped at depth two.
	var walkIface func(it *ast.InterfaceType)
	walkNamed := func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		it, ok := index[name]
		if !ok {
			unresolved = append(unresolved, name)
			return
		}
		walkIface(it)
	}

	walkIface = func(it *ast.InterfaceType) {
		for _, m := range it.Methods.List {
			if len(m.Names) == 0 {
				switch t := m.Type.(type) {
				case *ast.Ident: // embedded interface declared in this package
					walkNamed(t.Name)
				case *ast.InterfaceType: // an inline interface literal, at any depth
					walkIface(t)
				default: // qualified (`other.Iface`), generic, or a type expression this cannot read
					unresolved = append(unresolved, types.ExprString(m.Type))
				}
				continue
			}
			for _, n := range m.Names {
				if strings.HasSuffix(n.Name, suffix) {
					got = append(got, n.Name)
				}
			}
		}
	}
	walkNamed(iface)

	sort.Strings(got)
	sort.Strings(unresolved)
	return got, unresolved
}

// GUARD 3 — what the API's own CONTRACT offers (D4).
//
// Guards 1 and 2 are both blind to this. Guard 1 scans for CALLS, and there are none; guard 2 scans
// `internal/store`, where the doors legitimately exist for the reconciler. The API's `Store`
// interface declared both of them anyway, with no caller in the package and no possibility of one —
// so an unaudited door sat in the API's own contract, every fake had to implement it, and the next
// handler that wanted one would have found it already built and already wired.
//
// Note what does NOT discharge this. The compiler proves nothing here: there is no caller to refuse,
// and a fake carrying extra methods still satisfies a narrower interface. Only an assertion over the
// declaration can see it, which is why this is a guard and not a deletion.
//
// The mutation that must kill this: put either method back on the interface.
func TestTheAPIStoreInterfaceDeclaresNoSystemDoor(t *testing.T) {
	parsed := parseNonTestGoFiles(t, "../api", 0)
	var files []*ast.File
	for _, file := range parsed {
		files = append(files, file)
	}
	// The interface exists: a rename would otherwise make this guard silently vacuous.
	all, unresolved := interfaceMethodsNamed(files, "Store", "")
	if len(all) == 0 {
		t.Fatal("no `Store` interface with methods was found in internal/api")
	}
	// An embed this walk cannot follow is a part of the contract the guard is blind to, so it is a
	// FAILURE and not a note: "no system door found" would then mean "none found where I looked".
	if len(unresolved) != 0 {
		t.Fatalf("the Store interface embeds %v, which this guard cannot resolve — it cannot claim "+
			"the contract declares no system door until it can read all of it", unresolved)
	}
	got, _ := systemDoorMethodsOf(files, "Store")
	if len(got) != 0 {
		t.Errorf("internal/api's Store interface declares the system door(s) %v. The API may not "+
			"call one (guard 1), so declaring one puts an unaudited door in its contract and makes "+
			"every fake implement it (FR-026 D3).", got)
	}
}

func TestGuardThreeFailsOnAFixtureThatViolatesIt(t *testing.T) {
	const violation = `package api
type Store interface {
	GetIncident(ctx context.Context, id string) (domain.Incident, error)
	CreateIncidentBySystem(ctx context.Context, inc domain.Incident, openingBody, author string) (domain.Incident, error)
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 0 {
		t.Fatalf("the fixture resolves fully; %v says the walk is broken", unresolved)
	}
	if len(got) != 1 || got[0] != "CreateIncidentBySystem" {
		t.Fatalf("the guard did not see the violation it exists to catch: %v", got)
	}
}

// The EMBEDDED violation, which the first version of guard 3 passed over in silence (reviewer P2,
// party [322]). The door is not written on `Store`; it arrives through an interface `Store` embeds,
// and it is just as reachable, just as forced onto every fake, and just as unaudited.
func TestGuardThreeSeesASystemDoorArrivingThroughAnEmbeddedInterface(t *testing.T) {
	const violation = `package api
type SystemStore interface {
	CreateIncidentBySystem(ctx context.Context, inc domain.Incident) (domain.Incident, error)
}
type Store interface {
	SystemStore
	GetIncident(ctx context.Context, id string) (domain.Incident, error)
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 0 {
		t.Fatalf("both interfaces are in the fixture; %v means the walk did not follow the embed", unresolved)
	}
	if len(got) != 1 || got[0] != "CreateIncidentBySystem" {
		t.Fatalf("the embedded system door was not seen: %v", got)
	}
}

// An embed the walk CANNOT resolve must be reported, not silently treated as "nothing there".
// Without this the guard answers a narrower question than the one it is asked, which is how it was
// green over the case above.
func TestGuardThreeReportsAnEmbedItCannotResolve(t *testing.T) {
	const opaque = `package api
type Store interface {
	other.AuditStore
	Missing
	GetIncident(ctx context.Context, id string) (domain.Incident, error)
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", opaque, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	_, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 2 || unresolved[0] != "Missing" || unresolved[1] != "other.AuditStore" {
		t.Fatalf("an unreadable embed must be named, got %v", unresolved)
	}
}

// The INLINE embed, at a depth the first fix did not reach (reviewer P2, party [324]). Go accepts an
// interface literal embedded in an interface literal, and the compiler was asked before this test
// was written: `go tool compile` takes the form below.
func TestGuardThreeSeesADoorNestedInsideInlineInterfaces(t *testing.T) {
	const violation = `package api
type Store interface {
	interface {
		interface {
			CreateIncidentBySystem(ctx context.Context) error
		}
	}
	GetIncident(ctx context.Context, id string) error
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 0 {
		t.Fatalf("nothing here is unresolvable; %v means the walk misread an inline element", unresolved)
	}
	if len(got) != 1 || got[0] != "CreateIncidentBySystem" {
		t.Fatalf("a door two inline embeds deep was not seen: %v", got)
	}
}

// Mixed nesting: a named embed reached THROUGH an inline one, which is where a walk with two
// separate expansions loses the named half's cycle guard and resolution rules.
func TestGuardThreeFollowsANamedEmbedFoundInsideAnInlineOne(t *testing.T) {
	const violation = `package api
type SystemStore interface {
	AcknowledgeIncidentBySystem(ctx context.Context, id string) error
}
type Store interface {
	interface {
		SystemStore
	}
	GetIncident(ctx context.Context, id string) error
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 0 {
		t.Fatalf("SystemStore is declared in the fixture; %v is wrong", unresolved)
	}
	if len(got) != 1 || got[0] != "AcknowledgeIncidentBySystem" {
		t.Fatalf("a named embed inside an inline one was not followed: %v", got)
	}
}

// And fail-closed survives the inline path: an unreadable element nested inside a literal is still
// reported, rather than being dropped by the branch that handles literals.
func TestGuardThreeReportsAnUnreadableElementNestedInAnInlineInterface(t *testing.T) {
	const opaque = `package api
type Store interface {
	interface {
		other.AuditStore
	}
	GetIncident(ctx context.Context, id string) error
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", opaque, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	_, unresolved := interfaceMethodsNamed([]*ast.File{file}, "Store", "BySystem")
	if len(unresolved) != 1 || unresolved[0] != "other.AuditStore" {
		t.Fatalf("an unreadable element inside a literal must still be named, got %v", unresolved)
	}
}

// A cycle must end the walk rather than hang it. A malformed or mutually recursive interface graph
// is a thing a guard meets on a bad day, and hanging is the worst way to report it.
func TestGuardThreeTerminatesOnACycle(t *testing.T) {
	const cyclic = `package api
type A interface {
	B
	AlphaBySystem(ctx context.Context) error
}
type B interface {
	A
	BetaBySystem(ctx context.Context) error
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", cyclic, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := interfaceMethodsNamed([]*ast.File{file}, "A", "BySystem")
	if len(unresolved) != 0 {
		t.Fatalf("both sides of the cycle are declared here; %v is wrong", unresolved)
	}
	if len(got) != 2 || got[0] != "AlphaBySystem" || got[1] != "BetaBySystem" {
		t.Fatalf("the cycle must be walked once and completely, got %v", got)
	}
}

func TestGuardTwoFailsOnAFixtureThatViolatesIt(t *testing.T) {
	const violation = storeFixturePrelude + `
func (s *Store) AcknowledgeIncidentBySystem(ctx Context, id string) error { return nil }`
	got := declaredSystemDoorsIn(typeCheckFixture(t, violation))
	if len(got) != 1 || got[0] != "AcknowledgeIncidentBySystem" {
		t.Fatalf("the guard did not see the door it exists to catch: %v", got)
	}
	if systemDoors[got[0]] {
		t.Fatal("the fixture's door is in the allowed set — the fixture no longer violates anything")
	}
}

// ── iter-0232 round 4 item 6 (review P2-5): the transition doors, and a door without the suffix ──

// systemDoorMethodsOf is guard 3's question: the system doors the interface iface offers — every
// method of it, embedded ones included, that isSystemDoor names.
func systemDoorMethodsOf(files []*ast.File, iface string) (got []string, unresolved []string) {
	all, unresolved := interfaceMethodsNamed(files, iface, "")
	for _, name := range all {
		if isSystemDoor(name) {
			got = append(got, name)
		}
	}
	return got, unresolved
}

// The reconciler's two doors are system doors: they take no actor and write no audit row. Guard 1
// must see a handler reaching either of them.
func TestGuardOneSeesTheTransitionDoors(t *testing.T) {
	const violation = `package api
func (h *Handler) openSomething() error {
	_, err := h.store.OpenAutoIncidentOfTransition(ctx, inc, "body", "author", 7)
	return err
}
func (h *Handler) resolveSomething() error {
	_, err := h.store.ResolveAutoIncidentOfTransition(ctx, monitorID, 8, "body", "author")
	return err
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	hits := systemDoorCallsIn(file)
	sort.Strings(hits)
	if strings.Join(hits, ",") != "OpenAutoIncidentOfTransition,ResolveAutoIncidentOfTransition" {
		t.Fatalf("guard 1 saw %v in a handler calling both transition doors; want both", hits)
	}
}

// A door named by the suffix and missing from the list is still a door: the suffix is one way the
// guard finds a door, the list another.
func TestGuardOneSeesASuffixedDoorTheListDoesNotName(t *testing.T) {
	const violation = `package api
func (h *Handler) ack() error { return h.store.AcknowledgeIncidentBySystem(ctx, id) }`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if hits := systemDoorCallsIn(file); len(hits) != 1 || hits[0] != "AcknowledgeIncidentBySystem" {
		t.Fatalf("guard 1 saw %v; want AcknowledgeIncidentBySystem", hits)
	}
}

func TestGuardThreeSeesTheTransitionDoors(t *testing.T) {
	const violation = `package api
type Store interface {
	GetIncident(ctx context.Context, id string) (domain.Incident, error)
	OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, openingBody, author string, seq int64) (domain.Incident, error)
	interface {
		ResolveAutoIncidentOfTransition(ctx context.Context, monitorID string, seq int64, body, author string) (string, error)
	}
}`
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got, unresolved := systemDoorMethodsOf([]*ast.File{file}, "Store")
	if len(unresolved) != 0 {
		t.Fatalf("the fixture resolves fully; %v says the walk is broken", unresolved)
	}
	if strings.Join(got, ",") != "OpenAutoIncidentOfTransition,ResolveAutoIncidentOfTransition" {
		t.Fatalf("guard 3 saw %v on a Store offering both transition doors; want both", got)
	}
}

// GUARD 2b — every door has a MACHINE caller: a call in a non-test file of the module outside
// internal/store, internal/api and internal/testdb, or a call inside internal/store from a function
// that another door WITH such a caller reaches (the service evaluator's two doors, which only the
// evaluator calls). A door only tests call is an unaudited door already built for the next handler
// (CreateIncidentBySystem, kept for fixtures after the reconciler moved to the transition doors).
func TestEverySystemDoorHasAMachineCaller(t *testing.T) {
	callers := machineCallsOf(t, filepath.Join("..", ".."))
	missing, via := doorsWithoutAMachineCaller(analyzeStore(typeCheckStore(t)), systemDoors, callers)
	for _, name := range missing {
		t.Errorf("the system door %s has no caller outside internal/store and the tests: remove it, and give "+
			"the tests a helper of their own", name)
	}
	var doors []string
	for name := range systemDoors {
		doors = append(doors, name)
	}
	sort.Strings(doors)
	for _, name := range doors {
		if len(callers[name]) > 0 {
			t.Logf("%s ← %s", name, strings.Join(callers[name], ", "))
		} else if via[name] != "" {
			t.Logf("%s ← internal/store, under %s", name, via[name])
		}
	}
}

// doorsWithoutAMachineCaller reports the doors with no machine caller, and for each door reached only
// inside the store, the door with a machine caller it is reached under.
func doorsWithoutAMachineCaller(a *storeAnalysis, doors map[string]bool, callers map[string][]string) (missing []string, via map[string]string) {
	via = map[string]string{}
	var names []string
	for name := range doors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(callers[name]) > 0 {
			continue
		}
		for _, other := range names {
			if other == name || len(callers[other]) == 0 {
				continue
			}
			for f := range a.reachedFrom(map[string]bool{other: true}) {
				if f.Name() == name && f.Exported() {
					via[name] = other
				}
			}
			if via[name] != "" {
				break
			}
		}
		if via[name] == "" {
			missing = append(missing, name)
		}
	}
	return missing, via
}

// The rule of 2b on a store in miniature: a door the evaluator calls counts when the evaluator is a
// door with a machine caller, and does not when nothing with a machine caller reaches it.
func TestGuardTwoBFollowsADoorCalledOnlyInsideTheStore(t *testing.T) {
	a := analyzeStore(typeCheckFixture(t, storeFixturePrelude+`
func (s *Store) Evaluate(ctx Context, tx Tx) error { return s.evaluateOn(ctx, tx) }
func (s *Store) evaluateOn(ctx Context, tx Tx) error { return s.OpenTx(ctx, tx) }
func (s *Store) OpenTx(ctx Context, tx Tx) error {
	return tx.Exec(ctx, "INSERT INTO incidents (id) VALUES ($1)", "x")
}
func (s *Store) Orphan(ctx Context, tx Tx) error {
	return tx.Exec(ctx, "UPDATE incidents SET status = 'resolved'")
}`))
	doors := map[string]bool{"Evaluate": true, "OpenTx": true, "Orphan": true}
	missing, via := doorsWithoutAMachineCaller(a, doors, map[string][]string{"Evaluate": {"internal/scheduler/scheduler.go"}})
	if strings.Join(missing, ",") != "Orphan" || via["OpenTx"] != "Evaluate" {
		t.Fatalf("guard 2b found %v without a machine caller and OpenTx under %q; want [Orphan] and Evaluate", missing, via["OpenTx"])
	}
	missing, _ = doorsWithoutAMachineCaller(a, doors, map[string][]string{})
	if strings.Join(missing, ",") != "Evaluate,OpenTx,Orphan" {
		t.Fatalf("guard 2b found %v without a machine caller when nothing calls the store; want all three", missing)
	}
}

// machineCallsOf maps a called method or function name to the non-test files outside internal/store
// (and outside internal/api, which guard 1 holds to calling none) that call it.
func machineCallsOf(t *testing.T, root string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	fset := token.NewFileSet()
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				rel, _ := filepath.Rel(root, path)
				switch filepath.ToSlash(rel) {
				case "internal/store", "internal/api", "internal/testdb":
					return filepath.SkipDir
				}
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					out[sel.Sel.Name] = append(out[sel.Sel.Name], filepath.ToSlash(rel))
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}
