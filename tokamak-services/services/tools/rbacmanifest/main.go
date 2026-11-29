package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type callSite struct {
	Permission string
	File       string
	Line       int
}

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}

	constants, err := organizationPermissionConstants(root)
	must(err)
	rbacConstants, err := rbacPermissionConstants(root)
	must(err)
	for k, v := range rbacConstants {
		constants[k] = v
	}

	sites, err := scanCallSites(root, constants)
	must(err)

	sort.Slice(sites, func(i, j int) bool {
		if sites[i].Permission != sites[j].Permission {
			return sites[i].Permission < sites[j].Permission
		}
		if sites[i].File != sites[j].File {
			return sites[i].File < sites[j].File
		}
		return sites[i].Line < sites[j].Line
	})

	out, err := renderManifest(sites)
	must(err)

	target := filepath.Join(root, "core", "internal", "domain", "rbac", "manifest.go")
	must(os.WriteFile(target, out, 0o644)) //nolint:gosec // G306: generated manifest is a committed, world-readable artifact
	fmt.Printf("wrote %s with %d call sites\n", target, len(sites))
}

func rbacPermissionConstants(root string) (map[string]string, error) {
	return parsePermissionConstants(
		filepath.Join(root, "core", "internal", "domain", "rbac", "permissions.go"),
		"rbac.")
}

func organizationPermissionConstants(root string) (map[string]string, error) {
	return parsePermissionConstants(
		filepath.Join(root, "core", "internal", "domain", "organization", "permissions.go"),
		"organization.")
}

func parsePermissionConstants(path, prefix string) (map[string]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || len(valueSpec.Values) == 0 {
				continue
			}
			lit, ok := valueSpec.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				return nil, err
			}
			for _, name := range valueSpec.Names {
				out[prefix+name.Name] = value
			}
		}
	}
	return out, nil
}

func scanCallSites(root string, constants map[string]string) ([]callSite, error) {
	var sites []callSite
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "core", "internal"), func(path string, d os.DirEntry, err error) error { //nolint:gosec // G703: root is the generator CLI argument, not request input
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel := filepath.ToSlash(mustRel(root, path))
		if rel == "core/internal/domain/rbac/manifest.go" {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			for _, argIndex := range permissionArgIndexes(call) {
				if argIndex >= len(call.Args) {
					continue
				}
				permission, ok := permissionValue(call.Args[argIndex], constants)
				if !ok {
					continue
				}
				pos := fset.Position(call.Args[argIndex].Pos())
				sites = append(sites, callSite{
					Permission: permission,
					File:       rel,
					Line:       pos.Line,
				})
			}
			return true
		})
		return nil
	})
	return sites, err
}

func permissionArgIndexes(call *ast.CallExpr) []int {
	name := callName(call.Fun)
	switch name {
	case "RequirePermission", "RequireOrgPermission", "RequireTeamPermission", "chainTeamHandler", "rbacTeamChain", "requirePlatformPermission", "teamMW":
		return []int{0}
	case "RequireScopePermission", "SnapshotCanTeamPermission", "SnapshotCanTeamPermissionOrOrgAdmin":
		return []int{2}
	case "SnapshotCanAnyOrgPermission", "Can":
		return []int{1}
	case "CanAny":
		if len(call.Args) <= 1 {
			return nil
		}
		out := make([]int, 0, len(call.Args)-1)
		for i := 1; i < len(call.Args); i++ {
			out = append(out, i)
		}
		return out
	default:
		return nil
	}
}

func callName(expr ast.Expr) string {
	switch v := expr.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return v.Sel.Name
	default:
		return ""
	}
}

func permissionValue(expr ast.Expr, constants map[string]string) (string, bool) {
	switch v := expr.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(v.Value)
		return value, err == nil && strings.Contains(value, ".")
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok {
			value, found := constants[pkg.Name+"."+v.Sel.Name]
			return value, found
		}
	}
	return "", false
}

func renderManifest(sites []callSite) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("// Code generated by `make rbac-manifest`; DO NOT EDIT.\n\n")
	buf.WriteString("package rbac\n\n")
	buf.WriteString("type PermissionCallSite struct {\n")
	buf.WriteString("\tPermission string\n")
	buf.WriteString("\tFile       string\n")
	buf.WriteString("\tLine       int\n")
	buf.WriteString("}\n\n")
	buf.WriteString("var permissionCallSiteManifest = []PermissionCallSite{\n")
	for _, site := range sites {
		fmt.Fprintf(
			&buf,
			"\t{Permission: %q, File: %q, Line: %d},\n",
			site.Permission,
			site.File,
			site.Line,
		)
	}
	buf.WriteString("}\n\n")
	buf.WriteString("func PermissionCallSites() []PermissionCallSite {\n")
	buf.WriteString("\tout := make([]PermissionCallSite, len(permissionCallSiteManifest))\n")
	buf.WriteString("\tcopy(out, permissionCallSiteManifest)\n")
	buf.WriteString("\treturn out\n")
	buf.WriteString("}\n\n")
	buf.WriteString("func PermissionCallSiteCount(permission string) int {\n")
	buf.WriteString("\tcount := 0\n")
	buf.WriteString("\tfor _, site := range permissionCallSiteManifest {\n")
	buf.WriteString("\t\tif site.Permission == permission {\n")
	buf.WriteString("\t\t\tcount++\n")
	buf.WriteString("\t\t}\n")
	buf.WriteString("\t}\n")
	buf.WriteString("\treturn count\n")
	buf.WriteString("}\n\n")
	buf.WriteString("func WithPermissionCallSiteCounts(perms []Permission) []Permission {\n")
	buf.WriteString("\tout := append([]Permission(nil), perms...)\n")
	buf.WriteString("\tcounts := map[string]int{}\n")
	buf.WriteString("\tfor _, site := range permissionCallSiteManifest {\n")
	buf.WriteString("\t\tcounts[site.Permission]++\n")
	buf.WriteString("\t}\n")
	buf.WriteString("\tfor i := range out {\n")
	buf.WriteString("\t\tout[i].CallSiteCount = counts[out[i].Name]\n")
	buf.WriteString("\t}\n")
	buf.WriteString("\treturn out\n")
	buf.WriteString("}\n")
	return format.Source(buf.Bytes())
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func mustRel(root, path string) string {
	rel, err := filepath.Rel(root, path)
	must(err)
	return rel
}
