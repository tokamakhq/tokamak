package server

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestStripCallerScopeHeaders pins that caller-supplied scope attributions do
// not survive into a request forwarded under a delegation token.
//
// The gateway already dropped X-API-Key and Cookie so core never sees a raw
// credential beside the delegation JWT, but it forwarded X-Tokamak-Team-ID and
// X-Tokamak-Organization-ID untouched. Nothing upstream authenticates those —
// the gateway never sets them — and core used to read both
// (handlers/usage/limits.go), so a caller could nominate another tenant's usage
// subject and budget simply by setting a header. Core reads neither any more;
// the strip stays as defence in depth, because a direct cluster-internal caller
// bypasses the gateway and a future reader would be forgeable again the day it
// landed (the guard below is what catches that day).
func TestStripCallerScopeHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("X-Tokamak-Team-ID", "9999")
	h.Set("X-Tokamak-Organization-ID", "4242")
	h.Set("Authorization", "Bearer delegation-token")
	h.Set("Content-Type", "application/json")

	stripCallerScopeHeaders(h)

	for _, name := range []string{"X-Tokamak-Team-ID", "X-Tokamak-Organization-ID"} {
		if got := h.Get(name); got != "" {
			t.Errorf("%s survived the strip = %q, want empty", name, got)
		}
	}

	// The strip must be surgical: the delegation token and ordinary request
	// headers are not scope attributions and must pass through.
	if got := h.Get("Authorization"); got != "Bearer delegation-token" {
		t.Errorf("Authorization = %q, want the delegation token intact", got)
	}
	if got := h.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want it preserved", got)
	}
}

// TestCallerScopeHeadersCoverCoreReaders reads CORE'S SOURCE and fails when it
// names an X-Tokamak-*-ID header the gateway does not strip.
//
// The first version of this test compared callerScopeHeaders against a map
// hand-copied into this same file. That is a self-consistency check wearing a
// drift guard's name: when core grows a new scope-header reader, both sides
// stay blind and CI stays green — the one situation the guard exists for.
//
// So it walks core's tree instead. Gateway and core are separate Go modules,
// so this is a filesystem walk rather than an import, which means a wrong path
// would silently pass. It therefore FAILS LOUDLY when the tree is missing.
//
// ZERO READERS IS THE EXPECTED RESULT NOW. Core's last two X-Tokamak-*-ID reads
// (handlers/usage/limits.go) were deleted along with this change, so "found
// nothing" is the healthy state rather than the rotted one — and that is exactly
// the state in which a guard keyed on "found at least one" would have to be
// weakened into silence. Instead the pattern proves ITSELF on the way in: a
// fixture containing each read shape this codebase has used must match, so a
// pattern that has stopped recognising a read fails here rather than reporting
// an empty, green scan.
func TestCallerScopeHeadersCoverCoreReaders(t *testing.T) {
	coreDir := filepath.Join("..", "..", "..", "core")
	if _, err := os.Stat(coreDir); err != nil {
		t.Fatalf("cannot reach core's source at %s: %v — this guard is inert without it, "+
			"so fix the path rather than skipping", coreDir, err)
	}

	// Matches a READ of the header, not a write.
	//
	// The distinction matters: core's auth middleware SETS
	// X-Tokamak-Authz-Organization-ID on the request from the authenticated
	// principal. That is an output, not an input, and stripping every header
	// core merely names would strip it too. A read is what makes a header
	// caller-forgeable, so the guard looks for GetHeader(...) and
	// Header.Get(...) — and for the helper wrapper this codebase used to read
	// scope headers through (parseUintHeaderOrQuery), kept in the pattern so a
	// revived helper is still seen.
	pattern := regexp.MustCompile(
		`(?:GetHeader|Header\.Get|parseUintHeaderOrQuery)\(\s*(?:[A-Za-z0-9_.]+\s*,\s*)?"(X-Tokamak-[A-Za-z0-9-]*-ID)"`)

	// THE PATTERN'S OWN HEALTH CHECK. With no readers left in core, a pattern that
	// silently stopped matching would be indistinguishable from a clean tree. So
	// every read shape the guard claims to recognise is asserted against a fixture
	// first; the walk below is only trusted once this passes.
	for _, fixture := range []struct{ src, want string }{
		{`raw := c.GetHeader("X-Tokamak-Organization-ID")`, "X-Tokamak-Organization-ID"},
		{`v := r.Header.Get("X-Tokamak-Team-ID")`, "X-Tokamak-Team-ID"},
		{`id := parseUintHeaderOrQuery(c, "X-Tokamak-Organization-ID", "organization_id")`,
			"X-Tokamak-Organization-ID"},
	} {
		m := pattern.FindStringSubmatch(fixture.src)
		if m == nil || m[1] != fixture.want {
			t.Fatalf("the guard's pattern no longer recognises a scope-header read of the "+
				"shape %q; an empty scan of core would then be the pattern rotting, not core "+
				"being clean", fixture.src)
		}
	}
	// And it must not mistake a WRITE for a read, or it would demand the gateway
	// strip an output header core sets from the authenticated principal.
	if pattern.MatchString(`c.Header("X-Tokamak-Authz-Organization-ID", id)`) {
		t.Fatal("the guard's pattern matches a header WRITE; it would then insist on stripping " +
			"core's own authenticated output")
	}

	found := map[string][]string{}
	err := filepath.WalkDir(coreDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range pattern.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = append(found[m[1]], path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk core source: %v", err)
	}
	// ZERO IS THE ANSWER THIS CHANGE EXPECTS, and it is a real zero rather than a
	// rotted pattern because the fixtures above matched. Core no longer reads a
	// scope header anywhere; a read that appears is either a regression or a new
	// nomination channel, and either way the strip list below has to name it.
	t.Logf("guard scanned core and found %d scope-header read(s): %v", len(found), keysOf(found))

	stripped := map[string]bool{}
	for _, name := range callerScopeHeaders {
		stripped[name] = true
	}
	for name, files := range found {
		if !stripped[name] {
			t.Errorf("core reads %q (%s) but callerScopeHeaders does not strip it — "+
				"it is forgeable by any caller", name, strings.Join(files, ", "))
		}
	}
}

func keysOf(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
