package auth

import (
	"sync"
	"time"
)

const (
	// apiKeyCacheTTL is how long a resolved auth-service key is served from memory
	// before the auth service is queried again. Short enough that key rotations a
	// caller did not make (e.g. via another instance) take effect quickly, long
	// enough to spare the auth service a round-trip on every inference call.
	apiKeyCacheTTL = 60 * time.Second

	// apiKeyCacheMaxEntries bounds the cache so a large or adversarial number of
	// distinct providers cannot grow it without limit.
	apiKeyCacheMaxEntries = 1024
)

// cachedAPIKey is a single cache entry: the resolved key and when it expires.
type cachedAPIKey struct {
	value     string
	expiresAt time.Time
}

// apiKeyCache is a small, thread-safe, TTL-bounded cache for resolved provider
// API keys. It is intentionally tiny — get/set/delete plus size-bounded eviction.
//
// Note on consistency: each ProviderAPIKeyClient owns its own cache, and several
// services (the two InferenceProviders, DocumentOCRService) each
// build their own client. Store/Delete invalidate only the calling client's cache,
// so after a key rotation the other clients may serve the previous key until their
// entries expire (≤ apiKeyCacheTTL). This eventual-consistency window is acceptable
// for rotation; inject a single shared client if strict immediacy is ever required.
type apiKeyCache struct {
	mu      sync.RWMutex
	entries map[string]cachedAPIKey
	ttl     time.Duration
	maxSize int
	now     func() time.Time // injectable for tests; defaults to time.Now
}

// newAPIKeyCache builds a cache with the given TTL and maximum entry count.
func newAPIKeyCache(ttl time.Duration, maxSize int) *apiKeyCache {
	return &apiKeyCache{
		entries: make(map[string]cachedAPIKey),
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
	}
}

// get returns the cached value for key when present and unexpired. Expired entries
// are evicted lazily. A nil receiver is treated as an empty cache (always a miss).
func (c *apiKeyCache) get(key string) (string, bool) {
	if c == nil {
		return "", false
	}

	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return "", false
	}

	if c.expired(entry) {
		c.mu.Lock()
		// Re-check under the write lock so we never drop an entry a concurrent
		// set() just refreshed.
		if cur, still := c.entries[key]; still && c.expired(cur) {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		return "", false
	}

	return entry.value, true
}

// set stores value under key with a fresh TTL, evicting if the cache is full.
func (c *apiKeyCache) set(key, value string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxSize {
		c.evictLocked()
	}
	c.entries[key] = cachedAPIKey{value: value, expiresAt: c.now().Add(c.ttl)}
}

// delete removes any cached value for key. Used to invalidate immediately on
// store/delete so rotations and removals are never served stale.
func (c *apiKeyCache) delete(key string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *apiKeyCache) expired(entry cachedAPIKey) bool {
	return !c.now().Before(entry.expiresAt)
}

// evictLocked frees space. The caller must hold the write lock. It first drops all
// expired entries; if the cache is still at capacity it removes the entry with the
// earliest expiry. O(n) over a cap-bounded map.
func (c *apiKeyCache) evictLocked() {
	for k, entry := range c.entries {
		if c.expired(entry) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.maxSize {
		return
	}

	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, entry := range c.entries {
		if first || entry.expiresAt.Before(oldestExp) {
			oldestKey, oldestExp, first = k, entry.expiresAt, false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}
