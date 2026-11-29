// swaggermerge consolidates per-service swagger.json files into a
// single OpenAPI document that the gateway serves at /swagger and
// /api/swagger. It accepts one --service flag per service (each
// pointing at that service's swagger.json) plus --out for the merged
// output path.
//
// Merge rules:
//   - paths are unioned. A duplicate path (same method) is a fatal
//     conflict — services must own non-overlapping URL surfaces.
//   - components.schemas are unioned by name. A duplicate name with a
//     different shape is a fatal conflict (services must agree on
//     shared models, e.g. Principal lives in contract/).
//   - tags are unioned and de-duped by name.
//   - info / host / basePath / schemes / securityDefinitions come from
//     the --core file (the public-facing entrypoint).
//
// Usage: swaggermerge --core core.json --auth auth.json --ads ads.json --out combined.json
//
// With --check the merged document is compared against the file at --out
// instead of being written; a difference is a non-zero exit. `make lint`
// runs it that way so a committed swagger-combined.json cannot drift behind
// the per-service swagger.json files it is derived from.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"reflect"
	"sort"
)

type document map[string]any

func main() {
	var (
		corePath = flag.String("core", "", "path to core swagger.json (provides info/host/basePath)")
		authPath = flag.String("auth", "", "path to auth swagger.json (optional)")
		adsPath  = flag.String("ads", "", "path to ads swagger.json (optional)")
		outPath  = flag.String("out", "", "path to write the merged swagger.json")
		check    = flag.Bool("check", false, "compare the merged document with --out instead of writing it; exit 1 on drift")
	)
	flag.Parse()

	if *corePath == "" || *outPath == "" {
		fatal("usage: swaggermerge --core core.json --out combined.json [--auth ...] [--ads ...]")
	}

	merged, err := load(*corePath)
	if err != nil {
		fatal("load core: %v", err)
	}

	for _, src := range []struct {
		name string
		path string
	}{
		{"auth", *authPath},
		{"ads", *adsPath},
	} {
		if src.path == "" {
			continue
		}
		// Missing per-service specs are tolerated — a service may not
		// have been swag-generated yet. The intent is that --core is
		// mandatory and additions roll in incrementally.
		if _, statErr := os.Stat(src.path); statErr != nil {
			fmt.Fprintf(os.Stderr, "swaggermerge: skip %s (%s): %v\n", src.name, src.path, statErr)
			continue
		}
		other, err := load(src.path)
		if err != nil {
			fatal("load %s (%s): %v", src.name, src.path, err)
		}
		if err := mergePaths(merged, other, src.name); err != nil {
			fatal("merge paths from %s: %v", src.name, err)
		}
		if err := mergeSchemas(merged, other, src.name); err != nil {
			fatal("merge schemas from %s: %v", src.name, err)
		}
		mergeTags(merged, other)
	}

	if *check {
		existing, err := load(*outPath)
		if err != nil {
			fatal("check %s: %v (run `make swagger-combine`)", *outPath, err)
		}
		if drift := describeDrift(existing, merged); drift != "" {
			fatal("%s is stale: %s (run `make swagger-combine` and commit the result)", *outPath, drift)
		}
		fmt.Printf("swaggermerge: %s is up to date\n", *outPath)
		return
	}

	if err := write(*outPath, merged); err != nil {
		fatal("write %s: %v", *outPath, err)
	}
	fmt.Printf("merged swagger written to %s\n", *outPath)
}

// describeDrift compares two documents structurally (whitespace and key
// order are irrelevant) and names the first path that differs, or the
// top-level section when the difference is elsewhere. Empty means equal.
func describeDrift(committed, fresh document) string {
	if reflect.DeepEqual(committed, fresh) {
		return ""
	}
	committedPaths, _ := committed["paths"].(map[string]any)
	freshPaths, _ := fresh["paths"].(map[string]any)
	for _, p := range sortedKeys(freshPaths) {
		if _, ok := committedPaths[p]; !ok {
			return fmt.Sprintf("path %s is missing from the committed document", p)
		}
	}
	for _, p := range sortedKeys(committedPaths) {
		if _, ok := freshPaths[p]; !ok {
			return fmt.Sprintf("path %s is no longer produced by the merge", p)
		}
	}
	for _, p := range sortedKeys(freshPaths) {
		if !reflect.DeepEqual(committedPaths[p], freshPaths[p]) {
			return fmt.Sprintf("path %s differs", p)
		}
	}
	sections := map[string]any{}
	for k := range committed {
		sections[k] = nil
	}
	for k := range fresh {
		sections[k] = nil
	}
	for _, section := range sortedKeys(sections) {
		if !reflect.DeepEqual(committed[section], fresh[section]) {
			return fmt.Sprintf("section %q differs", section)
		}
	}
	return "documents differ"
}

func load(path string) (document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc document
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	return doc, nil
}

func write(path string, doc document) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// sharedInfraPaths are documented by every service but represent the
// same infrastructure surface (liveness, readiness, openapi, metrics).
// The first service to declare them wins; subsequent declarations are
// dropped silently to avoid a false-positive collision.
var sharedInfraPaths = map[string]bool{
	"/healthz":      true,
	"/readyz":       true,
	"/healthcheck":  true,
	"/openapi.json": true,
	"/swagger.json": true,
}

// mergePaths copies entries from src.paths into dst.paths. A duplicate
// (path, method) pair across services is a fatal conflict because the
// gateway routes each prefix to exactly one upstream — except for
// shared infrastructure paths (see sharedInfraPaths) where the first
// declaration wins.
func mergePaths(dst, src document, srcName string) error {
	srcPaths, _ := src["paths"].(map[string]any)
	dstPaths, _ := dst["paths"].(map[string]any)
	if dstPaths == nil {
		dstPaths = map[string]any{}
		dst["paths"] = dstPaths
	}
	keys := sortedKeys(srcPaths)
	for _, p := range keys {
		srcOps, _ := srcPaths[p].(map[string]any)
		existing, ok := dstPaths[p].(map[string]any)
		if !ok {
			dstPaths[p] = srcOps
			continue
		}
		if sharedInfraPaths[p] {
			// first declaration wins; ignore subsequent dupes
			continue
		}
		methods := sortedKeys(srcOps)
		for _, m := range methods {
			if _, dup := existing[m]; dup {
				return fmt.Errorf("path collision: %s %s already exists, conflicts with %s", m, p, srcName)
			}
			existing[m] = srcOps[m]
		}
	}
	return nil
}

// mergeSchemas merges definitions/components.schemas. Conflicts where
// the same schema name has a structurally different shape are fatal
// (services must agree on shared models via the contract package).
// Identical re-declarations are silently ignored.
func mergeSchemas(dst, src document, srcName string) error {
	// swag emits swagger 2.0 → "definitions"; if we ever upgrade to
	// OpenAPI 3 the equivalent is components.schemas. Handle both.
	if err := mergeSchemaMap(dst, src, "definitions", srcName); err != nil {
		return err
	}
	if comps, ok := src["components"].(map[string]any); ok {
		if dstComps, _ := dst["components"].(map[string]any); dstComps == nil {
			dst["components"] = comps
		} else if srcSchemas, ok := comps["schemas"].(map[string]any); ok {
			dstSchemas, _ := dstComps["schemas"].(map[string]any)
			if dstSchemas == nil {
				dstSchemas = map[string]any{}
				dstComps["schemas"] = dstSchemas
			}
			for _, name := range sortedKeys(srcSchemas) {
				if existing, ok := dstSchemas[name]; ok {
					if !reflect.DeepEqual(existing, srcSchemas[name]) {
						return fmt.Errorf("schema %s in components conflicts with %s", name, srcName)
					}
					continue
				}
				dstSchemas[name] = srcSchemas[name]
			}
		}
	}
	return nil
}

func mergeSchemaMap(dst, src document, key, srcName string) error {
	srcMap, _ := src[key].(map[string]any)
	if srcMap == nil {
		return nil
	}
	dstMap, _ := dst[key].(map[string]any)
	if dstMap == nil {
		dstMap = map[string]any{}
		dst[key] = dstMap
	}
	for _, name := range sortedKeys(srcMap) {
		if existing, ok := dstMap[name]; ok {
			if !reflect.DeepEqual(existing, srcMap[name]) {
				return fmt.Errorf("schema %s in %s conflicts with %s", name, key, srcName)
			}
			continue
		}
		dstMap[name] = srcMap[name]
	}
	return nil
}

// mergeTags unions tag entries by name. Order is stable.
func mergeTags(dst, src document) {
	srcTags, _ := src["tags"].([]any)
	if len(srcTags) == 0 {
		return
	}
	dstTags, _ := dst["tags"].([]any)
	seen := map[string]bool{}
	for _, t := range dstTags {
		if m, ok := t.(map[string]any); ok {
			if name, _ := m["name"].(string); name != "" {
				seen[name] = true
			}
		}
	}
	for _, t := range srcTags {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		dstTags = append(dstTags, m)
	}
	dst["tags"] = dstTags
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "swaggermerge: "+format+"\n", args...)
	os.Exit(1)
}
