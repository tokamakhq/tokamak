package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/authz"
)

// errAuthRejected marks definitive auth-service rejections — HTTP 4xx other
// than 429. Those are answers ("unknown principal", "bad credential"), not
// outages, so the degraded-mode stale fallback must not mask them with old
// grants. 5xx, network failures, and 429 stay eligible for the fallback.
var errAuthRejected = errors.New("auth service rejected the request")

// classifyAuthStatus wraps a non-200 response in errAuthRejected when the
// status is a definitive rejection.
func classifyAuthStatus(statusCode int, err error) error {
	if statusCode >= 400 && statusCode < 500 && statusCode != http.StatusTooManyRequests {
		return fmt.Errorf("%w: %w", errAuthRejected, err)
	}
	return err
}

// AccessClient implements authz.AccessReader against the auth service's
// principal-scopes endpoint, with an in-memory cache keyed by
// (user, scope kind, permission) and validated by rbac_version.
//
// Freshness contract: every delegation JWT carries the rbac_version current
// at mint time. Callers pass it as minVersion; a cached answer computed at
// or above that version is exact (grants can only have changed by bumping
// the version). A short TTL bounds staleness for callers without a version
// (background jobs).
type AccessClient struct {
	authServiceURL   string
	authServiceToken string
	httpClient       *http.Client
	ttl              time.Duration

	mu        sync.RWMutex
	cache     map[string]cachedAccess
	snapshots map[uint]cachedSnapshot
	group     singleflight.Group
}

type cachedAccess struct {
	access    authz.ScopeAccess
	fetchedAt time.Time
}

type cachedSnapshot struct {
	snapshot  authz.PermissionSnapshot
	fetchedAt time.Time
}

// Cache caps. Entries are tiny (a permission key plus a scope-id set), so
// the caps are generous; they exist to bound a long-running process serving
// many principals, where the maps would otherwise grow monotonically.
const (
	maxAccessEntries   = 8192
	maxSnapshotEntries = 4096
)

// pruneAccessLocked bounds the access cache. Call with mu held after an
// insert. Entries idle past 4×TTL go first; if the map is still over cap,
// the oldest-fetched entry goes. Evicted entries are refetched on next use —
// the stale-on-error fallback only weakens for principals idle long enough
// to be evicted, which is the memory bound doing its job.
func (c *AccessClient) pruneAccessLocked(now time.Time) {
	if len(c.cache) <= maxAccessEntries {
		return
	}
	cutoff := now.Add(-4 * c.ttl)
	for k, e := range c.cache {
		if e.fetchedAt.Before(cutoff) {
			delete(c.cache, k)
		}
	}
	for len(c.cache) > maxAccessEntries {
		oldestKey := ""
		var oldest time.Time
		for k, e := range c.cache {
			if oldestKey == "" || e.fetchedAt.Before(oldest) {
				oldestKey, oldest = k, e.fetchedAt
			}
		}
		delete(c.cache, oldestKey)
	}
}

// pruneSnapshotsLocked bounds the snapshot cache; same policy as
// pruneAccessLocked.
func (c *AccessClient) pruneSnapshotsLocked(now time.Time) {
	if len(c.snapshots) <= maxSnapshotEntries {
		return
	}
	cutoff := now.Add(-4 * c.ttl)
	for k, e := range c.snapshots {
		if e.fetchedAt.Before(cutoff) {
			delete(c.snapshots, k)
		}
	}
	for len(c.snapshots) > maxSnapshotEntries {
		oldestKey := uint(0)
		var oldest time.Time
		first := true
		for k, e := range c.snapshots {
			if first || e.fetchedAt.Before(oldest) {
				oldestKey, oldest, first = k, e.fetchedAt, false
			}
		}
		delete(c.snapshots, oldestKey)
	}
}

var _ authz.AccessReader = (*AccessClient)(nil)

func NewAccessClient(cfg *config.Config) *AccessClient {
	authURL, authToken := "", ""
	if cfg != nil {
		authURL = cfg.AuthServiceURL
		authToken = cfg.AuthServiceToken
	}
	return &AccessClient{
		authServiceURL:   strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken: strings.TrimSpace(authToken),
		httpClient:       &http.Client{Timeout: 10 * time.Second},
		ttl:              30 * time.Second,
		cache:            map[string]cachedAccess{},
		snapshots:        map[uint]cachedSnapshot{},
	}
}

// ScopeAccess resolves the principal's standing for (scopeKind, permission),
// serving from cache when the cached answer is at least minVersion fresh
// (or within the TTL when minVersion is 0).
func (c *AccessClient) ScopeAccess(ctx context.Context, userID uint, scopeKind, permission string, minVersion int64) (authz.ScopeAccess, error) {
	if c == nil || userID == 0 {
		return authz.ScopeAccess{}, fmt.Errorf("authz access client: invalid principal")
	}
	key := fmt.Sprintf("%d|%s|%s", userID, scopeKind, permission)

	if access, ok := c.cached(key, minVersion); ok {
		return access, nil
	}

	value, err, _ := c.group.Do(key, func() (any, error) {
		// Re-check under the flight: a concurrent fetch may have satisfied us.
		if access, ok := c.cached(key, minVersion); ok {
			return access, nil
		}
		access, err := c.fetch(ctx, userID, scopeKind, permission)
		if err != nil {
			return authz.ScopeAccess{}, err
		}
		c.mu.Lock()
		now := time.Now()
		c.cache[key] = cachedAccess{access: access, fetchedAt: now}
		c.pruneAccessLocked(now)
		c.mu.Unlock()
		return access, nil
	})
	if err != nil {
		// Fail-degraded: serve a stale cached answer (even below minVersion)
		// rather than denying every row when auth is briefly unreachable.
		// Staleness is bounded by the last successful fetch; permission
		// REVOCATIONS may take effect up to that staleness late, grants are
		// never invented. Definitive 4xx rejections are NOT outages and
		// propagate instead — stale grants must not mask a revoked
		// credential or an unknown principal.
		if !errors.Is(err, errAuthRejected) {
			if access, ok := c.cachedAnyVersion(key); ok {
				return access, nil
			}
		}
		return authz.ScopeAccess{}, err
	}
	return value.(authz.ScopeAccess), nil
}

func (c *AccessClient) cached(key string, minVersion int64) (authz.ScopeAccess, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.cache[key]
	if !ok {
		return authz.ScopeAccess{}, false
	}
	if minVersion > 0 {
		if entry.access.Version >= minVersion {
			return entry.access, true
		}
		return authz.ScopeAccess{}, false
	}
	if time.Since(entry.fetchedAt) <= c.ttl {
		return entry.access, true
	}
	return authz.ScopeAccess{}, false
}

func (c *AccessClient) cachedAnyVersion(key string) (authz.ScopeAccess, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.cache[key]
	return entry.access, ok
}

// principalScopesResponse mirrors auth's wire shape.
type principalScopesResponse struct {
	ScopeIDs      []uint `json:"scope_ids"`
	AdminOrgIDs   []uint `json:"admin_org_ids"`
	PlatformAdmin bool   `json:"platform_admin"`
	RBACVersion   int64  `json:"rbac_version"`
}

func (c *AccessClient) fetch(ctx context.Context, userID uint, scopeKind, permission string) (authz.ScopeAccess, error) {
	if c.authServiceURL == "" || c.authServiceToken == "" {
		return authz.ScopeAccess{}, fmt.Errorf("authz access client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/principals/%d/scopes?kind=%s&permission=%s",
		c.authServiceURL, userID, url.QueryEscape(scopeKind), url.QueryEscape(permission))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return authz.ScopeAccess{}, fmt.Errorf("build principal scopes request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return authz.ScopeAccess{}, fmt.Errorf("principal scopes request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return authz.ScopeAccess{}, classifyAuthStatus(resp.StatusCode,
			fmt.Errorf("principal scopes returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b))))
	}
	var payload principalScopesResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return authz.ScopeAccess{}, fmt.Errorf("decode principal scopes: %w", err)
	}

	access := authz.ScopeAccess{
		ScopeIDs:      make(map[uint]bool, len(payload.ScopeIDs)),
		AdminOrgIDs:   make(map[uint]bool, len(payload.AdminOrgIDs)),
		PlatformAdmin: payload.PlatformAdmin,
		Version:       payload.RBACVersion,
	}
	for _, id := range payload.ScopeIDs {
		access.ScopeIDs[id] = true
	}
	for _, id := range payload.AdminOrgIDs {
		access.AdminOrgIDs[id] = true
	}
	return access, nil
}

// PermissionSnapshot resolves the principal's full permission snapshot,
// serving from cache when the cached answer is at least minVersion fresh
// (or within the TTL when minVersion is 0). Same freshness + degraded-mode
// contract as ScopeAccess: singleflight collapses concurrent fetches and a
// stale cached snapshot is served when auth is briefly unreachable.
func (c *AccessClient) PermissionSnapshot(ctx context.Context, userID uint, minVersion int64) (authz.PermissionSnapshot, error) {
	if c == nil || userID == 0 {
		return authz.PermissionSnapshot{}, fmt.Errorf("authz access client: invalid principal")
	}

	if snap, ok := c.cachedSnapshot(userID, minVersion); ok {
		return snap, nil
	}

	// "snapshot|<id>" cannot collide with the ScopeAccess keys, whose
	// first segment is always the numeric user id.
	key := fmt.Sprintf("snapshot|%d", userID)
	value, err, _ := c.group.Do(key, func() (any, error) {
		// Re-check under the flight: a concurrent fetch may have satisfied us.
		if snap, ok := c.cachedSnapshot(userID, minVersion); ok {
			return snap, nil
		}
		snap, err := c.fetchSnapshot(ctx, userID)
		if err != nil {
			return authz.PermissionSnapshot{}, err
		}
		c.mu.Lock()
		now := time.Now()
		c.snapshots[userID] = cachedSnapshot{snapshot: snap, fetchedAt: now}
		c.pruneSnapshotsLocked(now)
		c.mu.Unlock()
		return snap, nil
	})
	if err != nil {
		// Fail-degraded: serve a stale cached answer (even below minVersion)
		// rather than denying every check when auth is briefly unreachable.
		// Staleness is bounded by the last successful fetch; permission
		// REVOCATIONS may take effect up to that staleness late, grants are
		// never invented. Definitive 4xx rejections are NOT outages and
		// propagate instead — stale grants must not mask a revoked
		// credential or an unknown principal.
		if !errors.Is(err, errAuthRejected) {
			if snap, ok := c.cachedSnapshotAnyVersion(userID); ok {
				return snap, nil
			}
		}
		return authz.PermissionSnapshot{}, err
	}
	return value.(authz.PermissionSnapshot), nil
}

func (c *AccessClient) cachedSnapshot(userID uint, minVersion int64) (authz.PermissionSnapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.snapshots[userID]
	if !ok {
		return authz.PermissionSnapshot{}, false
	}
	if minVersion > 0 {
		if entry.snapshot.Version >= minVersion {
			return entry.snapshot, true
		}
		return authz.PermissionSnapshot{}, false
	}
	if time.Since(entry.fetchedAt) <= c.ttl {
		return entry.snapshot, true
	}
	return authz.PermissionSnapshot{}, false
}

func (c *AccessClient) cachedSnapshotAnyVersion(userID uint) (authz.PermissionSnapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.snapshots[userID]
	return entry.snapshot, ok
}

// permissionSnapshotResponse mirrors auth's wire shape for
// GET /api/auth/internal/principals/{userId}/permission-snapshot.
type permissionSnapshotResponse struct {
	UserID      uint                       `json:"user_id"`
	Permissions map[string]map[string]bool `json:"permissions"`
	Version     int64                      `json:"version"`
}

func (c *AccessClient) fetchSnapshot(ctx context.Context, userID uint) (authz.PermissionSnapshot, error) {
	if c.authServiceURL == "" || c.authServiceToken == "" {
		return authz.PermissionSnapshot{}, fmt.Errorf("authz access client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/principals/%d/permission-snapshot", c.authServiceURL, userID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return authz.PermissionSnapshot{}, fmt.Errorf("build permission snapshot request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return authz.PermissionSnapshot{}, fmt.Errorf("permission snapshot request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return authz.PermissionSnapshot{}, classifyAuthStatus(resp.StatusCode,
			fmt.Errorf("permission snapshot returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b))))
	}
	var payload permissionSnapshotResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return authz.PermissionSnapshot{}, fmt.Errorf("decode permission snapshot: %w", err)
	}

	permissions := payload.Permissions
	if permissions == nil {
		// Auth serves the zero snapshot (permissions: null) for principals
		// with no grants; normalize so callers can index without nil checks.
		permissions = map[string]map[string]bool{}
	}
	return authz.PermissionSnapshot{
		// The requested principal, not payload.UserID: the zero snapshot
		// auth serves for grantless principals carries user_id 0.
		UserID:      userID,
		Permissions: permissions,
		Version:     payload.Version,
	}, nil
}
