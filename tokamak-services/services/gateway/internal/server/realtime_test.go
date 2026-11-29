package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

func TestLiftRealtimeToken(t *testing.T) {
	// A browser WebSocket: the token rides in the subprotocols and is removed
	// from them, leaving `realtime` for core to echo.
	r := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=m", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "realtime, openai-insecure-api-key.tkrt_abc.def.ghi")
	tok, present, refused := liftRealtimeToken(r)
	if !present || refused != "" || tok != "abc.def.ghi" {
		t.Fatalf("subprotocol token: got %q present=%v refused=%q", tok, present, refused)
	}
	if got := r.Header.Get("Sec-WebSocket-Protocol"); got != "realtime" {
		t.Fatalf("the token must leave the subprotocol list; got %q", got)
	}

	// A browser WebRTC offer: the token is the bearer.
	r = httptest.NewRequest(http.MethodPost, "/v1/realtime/calls", nil)
	r.Header.Set("Authorization", "Bearer tkrt_abc.def.ghi")
	tok, present, _ = liftRealtimeToken(r)
	if !present || tok != "abc.def.ghi" || r.Header.Get("Authorization") != "" {
		t.Fatalf("bearer token: got %q present=%v auth=%q", tok, present, r.Header.Get("Authorization"))
	}

	// A long-lived key in a browser-visible subprotocol is refused.
	r = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "realtime, openai-insecure-api-key.sk_live_secret")
	if _, _, refused := liftRealtimeToken(r); refused == "" {
		t.Fatal("an API key in the subprotocol must be refused")
	}

	// An ordinary API-key request carries no token.
	r = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	r.Header.Set("Authorization", "Bearer sk_live_secret")
	r.Header.Set("Sec-WebSocket-Protocol", "realtime")
	if _, present, refused := liftRealtimeToken(r); present || refused != "" {
		t.Fatalf("no token expected; present=%v refused=%q", present, refused)
	}
}

func TestRealtimeTokenPaths(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/v1/realtime", true},
		{http.MethodPost, "/v1/realtime/calls", true},
		{http.MethodPost, "/v1/realtime/client_secrets", false},
		{http.MethodPost, "/v1/chat/completions", false},
	} {
		if got := isRealtimeTokenPath(c.method, c.path); got != c.want {
			t.Errorf("%s %s: got %v want %v", c.method, c.path, got, c.want)
		}
	}
}

func TestRealtimeRoutesAreInferenceClass(t *testing.T) {
	if got := classForRequest(http.MethodGet, "/v1/realtime"); got != classRealtime {
		t.Fatalf("GET /v1/realtime class = %q, want realtime", got)
	}
	if got := classForRequest(http.MethodPost, "/v1/audio/transcriptions"); got != classInference {
		t.Fatalf("POST /v1/audio/transcriptions class = %q, want inference (32 MiB body cap)", got)
	}
	l := &concurrencyLimiter{}
	l.setLimits(10, 1)
	release, ok := l.acquire(classRealtime)
	if !ok || l.inFlightInference.Load() != 0 {
		t.Fatal("a realtime session must not hold an inference slot")
	}
	release()
}

// A tkrt_ token's principal is rate-limited as the credential that minted it:
// an API key's token lands on that key's bucket and class rule.
func TestRealtimeTokenIdentityFeedsThePrincipalLimits(t *testing.T) {
	cl := &pkgdelegation.Claims{
		TokamakPrincipalType:            pkgdelegation.PrincipalAPIKey,
		TokamakPrincipalAPIKeyID:        "key-123",
		TokamakPrincipalCredentialClass: string(contract.KeyClassInference),
		TokamakPrincipalOrganizationID:  7,
	}
	cl.Subject = "42"
	id := identityFromClaims(cl)
	if principalType(id.AuthMethod) != pkgdelegation.PrincipalAPIKey || id.keyClass() != contract.KeyClassInference {
		t.Fatalf("identity = %+v", id)
	}
	rules := principalRules(&trafficSettings{KeyInferenceRPM: 60}, id, classRealtime, http.MethodGet)
	found := false
	for _, r := range rules {
		if r.key == "key:key-123" && r.rule.Dimension == "key_inference" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no key bucket for the token's key; rules = %+v", rules)
	}
}
