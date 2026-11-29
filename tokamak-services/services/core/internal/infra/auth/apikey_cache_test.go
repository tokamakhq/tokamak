package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestAPIKeyCache_GetMissAndHit(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 8)

	if _, ok := cache.get("absent"); ok {
		t.Error("get on empty cache should miss")
	}

	cache.set("k", "v")
	if v, ok := cache.get("k"); !ok || v != "v" {
		t.Errorf(`get("k") = %q,%v; want "v",true`, v, ok)
	}
}

func TestAPIKeyCache_ExpiredEntryIsMissAndEvicted(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 8)
	clock := time.Unix(0, 0)
	cache.now = func() time.Time { return clock }

	cache.set("k", "v")
	clock = clock.Add(time.Minute + time.Second) // past TTL

	if _, ok := cache.get("k"); ok {
		t.Error("expired entry should miss")
	}
	// The lazy eviction in get() should have dropped it from the map.
	cache.mu.RLock()
	_, present := cache.entries["k"]
	cache.mu.RUnlock()
	if present {
		t.Error("expired entry should have been evicted on read")
	}
}

func TestAPIKeyCache_DeleteRemovesEntry(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 8)
	cache.set("k", "v")
	cache.delete("k")
	if _, ok := cache.get("k"); ok {
		t.Error("entry should be gone after delete")
	}
}

func TestAPIKeyCache_EvictsEarliestExpiryWhenFull(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 2)
	clock := time.Unix(0, 0)
	cache.now = func() time.Time { return clock }

	cache.set("a", "1") // expires at 60s
	clock = clock.Add(time.Second)
	cache.set("b", "2") // expires at 61s
	clock = clock.Add(time.Second)
	cache.set("c", "3") // cache full → evict earliest expiry ("a")

	if _, ok := cache.get("a"); ok {
		t.Error(`"a" should have been evicted as the earliest-expiring entry`)
	}
	if v, ok := cache.get("b"); !ok || v != "2" {
		t.Errorf(`get("b") = %q,%v; want "2",true`, v, ok)
	}
	if v, ok := cache.get("c"); !ok || v != "3" {
		t.Errorf(`get("c") = %q,%v; want "3",true`, v, ok)
	}
}

// TestAPIKeyCache_ConcurrentAccess hammers the cache from many goroutines. It must
// not panic or deadlock; run under `go test -race` (CI) it validates thread-safety.
func TestAPIKeyCache_ConcurrentAccess(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 64)
	const goroutines = 16
	const iterations = 500

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := fmt.Sprintf("k%d", (g+i)%32)
				switch i % 3 {
				case 0:
					cache.set(key, "v")
				case 1:
					cache.get(key)
				default:
					cache.delete(key)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestAPIKeyCache_NilReceiverIsSafe(t *testing.T) {
	var cache *apiKeyCache
	cache.set("k", "v") // must not panic
	cache.delete("k")   // must not panic
	if _, ok := cache.get("k"); ok {
		t.Error("nil cache should always miss")
	}
}

func TestAPIKeyCache_SetRefreshesExistingEntryWithoutEviction(t *testing.T) {
	cache := newAPIKeyCache(time.Minute, 1)
	clock := time.Unix(0, 0)
	cache.now = func() time.Time { return clock }

	cache.set("k", "v1")
	clock = clock.Add(30 * time.Second)
	cache.set("k", "v2") // same key: overwrite + refresh TTL, no eviction needed

	if v, ok := cache.get("k"); !ok || v != "v2" {
		t.Errorf(`get("k") = %q,%v; want "v2",true`, v, ok)
	}
	// Still valid 30s later (refreshed TTL), would have expired against the original.
	clock = clock.Add(40 * time.Second)
	if _, ok := cache.get("k"); !ok {
		t.Error("entry should still be valid after TTL refresh")
	}
}
