package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

// TestGenerationReadsAreAuthedOrgScopedAndUnpermissioned pins the C3a parity
// surface's perimeter (plan §4.6).
//
// Three properties, and each is a decision somebody could plausibly "fix" the
// wrong way later:
//
//  1. NOT PUBLIC. These endpoints publish a customer charge. An entry that lost
//     its identity requirement would expose one organization's money to an
//     unauthenticated caller.
//  2. NO PERMISSION, DELIBERATELY. Parity means the credential that MADE a
//     generation can look it up — a client reads `execution_id` off the response
//     it just received — and an inference API key's delegation does not carry
//     `org.billing.view`. Adding it here would make the endpoint unreachable from
//     the only credential with a reason to call it. What keeps that safe is (3)
//     plus core's WHERE clause; the charge itself was already in the `usage.cost`
//     that same credential received (AT-30).
//  3. ORG SCOPE PINNED. The gateway must forward these with the caller's
//     organization resolved, because core's repository filters on it.
//
// The paths are EXACT rather than a prefix on purpose. A `/v1/generation` prefix
// entry would also match a future `/v1/generations/{id}/anything` that nobody
// has reviewed.
func TestGenerationReadsAreAuthedOrgScopedAndUnpermissioned(t *testing.T) {
	for _, path := range []string{"/v1/generation", "/v1/generations"} {
		policy, ok := matchRoutePolicy(http.MethodGet, path)
		if !ok {
			t.Fatalf("GET %s: no gateway policy matched — the route would be forwarded "+
				"with no permission check at all, or refused outright", path)
		}
		if policy.Public {
			t.Errorf("GET %s: marked Public; it publishes a customer charge", path)
		}
		if policy.PurposeBased {
			t.Errorf("GET %s: marked PurposeBased; it is a caller-facing read, not an "+
				"internal delegation surface", path)
		}
		if policy.Permission != "" {
			t.Errorf("GET %s: gated on %q. Parity requires the inference credential to "+
				"reach it, and an API key's delegation carries no billing permission; org "+
				"isolation is core's WHERE clause, not a permission",
				path, policy.Permission)
		}
		if policy.ScopeKind != contract.ScopeOrg {
			t.Errorf("GET %s: scope %q, want %q — core filters generations by the caller's "+
				"organization and needs it resolved", path, policy.ScopeKind, contract.ScopeOrg)
		}
		if policy.Service != contract.ServiceCore {
			t.Errorf("GET %s: routed to %q, want core", path, policy.Service)
		}
	}
}

// TestGenerationEntriesDoNotSwallowNeighbouringPaths guards the exact-vs-prefix
// choice: a prefix entry would quietly cover paths nobody reviewed.
func TestGenerationEntriesDoNotSwallowNeighbouringPaths(t *testing.T) {
	for _, path := range []string{
		"/v1/generation/extra",
		"/v1/generations/123",
		"/v1/generationsomething",
	} {
		if policy, ok := matchRoutePolicy(http.MethodGet, path); ok {
			if policy.ExactPath == "/v1/generation" || policy.ExactPath == "/v1/generations" {
				t.Errorf("GET %s matched the generation entry %q; the entries must be exact",
					path, policy.ExactPath)
			}
		}
	}
}

// TestGenerationWritesAreNotCoveredByTheGenerationEntries — the entries are
// GET-only, so a future POST cannot inherit their unpermissioned policy by
// accident.
func TestGenerationWritesAreNotCoveredByTheGenerationEntries(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if policy, ok := matchRoutePolicy(method, "/v1/generation"); ok {
			if policy.ExactPath == "/v1/generation" {
				t.Errorf("%s /v1/generation matched the read entry; the entry must be GET-only",
					method)
			}
		}
	}
}
