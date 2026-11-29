package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
)

func serveJWKS(t *testing.T, keys map[string]ed25519.PublicKey) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	doc := jwksDocument{}
	for kid, key := range keys {
		doc.Keys = append(doc.Keys, jwksKey{
			Kid: kid,
			Kty: "OKP",
			Crv: "Ed25519",
			Alg: "EdDSA",
			Use: "sig",
			X:   base64.RawURLEncoding.EncodeToString(key),
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	return srv, &hits
}

func TestJWKSClient_FetchAndResolve(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519: %v", err)
	}
	srv, hits := serveJWKS(t, map[string]ed25519.PublicKey{"kid-1": pub})
	defer srv.Close()

	c, err := NewJWKSClient(srv.URL, time.Minute, nil)
	if err != nil {
		t.Fatalf("NewJWKSClient: %v", err)
	}
	got, err := c.PublicKey("kid-1")
	if err != nil {
		t.Fatalf("PublicKey: %v", err)
	}
	if string(got) != string(pub) {
		t.Fatalf("public key mismatch")
	}
	if atomic.LoadInt32(hits) != 1 {
		t.Fatalf("expected 1 fetch, got %d", atomic.LoadInt32(hits))
	}
	// Second call within refresh interval should be served from cache.
	if _, err := c.PublicKey("kid-1"); err != nil {
		t.Fatalf("PublicKey cached: %v", err)
	}
	if atomic.LoadInt32(hits) != 1 {
		t.Fatalf("expected 1 fetch (cached), got %d", atomic.LoadInt32(hits))
	}
}

func TestJWKSClient_UnknownKid(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	srv, _ := serveJWKS(t, map[string]ed25519.PublicKey{"kid-1": pub})
	defer srv.Close()
	c, _ := NewJWKSClient(srv.URL, time.Minute, nil)
	if _, err := c.PublicKey("nope"); !errors.Is(err, pkgdelegation.ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey, got %v", err)
	}
}

func TestJWKSClient_RefreshExplicit(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	srv, hits := serveJWKS(t, map[string]ed25519.PublicKey{"kid-1": pub})
	defer srv.Close()
	c, _ := NewJWKSClient(srv.URL, time.Minute, nil)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if atomic.LoadInt32(hits) != 1 {
		t.Fatalf("hits = %d", atomic.LoadInt32(hits))
	}
}

func TestJWKSClient_FetchFailureFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c, _ := NewJWKSClient(srv.URL, time.Minute, nil)
	if _, err := c.PublicKey("any"); err == nil {
		t.Fatalf("expected error on 500 + empty cache")
	}
}

func TestJWKSClient_StaticKeyResolver(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	r := NewStaticKeyResolver(map[string]ed25519.PublicKey{"kid-x": pub})
	got, err := r.PublicKey("kid-x")
	if err != nil {
		t.Fatalf("PublicKey: %v", err)
	}
	if string(got) != string(pub) {
		t.Fatalf("public key mismatch")
	}
	if _, err := r.PublicKey("nope"); !errors.Is(err, pkgdelegation.ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey, got %v", err)
	}
}

func TestNewJWKSClient_Validation(t *testing.T) {
	if _, err := NewJWKSClient("", time.Minute, nil); err == nil {
		t.Fatalf("expected error on empty URL")
	}
}
