package v1_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoTwoHandlersClaimTheSameV1Path is the guard that was missing when core
// stopped booting.
//
// Analytics A6 registered GET /v1/generation through the usage handler, and
// billing C3a added a dedicated handlers/generation package that registers the
// same path plus its plural. Both merged. gin does not tolerate a second
// registration of a path — it panics inside mountRoutes:
//
//	panic: handlers are already registered for path '/v1/generation'
//
// So core did not serve one of the two. It did not start AT ALL, and every
// symptom pointed somewhere else: the gateway answered 502, which reads as a
// provider outage rather than as core being dead.
//
// NOTHING TESTED ROUTE MOUNTING. The unit suites exercise handlers directly and
// never build the router, so a collision between two packages that never import
// each other was invisible until a live stack tried to boot.
//
// This walks the handler packages' route files and refuses two registrations of
// the same (method, path). It is deliberately SOURCE-based rather than a real
// mount: constructing the server needs a database, a JWKS endpoint and a dozen
// services, and a guard that only runs in an integration environment is a guard
// that does not run.
func TestNoTwoHandlersClaimTheSameV1Path(t *testing.T) {
	root := handlersRoot(t)
	type site struct{ file, pkg string }
	seen := map[string]site{}

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, "route.go") {
			return err
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Register" || len(call.Args) < 2 {
				return true
			}
			method := methodOf(call.Args[0])
			lit, ok := call.Args[1].(*ast.BasicLit)
			if method == "" || !ok || lit.Kind != token.STRING {
				return true
			}
			p, uerr := strconv.Unquote(lit.Value)
			if uerr != nil {
				return true
			}
			// SCOPED TO THE REAL RISK, because a bare source scan cannot see gin
			// groups: every route string is relative to whatever group its handler
			// mounts under, so an empty path or a bare ":id" collides constantly and
			// harmlessly. What is NOT harmless is two DIFFERENT packages claiming the
			// same named path — neither can see the other, and the loser is not
			// shadowed, it panics the process.
			if p == "" || p == "/" || strings.HasPrefix(strings.TrimPrefix(p, "/"), ":") {
				return true
			}
			rel, _ := filepath.Rel(root, path)
			pkg := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
			key := method + " " + p
			if prev, dup := seen[key]; dup && prev.pkg != pkg {
				t.Errorf("two handlers register %q: %s and %s.\n"+
					"gin panics on the second registration, so core does not start — it "+
					"does not silently prefer one. Give one of them a different path, or "+
					"remove the registration and keep the handler.", key, prev.file, rel)
				return true
			}
			seen[key] = site{file: rel, pkg: pkg}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk handler routes: %v", err)
	}
	if len(seen) == 0 {
		t.Fatal("found no Register calls; the walk is broken, not the code — a green " +
			"result here would mean nothing")
	}
	t.Logf("checked %d route registrations", len(seen))
}

func methodOf(arg ast.Expr) string {
	sel, ok := arg.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "http" {
		return ""
	}
	return strings.TrimPrefix(sel.Sel.Name, "Method")
}

func handlersRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	// .../internal/bootstrap/httpserver/routes/v1 -> .../internal/handlers
	root := filepath.Clean(filepath.Join(wd, "..", "..", "..", "..", "handlers"))
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("handlers root %s: %v", root, err)
	}
	return root
}
