package routing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type kidResolver struct {
	kid string
	key ed25519.PublicKey
}

func (k *kidResolver) PublicKey(kid string) (ed25519.PublicKey, error) {
	if kid != k.kid {
		return nil, pkgdelegation.ErrUnknownKey
	}
	return k.key, nil
}

type stubRevocation struct {
	mu      sync.Mutex
	revoked map[string]bool
}

func (s *stubRevocation) IsRevoked(jti string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revoked[jti], nil
}

func newStubRevocation() *stubRevocation {
	return &stubRevocation{revoked: map[string]bool{}}
}

// rig builds an HTTPDispatcher, a verifier configured to validate its
// tokens, and a gateway httptest.Server that runs gin with the
// dispatcher mounted as NoRoute. The injected AR is set on every
// inbound request.
type rig struct {
	core     *httptest.Server
	gateway  *httptest.Server
	verify   pkgdelegation.VerifyOptions
	revoke   *stubRevocation
	dispatch *HTTPDispatcher
}

func newRig(t *testing.T, ar contract.AuthorizedRequest, coreHandler http.Handler) *rig {
	t.Helper()
	core := httptest.NewServer(coreHandler)

	m, pub, kid, err := EphemeralMinter()
	if err != nil {
		core.Close()
		t.Fatalf("EphemeralMinter: %v", err)
	}
	d, err := NewHTTPDispatcher(HTTPDispatcherOptions{
		CoreURL: core.URL,
		Minter:  m,
	})
	if err != nil {
		core.Close()
		t.Fatalf("NewHTTPDispatcher: %v", err)
	}
	rev := newStubRevocation()
	verify := pkgdelegation.VerifyOptions{
		AcceptedAudience: contract.AudienceCore,
		AllowedPurposes:  []string{contract.PurposeCoreAccess},
		PublicKeys:       &kidResolver{kid: kid, key: pub},
		Revocation:       rev,
	}

	gw := gin.New()
	gw.Use(func(c *gin.Context) {
		// Per-request AR injection. Tests can override via header.
		copy := ar
		if rid := c.GetHeader("X-Test-Request-ID"); rid != "" {
			copy.RequestID = rid
		}
		contract.SetAuthorizedRequest(c, copy)
		c.Next()
	})
	gw.NoRoute(d.Handler())

	gws := httptest.NewServer(gw)

	t.Cleanup(func() {
		gws.Close()
		core.Close()
	})
	return &rig{
		core:     core,
		gateway:  gws,
		verify:   verify,
		revoke:   rev,
		dispatch: d,
	}
}

func TestHTTPDispatcher_NonStreamingPOST(t *testing.T) {
	var (
		gotBody []byte
		gotAuth string
		gotPath string
		gotMeth string
	)
	r := newRig(t, contract.AuthorizedRequest{
		Principal:  contract.Principal{ID: 42, OrgID: 7, Type: contract.PrincipalUser, Email: "alice@example.com"},
		Scope:      contract.ScopeRef{Kind: contract.ScopeTeam, ID: 62},
		Permission: "platform.admin",
		RequestID:  "req-1",
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMeth = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"echo":"ok"}`))
	}))

	body := []byte(`{"hello":"world"}`)
	resp, err := http.Post(r.gateway.URL+"/v1/anything", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d want 200", resp.StatusCode)
	}
	if string(gotBody) != string(body) {
		t.Fatalf("body mismatch: got %q want %q", gotBody, body)
	}
	if gotMeth != http.MethodPost {
		t.Fatalf("method = %s", gotMeth)
	}
	if gotPath != "/v1/anything" {
		t.Fatalf("path = %s", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("missing Bearer token: %q", gotAuth)
	}
	token := strings.TrimPrefix(gotAuth, "Bearer ")
	claims, err := pkgdelegation.Verify(token, r.verify)
	if err != nil {
		t.Fatalf("token verify failed: %v", err)
	}
	if claims.Subject != "42" {
		t.Fatalf("token sub = %s want 42", claims.Subject)
	}
	if claims.TokamakDelegationPurpose != contract.PurposeCoreAccess {
		t.Fatalf("purpose = %s", claims.TokamakDelegationPurpose)
	}
	if len(claims.Audience) == 0 || claims.Audience[0] != contract.AudienceCore {
		t.Fatalf("aud = %v", claims.Audience)
	}
	if claims.TokamakPrincipalEmail != "alice@example.com" {
		t.Fatalf("email claim = %s", claims.TokamakPrincipalEmail)
	}
	if claims.PrincipalOrganizationID() != 7 {
		t.Fatalf("organization_id claim = %d want 7", claims.PrincipalOrganizationID())
	}
	if claims.TokamakScopeKind != string(contract.ScopeTeam) || claims.TokamakScopeID != 62 {
		t.Fatalf("scope claims = %s:%d want team:62", claims.TokamakScopeKind, claims.TokamakScopeID)
	}
}

func TestHTTPDispatcher_TokenTTLUnder60s(t *testing.T) {
	var capturedAuth string
	r := newRig(t, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 1, Type: contract.PrincipalUser},
		RequestID: "req-ttl",
	}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		capturedAuth = req.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	resp, err := http.Get(r.gateway.URL + "/v1/x")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if !strings.HasPrefix(capturedAuth, "Bearer ") {
		t.Fatalf("no bearer captured")
	}
	token := strings.TrimPrefix(capturedAuth, "Bearer ")
	claims, err := pkgdelegation.Verify(token, r.verify)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time)
	if ttl <= 0 || ttl > 60*time.Second {
		t.Fatalf("ttl = %s, want 0 < ttl ≤ 60s", ttl)
	}
}

func TestHTTPDispatcher_StreamingSSE_FlushUnder200ms(t *testing.T) {
	r := newRig(t, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 1, Type: contract.PrincipalUser},
		RequestID: "req-stream",
	}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("ResponseWriter not a Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 5; i++ {
			_, _ = io.WriteString(w, "data: tick\n\n")
			flusher.Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.gateway.URL+"/v1/sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET sse: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	buf := make([]byte, 1024)
	prev := time.Now()
	chunks := 0
	for chunks < 5 {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			now := time.Now()
			gap := now.Sub(prev)
			if gap > 250*time.Millisecond {
				t.Fatalf("SSE chunk delivered after %s (>250ms); FlushInterval misconfigured", gap)
			}
			prev = now
			chunks += strings.Count(string(buf[:n]), "data: tick")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read sse: %v", err)
		}
	}
	if chunks < 5 {
		t.Fatalf("only %d SSE chunks observed", chunks)
	}
}

func TestHTTPDispatcher_ScopeFromBody_BodyRestored(t *testing.T) {
	gotBody := []byte{}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotBody, _ = io.ReadAll(req.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer core.Close()

	m, _, _, _ := EphemeralMinter()
	d, err := NewHTTPDispatcher(HTTPDispatcherOptions{CoreURL: core.URL, Minter: m})
	if err != nil {
		t.Fatalf("NewHTTPDispatcher: %v", err)
	}

	gw := gin.New()
	gw.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: 1, Type: contract.PrincipalUser},
			RequestID: "req-body",
		})
		// Simulate gateway middleware consuming body for ScopeFromBody
		// and restoring it before the proxy reaches it.
		b, _ := io.ReadAll(c.Request.Body)
		c.Request.Body = io.NopCloser(bytes.NewReader(b))
		c.Next()
	})
	gw.NoRoute(d.Handler())
	gws := httptest.NewServer(gw)
	defer gws.Close()

	payload := map[string]any{"team_id": 99, "x": "y"}
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(gws.URL+"/v1/body-route", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if string(gotBody) != string(raw) {
		t.Fatalf("body mismatch: got %q want %q", gotBody, raw)
	}
}

func TestHTTPDispatcher_RevocationRejects(t *testing.T) {
	var capturedAuth string
	r := newRig(t, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 1, Type: contract.PrincipalUser},
		RequestID: "req-rev",
	}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		capturedAuth = req.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	resp, err := http.Get(r.gateway.URL + "/v1/x")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	token := strings.TrimPrefix(capturedAuth, "Bearer ")
	claims, err := pkgdelegation.Verify(token, r.verify)
	if err != nil {
		t.Fatalf("baseline verify: %v", err)
	}
	r.revoke.revoked[claims.ID] = true
	if _, err := pkgdelegation.Verify(token, r.verify); err == nil {
		t.Fatalf("verify accepted revoked jti")
	}
}

func TestHTTPDispatcher_NewHTTPDispatcher_Validation(t *testing.T) {
	if _, err := NewHTTPDispatcher(HTTPDispatcherOptions{}); err == nil {
		t.Fatalf("expected error for missing CoreURL")
	}
	if _, err := NewHTTPDispatcher(HTTPDispatcherOptions{CoreURL: "not-a-url"}); err == nil {
		t.Fatalf("expected error for invalid CoreURL")
	}
	if _, err := NewHTTPDispatcher(HTTPDispatcherOptions{CoreURL: "http://x"}); err == nil {
		t.Fatalf("expected error for nil Minter")
	}
}

// silence unused-imports if URL/sync get pruned.
var _ = url.Parse
var _ = sync.Mutex{}
