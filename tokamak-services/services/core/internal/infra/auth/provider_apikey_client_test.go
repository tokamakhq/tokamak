package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tokamak/contract/utils/crypto"
	"tokamak/core/internal/config"
)

const testModelProviderSecret = "test-model-provider-secret"

func newTestClient(serverURL string) *ProviderAPIKeyClient {
	return NewProviderAPIKeyClient(&config.Config{
		AuthServiceURL:      serverURL,
		AuthServiceToken:    "test-token",
		ModelProviderSecret: testModelProviderSecret,
	})
}

func TestStoreProviderAPIKey_SendsAuthenticatedPutRequest(t *testing.T) {
	var gotMethod, gotAuth, gotPath, gotQuery, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := newTestClient(srv.URL).StoreProviderAPIKey(context.Background(), SystemOrgID, "prov_abc", "sk-secret"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("authorization = %q, want Bearer test-token", gotAuth)
	}
	if gotPath != "/api/auth/internal/providers/prov_abc/api-key" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "org_id=1" {
		t.Errorf("query = %q, want org_id=1", gotQuery)
	}
	if !strings.Contains(gotBody, "sk-secret") {
		t.Errorf("body = %q, want it to contain the api key", gotBody)
	}
}

func TestStoreProviderAPIKey_ErrorStatusReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	if err := newTestClient(srv.URL).StoreProviderAPIKey(context.Background(), SystemOrgID, "prov_abc", "sk-secret"); err == nil {
		t.Fatal("expected error on 500 response, got nil")
	}
}

func TestStoreProviderAPIKey_NotConfiguredReturnsError(t *testing.T) {
	c := NewProviderAPIKeyClient(&config.Config{}) // no URL/token
	if err := c.StoreProviderAPIKey(context.Background(), SystemOrgID, "prov_abc", "sk-secret"); err == nil {
		t.Fatal("expected error when auth service is not configured, got nil")
	}
}

func TestGetProviderAPIKey_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_key":"sk-from-auth"}`))
	}))
	defer srv.Close()

	key, found, err := newTestClient(srv.URL).GetProviderAPIKey(context.Background(), SystemOrgID, "prov_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if key != "sk-from-auth" {
		t.Errorf("key = %q, want sk-from-auth", key)
	}
}

func TestGetProviderAPIKey_NotFoundIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	key, found, err := newTestClient(srv.URL).GetProviderAPIKey(context.Background(), SystemOrgID, "prov_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found {
		t.Error("found = true, want false on 404")
	}
	if key != "" {
		t.Errorf("key = %q, want empty", key)
	}
}

func TestGetProviderAPIKey_ServerErrorReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	if _, _, err := newTestClient(srv.URL).GetProviderAPIKey(context.Background(), SystemOrgID, "prov_abc"); err == nil {
		t.Fatal("expected error on 502 response, got nil")
	}
}

func TestDeleteProviderAPIKey_SuccessAndNotFound(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				t.Errorf("method = %q, want DELETE", r.Method)
			}
			w.WriteHeader(status)
		}))
		if err := newTestClient(srv.URL).DeleteProviderAPIKey(context.Background(), SystemOrgID, "prov_abc"); err != nil {
			t.Errorf("status %d: unexpected error: %v", status, err)
		}
		srv.Close()
	}
}

func TestDeleteProviderAPIKey_ServerErrorReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	if err := newTestClient(srv.URL).DeleteProviderAPIKey(context.Background(), SystemOrgID, "prov_abc"); err == nil {
		t.Fatal("expected error on 500 response, got nil")
	}
}

func TestResolveAPIKey_EmptyReturnsEmpty(t *testing.T) {
	key, err := newTestClient("http://unused").ResolveAPIKey(context.Background(), "", "prov_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "" {
		t.Errorf("key = %q, want empty", key)
	}
}

func TestResolveAPIKey_MarkerFetchesFromAuthService(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"api_key":"sk-from-auth"}`))
	}))
	defer srv.Close()

	key, err := newTestClient(srv.URL).ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "sk-from-auth" {
		t.Errorf("key = %q, want sk-from-auth", key)
	}
}

func TestResolveAPIKey_MarkerNotFoundReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if _, err := newTestClient(srv.URL).ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err == nil {
		t.Fatal("expected error when marker is set but auth service has no key, got nil")
	}
}

func TestResolveAPIKey_LegacyCiphertextDecryptsLocally(t *testing.T) {
	ciphertext, err := crypto.EncryptString(testModelProviderSecret, "sk-legacy")
	if err != nil {
		t.Fatalf("failed to encrypt fixture: %v", err)
	}

	// No auth service should be contacted for legacy keys.
	key, err := newTestClient("http://unused").ResolveAPIKey(context.Background(), ciphertext, "prov_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "sk-legacy" {
		t.Errorf("key = %q, want sk-legacy", key)
	}
}

func TestResolveAPIKey_LegacyWithoutSecretReturnsError(t *testing.T) {
	c := NewProviderAPIKeyClient(&config.Config{AuthServiceURL: "http://unused", AuthServiceToken: "t"}) // no ModelProviderSecret
	if _, err := c.ResolveAPIKey(context.Background(), "some-ciphertext", "prov_abc"); err == nil {
		t.Fatal("expected error when model provider secret is not configured, got nil")
	}
}

func TestAPIKeyEndpoint_EncodesProviderID(t *testing.T) {
	var escapedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escapedPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"api_key":"k"}`))
	}))
	defer srv.Close()

	// A provider ID with path-special characters must not break routing.
	if _, _, err := newTestClient(srv.URL).GetProviderAPIKey(context.Background(), SystemOrgID, "weird/id with space"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(escapedPath, "weird%2Fid%20with%20space") {
		t.Errorf("escaped path = %q, want it to contain the URL-encoded provider id", escapedPath)
	}
}

func TestResolveAPIKey_CacheHitAvoidsSecondHTTPCall(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"api_key":"sk-cached"}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	for i := 0; i < 3; i++ {
		key, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc")
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if key != "sk-cached" {
			t.Fatalf("call %d: key = %q, want sk-cached", i, key)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("auth service hits = %d, want 1 (subsequent reads served from cache)", got)
	}
}

func TestResolveAPIKey_CacheExpiryTriggersRefetch(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"api_key":"sk-cached"}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	clock := time.Unix(1_000_000, 0)
	c.cache.now = func() time.Time { return clock }

	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("first call: unexpected error: %v", err)
	}
	// Still within the TTL window: served from cache, no new request.
	clock = clock.Add(apiKeyCacheTTL - time.Second)
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("within-ttl call: unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("hits before expiry = %d, want 1", got)
	}
	// Past the TTL: the entry is stale, so the auth service is queried again.
	clock = clock.Add(2 * time.Second)
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("post-ttl call: unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Errorf("hits after expiry = %d, want 2 (refetch)", got)
	}
}

func TestStoreProviderAPIKey_InvalidatesCache(t *testing.T) {
	var getHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			atomic.AddInt32(&getHits, 1)
			_, _ = w.Write([]byte(`{"api_key":"sk-v1"}`))
		case http.MethodPut:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("initial resolve: %v", err)
	}
	if err := c.StoreProviderAPIKey(context.Background(), SystemOrgID, "prov_abc", "sk-v2"); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("resolve after store: %v", err)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Errorf("GET hits = %d, want 2 (store should have invalidated the cache)", got)
	}
}

func TestDeleteProviderAPIKey_InvalidatesCache(t *testing.T) {
	var (
		getHits   int32
		mu        sync.Mutex
		keyExists = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			atomic.AddInt32(&getHits, 1)
			mu.Lock()
			exists := keyExists
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"api_key":"sk-v1"}`))
		case http.MethodDelete:
			mu.Lock()
			keyExists = false
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err != nil {
		t.Fatalf("initial resolve: %v", err)
	}
	if err := c.DeleteProviderAPIKey(context.Background(), SystemOrgID, "prov_abc"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// After delete the cached entry must be gone, so this re-queries the auth
	// service, which now reports the key as absent.
	if _, err := c.ResolveAPIKey(context.Background(), AuthServiceKeyMarker, "prov_abc"); err == nil {
		t.Fatal("resolve after delete: expected not-found error, got nil")
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Errorf("GET hits = %d, want 2 (delete should have invalidated the cache)", got)
	}
}
