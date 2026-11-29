package realtimestore

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// stores are the implementations under test: the in-process map always, and
// Redis when REALTIMESTORE_TEST_REDIS names one (host:port), so the Lua
// scripts run against a real server.
func stores(t *testing.T) map[string]Store {
	out := map[string]Store{"memory": NewMemory()}
	if addr := os.Getenv("REALTIMESTORE_TEST_REDIS"); addr != "" {
		client := goredis.NewClient(&goredis.Options{Addr: addr})
		t.Cleanup(func() { _ = client.Close() })
		out["redis"] = &redisStore{client: client}
	}
	if addrs := os.Getenv("REALTIMESTORE_TEST_REDIS_CLUSTER"); addrs != "" {
		client := goredis.NewClusterClient(&goredis.ClusterOptions{Addrs: strings.Split(addrs, ",")})
		t.Cleanup(func() { _ = client.Close() })
		out["redis-cluster"] = &redisStore{client: client}
	}
	return out
}

// Keys sees every key of a prefix, wherever its slot lives: on a cluster
// that means every master, not the one node a plain SCAN visits.
func TestKeys_ListsEveryKeyOfAPrefix(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			prefix := "realtimestore-test:keys:" + name + ":" + time.Now().Format("150405.000000") + ":"
			want := map[string]bool{}
			for i := 0; i < 40; i++ { // spread across hash slots
				k := prefix + string(rune('a'+i%26)) + strconv.Itoa(i)
				require.NoError(t, s.Set(ctx, k, "v", time.Minute))
				want[k] = true
			}
			keys, err := s.Keys(ctx, prefix)
			require.NoError(t, err)
			got := map[string]bool{}
			for _, k := range keys {
				got[k] = true
			}
			require.Equal(t, want, got)
			for k := range want {
				_ = s.Del(ctx, k)
			}
		})
	}
}

func TestSwap_SetsOnlyWhileTheOldValueHolds(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			key := "realtimestore-test:swap:" + name + ":" + time.Now().Format(time.RFC3339Nano)
			ok, err := s.Swap(ctx, key, "released", "a", time.Minute)
			require.NoError(t, err)
			require.False(t, ok, "nothing to swap")

			require.NoError(t, s.Set(ctx, key, "released", time.Minute))
			ok, err = s.Swap(ctx, key, "released", "a", time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			v, _, _ := s.Get(ctx, key)
			require.Equal(t, "a", v)

			ok, err = s.Swap(ctx, key, "released", "b", time.Minute)
			require.NoError(t, err)
			require.False(t, ok, "a's claim is not taken")
			v, _, _ = s.Get(ctx, key)
			require.Equal(t, "a", v)
			_ = s.Del(ctx, key)
		})
	}
}

func TestSwap_OneOfManyCallersWins(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			key := "realtimestore-test:race:" + name + ":" + time.Now().Format(time.RFC3339Nano)
			require.NoError(t, s.Set(ctx, key, "released", time.Minute))
			var wg sync.WaitGroup
			var mu sync.Mutex
			wins := 0
			for i := 0; i < 32; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					if ok, err := s.Swap(ctx, key, "released", string(rune('a'+i%26)), time.Minute); err == nil && ok {
						mu.Lock()
						wins++
						mu.Unlock()
					}
				}(i)
			}
			wg.Wait()
			require.Equal(t, 1, wins)
			_ = s.Del(ctx, key)
		})
	}
}
