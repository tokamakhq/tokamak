// Command routemanifest scans the production Go tree for direct gin
// route-registration call sites that bypass internal/contract.Registrar.
//
// Plan §7.4: every production gin route registration must live in
// internal/contract/registry.go. This tool walks the tree and reports
// (audit) — or fails (-check after Phase 1) — any other call site invoking
// gin's HTTP-verb / Handle / NoRoute / NoMethod / Static* helpers.
//
// Usage:
//
//	go run ./cmd/routemanifest [-root <dir>] [-check] [-emit]
//
//	-root   path to services/ (default: ".")
//	-check  exit non-zero on findings (Phase 1 graduation gate)
//	-emit   write internal/contract/route_policies_gen.go from registrar
//	        call-site annotations (placeholder until per-feature work
//	        seeds the manifest)
//
// The audit phase tolerates findings; CI invokes the same binary with
// -check once the registrar migration is complete (plan Phase 1, step 8).
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// forbiddenMethods lists the gin.IRoutes / gin.IRouter methods that
// register routes, fallbacks, or static handlers directly. Plan §7.4.
var forbiddenMethods = map[string]struct{}{
	"GET": {}, "POST": {}, "PUT": {}, "PATCH": {}, "DELETE": {},
	"HEAD": {}, "OPTIONS": {}, "Any": {}, "Match": {}, "Handle": {},
	"NoRoute": {}, "NoMethod": {},
	"Static": {}, "StaticFS": {}, "StaticFile": {}, "StaticFileFS": {},
}

// allowedFiles lists the internal/contract/ files where direct gin
// registrations are legitimate (the registrar wraps gin's Handle).
// All path components use forward slashes; we normalize on read.
var allowedFiles = []string{
	"internal/contract/registry.go",
}

// allowedDirs is empty: every direct gin call site under
// internal/interfaces/httpserver/ has been migrated to contract.Registrar.
// Phase 1 graduation per plan §10 step 9 is complete.
var allowedDirs = []string{}

type finding struct {
	File   string
	Line   int
	Method string
	Snip   string
}

func main() {
	var (
		root  = flag.String("root", ".", "services/ root")
		check = flag.Bool("check", false, "exit non-zero on findings outside the registrar package")
		emit  = flag.Bool("emit", false, "emit internal/contract/route_policies_gen.go")
	)
	flag.Parse()

	findings, err := scan(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Line < findings[j].Line
	})

	registrarOnly := make([]finding, 0, len(findings))
	tolerated := make([]finding, 0, len(findings))
	for _, f := range findings {
		if isAllowedFile(f.File) {
			continue
		}
		if isAllowedDir(f.File) {
			tolerated = append(tolerated, f)
			continue
		}
		registrarOnly = append(registrarOnly, f)
	}

	fmt.Printf("routemanifest: %d total finding(s)\n", len(findings))
	fmt.Printf("  - %d in tolerated dirs (pre-migration handlers under interfaces/httpserver/)\n", len(tolerated))
	fmt.Printf("  - %d outside the registrar package (must be zero before Phase 1 graduation)\n", len(registrarOnly))

	if len(registrarOnly) > 0 {
		fmt.Println("\nDirect gin registrations outside internal/contract/registry.go:")
		for _, f := range registrarOnly {
			fmt.Printf("  %s:%d  %s  %s\n", f.File, f.Line, f.Method, f.Snip)
		}
	}

	if *emit {
		// Per-feature work will populate the manifest via Registrar.Register.
		// For now we emit a deterministic stub so downstream tooling
		// (e.g. the future /v1/me/route-policies endpoint) has something
		// to import even before any routes are migrated.
		if err := writeStub(*root); err != nil {
			fmt.Fprintln(os.Stderr, "routemanifest: emit failed:", err)
			os.Exit(2)
		}
	}

	if *check && len(registrarOnly) > 0 {
		os.Exit(1)
	}
}

func scan(root string) ([]finding, error) {
	var findings []finding
	fset := token.NewFileSet()

	walkRoot := filepath.Join(root, "core", "internal")
	err := filepath.WalkDir(walkRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "vendor" || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)

		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			method := sel.Sel.Name
			if _, hit := forbiddenMethods[method]; !hit {
				return true
			}
			pos := fset.Position(call.Pos())
			findings = append(findings, finding{
				File:   rel,
				Line:   pos.Line,
				Method: method,
				Snip:   shortReceiver(sel),
			})
			return true
		})
		return nil
	})
	return findings, err
}

func shortReceiver(sel *ast.SelectorExpr) string {
	switch v := sel.X.(type) {
	case *ast.Ident:
		return v.Name + "." + sel.Sel.Name
	case *ast.SelectorExpr:
		return shortReceiver(v) + "." + sel.Sel.Name
	case *ast.CallExpr:
		return "<call>." + sel.Sel.Name
	}
	return "<expr>." + sel.Sel.Name
}

func isAllowedFile(rel string) bool {
	for _, a := range allowedFiles {
		if rel == a {
			return true
		}
	}
	return false
}

func isAllowedDir(rel string) bool {
	for _, a := range allowedDirs {
		if strings.HasPrefix(rel, a) {
			return true
		}
	}
	return false
}

func writeStub(root string) error {
	dst := filepath.Join(root, "internal", "contract", "route_policies_gen.go")
	body := `// Code generated by cmd/routemanifest. DO NOT EDIT.

package contract

// GeneratedRoutePolicies returns the manifest entries captured at
// init-time by Registrar.Register.
//
// TODO(plan §7.4): the codegen is a stub during the URL-pattern
// migration — it always returns nil. Boot code MUST NOT rely on this
// for invariant checks until cmd/routemanifest is taught to populate
// it from the call sites. Today's invariants run against the in-memory
// process manifest (manifest_collector.go) instead.
func GeneratedRoutePolicies() []RoutePolicy { return nil }
`
	return os.WriteFile(dst, []byte(body), 0o644) //nolint:gosec // G306: generated manifest is a committed, world-readable artifact
}
