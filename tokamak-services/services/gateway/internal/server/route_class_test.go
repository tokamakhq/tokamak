package server

import (
	"net/http"
	"testing"
	"time"

	"tokamak/contract"
)

func TestClassForRequest(t *testing.T) {
	cases := []struct {
		method, path string
		want         routeClass
	}{
		{http.MethodPost, "/v1/chat/completions", classInference},
		{http.MethodPost, "/v1/messages", classInference},
		{http.MethodPost, "/v1/responses", classInference},
		{http.MethodPost, "/v1/images/generations", classInference},
		{http.MethodPost, "/v1/systemone", classInference},
		{http.MethodGet, "/v1/billing/credits", classBilling},
		{http.MethodPost, "/v1/billing/deposits", classBilling},
		{http.MethodGet, "/swagger/index.html", classPublic},
		{http.MethodGet, "/v1/version", classPublic},
		{http.MethodGet, "/v1/admin/rbac/roles", classControl},
		{http.MethodGet, "/v1/models", classControl},
		{http.MethodPost, "/v1/metrics/task-7/v1/logs", classIngest},
		{http.MethodPost, "/v1/telemetry/users/9/v1/metrics", classIngest},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			if got := classForRequest(c.method, c.path); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

// The ingest check must precede the table lookup: those paths never reach
// the policy table, so a lookup would classify them by whatever prefix
// happened to match and hand them a control-plane body cap.
func TestClassForRequest_IngestWinsOverTableMatch(t *testing.T) {
	if got := classForRequest(http.MethodPost, "/v1/metrics/abc/v1/logs"); got != classIngest {
		t.Fatalf("got %q want ingest", got)
	}
}

func TestClassForRequest_AliasedCorePathResolves(t *testing.T) {
	if got := classForRequest(http.MethodPost, "/api/core/chat/completions"); got != classInference {
		t.Fatalf("/api/core alias must resolve to the same class, got %q", got)
	}
}

func TestPolicyClass_DerivedFallbacks(t *testing.T) {
	if got := (gatewayRoutePolicy{Public: true}).class(); got != classPublic {
		t.Fatalf("public policy: got %q", got)
	}
	if got := (gatewayRoutePolicy{Service: contract.ServiceBilling}).class(); got != classBilling {
		t.Fatalf("billing policy: got %q", got)
	}
	if got := (gatewayRoutePolicy{Service: contract.ServiceCore}).class(); got != classControl {
		t.Fatalf("core policy: got %q", got)
	}
	if got := (gatewayRoutePolicy{Class: classInference, Public: true}).class(); got != classInference {
		t.Fatal("an explicit Class must win over the derived fallback")
	}
}

func TestMaxBodyBytes_PerClass(t *testing.T) {
	cfg := Config{
		MaxBodyDefault:   10,
		MaxBodyInference: 20,
		MaxBodyUpload:    30,
		MaxBodyIngest:    40,
	}
	cases := map[routeClass]int64{
		classControl:   10,
		classPublic:    10,
		classBilling:   10,
		classInference: 20,
		classUpload:    30,
		classIngest:    40,
	}
	for class, want := range cases {
		if got := cfg.maxBodyBytes(class); got != want {
			t.Fatalf("%s: got %d want %d", class, got, want)
		}
	}
}

// The generous first-byte ceiling exists for generations; every other class
// must get a timeout proportional to its work.
func TestUpstreamTimeout_PerClass(t *testing.T) {
	cfg := Config{
		TimeoutInference: 5 * time.Minute,
		TimeoutControl:   30 * time.Second,
		TimeoutBilling:   20 * time.Second,
	}
	if got := cfg.upstreamTimeout(classInference); got != 5*time.Minute {
		t.Fatalf("inference: got %v", got)
	}
	if got := cfg.upstreamTimeout(classControl); got != 30*time.Second {
		t.Fatalf("control: got %v", got)
	}
	if got := cfg.upstreamTimeout(classBilling); got != 20*time.Second {
		t.Fatalf("billing: got %v", got)
	}
}

func TestIsRetryableMethod(t *testing.T) {
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		if !isRetryableMethod(m) {
			t.Fatalf("%s should be retryable", m)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if isRetryableMethod(m) {
			t.Fatalf("%s must never be retried", m)
		}
	}
}

func TestParseUnmatchedMode(t *testing.T) {
	cases := map[string]unmatchedMode{
		"":              unmatchedAuthenticated,
		"authenticated": unmatchedAuthenticated,
		"warn":          unmatchedWarn,
		"deny":          unmatchedDeny,
		"DENY":          unmatchedDeny,
		"nonsense":      unmatchedAuthenticated,
	}
	for in, want := range cases {
		if got := parseUnmatchedMode(in); got != want {
			t.Fatalf("parseUnmatchedMode(%q) = %q want %q", in, got, want)
		}
	}
}

// Adding Class must not perturb the matcher: the /v1/billing rows tie on
// prefix length and are resolved by source order, so a comparator change
// would silently make every billing GET require org.billing.manage.
func TestRoutePolicyOrdering_BillingRowsUnchanged(t *testing.T) {
	get, ok := matchRoutePolicy(http.MethodGet, "/v1/billing/credits")
	if !ok || get.Permission != "org.billing.view" {
		t.Fatalf("GET /v1/billing/credits resolved to %+v", get)
	}
	post, ok := matchRoutePolicy(http.MethodPost, "/v1/billing/deposits")
	if !ok || post.Permission != "org.billing.manage" {
		t.Fatalf("POST /v1/billing/deposits resolved to %+v", post)
	}
	if post.KeyClass != contract.KeyClassManagement {
		t.Fatalf("billing mutations must still demand a management key, got %q", post.KeyClass)
	}
}

func TestRoutePolicyClass_InferenceRowsTagged(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/systemone"} {
		p, ok := matchRoutePolicy(http.MethodPost, path)
		if !ok {
			t.Fatalf("%s matched nothing", path)
		}
		if p.Class != classInference {
			t.Fatalf("%s: class %q want inference", path, p.Class)
		}
		if p.KeyClass != contract.KeyClassInference {
			t.Fatalf("%s: the key-class gate must be untouched, got %q", path, p.KeyClass)
		}
	}
}

// The 256 MiB upload ceiling is only reachable if something actually
// resolves to classUpload. Before these rows existed, media and files fell
// through to the NoRoute proxy, classified as control plane, and uploads
// between 10 MiB and 256 MiB were refused while the documented setting sat
// inert.
func TestClassForRequest_MediaAndFilesAreUploads(t *testing.T) {
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/media"},
		{http.MethodPost, "/v1/media/upload"},
		{http.MethodGet, "/v1/media/abc123"},
		{http.MethodPost, "/v1/files"},
		{http.MethodGet, "/v1/files/abc123"},
		{http.MethodPost, "/api/core/media/upload"},
	} {
		if got := classForRequest(c.method, c.path); got != classUpload {
			t.Fatalf("%s %s: got %q want upload", c.method, c.path, got)
		}
	}
}

func TestMediaPolicy_MirrorsCoreManifest(t *testing.T) {
	p, ok := matchRoutePolicy(http.MethodPost, "/v1/media/upload")
	if !ok {
		t.Fatal("no policy matched /v1/media/upload")
	}
	// Core registers these AuthzAuthOnly + ScopeNone; the gateway row must
	// say the same thing and add no authorization of its own (R11).
	if p.Permission != "" {
		t.Fatalf("media must stay auth-only, got permission %q", p.Permission)
	}
	if p.ScopeKind != contract.ScopeNone || p.ScopeSource != contract.ScopeStatic {
		t.Fatalf("scope %q/%q must mirror core's ScopeNone/ScopeStatic", p.ScopeKind, p.ScopeSource)
	}
	if p.Public {
		t.Fatal("the authenticated media rows must not be public")
	}
	if p.KeyClass != contract.KeyClassUnset {
		t.Fatal("media carries no key-class restriction")
	}
}

// Adding the media rows must not make an upload body cap apply to the
// inference dialects or vice versa.
func TestMediaRows_DoNotShadowInference(t *testing.T) {
	if got := classForRequest(http.MethodPost, "/v1/chat/completions"); got != classInference {
		t.Fatalf("inference class regressed to %q", got)
	}
	if got := classForRequest(http.MethodGet, "/v1/models"); got != classControl {
		t.Fatalf("models class regressed to %q", got)
	}
}
