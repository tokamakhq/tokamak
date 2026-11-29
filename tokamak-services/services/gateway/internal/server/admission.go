package server

import (
	"net/http"
	"strings"
)

// Infrastructure paths the gateway answers itself, from memory, without
// touching an upstream.
const (
	pathHealthz     = "/healthz"
	pathReadyz      = "/readyz"
	pathHealthcheck = "/healthcheck"
	pathJWKS        = "/.well-known/tokamak-authz-jwks.json"
)

// isHealthProbe reports whether a request is an orchestrator health probe.
//
// Health probes must bypass admission control entirely, and the reason is a
// feedback loop rather than a nicety: the concurrency ceiling and the rate
// limiter are mounted globally, so at saturation they answer 503 BEFORE the
// health handler runs. The container healthcheck then fails, the orchestrator
// kills the pod, and its share of the load moves to the remaining replicas —
// which saturate sooner. Load shedding is supposed to protect the process;
// routed through the healthcheck it destroys it instead.
//
// This is a path check rather than a reordering of router.Use, deliberately.
// Mounting the health routes before the middleware would work today and break
// silently the first time someone adds a route above the Use block — and
// implicit registration-order coupling is what produced the defect in the
// first place.
func isHealthProbe(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	switch strings.TrimSuffix(path, "/") {
	case pathHealthz, pathReadyz, pathHealthcheck:
		return true
	default:
		return false
	}
}

// isSelfServedInfra reports whether a request targets an endpoint the gateway
// answers from its own memory for the PLATFORM rather than for a customer:
// the orchestrator's health probes, and the delegation JWKS every other
// service fetches to verify gateway-minted tokens.
//
// Both are infrastructure traffic that arrives from infrastructure addresses
// and must not be governed by controls written for customer traffic. What
// they are exempt from is stated at each use site — this predicate only says
// which endpoints they are.
func isSelfServedInfra(method, path string) bool {
	if isHealthProbe(method, path) {
		return true
	}
	return (method == http.MethodGet || method == http.MethodHead) &&
		strings.TrimSuffix(path, "/") == pathJWKS
}

// isConcurrencyExempt reports whether a request must not be shed by the
// in-flight ceiling.
//
// Health probes, for the loop above. JWKS as well, for a similar one a level
// up: every other service verifies gateway-minted tokens by fetching that
// document, so shedding it under load does not degrade the gateway, it stops
// core and billing from accepting ANY request. It is a small, cacheable,
// in-memory response that costs nothing to serve, and it stays subject to the
// rate limiter — exempting it from shedding is not exempting it from abuse
// control.
func isConcurrencyExempt(method, path string) bool {
	return isSelfServedInfra(method, path)
}

// normalizeMethod bounds the `method` metric label.
//
// gin routes an unregistered method to the NoRoute handler, so any valid HTTP
// token reaches the metrics middleware. Passing it straight into a persistent
// CounterVec lets a caller mint a new child series per distinct method and
// grow gateway memory without limit — the same cardinality discipline the
// `route` label already follows by carrying the matched policy pattern rather
// than the request path.
func normalizeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
		http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "other"
	}
}
