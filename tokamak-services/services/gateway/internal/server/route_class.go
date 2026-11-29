package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// routeClass is the traffic-shaping dimension of a route: the property
// that decides its body cap, its upstream timeout, its concurrency pool
// and which rate-limit rule applies.
//
// It is deliberately SEPARATE from the three authorization dimensions the
// policy table already carries. Permission answers "may this principal do
// this?", KeyClass answers "may this kind of credential reach this surface
// at all?", ScopeKind answers "which tenant is this about?" — and none of
// them answers "how much of this traffic will we carry, and for how long".
// A billing read and an inference call can share a permission model and
// still need a 30-second and a 5-minute timeout respectively.
type routeClass string

const (
	classControl   routeClass = "control"
	classInference routeClass = "inference"
	classBilling   routeClass = "billing"
	classPublic    routeClass = "public"
	classIngest    routeClass = "ingest"
	classUpload    routeClass = "upload"
	// classRealtime is the OpenAI Realtime surface: a WebSocket session that
	// holds its connection for up to the session limit. It shares only the
	// global concurrency pool, never the inference one, so open voice
	// sessions cannot starve text generations; core caps each
	// organization's sessions.
	classRealtime routeClass = "realtime"
)

// routeClassKey / routeLabelKey memoize the policy-table lookup on the gin
// context.
//
// Resolving the class means scanning the 57-entry policy table, and five
// separate stages want the answer on every request — metrics, concurrency,
// the edge limiter, the body cap and the proxy handler. Five linear scans
// per request is real work on the hottest path in the service for a value
// that cannot change mid-request.
const (
	routeClassKey = "tokamak.route_class"
	routeLabelKey = "tokamak.route_label"
)

// classForContext returns the request's class, resolving it once.
func classForContext(c *gin.Context) routeClass {
	if v, ok := c.Get(routeClassKey); ok {
		if class, ok := v.(routeClass); ok {
			return class
		}
	}
	class := classForRequest(c.Request.Method, c.Request.URL.Path)
	c.Set(routeClassKey, class)
	return class
}

// classForRequest resolves the class for a request.
//
// Order is load-bearing: the OTLP ingest bypass is checked FIRST because
// those paths never reach the policy table (handler() short-circuits them
// before identity resolution), so a table lookup would classify them by
// whatever prefix happens to match and give them a control-plane body cap.
func classForRequest(method, path string) routeClass {
	if isOTLPIngestPath(method, path) {
		return classIngest
	}
	policy, matched := matchRoutePolicy(method, coreAuthorizationPathFor(path))
	if !matched {
		return classControl
	}
	return policy.class()
}

// class returns the policy's declared class, falling back to a value
// derived from what the policy already says. The fallback keeps every
// existing table entry meaningful without a Class on every row: a Public
// entry is public traffic, a billing-service entry is billing traffic, and
// everything else is control plane.
func (p gatewayRoutePolicy) class() routeClass {
	if p.Class != "" {
		return p.Class
	}
	switch {
	case p.Public:
		return classPublic
	case p.Service == contract.ServiceBilling:
		return classBilling
	default:
		return classControl
	}
}

// maxBodyBytes returns the request body ceiling for a class.
func (c Config) maxBodyBytes(class routeClass) int64 {
	switch class {
	case classInference:
		return c.MaxBodyInference
	case classUpload:
		return c.MaxBodyUpload
	case classIngest:
		return c.MaxBodyIngest
	default:
		return c.MaxBodyDefault
	}
}

// upstreamTimeout returns the first-byte ceiling for a class.
//
// The single global 5-minute header timeout was sized for the worst case —
// a large non-streaming generation — and applying it to a control-plane
// read means a hung core holds that connection for five minutes before the
// caller learns anything.
func (c Config) upstreamTimeout(class routeClass) time.Duration {
	switch class {
	case classInference, classRealtime:
		return c.TimeoutInference
	case classBilling:
		return c.TimeoutBilling
	case classIngest:
		return c.TimeoutInference
	default:
		return c.TimeoutControl
	}
}

// bodyReadDeadline returns how long a caller may take to send its request
// body. It is generous for uploads and tight for the control plane, and it
// bounds only the request — never the response, so streaming is unaffected.
func (c Config) bodyReadDeadline(class routeClass) time.Duration {
	switch class {
	case classUpload:
		return c.TimeoutInference * 2
	case classInference, classIngest:
		return c.TimeoutInference
	default:
		return c.TimeoutControl
	}
}

// unmatchedMode decides what happens to a path no policy row matches.
type unmatchedMode string

const (
	// unmatchedAuthenticated is the historical behaviour: emit an
	// authenticated-only authorization request and let the upstream
	// service apply its own checks. Fail-open on policy.
	unmatchedAuthenticated unmatchedMode = "authenticated"
	// unmatchedWarn behaves identically but logs and counts, so an
	// operator can measure the gap before closing it.
	unmatchedWarn unmatchedMode = "warn"
	// unmatchedDeny refuses with 404. Safe only once CI proves core's
	// route manifest is a subset of the gateway table.
	unmatchedDeny unmatchedMode = "deny"
)

func parseUnmatchedMode(raw string) unmatchedMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "deny":
		return unmatchedDeny
	case "warn":
		return unmatchedWarn
	default:
		return unmatchedAuthenticated
	}
}

// coreAuthorizationPathFor is the path-only half of coreAuthorizationPath,
// usable where no *http.Request is in hand.
func coreAuthorizationPathFor(path string) string {
	if strings.HasPrefix(path, "/api/core") {
		path = "/v1" + strings.TrimPrefix(path, "/api/core")
		if path == "/v1" {
			return "/v1/"
		}
	}
	return path
}

// isReadRequest reports whether a method is safe to retry.
func isRetryableMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}
