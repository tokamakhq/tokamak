package server

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// billingAuthStub stands in for tokamak-auth on the two endpoints the
// gateway calls before it forwards: GET /api/auth/identity (identity
// resolution) and POST /api/auth/authorize (the RBAC decision).
// The caller's resolved identity in every test: user 42, org 7, rbac v3.
// The authorize stub echoes the same org/snapshot unless a test overrides
// them to simulate a decision that describes a different principal.
const (
	testIdentityOrg      = int64(7)
	testIdentitySnapshot = int64(3)
)

type billingAuthStub struct {
	// allow drives the authorize verdict.
	allow bool
	// authorizeStatus, when non-zero, replaces the 200 on /authorize.
	authorizeStatus int
	// identityStatus, when non-zero, replaces the 200 on /identity. A 4xx
	// is how Auth reports an invalid or expired credential; a 5xx is how it
	// reports that it could not decide.
	identityStatus int
	// identityGarbage makes /identity answer 200 with a body that is not
	// valid JSON — a broken dependency, not a bad credential.
	identityGarbage bool
	// respOrg / respSnapshot override what the decision claims it was
	// evaluated against. Zero means "echo the identity"; use the
	// omit* flags below to assert a field is absent entirely.
	respOrg      int64
	respSnapshot int64
	// omitRespOrg / omitRespSnapshot make the decision leave the field at
	// zero, i.e. Auth vouching for nothing. On a permission-checked route
	// that must NOT be read as a wildcard.
	omitRespOrg      bool
	omitRespSnapshot bool

	mu sync.Mutex
	// authorizeCalls records every check request Auth received.
	authorizeCalls []contract.AuthorizationCheckRequest
	// identityCalls counts identity resolutions, so a test can prove the
	// caller is resolved exactly once per request.
	identityCalls int
}

func (s *billingAuthStub) calls() []contract.AuthorizationCheckRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.AuthorizationCheckRequest(nil), s.authorizeCalls...)
}

func (s *billingAuthStub) identityHits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identityCalls
}

func (s *billingAuthStub) start(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/identity", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.identityCalls++
		s.mu.Unlock()
		if s.identityStatus != 0 {
			http.Error(w, "invalid credential", s.identityStatus)
			return
		}
		if s.identityGarbage {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"id": <<not json>>`)); err != nil {
				t.Errorf("write garbage identity: %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(identityResponse{
			ID:             "42",
			Email:          "dev@tokamak.local",
			Subject:        "42",
			AuthMethod:     "jwt",
			OrganizationID: testIdentityOrg,
			RBACVersion:    testIdentitySnapshot,
		}); err != nil {
			t.Errorf("encode identity: %v", err)
		}
	})
	mux.HandleFunc("/api/auth/authorize", func(w http.ResponseWriter, r *http.Request) {
		var req contract.AuthorizationCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode authorize request: %v", err)
		}
		s.mu.Lock()
		s.authorizeCalls = append(s.authorizeCalls, req)
		s.mu.Unlock()
		org, snapshot := s.respOrg, s.respSnapshot
		if org == 0 && !s.omitRespOrg {
			org = testIdentityOrg
		}
		if snapshot == 0 && !s.omitRespSnapshot {
			snapshot = testIdentitySnapshot
		}
		if s.omitRespOrg {
			org = 0
		}
		if s.omitRespSnapshot {
			snapshot = 0
		}
		w.Header().Set("Content-Type", "application/json")
		if s.authorizeStatus != 0 {
			w.WriteHeader(s.authorizeStatus)
		}
		if err := json.NewEncoder(w).Encode(contract.AuthorizationCheckResponse{
			Allowed:         s.allow,
			Permission:      req.Permission,
			OrganizationID:  org,
			SnapshotVersion: snapshot,
		}); err != nil {
			t.Errorf("encode authorize response: %v", err)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// billingUpstream records what the billing service actually receives.
type billingUpstream struct {
	mu     sync.Mutex
	hits   int
	header http.Header
	path   string
}

func (u *billingUpstream) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hits++
		u.header = r.Header.Clone()
		u.path = r.URL.Path
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
			t.Errorf("write upstream response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (u *billingUpstream) snapshot() (int, http.Header, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits, u.header, u.path
}

// billingGateway wires auth stub + billing upstream behind a real gateway
// listener. A live listener (rather than httptest.ResponseRecorder) is
// required because httputil.ReverseProxy reaches for http.CloseNotifier
// on requests whose context cannot be cancelled.
func billingGateway(t *testing.T, auth *billingAuthStub, upstream *billingUpstream, mountBilling bool) string {
	t.Helper()
	authURL := auth.start(t)
	billingURL := upstream.start(t)
	if !mountBilling {
		billingURL = ""
	}
	router, _ := testGatewayRouterWithBilling(t, authURL, authURL, billingURL)
	gw := httptest.NewServer(router)
	t.Cleanup(gw.Close)
	return gw.URL
}

// callBilling issues a credentialed request through the gateway. Every
// credential shape the gateway knows about is attached so the
// header-stripping assertions have something to catch.
func callBilling(t *testing.T, gatewayURL, method, path string, withCredential bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, gatewayURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if withCredential {
		req.Header.Set("Authorization", "Bearer caller-access-token")
		req.Header.Set("X-API-Key", "sk_live_caller")
		req.Header.Set("Cookie", "session=caller-session")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func parseForwardedClaims(t *testing.T, header http.Header) *pkgdelegation.Claims {
	t.Helper()
	auth := header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		t.Fatalf("forwarded Authorization = %q, want a Bearer token", auth)
	}
	claims := &pkgdelegation.Claims{}
	raw := strings.TrimPrefix(auth, "Bearer ")
	if _, _, err := jwt.NewParser(jwt.WithoutClaimsValidation()).ParseUnverified(raw, claims); err != nil {
		t.Fatalf("parse forwarded token: %v", err)
	}
	return claims
}

// TestBillingProxy_MintsBillingScopedToken is the heart of the revived
// mintForward path: what billing sees must be a fresh delegation JWT
// scoped to billing, not the caller's own credential.
func TestBillingProxy_MintsBillingScopedToken(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	hits, header, path := upstream.snapshot()
	if hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}
	if path != "/v1/billing/ping" {
		t.Errorf("forwarded path = %q, want /v1/billing/ping", path)
	}
	claims := parseForwardedClaims(t, header)
	if len(claims.Audience) != 1 || claims.Audience[0] != contract.AudienceBilling {
		t.Errorf("aud = %v, want [%s]", claims.Audience, contract.AudienceBilling)
	}
	if claims.TokamakDelegationPurpose != contract.PurposeBillingAccess {
		t.Errorf("purpose = %q, want %q", claims.TokamakDelegationPurpose, contract.PurposeBillingAccess)
	}
	if claims.Issuer != pkgdelegation.Issuer {
		t.Errorf("iss = %q, want %q", claims.Issuer, pkgdelegation.Issuer)
	}
	if claims.Subject != "42" {
		t.Errorf("sub = %q, want the resolved caller id", claims.Subject)
	}
	if claims.TokamakPrincipalOrganizationID != 7 {
		t.Errorf("org = %d, want 7", claims.TokamakPrincipalOrganizationID)
	}
}

// TestBillingProxy_StripsCallerCredentials pins that the delegation JWT is
// the ONLY inbound credential billing sees. Forwarding the caller's raw
// bearer / API key / cookie would let a compromised billing service replay
// a user credential against the rest of the platform.
func TestBillingProxy_StripsCallerCredentials(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, header, _ := upstream.snapshot()
	if got := header.Get("Authorization"); got == "Bearer caller-access-token" {
		t.Error("caller Authorization was forwarded verbatim")
	}
	if got := header.Get("X-API-Key"); got != "" {
		t.Errorf("X-API-Key forwarded = %q, want it stripped", got)
	}
	if got := header.Get("Cookie"); got != "" {
		t.Errorf("Cookie forwarded = %q, want it stripped", got)
	}
}

func TestBillingProxy_401WithoutCredential(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", false) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 — an anonymous request must never reach billing", hits)
	}
	if calls := auth.calls(); len(calls) != 0 {
		t.Errorf("authorize calls = %d, want 0", len(calls))
	}
}

func TestBillingProxy_403WhenAuthorizeDenies(t *testing.T) {
	auth := &billingAuthStub{allow: false, authorizeStatus: http.StatusForbidden}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 — a denied request must never reach billing", hits)
	}
}

// TestBillingProxy_403WhenAuthorizeReturnsNotAllowed covers the other deny
// shape: HTTP 200 carrying allowed=false.
func TestBillingProxy_403WhenAuthorizeReturnsNotAllowed(t *testing.T) {
	auth := &billingAuthStub{allow: false}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0", hits)
	}
}

// TestBillingProxy_PermissionPerMethod pins the read/write split: reads ask
// Auth for org.billing.view, mutations for org.billing.manage.
func TestBillingProxy_PermissionPerMethod(t *testing.T) {
	cases := []struct {
		method string
		want   string
	}{
		{http.MethodGet, "org.billing.view"},
		{http.MethodHead, "org.billing.view"},
		{http.MethodPost, "org.billing.manage"},
		{http.MethodPut, "org.billing.manage"},
		{http.MethodPatch, "org.billing.manage"},
		{http.MethodDelete, "org.billing.manage"},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			auth := &billingAuthStub{allow: true}
			upstream := &billingUpstream{}
			gw := billingGateway(t, auth, upstream, true)

			resp := callBilling(t, gw, tc.method, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			calls := auth.calls()
			if len(calls) != 1 {
				t.Fatalf("authorize calls = %d, want 1", len(calls))
			}
			if calls[0].Permission != tc.want {
				t.Errorf("permission = %q, want %q", calls[0].Permission, tc.want)
			}
			if calls[0].Service != contract.ServiceBilling {
				t.Errorf("service = %q, want %q", calls[0].Service, contract.ServiceBilling)
			}
			if calls[0].Scope.Kind != contract.ScopeOrg {
				t.Errorf("scope kind = %q, want %q", calls[0].Scope.Kind, contract.ScopeOrg)
			}
		})
	}
}

// TestBillingProxy_OptionsShortCircuits pins that CORS preflights never
// reach Auth or billing.
func TestBillingProxy_OptionsShortCircuits(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodOptions, "/v1/billing/ping", false) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	hits, _, _ := upstream.snapshot()
	if hits != 0 || len(auth.calls()) != 0 {
		t.Errorf("preflight reached upstream(%d)/auth(%d)", hits, len(auth.calls()))
	}
}

// TestBillingProxy_NotMountedWithoutURL pins the config gate: with
// TOKAMAK_BILLING_URL unset the gateway must not advertise a billing
// surface, so nothing reaches a billing upstream.
func TestBillingProxy_NotMountedWithoutURL(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, false)

	callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 — billing must not be mounted", hits)
	}
}

// ── Identity/decision binding (identity resolved once, before authorize) ──

// TestBillingProxy_InvalidCredentialIs401BeforeAuthorize pins the ordering
// fix. A credential Auth cannot validate must fail as a clean 401 *before*
// Auth is asked to authorize anything. Previously authorization ran first
// and Auth answered the authorize call with 502 "identity validation
// failed", which the gateway surfaced as 502 "authorization unavailable" —
// telling a client with a bad token to retry.
func TestBillingProxy_InvalidCredentialIs401BeforeAuthorize(t *testing.T) {
	auth := &billingAuthStub{allow: true, identityStatus: http.StatusUnauthorized}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if calls := auth.calls(); len(calls) != 0 {
		t.Errorf("authorize calls = %d, want 0 — an unidentifiable caller must never reach the authorize call", len(calls))
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0", hits)
	}
}

// TestBillingProxy_AuthFailureIsDependencyFailureNot401 pins the other half
// of the classification: when Auth cannot render a verdict, the caller's
// credential may be perfectly good. Answering 401 would send a client into
// a pointless re-authentication loop while a dependency is down, so these
// are 502 "authorization unavailable" — and still never reach /authorize or
// billing.
func TestBillingProxy_AuthFailureIsDependencyFailureNot401(t *testing.T) {
	cases := []struct {
		name string
		auth *billingAuthStub
	}{
		{"auth 500", &billingAuthStub{allow: true, identityStatus: http.StatusInternalServerError}},
		{"auth 502", &billingAuthStub{allow: true, identityStatus: http.StatusBadGateway}},
		{"auth 503", &billingAuthStub{allow: true, identityStatus: http.StatusServiceUnavailable}},
		{"auth returns unparseable 200", &billingAuthStub{allow: true, identityGarbage: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &billingUpstream{}
			gw := billingGateway(t, tc.auth, upstream, true)

			resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 — Auth failing is not the caller's credential being bad", resp.StatusCode)
			}
			if calls := tc.auth.calls(); len(calls) != 0 {
				t.Errorf("authorize calls = %d, want 0", len(calls))
			}
			if hits, _, _ := upstream.snapshot(); hits != 0 {
				t.Errorf("upstream hits = %d, want 0", hits)
			}
		})
	}
}

// TestBillingProxy_AuthUnreachableIsDependencyFailure covers a dead Auth
// (transport failure, not an HTTP status) rather than one returning 5xx.
func TestBillingProxy_AuthUnreachableIsDependencyFailure(t *testing.T) {
	// Bind and immediately close so the port is almost certainly dead.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAuthURL := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	upstream := &billingUpstream{}
	billingURL := upstream.start(t)
	router, _ := testGatewayRouterWithBilling(t, deadAuthURL, deadAuthURL, billingURL)
	gw := httptest.NewServer(router)
	t.Cleanup(gw.Close)

	resp := callBilling(t, gw.URL, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for an unreachable Auth", resp.StatusCode)
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0", hits)
	}
}

// TestBillingProxy_RejectedCredentialShapesAre401 keeps the credential side
// of the classification explicit: a 4xx from Auth is a verdict about this
// credential, so it stays a 401.
func TestBillingProxy_RejectedCredentialShapesAre401(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			auth := &billingAuthStub{allow: true, identityStatus: status}
			upstream := &billingUpstream{}
			gw := billingGateway(t, auth, upstream, true)

			resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("auth %d: gateway status = %d, want 401", status, resp.StatusCode)
			}
			if calls := auth.calls(); len(calls) != 0 {
				t.Errorf("authorize calls = %d, want 0", len(calls))
			}
			if hits, _, _ := upstream.snapshot(); hits != 0 {
				t.Errorf("upstream hits = %d, want 0", hits)
			}
		})
	}
}

// TestBillingProxy_ResolvesIdentityExactlyOnce pins that the request makes
// a single /api/auth/identity round-trip. Two resolutions were the
// TOCTOU window: the authorize call and the minted token could observe
// different identity state.
func TestBillingProxy_ResolvesIdentityExactlyOnce(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := auth.identityHits(); got != 1 {
		t.Fatalf("identity resolutions = %d, want exactly 1", got)
	}
}

// TestBillingProxy_AuthorizesResolvedOrganization pins that the check is
// bound to the resolved principal's organization rather than left for Auth
// to infer, so "authorized for org X" and "token says org X" are the same X.
func TestBillingProxy_AuthorizesResolvedOrganization(t *testing.T) {
	auth := &billingAuthStub{allow: true}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	calls := auth.calls()
	if len(calls) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(calls))
	}
	if calls[0].OrganizationID != testIdentityOrg {
		t.Errorf("authorize organization = %d, want the resolved identity's %d", calls[0].OrganizationID, testIdentityOrg)
	}
	_, header, _ := upstream.snapshot()
	claims := parseForwardedClaims(t, header)
	if claims.TokamakPrincipalOrganizationID != testIdentityOrg {
		t.Errorf("token organization = %d, want %d", claims.TokamakPrincipalOrganizationID, testIdentityOrg)
	}
}

// TestBillingProxy_OrganizationMismatchFailsClosed is the TOCTOU guard:
// when Auth reports it authorized a different organization than the one
// the token would carry, the gateway must refuse rather than hand billing
// a token whose org disagrees with the permission that was granted.
func TestBillingProxy_OrganizationMismatchFailsClosed(t *testing.T) {
	auth := &billingAuthStub{allow: true, respOrg: 999}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want a failure — org 999 was authorized but the token would say %d", testIdentityOrg)
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 — a mismatched decision must never be forwarded", hits)
	}
}

// TestBillingProxy_SnapshotMismatchFailsClosed covers the other half of
// the binding: an RBAC write landing between identity resolution and the
// authorize call means the decision was taken against state the token
// would misreport. Transient and retryable, so fail closed.
func TestBillingProxy_SnapshotMismatchFailsClosed(t *testing.T) {
	auth := &billingAuthStub{allow: true, respSnapshot: testIdentitySnapshot + 1}
	upstream := &billingUpstream{}
	gw := billingGateway(t, auth, upstream, true)

	resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", true) //nolint:bodyclose // callBilling closes the body in t.Cleanup
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("status = 200, want a failure on a snapshot mismatch")
	}
	if hits, _, _ := upstream.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0", hits)
	}
}

// TestBillingProxy_NoUpstreamHitOnAnyFailure is the blanket invariant: no
// failure mode may leak a request to billing.
func TestBillingProxy_NoUpstreamHitOnAnyFailure(t *testing.T) {
	cases := []struct {
		name           string
		auth           *billingAuthStub
		withCredential bool
	}{
		{"no credential", &billingAuthStub{allow: true}, false},
		{"invalid credential", &billingAuthStub{allow: true, identityStatus: http.StatusUnauthorized}, true},
		{"identity unavailable", &billingAuthStub{allow: true, identityStatus: http.StatusBadGateway}, true},
		{"identity unparseable", &billingAuthStub{allow: true, identityGarbage: true}, true},
		{"authorize denies (403)", &billingAuthStub{allow: false, authorizeStatus: http.StatusForbidden}, true},
		{"authorize denies (200 + allowed=false)", &billingAuthStub{allow: false}, true},
		{"authorize errors (500)", &billingAuthStub{allow: false, authorizeStatus: http.StatusInternalServerError}, true},
		{"organization mismatch", &billingAuthStub{allow: true, respOrg: 999}, true},
		{"snapshot mismatch", &billingAuthStub{allow: true, respSnapshot: 99}, true},
		// A decision that vouches for nothing must not pass the binding
		// guard on a permission-checked route.
		{"decision omits organization", &billingAuthStub{allow: true, omitRespOrg: true}, true},
		{"decision omits snapshot", &billingAuthStub{allow: true, omitRespSnapshot: true}, true},
		{"decision omits both", &billingAuthStub{allow: true, omitRespOrg: true, omitRespSnapshot: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &billingUpstream{}
			gw := billingGateway(t, tc.auth, upstream, true)

			resp := callBilling(t, gw, http.MethodGet, "/v1/billing/ping", tc.withCredential) //nolint:bodyclose // callBilling closes the body in t.Cleanup
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("status = 200, want a failure")
			}
			if hits, _, _ := upstream.snapshot(); hits != 0 {
				t.Fatalf("upstream hits = %d, want 0", hits)
			}
		})
	}
}

// TestVerifyDecisionBinding unit-tests the binding rules directly,
// including the cases that must NOT trip it.
func TestVerifyDecisionBinding(t *testing.T) {
	identity := identityResponse{ID: "42", OrganizationID: 7, RBACVersion: 3}
	// A permission-checked request: Auth really rendered this decision, so
	// every field it omits is a field it declined to vouch for.
	orgScoped := contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeOrg},
		Permission: "org.billing.view",
	}
	platformScoped := contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopePlatform},
		Permission: "admin.workspace.manage",
	}
	// Auth-only / purpose-based routes: wrapServiceProxy synthesizes
	// {Allowed: true} without calling /authorize, so there is nothing to
	// bind against and the omissions are expected.
	synthesized := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg}}

	cases := []struct {
		name      string
		identity  identityResponse
		req       contract.AuthorizationCheckRequest
		resp      contract.AuthorizationCheckResponse
		mintOrgID int64
		wantErr   bool
	}{
		{"agreeing org and snapshot", identity, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7, SnapshotVersion: 3}, 7, false},
		{"org mismatch", identity, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 999, SnapshotVersion: 3}, 7, true},
		{"snapshot mismatch", identity, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7, SnapshotVersion: 4}, 7, true},
		// Missing fields are NOT wildcards on a permission-checked route.
		{"checked route: decision omits org", identity, orgScoped,
			contract.AuthorizationCheckResponse{SnapshotVersion: 3}, 7, true},
		{"checked route: decision omits snapshot", identity, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7}, 7, true},
		{"checked route: decision omits both", identity, orgScoped,
			contract.AuthorizationCheckResponse{}, 7, true},
		{"checked route: token carries no org", identity, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7, SnapshotVersion: 3}, 0, true},
		// The exemption survives only for synthesized decisions.
		{"synthesized decision omits both", identity, synthesized,
			contract.AuthorizationCheckResponse{Allowed: true}, 7, false},
		// Platform-scoped routes deliberately mint with no org attribution,
		// so an echoed org must not be read as a mismatch.
		{"platform scope ignores org", identity, platformScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7, SnapshotVersion: 3}, 0, false},
		// Mint falls back to the decision's snapshot when the identity has
		// none, so those agree by construction.
		{"identity omits snapshot", identityResponse{ID: "42", OrganizationID: 7}, orgScoped,
			contract.AuthorizationCheckResponse{OrganizationID: 7, SnapshotVersion: 9}, 7, false},
		// Nobody carries an org (org-less caller): nothing to disagree about.
		{"no org anywhere", identityResponse{ID: "42", RBACVersion: 3}, orgScoped,
			contract.AuthorizationCheckResponse{SnapshotVersion: 3}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyDecisionBinding(tc.identity, tc.req, tc.resp, tc.mintOrgID)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a binding error")
				}
				if !errors.Is(err, errDecisionIdentityMismatch) {
					t.Fatalf("error %v does not wrap errDecisionIdentityMismatch", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
