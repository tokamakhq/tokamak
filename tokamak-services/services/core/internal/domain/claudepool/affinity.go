package claudepool

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Credential affinity.
//
// Anthropic caches prompt prefixes per account, so the pool keeps a session on
// the credential it last used. The key used to be `userID|model` in one core
// process's memory: two sessions of one user competed for one slot, and N
// replicas split one session's turns across accounts. It is now
// HMAC(secret, org ‖ user ‖ model ‖ session) (domain/sessionrouting), held in
// an AffinityStore that every replica shares when Redis is configured.
//
// INVARIANT: an affinity hit only REORDERS candidates that already passed
// Credential.Selectable. It never adds one, so a disabled, rate-limited or
// over-ceiling credential can never be chosen through affinity (Begin).

// AffinityStore holds session → credential id for a TTL. Implementations
// must be safe for concurrent use and must never fail the request: a store
// that cannot answer reports a miss, and a write it cannot make is dropped.
type AffinityStore interface {
	Get(ctx context.Context, key string) (int64, bool)
	Set(ctx context.Context, key string, credID int64, ttl time.Duration)
}

// MemoryAffinityStore is the per-process store: the default, and the
// fallback the Redis store uses when Redis cannot answer.
type MemoryAffinityStore struct {
	mu      sync.Mutex
	entries map[string]affinityEntry
	now     func() time.Time
}

type affinityEntry struct {
	credID  int64
	expires time.Time
}

// NewMemoryAffinityStore returns an empty per-process store.
func NewMemoryAffinityStore() *MemoryAffinityStore {
	return &MemoryAffinityStore{entries: make(map[string]affinityEntry), now: time.Now}
}

// maxMemoryAffinityEntries triggers an opportunistic sweep of expired entries,
// keeping the map bounded without a background goroutine.
const maxMemoryAffinityEntries = 4096

// Get implements AffinityStore.
func (a *MemoryAffinityStore) Get(_ context.Context, key string) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.entries[key]
	if !ok {
		return 0, false
	}
	if a.now().After(e.expires) {
		delete(a.entries, key)
		return 0, false
	}
	return e.credID, true
}

// Set implements AffinityStore.
func (a *MemoryAffinityStore) Set(_ context.Context, key string, credID int64, ttl time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if len(a.entries) > maxMemoryAffinityEntries {
		for k, e := range a.entries {
			if now.After(e.expires) {
				delete(a.entries, k)
			}
		}
	}
	a.entries[key] = affinityEntry{credID: credID, expires: now.Add(ttl)}
}

// SetClock replaces the clock (tests).
func (a *MemoryAffinityStore) SetClock(now func() time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.now = now
}

// legacyAffinityKey is the session-less key, for a caller that has no request
// session to offer (the Insights summarizer): per (user, model), in this
// process's key space. The "u:" prefix keeps it out of the hex key space the
// hashed keys use.
func legacyAffinityKey(userID uint, model string) string {
	return "u:" + itoa(uint64(userID)) + "|" + strings.ToLower(model)
}

// reorderByAffinity moves the credential affinity names to the front of
// candidates, when it is one of them. candidates are the Selectable rows;
// an id that is not among them is ignored, so affinity cannot admit a
// credential selection refused.
func reorderByAffinity(candidates []*Credential, id int64) []*Credential {
	for i, c := range candidates {
		if c.ID == id {
			if i == 0 {
				return candidates
			}
			return append([]*Credential{c}, append(candidates[:i:i], candidates[i+1:]...)...)
		}
	}
	return candidates
}
