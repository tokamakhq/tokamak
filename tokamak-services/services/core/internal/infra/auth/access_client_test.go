package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/core/internal/config"
)

func newFakeAuth(t *testing.T, hits *atomic.Int64, version *atomic.Int64, scopeIDs func() []uint) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"scope_ids":      scopeIDs(),
			"admin_org_ids":  []uint{},
			"platform_admin": false,
			"rbac_version":   version.Load(),
		})
	}))
}

func newTestAccessClient(serverURL string) *AccessClient {
	return NewAccessClient(&config.Config{AuthServiceURL: serverURL, AuthServiceToken: "svc-token"})
}

// TestAccessClient_VersionKeyedCache pins the freshness contract: an answer
// computed at version >= minVersion is served from cache without a network
// hop; a higher minVersion (newer delegation JWT after a grant) forces a
// refetch.
func TestAccessClient_VersionKeyedCache(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(7)
	scopes := atomic.Value{}
	scopes.Store([]uint{10, 11})
	server := newFakeAuth(t, &hits, &version, func() []uint { return scopes.Load().([]uint) })
	defer server.Close()

	client := newTestAccessClient(server.URL)
	ctx := context.Background()

	access, err := client.ScopeAccess(ctx, 42, "team", "team.board.read", 7)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if !access.ScopeIDs[10] || !access.ScopeIDs[11] || access.Version != 7 {
		t.Fatalf("access = %+v, want teams 10,11 at version 7", access)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Same version: cache hit, no network.
	if _, err := client.ScopeAccess(ctx, 42, "team", "team.board.read", 7); err != nil {
		t.Fatalf("cached read: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after cached read = %d, want 1", hits.Load())
	}

	// A grant happened: auth version moves to 8, a fresh delegation JWT
	// carries minVersion 8 -> the client must refetch.
	version.Store(8)
	scopes.Store([]uint{10, 11, 12})
	access, err = client.ScopeAccess(ctx, 42, "team", "team.board.read", 8)
	if err != nil {
		t.Fatalf("refetch: %v", err)
	}
	if !access.ScopeIDs[12] || access.Version != 8 {
		t.Fatalf("access after refetch = %+v, want team 12 visible at version 8", access)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after version bump = %d, want 2", hits.Load())
	}
}

// TestAccessClient_StaleOnError pins the degraded mode: when auth is down,
// a previously cached answer is served (bounded staleness) instead of
// denying every row.
func TestAccessClient_StaleOnError(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(3)
	server := newFakeAuth(t, &hits, &version, func() []uint { return []uint{5} })

	client := newTestAccessClient(server.URL)
	ctx := context.Background()
	if _, err := client.ScopeAccess(ctx, 9, "team", "team.view", 3); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	server.Close() // auth goes down

	access, err := client.ScopeAccess(ctx, 9, "team", "team.view", 99)
	if err != nil {
		t.Fatalf("stale-on-error should serve the cached answer, got %v", err)
	}
	if !access.ScopeIDs[5] {
		t.Fatalf("stale access = %+v, want cached team 5", access)
	}

	// A cold key with auth down is a real error.
	if _, err := client.ScopeAccess(ctx, 1000, "team", "team.view", 1); err == nil {
		t.Fatalf("cold key with auth down must error")
	}
}

func newFakeAuthSnapshot(t *testing.T, hits *atomic.Int64, version *atomic.Int64, permissions func() map[string]map[string]bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/permission-snapshot") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_id":     42,
			"permissions": permissions(),
			"version":     version.Load(),
		})
	}))
}

// TestAccessClient_PermissionSnapshotVersionKeyedCache pins the freshness
// contract for the full-snapshot read: an answer computed at version >=
// minVersion is served from cache without a network hop; a higher
// minVersion (newer delegation JWT after a grant) forces a refetch.
func TestAccessClient_PermissionSnapshotVersionKeyedCache(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(7)
	perms := atomic.Value{}
	perms.Store(map[string]map[string]bool{
		"team:10": {"team.board.read": true},
	})
	server := newFakeAuthSnapshot(t, &hits, &version, func() map[string]map[string]bool {
		return perms.Load().(map[string]map[string]bool)
	})
	defer server.Close()

	client := newTestAccessClient(server.URL)
	ctx := context.Background()

	snap, err := client.PermissionSnapshot(ctx, 42, 7)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if snap.UserID != 42 || !snap.Permissions["team:10"]["team.board.read"] || snap.Version != 7 {
		t.Fatalf("snapshot = %+v, want team:10 board.read at version 7", snap)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Same version: cache hit, no network.
	if _, err := client.PermissionSnapshot(ctx, 42, 7); err != nil {
		t.Fatalf("cached read: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after cached read = %d, want 1", hits.Load())
	}

	// A grant happened: auth version moves to 8, a fresh delegation JWT
	// carries minVersion 8 -> the client must refetch.
	version.Store(8)
	perms.Store(map[string]map[string]bool{
		"team:10": {"team.board.read": true},
		"team:12": {"team.board.read": true},
	})
	snap, err = client.PermissionSnapshot(ctx, 42, 8)
	if err != nil {
		t.Fatalf("refetch: %v", err)
	}
	if !snap.Permissions["team:12"]["team.board.read"] || snap.Version != 8 {
		t.Fatalf("snapshot after refetch = %+v, want team 12 visible at version 8", snap)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after version bump = %d, want 2", hits.Load())
	}
}

// TestAccessClient_PermissionSnapshotStaleOnError pins the degraded mode:
// when auth is down, a previously cached snapshot is served (bounded
// staleness) instead of denying every check.
func TestAccessClient_PermissionSnapshotStaleOnError(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(3)
	server := newFakeAuthSnapshot(t, &hits, &version, func() map[string]map[string]bool {
		return map[string]map[string]bool{"team:5": {"team.view": true}}
	})

	client := newTestAccessClient(server.URL)
	ctx := context.Background()
	if _, err := client.PermissionSnapshot(ctx, 9, 3); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	server.Close() // auth goes down

	snap, err := client.PermissionSnapshot(ctx, 9, 99)
	if err != nil {
		t.Fatalf("stale-on-error should serve the cached snapshot, got %v", err)
	}
	if !snap.Permissions["team:5"]["team.view"] {
		t.Fatalf("stale snapshot = %+v, want cached team:5 team.view", snap)
	}

	// A cold principal with auth down is a real error.
	if _, err := client.PermissionSnapshot(ctx, 1000, 1); err == nil {
		t.Fatalf("cold principal with auth down must error")
	}
}

// TestAccessClient_PermissionSnapshotNormalizesEmpty pins the zero-grant
// shape: auth serves {"user_id":0,"permissions":null} for principals with
// no grants; the client must hand back an indexable empty map stamped with
// the requested principal.
func TestAccessClient_PermissionSnapshotNormalizesEmpty(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(4)
	server := newFakeAuthSnapshot(t, &hits, &version, func() map[string]map[string]bool {
		return nil
	})
	defer server.Close()

	client := newTestAccessClient(server.URL)
	snap, err := client.PermissionSnapshot(context.Background(), 42, 4)
	if err != nil {
		t.Fatal(err)
	}
	if snap.UserID != 42 || snap.Permissions == nil || len(snap.Permissions) != 0 {
		t.Fatalf("snapshot = %+v, want user 42 with empty non-nil permissions", snap)
	}
	if snap.Permissions["team:1"]["team.view"] {
		t.Fatal("empty snapshot must not grant anything")
	}
}

// TestScopeAccessAllows pins the expansion helper used by row filters.
func TestScopeAccessAllows(t *testing.T) {
	var hits, version atomic.Int64
	version.Store(1)
	server := newFakeAuth(t, &hits, &version, func() []uint { return []uint{} })
	defer server.Close()

	client := newTestAccessClient(server.URL)
	access, err := client.ScopeAccess(context.Background(), 7, "team", "team.view", 1)
	if err != nil {
		t.Fatal(err)
	}
	if access.Allows(33, 0) {
		t.Fatal("no grants must not allow")
	}
	access.AdminOrgIDs = map[uint]bool{2: true}
	if !access.Allows(33, 2) {
		t.Fatal("org admin must reach teams of their org")
	}
	if access.Allows(33, 3) {
		t.Fatal("org admin must not reach teams of other orgs")
	}
	access.PlatformAdmin = true
	if !access.Allows(99, 0) {
		t.Fatal("platform admin must reach everything")
	}
}

// TestAccessClient_RejectionSkipsStaleFallback pins the degraded-mode
// contract: a definitive 4xx from auth (revoked token, unknown principal)
// propagates instead of being masked by a stale cached answer, while a 5xx
// outage still serves the stale answer.
func TestAccessClient_RejectionSkipsStaleFallback(t *testing.T) {
	var status atomic.Int64
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := int(status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		if strings.Contains(r.URL.Path, "permission-snapshot") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user_id":     7,
				"permissions": map[string]map[string]bool{"team:10": {"team.board.read": true}},
				"version":     5,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"scope_ids":      []uint{10},
			"admin_org_ids":  []uint{},
			"platform_admin": false,
			"rbac_version":   5,
		})
	}))
	defer server.Close()

	client := newTestAccessClient(server.URL)
	ctx := context.Background()

	// Warm both caches at version 5.
	if _, err := client.ScopeAccess(ctx, 7, "team", "team.board.read", 5); err != nil {
		t.Fatalf("warm access fetch: %v", err)
	}
	if _, err := client.PermissionSnapshot(ctx, 7, 5); err != nil {
		t.Fatalf("warm snapshot fetch: %v", err)
	}

	// 4xx with a warm-but-version-stale cache: the rejection propagates.
	status.Store(http.StatusUnauthorized)
	if _, err := client.ScopeAccess(ctx, 7, "team", "team.board.read", 6); err == nil {
		t.Fatalf("access: 4xx rejection must propagate, not serve the stale cache")
	} else if !errors.Is(err, errAuthRejected) {
		t.Fatalf("access: error must wrap errAuthRejected, got %v", err)
	}
	if _, err := client.PermissionSnapshot(ctx, 7, 6); err == nil {
		t.Fatalf("snapshot: 4xx rejection must propagate, not serve the stale cache")
	} else if !errors.Is(err, errAuthRejected) {
		t.Fatalf("snapshot: error must wrap errAuthRejected, got %v", err)
	}

	// 5xx outage: the stale cached answers are served.
	status.Store(http.StatusServiceUnavailable)
	access, err := client.ScopeAccess(ctx, 7, "team", "team.board.read", 6)
	if err != nil {
		t.Fatalf("access: outage must serve the stale answer, got %v", err)
	}
	if !access.ScopeIDs[10] || access.Version != 5 {
		t.Fatalf("access: stale answer = %+v, want scope 10 at version 5", access)
	}
	snap, err := client.PermissionSnapshot(ctx, 7, 6)
	if err != nil {
		t.Fatalf("snapshot: outage must serve the stale answer, got %v", err)
	}
	if !snap.Permissions["team:10"]["team.board.read"] || snap.Version != 5 {
		t.Fatalf("snapshot: stale answer = %+v, want team:10 grant at version 5", snap)
	}
}
