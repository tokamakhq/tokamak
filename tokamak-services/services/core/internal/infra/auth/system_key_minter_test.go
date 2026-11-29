package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tokamak/core/internal/domain/user"
)

func TestSystemKeyMinterCreatesAuthSystemKey(t *testing.T) {
	var gotAuth string
	var gotPath string
	var gotReq systemKeyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(systemKeyResponse{
			ID:        "key_123",
			Name:      "github-bot-router-alice",
			Prefix:    "sk_live",
			Suffix:    "abcd",
			Source:    "system",
			IsSystem:  true,
			CreatedAt: time.Unix(1, 0).UTC(),
			ExpiresAt: time.Unix(301, 0).UTC(),
			Key:       "sk_live_secret",
		})
	}))
	defer srv.Close()

	minter := NewSystemKeyMinter(srv.URL+"/", "svc_secret")
	key, secret, err := minter.CreateSystemKey(context.Background(), &user.User{ID: 42}, "github-bot-router-alice", 90*time.Second)
	if err != nil {
		t.Fatalf("CreateSystemKey error = %v", err)
	}
	if gotPath != "/api/auth/internal/users/42/system-key" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer svc_secret" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotReq.Name != "github-bot-router-alice" {
		t.Fatalf("name = %q", gotReq.Name)
	}
	if gotReq.ExpiresInSeconds != 90 {
		t.Fatalf("expires_in_seconds = %d", gotReq.ExpiresInSeconds)
	}
	if secret != "sk_live_secret" {
		t.Fatalf("secret = %q", secret)
	}
	if key == nil || key.ID != "key_123" || !key.IsSystem || key.UserID != 42 {
		t.Fatalf("key = %#v", key)
	}
}

func TestSystemKeyMinterRejectsEmptyAuthKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(systemKeyResponse{ID: "key_123"})
	}))
	defer srv.Close()

	minter := NewSystemKeyMinter(srv.URL, "svc_secret")
	_, _, err := minter.CreateSystemKey(context.Background(), &user.User{ID: 42}, "router", time.Minute)
	if err == nil {
		t.Fatal("expected empty key response to error")
	}
}

func TestTTLSecondsRoundsUp(t *testing.T) {
	if got := ttlSeconds(1500 * time.Millisecond); got != 2 {
		t.Fatalf("ttlSeconds = %d, want 2", got)
	}
	if got := ttlSeconds(0); got != 0 {
		t.Fatalf("ttlSeconds(0) = %d, want 0", got)
	}
}
