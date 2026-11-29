package orgscope

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// orgOwnedRepoFiles are the per-organization resource repositories whose rows
// are isolated by the caller's ACTIVE organization (the orgscope pattern, plus Initiatives). A multi-row read in one of these files that does
// not apply the per-org filter is a cross-org data leak — exactly the bug that
// shipped for Initiatives until the schema added organization_id.
//
// TestOrgOwnedReposScopeEveryListRead turns that class of regression into a CI
// failure: every multi-row read (gorm's .Find) must scope to the caller's org
// via orgscope.* or an explicit organization_id predicate.
//
// When you add a new per-organization resource repository, add its file here.
// A read that is intentionally cross-org (system/background path) or is scoped
// by a parent id (child/junction table whose parent is already org-scoped) must
// carry an `// orgscope:exempt <reason>` comment inside the method body.
var orgOwnedRepoFiles = []string{
	"../repository/modelrepo/provider_repository.go",
	"../repository/modelrepo/provider_model_repository.go",
	"../repository/modelrepo/model_catalog_repository.go",
}

// exemptMarker opts a method out of the check (with a reason) when it reads
// across orgs by design (system/background) or is scoped by an already
// org-scoped parent id.
const exemptMarker = "orgscope:exempt"

func TestOrgOwnedReposScopeEveryListRead(t *testing.T) {
	for _, file := range orgOwnedRepoFiles {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v (is orgOwnedRepoFiles stale?)", file, err)
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil {
				continue
			}
			// gorm's .Find scans every matching row into a slice, so an
			// unfiltered call enumerates across organizations. Detect it
			// structurally (AST) so a chain that puts .Find on its own line
			// is not missed. Single-row by-id reads (.First/.Take) are guarded
			// by handler-level authorization and are intentionally not covered.
			if !callsMethod(fn.Body, "Find") {
				continue
			}
			body := string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
			if strings.Contains(body, exemptMarker) {
				continue // explicitly opted out, with a reason
			}
			if strings.Contains(body, "orgscope") || strings.Contains(body, "organization_id") {
				continue // scoped to the caller's org
			}
			t.Errorf("%s: %s.%s runs a multi-row .Find without an org filter "+
				"(expected orgscope.* or an organization_id predicate). Add the "+
				"active-org filter, or annotate the method with "+
				"`// orgscope:exempt <reason>` if the read is intentionally "+
				"cross-org or scoped by an already-org-scoped parent id.",
				file, receiverName(fn), fn.Name.Name)
		}
	}
}

// callsMethod reports whether n contains a call to a method named method
// (e.g. a `.Find(...)` selector call) anywhere in the subtree.
func callsMethod(n ast.Node, method string) bool {
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found {
			return false
		}
		if call, ok := node.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel != nil && sel.Sel.Name == method {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	switch t := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.Ident:
		return t.Name
	}
	return ""
}
