package claudepool

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"tokamak/core/internal/domain/sessionrouting"
)

// Against a real Redis (TOKAMAK_CORE_TEST_REDIS_ADDR=host:port): two
// replicas' stores share one affinity, keys carry only the hashed session,
// and entries expire with the TTL.
func TestRedisAffinityStoreSharesAcrossReplicas(t *testing.T) {
	addr := os.Getenv("TOKAMAK_CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TOKAMAK_CORE_TEST_REDIS_ADDR not set")
	}
	newClient := func() goredis.UniversalClient {
		c := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{addr}})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	replicaA, replicaB := NewRedisAffinityStore(newClient()), NewRedisAffinityStore(newClient())
	ctx := context.Background()
	key := sessionrouting.NewKeyer([]byte("t")).Affinity(7, 1, "claude-sonnet-4-5", "raw-session-xyz").Hex()

	replicaA.Set(ctx, key, 42, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if id, ok := replicaB.Get(ctx, key); ok && id == 42 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replica B never saw replica A's affinity")
		}
		time.Sleep(10 * time.Millisecond)
	}

	keys, err := newClient().Keys(ctx, RedisAffinityPrefix+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if strings.Contains(k, "raw-session-xyz") {
			t.Fatalf("redis key %q carries the raw session", k)
		}
	}

	time.Sleep(2100 * time.Millisecond)
	if _, ok := replicaB.Get(ctx, key); ok {
		t.Fatal("affinity outlived its TTL")
	}
}

// Redis unreachable: reads fall back to this replica's copy, writes still
// land locally, nothing errors.
func TestRedisAffinityStoreFallsBackWhenRedisIsDown(t *testing.T) {
	client := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{"127.0.0.1:1"}, MaxRetries: -1, DialTimeout: 20 * time.Millisecond})
	defer client.Close()
	s := NewRedisAffinityStore(client)
	ctx := context.Background()
	if _, ok := s.Get(ctx, "missing"); ok {
		t.Fatal("a miss everywhere must be a miss")
	}
	start := time.Now()
	s.Set(ctx, "k", 5, time.Minute)
	if id, ok := s.Get(ctx, "k"); !ok || id != 5 {
		t.Fatalf("local fallback lost the write: %v %v", id, ok)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a down Redis stalled the request path for %s", d)
	}
	if NewRedisAffinityStore(nil) != nil {
		t.Fatal("no client, no store")
	}
}

// Redis answers "no such key" while this replica holds a fresh write (its
// async Redis write is still in flight or was lost): the local copy answers.
func TestRedisAffinityStoreMissFallsBackToLocalWrite(t *testing.T) {
	addr := os.Getenv("TOKAMAK_CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TOKAMAK_CORE_TEST_REDIS_ADDR not set")
	}
	client := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{addr}})
	defer client.Close()
	s := NewRedisAffinityStore(client)
	ctx := context.Background()
	key := sessionrouting.NewKeyer([]byte("t")).Affinity(7, 2, "claude-sonnet-4-5", "local-only").Hex()
	s.local.Set(ctx, key, 9, time.Minute) // as if the Redis write never landed
	_ = client.Del(ctx, RedisAffinityPrefix+key).Err()
	if id, ok := s.Get(ctx, key); !ok || id != 9 {
		t.Fatalf("a Redis miss must fall back to this replica's own write: %v %v", id, ok)
	}
}
