package usagetracking_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// coreInternalRoot is where the discovery walk starts, relative to this package.
const coreInternalRoot = "../../.."

// excusedSite is one allowlist entry.
type excusedSite struct {
	// Count is how many unminted literals that file is allowed to contain.
	//
	// Load-bearing, not decoration. Keyed by path alone, an allowlist entry
	// excuses the WHOLE FILE — so a second, genuinely billable UsageEvent added
	// to an excused file would be waved through by the entry that was only
	// ever meant to cover a prospective estimate. Pinning the count makes any new
	// literal in an excused file fail until someone looks at it.
	Count  int
	Reason string
}

// excusedSites are the UsageEvent literals that legitimately carry no
// ExecutionID.
//
// An allowlist rather than a heuristic, because "which funnels bill" is a
// product decision that has to be stated by a human and reviewed when it
// changes — not inferred from whatever the code happens to look like. Adding an
// entry here is the reviewable act.
var excusedSites = map[string]excusedSite{

	"internal/handlers/usagelimitguard/guard.go": {
		Count: 1,
		Reason: "Not a funnel site: builds a throwaway event to price a PROSPECTIVE " +
			"request via EstimateCost. Nothing is persisted, so there is no row to " +
			"key and minting here would burn an id per pre-flight check.",
	},

	"internal/infra/billing/limit_reserver.go": {
		Count: 1,
		Reason: "Prospective usage-budget estimate for billing-disabled or unpriced admission. " +
			"EstimateCost does not persist an event; the actual execution ID still belongs to admission and settlement.",
	},

	// The settlement builders (C2). A SECOND kind of excuse from the two above:
	// these sites do persist a billable row, and it does carry an execution id —
	// but the id is the ATTEMPT's, stamped by the settler inside the settle
	// transaction (A0 EX-3), not minted here. Minting at these sites would
	// produce an id that is immediately overwritten, and a reader who found it
	// would reasonably conclude it mattered.
	//
	// What keeps this excuse honest is not the sentence: it is that the settle
	// path cannot write a row without one. uq_token_usage_execution_id is NOT
	// NULL-tolerant for inference rows, so a settlement that failed to stamp the
	// id fails its transaction rather than writing an unjoinable row.
}

// usageTrackingImportPath is the package whose UsageEvent the walk looks for.
const usageTrackingImportPath = "tokamak/core/internal/domain/usagetracking"

// literalSite is one usagetracking.UsageEvent composite literal found in the
// tree.
type literalSite struct {
	// Path is slash-separated and rooted at services/core, so it is stable
	// across machines and usable as an allowlist key.
	Path        string
	Line        int
	SetsFieldID bool
}

func (s literalSite) String() string {
	return fmt.Sprintf("%s:%d", s.Path, s.Line)
}

// TestEveryUsageEventSiteSetsAnExecutionID is the funnel half of the C0 route
// conformance gate.
//
// It is DISCOVERY-DRIVEN for the same reason billingroute's check is: a test
// that walks a hand-written list of funnel sites can only verify what someone
// already remembered to list, and the failure this guards against is a SEVENTH
// funnel site added by someone who never read A0. So the test parses the source
// tree, finds every construction of usagetracking.UsageEvent, and demands that
// each one either sets the ExecutionID field or appears in excusedSites with a
// reason.
//
// WHAT IT PROVES IS SYNTACTIC, AND ONLY THAT. It checks that the field is
// ASSIGNED, not that the value is a freshly minted, valid, correctly owned id.
// All of these pass it: `ExecutionID: nil`, a pointer to uuid.Nil, an id derived
// from something the caller sent, and — after C1 admits an attempt — a second
// NewExecutionID() that disagrees with the attempt's. It also cannot see a
// literal written through a type alias, or one inside this package (such a file
// does not import itself), and pinned counts catch an ADDED literal in an excused
// file but not a REPLACED one.
//
// Runtime covers part of the gap: Service.ensureExecutionID mints
// a stable id for any billable event that arrives without one and alerts, and
// executionIDColumn refuses uuid.Nil. So presence and non-zeroness are
// guaranteed at write time. OWNERSHIP is not — a caller-derived value, or a
// second valid mint that disagrees with the attempt's after C1, is indetectable
// both here and there. Only the C1 assertion that
// token_usage.execution_id == billing_attempts.execution_id can close that, and
// it needs attempts to exist first.
//
// This gate exists to make an unclassified new funnel site visible at review
// time. It is not the thing that keeps the data correct.
//
// What breaks without it: a new billable route records usage with no execution
// id. Nothing fails, no test goes red, and the row cannot be joined by the
// reconciliation that matches metering against money (A0 EX-3) — so the request
// is served, the provider is paid, and the charge is unattributable.
func TestEveryUsageEventSiteSetsAnExecutionID(t *testing.T) {
	sites := discoverUsageEventSites(t, coreInternalRoot)

	if len(sites) == 0 {
		t.Fatal("discovery found no usagetracking.UsageEvent literals; the walk is broken, " +
			"not the code — a green result here would be meaningless")
	}

	var missing []string
	excusedSeen := map[string]int{}
	for _, s := range sites {
		if entry, excused := excusedSites[s.Path]; excused {
			if s.SetsFieldID {
				t.Errorf("%s sets ExecutionID but its file is on the excused list (%s). "+
					"Either drop the allowlist entry or drop the field.", s, entry.Reason)
				continue
			}
			excusedSeen[s.Path]++
			continue
		}
		if !s.SetsFieldID {
			missing = append(missing, s.String())
		}
	}

	if len(missing) > 0 {
		t.Errorf("usagetracking.UsageEvent constructed without ExecutionID at:\n  %s\n\n"+
			"Every funnel site that persists a billable row must mint one with "+
			"usagetracking.NewExecutionID() (A0 EX-1/EX-2). If this site genuinely "+
			"records usage for work Tokamak did not perform, add it to excusedSites "+
			"with the reason.", strings.Join(missing, "\n  "))
	}

	// A stale or under-counted allowlist is its own defect: an excuse for a site
	// that no longer exists has stopped being true, and an excuse keyed only by
	// path covers the WHOLE FILE — so the next UsageEvent added to an excused file
	// would be waved through by an entry never written for it.
	for path, entry := range excusedSites {
		got := excusedSeen[path]
		if got == 0 {
			t.Errorf("excusedSites lists %q but discovery found no unminted UsageEvent literal "+
				"there; remove the stale entry", path)
			continue
		}
		if got != entry.Count {
			t.Errorf("excusedSites excuses %d unminted literal(s) in %q but discovery found %d. "+
				"A new UsageEvent appeared in an excused file — check whether it is billable "+
				"before raising the count.", entry.Count, path, got)
		}
	}
}

// TestFunnelConformanceIsRedOnAnUnsetSite proves the check above can fail.
//
// The gate's whole value is its redness, and a discovery walk that silently
// matched nothing would pass for every possible tree. So this rehearses the
// failure on a synthetic package: a UsageEvent literal with no ExecutionID must
// be reported, and the same literal with one must not be.
func TestFunnelConformanceIsRedOnAnUnsetSite(t *testing.T) {
	const unminted = `package fake

import "tokamak/core/internal/domain/usagetracking"

func record() usagetracking.UsageEvent {
	return usagetracking.UsageEvent{UserID: 1, Model: "m", RecordTokenUsage: true}
}
`
	const minted = `package fake

import "tokamak/core/internal/domain/usagetracking"

func record() usagetracking.UsageEvent {
	return usagetracking.UsageEvent{
		UserID:           1,
		ExecutionID:      usagetracking.NewExecutionID(),
		Model:            "m",
		RecordTokenUsage: true,
	}
}
`

	// The alias case is the one a selector-only walk silently misses.
	const aliasedUnminted = `package fake

import ut "tokamak/core/internal/domain/usagetracking"

func record() ut.UsageEvent {
	return ut.UsageEvent{UserID: 1, Model: "m", RecordTokenUsage: true}
}
`

	for _, tc := range []struct {
		name    string
		src     string
		wantSet bool
	}{
		{"an unminted site is discovered and reported as missing", unminted, false},
		{"a minted site is discovered and accepted", minted, true},
		{"an unminted site behind an import alias is still discovered", aliasedUnminted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pkgDir := filepath.Join(dir, "fakeroute")
			if err := os.MkdirAll(pkgDir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(pkgDir, "handler.go"), []byte(tc.src), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}

			sites := discoverUsageEventSites(t, dir)
			if len(sites) != 1 {
				t.Fatalf("expected exactly 1 discovered site, got %d: %v", len(sites), sites)
			}
			if sites[0].SetsFieldID != tc.wantSet {
				t.Fatalf("expected SetsFieldID=%v, got %v for site %s", tc.wantSet, sites[0].SetsFieldID, sites[0])
			}
		})
	}
}

// usageTrackingLocalName reports the identifier this file binds the
// usagetracking package to, honouring an alias, and whether it imports it at all.
//
// A dot-import binds the package's names straight into file scope, so UsageEvent
// would appear with no selector and silently escape a selector-based walk. That
// is reported as an outright failure rather than tolerated: the repo uses no
// dot-imports, and a gate should say so out loud instead of going quiet.
func usageTrackingLocalName(file *ast.File) (string, bool) {
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != usageTrackingImportPath {
			continue
		}
		if imp.Name == nil {
			return "usagetracking", true
		}
		switch imp.Name.Name {
		case ".":
			panic("funnel conformance: " + usageTrackingImportPath +
				" is dot-imported, which makes UsageEvent literals unfindable by selector; " +
				"the walk would silently stop covering that file")
		case "_":
			// Imported for side effects only; the type is not nameable here.
			return "", false
		default:
			return imp.Name.Name, true
		}
	}
	return "", false
}

// discoverUsageEventSites parses every non-test .go file under root and returns
// one entry per usagetracking.UsageEvent composite literal.
//
// It matches on the SELECTOR rather than on a type resolved by go/types, so it
// needs no build step and cannot be defeated by a package that fails to compile
// — which is the state a tree is in while someone is adding a funnel site.
//
// The naive form of that ("does the selector read usagetracking.UsageEvent") is
// fail-open: a file importing the package under an alias writes `ut.UsageEvent`,
// matches nothing, and gets no gate at all. So the local name is resolved PER
// FILE from the import declaration, which closes the alias hole without a type
// checker. A file that does not import the package cannot construct the type and
// is skipped outright.
func discoverUsageEventSites(t *testing.T, root string) []literalSite {
	t.Helper()

	absRoot, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("abs %s: %v", root, err)
	}

	var out []literalSite
	err = filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		// Test files are excluded: a fixture event in a test is not a funnel.
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}

		rel, relErr := filepath.Rel(absRoot, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)

		local, imports := usageTrackingLocalName(file)
		if !imports {
			// A file that does not import the package cannot name the type.
			return nil
		}

		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != local || sel.Sel.Name != "UsageEvent" {
				return true
			}

			site := literalSite{Path: rel, Line: fset.Position(lit.Pos()).Line}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ExecutionID" {
					site.SetsFieldID = true
				}
			}
			out = append(out, site)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", absRoot, err)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Line < out[j].Line
	})
	return out
}
