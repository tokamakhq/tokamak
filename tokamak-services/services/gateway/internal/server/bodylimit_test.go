package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/gateway/internal/delegation"
)

func bodyRouter(t *testing.T, cfg Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(credentialRouteCacheHeaders())
	r.Use(limitRequestBody(cfg.normalize()))
	r.POST("/*path", func(c *gin.Context) {
		n, err := io.Copy(io.Discard, c.Request.Body)
		if err != nil {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"read": n})
			return
		}
		c.JSON(http.StatusOK, gin.H{"read": n})
	})
	return r
}

func TestLimitRequestBody_RejectsDeclaredOversize(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 1024})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/users", bytes.NewReader(make([]byte, 4096)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413", w.Code)
	}
	if !strings.Contains(w.Body.String(), "body_too_large") {
		t.Fatalf("missing machine-readable code: %s", w.Body.String())
	}
}

// A body that lies about its length must still be bounded — this is the
// case an eager Content-Length check alone would miss.
func TestLimitRequestBody_OIDCTokenRefusalIsUncacheable(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 1024})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/oidc/token", bytes.NewReader(make([]byte, 4096)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := w.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/auth/oidc/tokens", bytes.NewReader(make([]byte, 4096)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || w.Header().Get("Cache-Control") != "" || w.Header().Get("Pragma") != "" {
		t.Fatal("cache policy leaked to a non-credential route")
	}
}

func TestIsCredentialRoute(t *testing.T) {
	for path, want := range map[string]bool{
		"/v1/auth/oidc/token":     true,
		"/auth/refresh-token":     true,
		"/api/auth/logout":        true,
		"/auth/password/login":    true,
		"/auth/google/start":      true,
		"/auth/google/token":      true,
		"/auth/google/link":       true,
		"/auth/email-code/verify": true,
		"/auth/mcp/token":         true,
		"/api/auth/mcp/authorize": true,
		"/v1/auth/oidc/tokens":    false,
		"/auth/me":                false,
		"/v1/mcp":                 false,
	} {
		if got := isCredentialRoute(path); got != want {
			t.Errorf("isCredentialRoute(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestLimitRequestBody_BoundsUndeclaredBody(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 1024})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/users", bytes.NewReader(make([]byte, 8192)))
	req.ContentLength = -1 // chunked: length unknown up front
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413 for an undeclared oversize body", w.Code)
	}
}

func TestLimitRequestBody_AllowsWithinLimit(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 4096})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/users", bytes.NewReader(make([]byte, 1024)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d want 200", w.Code)
	}
}

// The inference dialects carry much larger prompts than the control plane;
// one global cap would either break them or over-admit everything else.
func TestLimitRequestBody_InferenceGetsItsOwnCeiling(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 1024, MaxBodyInference: 65536})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(make([]byte, 4096)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("inference body within its own ceiling got %d", w.Code)
	}
}

func TestLimitRequestBody_IngestCeilingApplies(t *testing.T) {
	r := bodyRouter(t, Config{MaxBodyDefault: 1 << 20, MaxBodyIngest: 512})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/metrics/task-1/v1/logs", bytes.NewReader(make([]byte, 4096)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("OTLP ingest must be bounded; got %d", w.Code)
	}
}

// The scope resolver must never buffer a body larger than its peek limit,
// and must still forward every byte the caller sent.
func TestScopeFromBody_LargeBodyStreamsThroughUnbuffered(t *testing.T) {
	setScopePeekLimit(64)
	t.Cleanup(func() { setScopePeekLimit(1 << 20) })

	payload := []byte(`{"organization_id":7,"padding":"` + strings.Repeat("x", 4096) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")

	scope, ok := scopeFromBody(req)
	if ok {
		t.Fatalf("a body past the peek limit must not yield a scope, got %+v", scope)
	}
	if req.GetBody != nil {
		t.Fatal("an unbuffered body must not advertise GetBody: nothing can replay it")
	}
	forwarded, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read forwarded body: %v", err)
	}
	if !bytes.Equal(forwarded, payload) {
		t.Fatalf("forwarded body differs from what the caller sent (%d vs %d bytes)", len(forwarded), len(payload))
	}
}

func TestScopeFromBody_SmallBodyStillResolvesAndReplays(t *testing.T) {
	setScopePeekLimit(1 << 20)
	payload := []byte(`{"organization_id":7}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")

	scope, ok := scopeFromBody(req)
	if !ok || scope.OrganizationID != 7 {
		t.Fatalf("expected org 7 from body, got %+v ok=%v", scope, ok)
	}
	if req.GetBody == nil {
		t.Fatal("a fully-buffered body should stay replayable")
	}
	again, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody: %v", err)
	}
	replayed, _ := io.ReadAll(again)
	if !bytes.Equal(replayed, payload) {
		t.Fatalf("replayed body differs: %q", replayed)
	}
}

// The director must not copy bodies into memory any more: its only reason
// to do so was a retry path that never applies to requests with bodies.
func TestDirector_DoesNotBufferBody(t *testing.T) {
	p, err := newCoreProxy(Config{CoreURL: "http://core:8090", AuthURL: "http://auth:8092"}.normalize(), testMinter(t))
	if err != nil {
		t.Fatalf("newCoreProxy: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/media/upload", bytes.NewReader(make([]byte, 4096)))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.GetBody = nil

	p.director(req)

	if req.GetBody != nil {
		t.Fatal("director must not build a rewindable snapshot of an upload body")
	}
}

func testMinter(t *testing.T) *delegation.Minter {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := delegation.NewMinter("test-kid", privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The body ceiling is the gateway's, so the refusal must be the gateway's on
// EVERY proxy — not just the core one. An oversized chunked body to the auth
// or billing upstream previously answered 502, because only coreProxy had a
// custom error handler.
func TestServiceProxy_OversizedBodyAnswers413(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	proxy, err := serviceProxy(Config{}.normalize(), upstream.URL, "auth")
	if err != nil {
		t.Fatalf("serviceProxy: %v", err)
	}

	router := gin.New()
	router.Use(credentialRouteCacheHeaders())
	router.Use(limitRequestBody(Config{MaxBodyDefault: 1024}.normalize()))
	router.POST("/*path", proxy)

	// A real server, not a ResponseRecorder: ReverseProxy needs a
	// ResponseWriter that supports the full interface set, and chunked
	// transfer-encoding only exists on the wire.
	front := httptest.NewServer(router)
	defer front.Close()

	req, err := http.NewRequest(http.MethodPost, front.URL+"/api/auth/refresh-token",
		io.NopCloser(bytes.NewReader(make([]byte, 8192))))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1 // chunked: the eager Content-Length check cannot catch it

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413 — the gateway's own limit must not surface as an upstream fault", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store on credential-route body refusal", got)
	}
	if got := resp.Header.Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache on credential-route body refusal", got)
	}
}

func TestUpstreamErrorResponder_MapsBodyLimitTo413(t *testing.T) {
	handler := upstreamErrorResponder("auth")
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/x", nil)
	handler(w, req, &http.MaxBytesError{Limit: 1024})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413", w.Code)
	}
}

// A client that hangs up has no connection left to write to, and must not be
// logged as an upstream fault.
func TestUpstreamErrorResponder_CancellationWritesNothing(t *testing.T) {
	handler := upstreamErrorResponder("auth")
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/x", nil)
	handler(w, req, context.Canceled)
	if w.Body.Len() != 0 {
		t.Fatalf("expected no body, got %q", w.Body.String())
	}
}

func testJWKS(t *testing.T) *delegation.JWKS {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return delegation.NewJWKS(map[string]ed25519.PublicKey{"test-kid": publicKey})
}

// If a body ceiling sits below the peek limit the peek read trips
// MaxBytesReader mid-way. Returning without restoring what was consumed
// forwards a TRUNCATED body upstream — the caller's request silently becomes
// a different request.
func TestScopeFromBody_PeekErrorRestoresConsumedPrefix(t *testing.T) {
	setScopePeekLimit(1 << 20)
	t.Cleanup(func() { setScopePeekLimit(1 << 20) })

	payload := []byte(`{"organization_id":7,"pad":"` + strings.Repeat("y", 4096) + `"}`)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	// A ceiling well below both the payload and the peek limit.
	req.Body = http.MaxBytesReader(w, req.Body, 512)

	scope, ok := scopeFromBody(req)
	if ok {
		t.Fatalf("a failed peek must not yield a scope, got %+v", scope)
	}
	// The prefix the peek consumed must still be at the front of the body.
	forwarded, _ := io.ReadAll(req.Body)
	if len(forwarded) == 0 {
		t.Fatal("the consumed prefix was dropped; the upstream would receive a truncated body")
	}
	if !bytes.HasPrefix(payload, forwarded[:min(len(forwarded), 64)]) {
		t.Fatal("the restored body does not match the start of what the caller sent")
	}
}

// Defence in depth: the peek should never be able to exceed a body ceiling
// in the first place.
func TestNormalize_ClampsScopePeekToSmallestBodyCeiling(t *testing.T) {
	cfg := Config{
		ScopePeekBytes: 1 << 20,
		MaxBodyDefault: 4096,
	}.normalize()
	if cfg.ScopePeekBytes > 4096 {
		t.Fatalf("peek %d exceeds the smallest body ceiling 4096", cfg.ScopePeekBytes)
	}
	big := Config{}.normalize()
	if big.ScopePeekBytes != 1<<20 {
		t.Fatalf("with ordinary ceilings the peek should stay at 1MiB, got %d", big.ScopePeekBytes)
	}
}

// A size ceiling bounds BYTES, not DURATION. Without a read deadline a
// client can drip a chunked body under the cap forever, holding a
// concurrency slot — slow-loris moved from the header phase to the body.
func TestBodyReadDeadline_PerClass(t *testing.T) {
	cfg := Config{TimeoutControl: 30 * time.Second, TimeoutInference: 5 * time.Minute}.normalize()

	if got := cfg.bodyReadDeadline(classControl); got != 30*time.Second {
		t.Fatalf("control: got %v", got)
	}
	if got := cfg.bodyReadDeadline(classInference); got != 5*time.Minute {
		t.Fatalf("inference: got %v", got)
	}
	// A large upload over a slow link legitimately takes longer.
	if got := cfg.bodyReadDeadline(classUpload); got <= cfg.bodyReadDeadline(classInference) {
		t.Fatalf("upload deadline %v should exceed the inference one", got)
	}
}

// The deadline must bound the REQUEST only — bounding the response is what
// would truncate SSE, which is why the write deadline stays zero.
func TestBodyReadDeadline_DoesNotTouchWriteTimeout(t *testing.T) {
	if got := (Config{}.normalize()).WriteTimeout; got != 0 {
		t.Fatalf("WriteTimeout became %v; a response deadline truncates streams", got)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	readDeadline time.Time
}

func (r *deadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.readDeadline = deadline
	return nil
}

func TestCredentialCacheWriterPreservesResponseController(t *testing.T) {
	base := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(base)
	wrapped := &credentialCacheWriter{ResponseWriter: c.Writer}
	want := time.Unix(1700000000, 123)
	if err := http.NewResponseController(wrapped).SetReadDeadline(want); err != nil {
		t.Fatalf("SetReadDeadline through credential cache writer: %v", err)
	}
	if !base.readDeadline.Equal(want) {
		t.Fatalf("wrapped writer deadline = %v, want %v", base.readDeadline, want)
	}
}
