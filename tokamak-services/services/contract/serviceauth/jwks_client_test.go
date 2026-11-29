package serviceauth_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/serviceauth"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// validJWKSDocument produces a JWKS document with one Ed25519 key and
// returns it as both the bytes and the parsed kid/pub.
func validJWKSDocument(t *testing.T) (string, string, ed25519.PublicKey) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	kid := "k1"
	doc := fmt.Sprintf(`{"keys":[{"kid":%q,"kty":"OKP","crv":"Ed25519","alg":"EdDSA","use":"sig","x":%q}]}`, kid, b64(pub))
	return doc, kid, pub
}

func TestJWKSClient_PublicKey_HappyPath(t *testing.T) {
	doc, kid, pub := validJWKSDocument(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(doc))
	}))
	defer ts.Close()

	c, err := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	got, err := c.PublicKey(kid)
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	if !pub.Equal(got) {
		t.Fatalf("returned key does not match published key")
	}
}

func TestJWKSClient_PublicKey_SurfacesRefreshError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()

	c, err := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	_, err = c.PublicKey("anything")
	if err == nil {
		t.Fatalf("expected error when JWKS endpoint returns 500")
	}
	if !errors.Is(err, pkgdelegation.ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey wrap, got %v", err)
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected underlying status 500 surfaced, got %v", err)
	}
}

func TestJWKSClient_Refresh_RejectsOversizeBody(t *testing.T) {
	// Serve >1 MiB of garbage to trigger the LimitReader cap.
	huge := strings.Repeat("x", (1<<20)+16)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(huge))
	}))
	defer ts.Close()

	c, err := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := c.Refresh(t.Context()); err == nil {
		t.Fatalf("expected oversize body to be rejected")
	}
}

func TestJWKSClient_ConcurrentRefreshCoalesces(t *testing.T) {
	doc, _, _ := validJWKSDocument(t)
	var hits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		time.Sleep(20 * time.Millisecond) // slow enough to overlap callers
		_, _ = w.Write([]byte(doc))
	}))
	defer ts.Close()

	c, err := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	const goroutines = 20
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = c.Refresh(t.Context())
		}()
	}
	wg.Wait()

	// Without coalescing each goroutine would hit the server; with the
	// refreshMu serialization the first call populates the cache and the
	// rest short-circuit. We accept up to 2 hits to be robust against
	// scheduler races at the boundary of the time window.
	if got := atomic.LoadInt32(&hits); got > 2 {
		t.Fatalf("expected concurrent refreshes to coalesce (≤2 hits), got %d", got)
	}
}

func TestJWKSClient_RejectsEmptyKeySet(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer ts.Close()

	c, err := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := c.Refresh(t.Context()); err == nil {
		t.Fatalf("expected empty key set to be rejected")
	}
}

func TestJWKSClient_LastRefreshAge(t *testing.T) {
	doc, _, _ := validJWKSDocument(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(doc))
	}))
	defer ts.Close()

	c, _ := serviceauth.NewJWKSClient(ts.URL, time.Minute, nil)
	if got := c.LastRefreshAge(); got != -1 {
		t.Fatalf("expected -1 before first refresh, got %v", got)
	}
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := c.LastRefreshAge(); got < 0 {
		t.Fatalf("expected non-negative age after refresh, got %v", got)
	}
}
