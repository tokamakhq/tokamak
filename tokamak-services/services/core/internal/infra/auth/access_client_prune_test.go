package auth

import (
	"fmt"
	"testing"
	"time"

	"tokamak/core/internal/domain/authz"
)

// TestAccessClientCacheBounds pins the eviction policy: the caches never
// exceed their caps, idle entries past 4×TTL are dropped first, and the
// freshest entries survive.
func TestAccessClientCacheBounds(t *testing.T) {
	c := NewAccessClient(nil)
	now := time.Now()

	// Overfill the access cache: half ancient, half fresh.
	for i := 0; i < maxAccessEntries+100; i++ {
		fetchedAt := now
		if i < maxAccessEntries/2 {
			fetchedAt = now.Add(-10 * c.ttl)
		}
		c.cache[fmt.Sprintf("%d|org|x", i)] = cachedAccess{access: authz.ScopeAccess{Version: 1}, fetchedAt: fetchedAt}
	}
	c.pruneAccessLocked(now)
	if len(c.cache) > maxAccessEntries {
		t.Fatalf("access cache exceeds cap after prune: %d > %d", len(c.cache), maxAccessEntries)
	}
	if _, ok := c.cache[fmt.Sprintf("%d|org|x", maxAccessEntries+99)]; !ok {
		t.Fatalf("freshest access entry must survive the prune")
	}
	if _, ok := c.cache["0|org|x"]; ok {
		t.Fatalf("ancient access entry must be evicted")
	}

	// Overfill the snapshot cache with entries all fresh: the oldest-fetched
	// eviction path must still enforce the cap.
	for i := 0; i < maxSnapshotEntries+10; i++ {
		c.snapshots[uint(i+1)] = cachedSnapshot{
			snapshot:  authz.PermissionSnapshot{UserID: uint(i + 1), Version: 1},
			fetchedAt: now.Add(time.Duration(i) * time.Millisecond),
		}
	}
	c.pruneSnapshotsLocked(now.Add(time.Duration(maxSnapshotEntries+10) * time.Millisecond))
	if len(c.snapshots) > maxSnapshotEntries {
		t.Fatalf("snapshot cache exceeds cap after prune: %d > %d", len(c.snapshots), maxSnapshotEntries)
	}
	if _, ok := c.snapshots[uint(maxSnapshotEntries+10)]; !ok {
		t.Fatalf("freshest snapshot must survive the prune")
	}
}
