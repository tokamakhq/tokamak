package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestAPIKeyValidatorValidKeyAndCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/auth/validate-api-key" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"615","subject":"uuid-615","email":"ish@example.com","api_key_id":"key-1","api_key_source":"cli","is_system":false}`))
	}))
	defer srv.Close()

	v := NewAPIKeyValidator(srv.URL)
	info, ok, err := v.ValidateAPIKey(context.Background(), "sk_live_abc")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want valid", ok, err)
	}
	if info.UserID != "615" || info.KeyID != "key-1" || info.KeySource != "cli" {
		t.Fatalf("identity not mapped: %+v", info)
	}

	// Second call must be served from cache.
	if _, ok, err := v.ValidateAPIKey(context.Background(), "sk_live_abc"); err != nil || !ok {
		t.Fatalf("cached call: ok=%v err=%v", ok, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("auth hits = %d, want 1 (cache miss leak)", hits.Load())
	}
}

func TestAPIKeyValidatorRejection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	v := NewAPIKeyValidator(srv.URL)
	info, ok, err := v.ValidateAPIKey(context.Background(), "sk_live_bad")
	if err != nil || ok || info != nil {
		t.Fatalf("want clean rejection, got info=%v ok=%v err=%v", info, ok, err)
	}
	// Negative verdicts are cached too.
	if _, ok, err := v.ValidateAPIKey(context.Background(), "sk_live_bad"); err != nil || ok {
		t.Fatalf("cached rejection: ok=%v err=%v", ok, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("auth hits = %d, want 1", hits.Load())
	}
}

func TestAPIKeyValidatorServerErrorIsTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	v := NewAPIKeyValidator(srv.URL)
	if _, _, err := v.ValidateAPIKey(context.Background(), "sk_live_x"); err == nil {
		t.Fatal("5xx must surface as an error so the caller falls back to its local table")
	}
}

func TestAPIKeyValidatorMissingIDIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"email":"x@example.com"}`))
	}))
	defer srv.Close()

	v := NewAPIKeyValidator(srv.URL)
	if _, _, err := v.ValidateAPIKey(context.Background(), "sk_live_x"); err == nil {
		t.Fatal("identity without principal id must not validate")
	}
}
