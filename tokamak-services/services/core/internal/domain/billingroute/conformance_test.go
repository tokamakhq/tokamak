package billingroute_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"tokamak/core/internal/domain/billingroute"
)

// handlersRoot is where the discovery walk starts, relative to this package.
const handlersRoot = "../../handlers"

// ── Discovery ───────────────────────────────────────────────────────────────
//
// The conformance check discovers provider-reaching handler packages from the
// SOURCE TREE, not from the registry. That direction is the whole design: a
// check driven by the registry can only verify what someone already thought to
// declare, and the failure mode AT-41 exists to prevent is a route nobody
// thought about. Discovery finds the code and demands a declaration for it.

// registerSite is one route-registration call found in the tree.
type registerSite struct {
	File   string
	Line   int
	Method string
	Path   string
}

func (s registerSite) String() string {
	return fmt.Sprintf("%s:%d  %s %q", s.File, s.Line, s.Method, s.Path)
}

// discovered is what the walk found about one handler package.
type discovered struct {
	Package         string
	ReachesProvider bool
	// MutatingRoutes are the POST/PUT/PATCH registrations. GET and DELETE are
	// excluded deliberately: a read cannot start a generation, and including
	// them would bury the signal under two dozen list endpoints.
	MutatingRoutes []registerSite

	// Unresolvable are registrar calls whose method or path this walk could not
	// constant-fold — `reg.RegisterCatchAll(proxyPath, …)` with a package
	// constant, say, or a method held in a variable.
	//
	// Recorded rather than skipped, because skipping is fail-OPEN in the exact
	// direction that matters: a provider-reaching package could mount an
	// unclassified billable route through a constant and leave the declared/
	// registered counts in agreement, so conformance would pass. Making them
	// visible turns "the walk cannot see this" into a reviewable failure instead
	// of silence.
	Unresolvable []registerSite
}

// mutatingMethods are the http.Method* selector names that can begin a
// generation.
var mutatingMethods = map[string]string{
	"MethodPost":  "POST",
	"MethodPut":   "PUT",
	"MethodPatch": "PATCH",
}

// discoverPackages walks root (a directory of handler packages) and reports, per
// immediate subdirectory, whether it imports the provider-reaching client and
// which mutating routes it registers.
func discoverPackages(t *testing.T, root string) map[string]discovered {
	t.Helper()

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}

	out := map[string]discovered{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pkg := "handlers/" + e.Name()
		d := discovered{Package: pkg}

		dir := filepath.Join(root, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, f := range files {
			name := f.Name()
			// Test files are excluded: a fake inference client in a test must not
			// make its package a producer.
			if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			for _, imp := range file.Imports {
				v, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if slices.Contains(billingroute.ProviderReachingImports, v) {
					d.ReachesProvider = true
				}
			}

			httpAlias := httpLocalName(file)

			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				// The two registrar entry points have DIFFERENT argument shapes, and
				// conflating them is how a mount goes missing:
				//
				//   Register(method, path, policy, handler, ...)
				//   RegisterCatchAll(path, policy, handler, ...)
				//
				// Reading Args[0] as a method for both means every RegisterCatchAll
				// fails the http.Method* match and is silently skipped — so a
				// catch-all mount inside a provider-reaching handler package would
				// never reach the count comparison, and the package would pass
				// conformance with an unclassified billable surface.
				var (
					method string
					rel    string
				)
				pos := fset.Position(call.Pos())
				switch sel.Sel.Name {
				case "Register":
					if len(call.Args) < 2 {
						return true
					}
					verb, class := classifyMethod(call.Args[0], httpAlias)
					switch class {
					case methodNonProducing:
						// Cannot start a generation; correctly ignored.
						return true
					case methodUnknown:
						d.Unresolvable = append(d.Unresolvable, registerSite{
							File: path, Line: pos.Line, Method: "?", Path: "?",
						})
						return true
					default:
						// values not listed above need no handling here
					}
					method = verb
					var pathOK bool
					if rel, pathOK = stringArg(call.Args[1]); !pathOK {
						d.Unresolvable = append(d.Unresolvable, registerSite{
							File: path, Line: pos.Line, Method: verb, Path: "?",
						})
						return true
					}
				case "RegisterCatchAll":
					if len(call.Args) < 1 {
						return true
					}
					var ok bool
					if rel, ok = stringArg(call.Args[0]); !ok {
						d.Unresolvable = append(d.Unresolvable, registerSite{
							File: path, Line: pos.Line, Method: catchAllMethod, Path: "?",
						})
						return true
					}
					// A catch-all answers every verb, so it certainly answers POST.
					// Recorded as ANY rather than dropped: it must be classified.
					method = catchAllMethod
				default:
					return true
				}

				d.MutatingRoutes = append(d.MutatingRoutes, registerSite{
					File: path, Line: pos.Line, Method: method, Path: rel,
				})
				return true
			})
		}
		out[pkg] = d
	}
	return out
}

// catchAllMethod is the verb recorded for a RegisterCatchAll mount, which
// accepts every method and therefore accepts the mutating ones.
const catchAllMethod = "ANY"

// stringArg unquotes a string-literal argument.
func stringArg(arg ast.Expr) (string, bool) {
	lit, ok := arg.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return v, true
}

// nonProducingMethods are the http.Method* names that cannot begin a customer
// generation, so a route registered under one needs no billing classification.
//
// AN EXACT ALLOWLIST, not "anything absent from mutatingMethods". The earlier
// form accepted any selector whose name merely started with "Method" and called
// it a read, so http.MethodConnect fell into neither MutatingRoutes nor
// Unresolvable — a provider-reaching route mounted under it would not exist as
// far as the gate was concerned. Enumerating instead forces a new or unusual verb
// to be classified deliberately.
//
// The membership test is "can this verb start a generation", not "is this verb
// safe". DELETE changes state and is still here: starting a generation needs a
// request that describes the work, and a delete cancels or removes rather than
// commissioning anything. OPTIONS and TRACE are preflight and echo. CONNECT is
// deliberately ABSENT — nothing in this repo mounts one, and a tunnel is exactly
// the kind of surface that should be looked at rather than assumed harmless.
var nonProducingMethods = map[string]bool{
	"MethodGet":     true,
	"MethodHead":    true,
	"MethodDelete":  true,
	"MethodOptions": true,
	"MethodTrace":   true,
}

// methodClass is what the walk concluded about a Register call's method argument.
type methodClass int

const (
	// methodNonProducing is a verb that cannot begin a generation; ignore it.
	methodNonProducing methodClass = iota
	// methodMutating is a verb that can; record the route.
	methodMutating
	// methodUnknown means the walk could not fold the argument, or folded it to a
	// verb nobody has classified. Fail closed.
	methodUnknown
)

// classifyMethod resolves a Register call's first argument.
//
// httpAlias is the local name this file binds net/http to, resolved from the
// import rather than assumed, so a file that imports it as `nethttp` is read
// correctly and a local variable coincidentally named `http` is not mistaken for
// the package.
func classifyMethod(arg ast.Expr, httpAlias string) (string, methodClass) {
	sel, ok := arg.(*ast.SelectorExpr)
	if !ok {
		return "", methodUnknown
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok || httpAlias == "" || ident.Name != httpAlias {
		return "", methodUnknown
	}
	if verb, mutating := mutatingMethods[sel.Sel.Name]; mutating {
		return verb, methodMutating
	}
	if nonProducingMethods[sel.Sel.Name] {
		return "", methodNonProducing
	}
	return "", methodUnknown
}

// httpLocalName reports the identifier this file binds net/http to.
func httpLocalName(file *ast.File) string {
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "net/http" {
			continue
		}
		if imp.Name == nil {
			return "http"
		}
		if imp.Name.Name == "." || imp.Name.Name == "_" {
			return ""
		}
		return imp.Name.Name
	}
	return ""
}

// ── The check ───────────────────────────────────────────────────────────────

// conformance compares discovery against the registry and returns every
// problem. It takes the discovery result as a parameter so the "prove it goes
// red" test can feed it a synthetic package (see
// TestConformance_IsRedOnAnUnclassifiedRoute) instead of having to write a file
// into the real tree.
func conformance(found map[string]discovered) []error {
	var problems []error
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Errorf(format, args...))
	}

	pkgs := make([]string, 0, len(found))
	for p := range found {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)

	for _, pkg := range pkgs {
		d := found[pkg]
		decl, declared := billingroute.DeclarationFor(pkg)

		// Fail closed before anything else. An unfoldable mount means the counts
		// below are computed from an incomplete picture, so agreement between them
		// proves nothing — and the missing route is exactly the kind this gate
		// exists to catch.
		if len(d.Unresolvable) > 0 && d.ReachesProvider {
			add("%s has %d registrar call(s) whose method or path could not be resolved "+
				"statically, so discovery cannot see what they mount:\n    %s\n"+
				"    Use a string literal and an http.Method* selector at the Register call, "+
				"or extend the walk. A route the gate cannot see is a route nobody classified.",
				pkg, len(d.Unresolvable), formatSites(d.Unresolvable))
		}

		if d.ReachesProvider && !declared {
			add("%s imports %s but has no entry in billingroute.Declarations().\n"+
				"    A handler package that can reach an upstream provider must state whether "+
				"its routes cost money (ADR-0002 AT-41). Add a PackageDeclaration; if none of "+
				"its routes produces a customer generation, say so with a Rationale and a "+
				"FollowUp for the cost the platform absorbs.\n"+
				"    Mutating routes found: %s",
				pkg, billingroute.ProviderReachingImport, formatSites(d.MutatingRoutes))
			continue
		}
		if !declared {
			continue
		}

		// A declaration that has gone stale in either direction is worth failing
		// on: "declared not to reach a provider" while importing the client is a
		// classification made against code that has since changed.
		if decl.ReachesProvider != d.ReachesProvider {
			add("%s: declaration says ReachesProvider=%v but the source %s import %s",
				pkg, decl.ReachesProvider,
				map[bool]string{true: "does", false: "does not"}[d.ReachesProvider],
				billingroute.ProviderReachingImport)
		}

		if decl.MutatingRoutesAreProducers {
			// The package asserts every mutating route it registers is a declared
			// producer, so the counts must agree. A count comparison is used rather
			// than a path comparison because the full path depends on the gin group
			// prefix, which is assembled at run time from router.Group(...) calls —
			// resolving it statically would mean re-implementing the registrar, and
			// a resolver with a bug would fail open.
			declaredRoutes := 0
			for _, c := range decl.Producers {
				if c.Kind == billingroute.KindHTTPRoute && isMutating(c.Method) {
					declaredRoutes++
				}
			}
			if declaredRoutes != len(d.MutatingRoutes) {
				add("%s registers %d mutating route(s) but declares %d.\n"+
					"    Every POST/PUT/PATCH in a producing package must be classified, "+
					"because any of them can be the one that starts a generation.\n"+
					"    Registered: %s",
					pkg, len(d.MutatingRoutes), declaredRoutes, formatSites(d.MutatingRoutes))
			}
		}
	}

	// Registry-side problems are reported through the same channel so one
	// failure message covers both halves.
	problems = append(problems, billingroute.Validate()...)
	return problems
}

func isMutating(method string) bool {
	// A catch-all counts: it answers every verb, so a declaration that classifies
	// one must be able to say so and have it counted against the discovered
	// mount. Without this a correctly-declared catch-all would still fail the
	// count comparison, and the only way to go green would be to stop declaring
	// it — the opposite of what the gate is for.
	if method == catchAllMethod {
		return true
	}
	for _, v := range mutatingMethods {
		if v == method {
			return true
		}
	}
	return false
}

func formatSites(sites []registerSite) string {
	if len(sites) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(sites))
	for _, s := range sites {
		parts = append(parts, s.String())
	}
	return "\n      " + strings.Join(parts, "\n      ")
}

// ── Tests ───────────────────────────────────────────────────────────────────

// TestConformance_EveryProviderReachingRouteIsClassified is the CI gate of
// AT-41. It fails when a handler package can reach a provider and nobody has
// recorded whether its routes cost money.
func TestConformance_EveryProviderReachingRouteIsClassified(t *testing.T) {
	found := discoverPackages(t, handlersRoot)

	// Guard the guard: if the walk finds nothing that reaches a provider, the
	// check is vacuous and would pass over a tree with every classification
	// deleted.
	var reaching int
	for _, d := range found {
		if d.ReachesProvider {
			reaching++
		}
	}
	if reaching == 0 {
		t.Fatalf("discovery found no provider-reaching handler package under %s; "+
			"the import path %q has probably moved, and this check is passing vacuously",
			handlersRoot, billingroute.ProviderReachingImport)
	}

	if problems := conformance(found); len(problems) > 0 {
		for _, p := range problems {
			t.Errorf("%v", p)
		}
	}
}

// TestDiscovery_ParsesBothRegistrarArgumentShapes pins the arg-shape handling
// the walk depends on.
//
// The registrar has two entry points with the path in DIFFERENT positions —
// Register(method, path, …) and RegisterCatchAll(path, …). Reading Args[0] as a
// method for both makes every catch-all fail the http.Method* match and vanish
// from discovery, so a catch-all mount in a provider-reaching package would slip
// past the count comparison. That is a silent hole in a gate whose only job is to
// not have one.
func TestDiscovery_ParsesBothRegistrarArgumentShapes(t *testing.T) {
	const src = `package fake

import (
	"net/http"

	"tokamak/contract"
)

const proxyPath = "/constant/*path"

func mount(reg *contract.Registrar, policy contract.RoutePolicy, h func()) {
	reg.Register(http.MethodPost, "/generate", policy, nil)
	reg.RegisterCatchAll("/proxy/*path", policy, nil)
	reg.Register(http.MethodGet, "/list", policy, nil)
	reg.Register(http.MethodHead, "/probe", policy, nil)
	// DELETE changes state but cannot commission a generation, and the repo
	// registers dozens; flagging them would make the gate unusable.
	reg.Register(http.MethodDelete, "/gone", policy, nil)
	// None of these can be folded to a classified verb+path by the walk; all
	// must be REPORTED rather than silently skipped.
	reg.RegisterCatchAll(proxyPath, policy, nil)
	reg.Register(someVerb, "/varverb", policy, nil)
	// A real http.Method* constant that nobody has classified. Previously
	// treated as a read purely because its name starts with "Method".
	reg.Register(http.MethodConnect, "/tunnel", policy, nil)
}

var someVerb = http.MethodPost
`
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "fakeinfer")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "routes.go"), []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	found := discoverPackages(t, dir)
	d, ok := found["handlers/fakeinfer"]
	if !ok {
		t.Fatalf("discovery missed the synthetic package; got keys %v", keysOf(found))
	}

	// The POST and the catch-all, but not the GET: a read cannot start a
	// generation.
	if len(d.MutatingRoutes) != 2 {
		t.Fatalf("expected 2 mutating mounts (POST + catch-all), got %d: %s",
			len(d.MutatingRoutes), formatSites(d.MutatingRoutes))
	}

	var sawPost, sawCatchAll bool
	for _, s := range d.MutatingRoutes {
		switch s.Method {
		case "POST":
			sawPost = true
			if s.Path != "/generate" {
				t.Errorf("POST path = %q, want /generate", s.Path)
			}
		case catchAllMethod:
			sawCatchAll = true
			if s.Path != "/proxy/*path" {
				t.Errorf("catch-all path = %q, want /proxy/*path", s.Path)
			}
		default:
			t.Errorf("unexpected discovered method %q", s.Method)
		}
	}
	if !sawPost {
		t.Error("the Register(http.MethodPost, path, …) shape was not discovered")
	}
	if !sawCatchAll {
		t.Error("the RegisterCatchAll(path, …) shape was not discovered — " +
			"its path argument is in position 0, not position 1")
	}

	// And a declared catch-all must be countable, or a correct declaration could
	// never satisfy the count comparison.
	if !isMutating(catchAllMethod) {
		t.Error("isMutating rejects the catch-all verb, so a declared catch-all can never balance")
	}

	// The three unclassifiable mounts must be visible, not skipped. Silence there
	// is fail-open: an unclassified billable route mounted through a constant, a
	// variable verb, or an unenumerated http.Method* would leave the counts in
	// agreement and pass.
	if len(d.Unresolvable) != 3 {
		t.Errorf("expected 3 unresolvable mounts (constant path, variable verb, "+
			"unclassified http.MethodConnect), got %d: %s",
			len(d.Unresolvable), formatSites(d.Unresolvable))
	}

	// Non-producing verbs must NOT be reported — that distinction is what keeps
	// the fail-closed rule from drowning in false positives and being switched
	// off. DELETE in particular: the repo registers many, and flagging them all
	// would have made this gate unusable.
	for _, s := range d.Unresolvable {
		if s.Path == "/list" || s.Path == "/probe" || s.Path == "/gone" {
			t.Errorf("a non-producing verb was misreported as unresolvable at %s", s)
		}
	}
}

// TestClassifyMethodResolvesTheHTTPImport pins that the walk trusts the import,
// not the spelling of the identifier.
func TestClassifyMethodResolvesTheHTTPImport(t *testing.T) {
	parse := func(t *testing.T, src string) *ast.File {
		t.Helper()
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return f
	}

	t.Run("an aliased net/http import is still understood", func(t *testing.T) {
		f := parse(t, "package p\nimport nethttp \"net/http\"\nvar v = nethttp.MethodPost\n")
		if got := httpLocalName(f); got != "nethttp" {
			t.Fatalf("httpLocalName = %q, want nethttp", got)
		}
	})

	t.Run("a local identifier named http is not the package", func(t *testing.T) {
		f := parse(t, "package p\nvar v = 1\n")
		if got := httpLocalName(f); got != "" {
			t.Fatalf("httpLocalName = %q, want empty for a file that does not import net/http", got)
		}
		// With no net/http import, `http.MethodPost` cannot be the stdlib
		// constant, so it must fail closed rather than be read as a POST.
		expr := parse(t, "package p\nvar v = http.MethodPost\n").Decls[0].(*ast.GenDecl).
			Specs[0].(*ast.ValueSpec).Values[0]
		if _, class := classifyMethod(expr, httpLocalName(f)); class != methodUnknown {
			t.Fatalf("expected methodUnknown when net/http is not imported, got class %v", class)
		}
	})
}

func keysOf(m map[string]discovered) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestConformance_IsRedOnAnUnclassifiedRoute proves the gate actually bites, by
// feeding it a package that reaches a provider and is absent from the registry.
//
// Proving this matters more than it looks: a conformance check that silently
// passes is worse than none, because it is evidence that a review will trust.
// The synthetic package is fed through the same conformance() the real test
// uses, so what is proven is the production check and not a copy of it.
func TestConformance_IsRedOnAnUnclassifiedRoute(t *testing.T) {
	// A brand-new inference handler package, exactly as a contributor would add
	// it: it imports the provider client and mounts a POST.
	found := map[string]discovered{
		"handlers/embeddings": {
			Package:         "handlers/embeddings",
			ReachesProvider: true,
			MutatingRoutes: []registerSite{
				{File: "handlers/embeddings/route.go", Line: 42, Method: "POST", Path: "/embeddings"},
			},
		},
	}

	problems := conformance(found)
	if len(problems) == 0 {
		t.Fatal("conformance() accepted an unclassified provider-reaching package; " +
			"the AT-41 gate is not enforcing anything")
	}
	var named bool
	for _, p := range problems {
		if strings.Contains(p.Error(), "handlers/embeddings") {
			named = true
		}
	}
	if !named {
		t.Fatalf("conformance() failed but did not name the unclassified package; a gate "+
			"whose message does not point at the problem will be worked around. Got: %v", problems)
	}
}

// TestConformance_IsRedOnAnUncllassifiedRouteInAKnownPackage covers the other
// half: a new POST added to a package that IS declared. That is the more likely
// regression — nobody adds a handler package often, but adding a route to
// handlers/chat is a normal afternoon.
func TestConformance_IsRedOnANewRouteInADeclaredPackage(t *testing.T) {
	decl, ok := billingroute.DeclarationFor("handlers/chat")
	if !ok {
		t.Fatal("handlers/chat must be declared for this test to mean anything")
	}
	if !decl.MutatingRoutesAreProducers {
		t.Fatal("handlers/chat must assert MutatingRoutesAreProducers, or a new POST in it " +
			"would not be caught")
	}

	found := map[string]discovered{
		"handlers/chat": {
			Package:         "handlers/chat",
			ReachesProvider: true,
			MutatingRoutes: []registerSite{
				{File: "handlers/chat/completion_route.go", Line: 50, Method: "POST", Path: "/completions"},
				// The new one.
				{File: "handlers/chat/completion_route.go", Line: 60, Method: "POST", Path: "/completions/batch"},
			},
		},
	}

	problems := conformance(found)
	var named bool
	for _, p := range problems {
		if strings.Contains(p.Error(), "registers 2 mutating route(s) but declares 1") {
			named = true
		}
	}
	if !named {
		t.Fatalf("adding a POST to a declared producing package must fail the gate. Got: %v", problems)
	}
}

// TestRegistry_IsInternallyConsistent runs the registry's own rules with no
// discovery involved, so a registry problem is reported separately from a
// discovery problem.
func TestRegistry_IsInternallyConsistent(t *testing.T) {
	for _, p := range billingroute.Validate() {
		t.Errorf("%v", p)
	}
}

// TestRegistry_MustLookupPanicsOnAnUnknownRoute pins the boot-time behaviour.
// The zero Classification is the most PERMISSIVE possible answer (no admission,
// no charge), so returning it for an unknown route would let unmetered spend
// boot cleanly.
func TestRegistry_MustLookupPanicsOnAnUnknownRoute(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("MustLookup must panic on an unclassified route")
		}
		if !strings.Contains(fmt.Sprint(r), "AT-41") {
			t.Fatalf("the panic must say why, citing the rule; got %v", r)
		}
	}()
	_ = billingroute.MustLookup("POST", "/v1/nothing/here")
}

// TestRegistry_KnownRoutesResolve pins the §10 rows that C1 will look up.
func TestRegistry_KnownRoutesResolve(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		producer     billingroute.Producer
		billable     bool
	}{
		{"POST", "/v1/chat/completions", billingroute.ProducerChatCompletions, true},
		{"POST", "/v1/messages", billingroute.ProducerMessages, true},
		{"POST", "/v1/messages/count_tokens", billingroute.ProducerMessagesCount, false},
		{"POST", "/v1/responses", billingroute.ProducerResponses, true},
		{"POST", "/v1/systemone", billingroute.ProducerSystemOne, true},
		{"POST", "/v1/images/generations", billingroute.ProducerImageGeneration, true},
		{"POST", "/v1/metrics/:taskId/v1/logs", billingroute.ProducerOTLPTaskLogs, false},
	} {
		c := billingroute.MustLookup(tc.method, tc.path)
		if c.Producer != tc.producer {
			t.Errorf("%s %s: producer = %q, want %q", tc.method, tc.path, c.Producer, tc.producer)
		}
		if c.Billable() != tc.billable {
			t.Errorf("%s %s: billable = %v, want %v", tc.method, tc.path, c.Billable(), tc.billable)
		}
		if c.RequiresAttempt() != tc.billable {
			t.Errorf("%s %s: RequiresAttempt = %v, want %v (a billable producer needs an "+
				"attempt row, and a non-billable one must not create money state)",
				tc.method, tc.path, c.RequiresAttempt(), tc.billable)
		}
	}
}

// TestRegistry_OTLPIsUsageOnly pins the plan §10 row 2 cell explicitly, because
// "OTLP = usage-only" is the one classification the plan states as a value
// rather than as a rule.
func TestRegistry_OTLPIsUsageOnly(t *testing.T) {
	c := billingroute.MustLookup("POST", "/v1/metrics/:taskId/v1/logs")
	if c.Charging != billingroute.ChargeNoneV1 {
		t.Errorf("OTLP must charge nothing in v1, got %q", c.Charging)
	}
	if c.Admission != billingroute.AdmissionNone {
		t.Errorf("OTLP needs no admission (AT-22: it produces no attempt at all), got %q", c.Admission)
	}
	if c.UsageKey != billingroute.UsageKeyOTLPRequestID {
		t.Errorf("OTLP keys usage on the exporter's namespace (A0 EX-4), got %q", c.UsageKey)
	}
	if c.ReachesProvider {
		t.Error("OTLP ingest records usage that already happened; it reaches no provider")
	}
}
