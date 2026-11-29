package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestInviteChecker_ApprovedAndHeaders(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer svc-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer svc-token")
		}
		if got := r.URL.Path; got != "/api/auth/internal/invites/approved" {
			t.Errorf("path = %q", got)
		}
		if got := r.URL.Query().Get("email"); got != "user@gmail.com" {
			t.Errorf("email query = %q, want lowercased user@gmail.com", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"approved":true}`))
	}))
	defer srv.Close()

	ic := NewInviteChecker(srv.URL, "svc-token")
	// Mixed-case input must be normalized before the call.
	if !ic.HasApprovedInvite(context.Background(), "User@Gmail.com") {
		t.Fatal("expected approved=true")
	}
	// Second call within TTL is served from cache (no extra HTTP hit).
	if !ic.HasApprovedInvite(context.Background(), "user@gmail.com") {
		t.Fatal("expected cached approved=true")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("auth called %d times, want 1 (cache miss then hit)", n)
	}
}

func TestInviteChecker_NotApproved(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"approved":false}`))
	}))
	defer srv.Close()

	ic := NewInviteChecker(srv.URL, "svc-token")
	if ic.HasApprovedInvite(context.Background(), "nope@gmail.com") {
		t.Fatal("expected approved=false")
	}
	if ic.HasApprovedInvite(context.Background(), "nope@gmail.com") {
		t.Fatal("expected approved=false on second lookup")
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("auth called %d times, want 2 (negative results are not cached)", n)
	}
}

func TestInviteChecker_FailsClosed(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"5xx":          func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"403":          func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"garbage body": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`not json`)) },
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			ic := NewInviteChecker(srv.URL, "svc-token")
			if ic.HasApprovedInvite(context.Background(), "user@gmail.com") {
				t.Fatal("expected fail-closed (false) on auth error")
			}
		})
	}
}

func TestInviteChecker_EmptyEmailAndUnconfigured(t *testing.T) {
	ic := NewInviteChecker("https://auth.example", "svc-token")
	if ic.HasApprovedInvite(context.Background(), "   ") {
		t.Fatal("blank email must not be approved (and must not hit auth)")
	}

	// No URL/token configured → fail closed without panicking.
	unset := NewInviteChecker("", "")
	if unset.HasApprovedInvite(context.Background(), "user@gmail.com") {
		t.Fatal("unconfigured checker must fail closed")
	}

	var nilChecker *InviteChecker
	if nilChecker.HasApprovedInvite(context.Background(), "user@gmail.com") {
		t.Fatal("nil checker must fail closed")
	}
}
