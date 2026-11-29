// Command forbiddenheaderlint enforces plan §5.4 / §5.6: no handler
// inside what will become internal/core/... may read raw auth-bearing
// headers (Authorization, X-API-Key, X-Auth-Method, X-Principal-*,
// X-User-*, X-Scopes). Those reads belong on the gateway side, where
// the Composite Validator and minted delegated tokens live.
//
// Today the boundary is "everything under
// internal/interfaces/httpserver/handlers and routes that is NOT the
// gateway-owned subtree per plan §4.1". Once the Phase 2 directory
// move (internal/core/) lands, the scanner switches to that path.
//
// Usage:
//
//	go run ./cmd/forbiddenheaderlint [-root <dir>] [-check]
//
//	-root  path to services/ (default: ".")
//	-check exit non-zero on findings (Phase 1 graduation gate)
//
// Findings tolerated by services/forbidden_header_reads_grandfather.txt
// (one path per line, relative to services/) do not fail -check. The
// list is monotone-shrinking; adding requires reviewer approval.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// forbiddenHeaderNames lists the auth-bearing header names that core
// handlers must not read. Plan §5.4 / §5.6.
var forbiddenHeaderNames = []string{
	"Authorization",
	"X-API-Key",
	"X-Auth-Method",
	"X-Principal-Id",
	"X-Principal-ID",
	"X-User-Id",
	"X-User-ID",
	"X-User-Email",
	"X-User-Subject",
	"X-User-Username",
	"X-User-Name",
	"X-Scopes",
}

// gatewayOwnedPrefixes lists path prefixes that today serve the
// gateway side per plan §4.1. Files under these are exempt — the
// gateway legitimately reads Authorization and similar headers.
var gatewayOwnedPrefixes = []string{
	"core/internal/gateway/",
	"core/internal/infra/auth/",
	"core/internal/infra/router/",
	"core/internal/domain/apikey/",
	// AcceptGatewayJWT middleware reads the gateway-minted delegation
	// JWT off the Authorization header. Plan §4.6 — this is the one
	// place inside core handlers that legitimately reads it.
	"core/internal/handlers/middleware/accept_gateway_jwt",
}

// scanRoots restricts the walker to the trees that hold core-side
// handlers + routes. Restricting the walker keeps run time low.
var scanRoots = []string{
	"core/internal/handlers",
	"core/internal/bootstrap/httpserver",
	"core/internal/domain",
	"core/internal/application",
}

type finding struct {
	File   string
	Line   int
	Method string
	Header string
}

func main() {
	var (
		root  = flag.String("root", ".", "services/ root")
		check = flag.Bool("check", false, "exit non-zero on un-grandfathered findings")
	)
	flag.Parse()

	grandfather, err := readGrandfather(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	all, err := scan(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].File != all[j].File {
			return all[i].File < all[j].File
		}
		return all[i].Line < all[j].Line
	})

	gateway := 0
	grandfathered := 0
	violations := []finding{}
	for _, f := range all {
		if isGatewayOwned(f.File) {
			gateway++
			continue
		}
		if grandfather[f.File] {
			grandfathered++
			continue
		}
		violations = append(violations, f)
	}

	fmt.Printf("forbiddenheaderlint: scanned trees: %v\n", scanRoots)
	fmt.Printf("  - %d total reads of forbidden headers\n", len(all))
	fmt.Printf("  - %d in gateway-owned prefixes (allowed)\n", gateway)
	fmt.Printf("  - %d in files on the grandfather list (tolerated)\n", grandfathered)
	fmt.Printf("  - %d violations (must be zero before Phase 1 graduation)\n", len(violations))

	if len(violations) > 0 {
		fmt.Println("\nForbidden header reads in core-bound files:")
		for _, f := range violations {
			fmt.Printf("  %s:%d  %s(%q)\n", f.File, f.Line, f.Method, f.Header)
		}
	}

	if *check && len(violations) > 0 {
		os.Exit(1)
	}
}

func readGrandfather(root string) (map[string]bool, error) {
	path := filepath.Join(root, "core", "grandfather", "forbidden_header_reads.txt")
	f, err := os.Open(path) //nolint:gosec // G304: path comes from walking the repository tree being linted
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, nil
		}
		return nil, err
	}
	defer f.Close()

	out := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Accept "<path>" or "<path>  # comment".
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line != "" {
			out[filepath.ToSlash(line)] = true
		}
	}
	return out, sc.Err()
}

func scan(root string) ([]finding, error) {
	forbiddenSet := make(map[string]bool, len(forbiddenHeaderNames))
	for _, h := range forbiddenHeaderNames {
		forbiddenSet[h] = true
		// Also tolerate canonical / lowercase variants.
		forbiddenSet[strings.ToLower(h)] = true
	}

	var findings []finding
	fset := token.NewFileSet()

	for _, sub := range scanRoots {
		walk := filepath.Join(root, sub)
		err := filepath.WalkDir(walk, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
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

			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				method := selectorName(call.Fun)
				if method != "GetHeader" && method != "Get" {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				// `Get` is too generic — only flag when the receiver
				// chain includes ".Header" so we hit
				// c.Request.Header.Get("...") but not e.g. map.Get.
				if method == "Get" && !receiverHasHeader(call.Fun) {
					return true
				}
				if forbiddenSet[val] {
					pos := fset.Position(call.Pos())
					findings = append(findings, finding{
						File:   rel,
						Line:   pos.Line,
						Method: method,
						Header: val,
					})
				}
				return true
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return findings, nil
}

func selectorName(expr ast.Expr) string {
	if sel, ok := expr.(*ast.SelectorExpr); ok {
		return sel.Sel.Name
	}
	return ""
}

// receiverHasHeader walks a selector chain and reports whether any
// segment is named "Header". Catches c.Request.Header.Get(...) without
// false-positiving plain map .Get reads.
func receiverHasHeader(expr ast.Expr) bool {
	for {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if sel.X != nil {
			if x, ok := sel.X.(*ast.SelectorExpr); ok && x.Sel.Name == "Header" {
				return true
			}
		}
		expr = sel.X
	}
}

func isGatewayOwned(rel string) bool {
	for _, p := range gatewayOwnedPrefixes {
		if strings.HasPrefix(rel, p) {
			return true
		}
	}
	return false
}
