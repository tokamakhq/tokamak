package model

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The model resolution cache.
//
// Resolving a public model id is a lookup, then an alias lookup on a miss,
// then a provider read for the servable filter. Every generation request pays
// that cost, and so does every request for a model the catalog does not have.
// The catalog is global (providers and provider_models are platform-wide, see
// provider_model_repository.go), so one process-wide cache can hold the answer
// for a short TTL.
//
// What is cached is the answer BEFORE routingcost.Select: the servable
// candidates after alias resolution, or which kind of miss it was. Select
// still runs per request, because it reads the request's own units.
//
// Invalidation is a process-wide catalog version. Every repository write to
// providers, provider_models or model_aliases calls NoteCatalogWrite, and an
// entry cached under an older version is never served. That reaches THIS
// process only: another replica keeps its entries until the TTL runs out, so
// a model an admin adds or re-enables can take up to ResolutionCacheTTL to
// appear there.

// ResolutionCacheTTL bounds how long any replica can serve a resolution
// (found or missing) after the catalog changed somewhere else.
const ResolutionCacheTTL = 30 * time.Second

// resolutionCacheMaxEntries bounds the cache. The key is caller-supplied (any
// string a client puts in `model`), so without a bound a client could grow it
// without limit by asking for a fresh name every time.
const resolutionCacheMaxEntries = 4096

// resolutionCacheMaxKeyBytes is the longest lookup string that is cached. No
// catalog id or alias is near it (aliases are at most MaxModelAliasLength); a
// longer one is resolved every time and never stored.
const resolutionCacheMaxKeyBytes = 512

var catalogVersion atomic.Uint64

// NoteCatalogWrite invalidates every cached resolution in this process. The
// model repositories call it after any write to providers, provider_models,
// model_catalogs or model_aliases.
//
// A write inside a transaction bumps the version when its statement runs, not
// at commit. A lookup that reads between the two can cache the pre-commit
// state; the TTL bounds that, exactly as it bounds another replica's copy.
func NoteCatalogWrite() { catalogVersion.Add(1) }

// CatalogVersion is the current catalog version (see NoteCatalogWrite).
func CatalogVersion() uint64 { return catalogVersion.Load() }

// ResolutionMiss says why a resolution found no servable candidate. The two
// kinds answer different 404 messages, so the cache keeps them apart.
type ResolutionMiss int

const (
	// ResolutionFound: at least one servable candidate.
	ResolutionFound ResolutionMiss = iota
	// ResolutionNoModel: no provider model carries the id, directly or
	// through an alias.
	ResolutionNoModel
	// ResolutionNoActiveProvider: provider models carry it, but none has an
	// active parent provider.
	ResolutionNoActiveProvider
)

// Resolution is the cached answer for one lookup string. Candidates and
// Providers are shared between requests and must be treated as read-only.
type Resolution struct {
	Miss       ResolutionMiss
	Candidates []*ProviderModel
	Providers  map[uint]*Provider
}

// Found reports a resolution with at least one servable candidate.
func (r Resolution) Found() bool { return r.Miss == ResolutionFound && len(r.Candidates) > 0 }

type resolutionKey struct {
	lookup          string
	includeInactive bool
}

type resolutionEntry struct {
	res     Resolution
	version uint64
	expires time.Time
}

// ResolutionCache is the process-wide, short-lived resolution cache. The zero
// value is not usable; use NewResolutionCache. A nil *ResolutionCache caches
// nothing.
type ResolutionCache struct {
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	mu      sync.Mutex
	entries map[resolutionKey]resolutionEntry
}

// NewResolutionCache returns a cache with ResolutionCacheTTL.
func NewResolutionCache() *ResolutionCache {
	return newResolutionCache(ResolutionCacheTTL, resolutionCacheMaxEntries, time.Now)
}

func newResolutionCache(ttl time.Duration, maxEntries int, now func() time.Time) *ResolutionCache {
	return &ResolutionCache{ttl: ttl, maxEntries: maxEntries, now: now, entries: map[resolutionKey]resolutionEntry{}}
}

// NewResolutionCacheForTest builds a cache with a caller-controlled clock and
// size, for tests in other packages.
func NewResolutionCacheForTest(ttl time.Duration, maxEntries int, now func() time.Time) *ResolutionCache {
	return newResolutionCache(ttl, maxEntries, now)
}

// Get returns the cached resolution for lookup, when one is fresh and was
// cached under the current catalog version.
func (c *ResolutionCache) Get(lookup string, includeInactive bool) (Resolution, bool) {
	if c == nil {
		return Resolution{}, false
	}
	key := resolutionKey{lookup: strings.TrimSpace(lookup), includeInactive: includeInactive}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return Resolution{}, false
	}
	if e.version != CatalogVersion() || !c.now().Before(e.expires) {
		delete(c.entries, key)
		return Resolution{}, false
	}
	return e.res, true
}

// Put stores a resolution computed while the catalog was at version. The
// caller reads the version BEFORE its lookups: a write that lands during them
// moves the version on, and the entry is then never served.
func (c *ResolutionCache) Put(lookup string, includeInactive bool, version uint64, res Resolution) {
	if c == nil {
		return
	}
	lookup = strings.TrimSpace(lookup)
	if lookup == "" || len(lookup) > resolutionCacheMaxKeyBytes || version != CatalogVersion() {
		return
	}
	key := resolutionKey{lookup: lookup, includeInactive: includeInactive}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		c.evictLocked()
	}
	c.entries[key] = resolutionEntry{res: res, version: version, expires: c.now().Add(c.ttl)}
}

// evictLocked makes room: expired and stale entries go first; when none is,
// the whole map is dropped. Clearing is crude, but it is O(n) once per n
// inserts and never lets a flood of unknown names pin memory.
func (c *ResolutionCache) evictLocked() {
	now, version := c.now(), CatalogVersion()
	for k, e := range c.entries {
		if e.version != version || !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= c.maxEntries {
		c.entries = make(map[resolutionKey]resolutionEntry, c.maxEntries)
	}
}

// Len is the number of stored entries, fresh or not. For tests.
func (c *ResolutionCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// resolutionMemo is one request's resolutions. The model gate resolves before
// traffic-guard and the dialect handler resolves again after it; the memo makes
// the second read the first one's answer even if the cache entry expired or
// was invalidated in between, so the two can never disagree about a request.
type resolutionMemo struct {
	mu      sync.Mutex
	entries map[resolutionKey]Resolution
}

type resolutionMemoKey struct{}

// WithResolutionMemo returns ctx carrying a per-request resolution memo. A ctx
// that already carries one is returned as is.
func WithResolutionMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(resolutionMemoKey{}).(*resolutionMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, resolutionMemoKey{}, &resolutionMemo{entries: map[resolutionKey]Resolution{}})
}

// MemoizedResolution returns the resolution this request already made for
// lookup, if any.
func MemoizedResolution(ctx context.Context, lookup string, includeInactive bool) (Resolution, bool) {
	m, ok := ctx.Value(resolutionMemoKey{}).(*resolutionMemo)
	if !ok {
		return Resolution{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	res, found := m.entries[resolutionKey{lookup: strings.TrimSpace(lookup), includeInactive: includeInactive}]
	return res, found
}

// MemoizeResolution records a resolution on the request's memo, when ctx
// carries one.
func MemoizeResolution(ctx context.Context, lookup string, includeInactive bool, res Resolution) {
	m, ok := ctx.Value(resolutionMemoKey{}).(*resolutionMemo)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[resolutionKey{lookup: strings.TrimSpace(lookup), includeInactive: includeInactive}] = res
}
