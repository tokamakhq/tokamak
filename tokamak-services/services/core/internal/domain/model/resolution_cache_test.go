package model

import (
	"context"
	"strings"
	"testing"
	"time"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func found(id uint) Resolution {
	return Resolution{Miss: ResolutionFound, Candidates: []*ProviderModel{{ID: id, ProviderID: 1}}, Providers: map[uint]*Provider{1: {ID: 1, Active: true}}}
}

func TestResolutionCacheServesFreshEntriesAndExpiresThem(t *testing.T) {
	clock := &testClock{t: time.Unix(1000, 0)}
	c := newResolutionCache(30*time.Second, 16, clock.now)

	c.Put(" acme/model ", false, CatalogVersion(), found(7))
	if res, ok := c.Get("acme/model", false); !ok || !res.Found() || res.Candidates[0].ID != 7 {
		t.Fatalf("fresh entry not served: %+v %v", res, ok)
	}
	if _, ok := c.Get("acme/model", true); ok {
		t.Fatal("includeInactive is part of the key")
	}

	c.Put("ghost", false, CatalogVersion(), Resolution{Miss: ResolutionNoModel})
	if res, ok := c.Get("ghost", false); !ok || res.Found() || res.Miss != ResolutionNoModel {
		t.Fatalf("negative entry not served: %+v %v", res, ok)
	}

	clock.t = clock.t.Add(30 * time.Second)
	if _, ok := c.Get("acme/model", false); ok {
		t.Fatal("entry served at its TTL")
	}
	if _, ok := c.Get("ghost", false); ok {
		t.Fatal("negative entry served at its TTL")
	}
}

func TestResolutionCacheTTLIsWithinTheAgreedWindow(t *testing.T) {
	// The agreed window is 30-60 s. Longer hides an admin's change on other
	// replicas for longer; the admin copy promises about half a minute.
	if ResolutionCacheTTL < 30*time.Second || ResolutionCacheTTL > 60*time.Second {
		t.Fatalf("ResolutionCacheTTL = %s, want 30-60s", ResolutionCacheTTL)
	}
}

func TestNoteCatalogWriteInvalidatesEveryEntry(t *testing.T) {
	c := NewResolutionCache()
	c.Put("a", false, CatalogVersion(), found(1))
	c.Put("b", true, CatalogVersion(), Resolution{Miss: ResolutionNoModel})

	NoteCatalogWrite()

	if _, ok := c.Get("a", false); ok {
		t.Fatal("positive entry survived a catalog write")
	}
	if _, ok := c.Get("b", true); ok {
		t.Fatal("negative entry survived a catalog write")
	}
}

func TestPutRefusesAResolutionReadBeforeAWrite(t *testing.T) {
	c := NewResolutionCache()
	before := CatalogVersion()
	NoteCatalogWrite() // a write lands while the lookup runs
	c.Put("a", false, before, found(1))
	if _, ok := c.Get("a", false); ok {
		t.Fatal("a resolution read before a write was cached")
	}
}

func TestResolutionCacheIsBounded(t *testing.T) {
	clock := &testClock{t: time.Unix(1000, 0)}
	c := newResolutionCache(time.Minute, 8, clock.now)
	for i := 0; i < 100; i++ {
		c.Put(strings.Repeat("x", i+1), false, CatalogVersion(), Resolution{Miss: ResolutionNoModel})
		if c.Len() > 8 {
			t.Fatalf("cache grew to %d entries past its bound", c.Len())
		}
	}
	// Overwriting a stored key never evicts.
	c.Put("x", false, CatalogVersion(), Resolution{Miss: ResolutionNoModel})
	n := c.Len()
	c.Put("x", false, CatalogVersion(), found(2))
	if c.Len() != n {
		t.Fatalf("overwrite changed size %d -> %d", n, c.Len())
	}

	long := strings.Repeat("m", resolutionCacheMaxKeyBytes+1)
	c.Put(long, false, CatalogVersion(), Resolution{Miss: ResolutionNoModel})
	if _, ok := c.Get(long, false); ok {
		t.Fatal("an over-long lookup string was cached")
	}
}

func TestNilResolutionCacheCachesNothing(t *testing.T) {
	var c *ResolutionCache
	c.Put("a", false, CatalogVersion(), found(1))
	if _, ok := c.Get("a", false); ok || c.Len() != 0 {
		t.Fatal("nil cache served an entry")
	}
}

func TestResolutionMemoIsPerRequest(t *testing.T) {
	if _, ok := MemoizedResolution(context.Background(), "a", false); ok {
		t.Fatal("a bare context has no memo")
	}
	MemoizeResolution(context.Background(), "a", false, found(1)) // no memo: a no-op

	ctx := WithResolutionMemo(context.Background())
	if WithResolutionMemo(ctx) != ctx {
		t.Fatal("a second WithResolutionMemo replaced the first memo")
	}
	MemoizeResolution(ctx, " a ", false, found(3))
	NoteCatalogWrite() // the memo is the request's answer, whatever the cache does
	if res, ok := MemoizedResolution(ctx, "a", false); !ok || res.Candidates[0].ID != 3 {
		t.Fatalf("memo lost: %+v %v", res, ok)
	}
	if _, ok := MemoizedResolution(WithResolutionMemo(context.Background()), "a", false); ok {
		t.Fatal("memo leaked into another request")
	}
}
