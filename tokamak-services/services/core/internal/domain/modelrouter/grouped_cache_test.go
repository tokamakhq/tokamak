package modelrouter

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGroupedCacheLimitsAndExpiry(t *testing.T) {
	now := time.Now()
	cache := newGroupedTTLCache[sessionKey, int](3, 2, time.Minute, func() time.Time { return now }, func(key sessionKey) string { return key.group })
	first := sessionKey{"1", "first"}
	second := sessionKey{"1", "second"}
	other := sessionKey{"2", "other"}
	cache.put(other, 9)
	cache.put(first, 1)
	cache.put(second, 2)
	cache.get(first)
	cache.put(sessionKey{"1", "third"}, 3)
	_, found := cache.get(second)
	require.False(t, found)
	_, found = cache.get(other)
	require.True(t, found)
	cache.put(other, 10)
	require.Len(t, cache.entries, 3)
	cache.put(sessionKey{"3", "fourth"}, 4)
	_, found = cache.get(first)
	require.False(t, found)
	now = now.Add(time.Minute)
	_, found = cache.get(other)
	require.False(t, found)
	require.NotContains(t, cache.groups, "2")
	cache.purge()
	require.Empty(t, cache.groups)
	require.Empty(t, cache.entries)
	cache.put(first, 5)
	value, found := cache.get(first)
	require.True(t, found)
	require.Equal(t, 5, value)
}

func TestSessionMemoryOneOrgCannotChurnAnother(t *testing.T) {
	memory := newSessionMemory(nil)
	other := refOf(Subject{OrganizationID: 2}, "other", []string{"first"})
	memory.record(other, sessionTurn{model: "retained"})
	for index := 0; index < sessionMemorySize*2; index++ {
		ref := refOf(Subject{OrganizationID: 1}, fmt.Sprint(index), []string{"first"})
		memory.record(ref, sessionTurn{model: "churn"})
	}
	other.turn = "next"
	require.Equal(t, "retained", memory.previous(other).model)
	require.Len(t, memory.entries.entries, sessionMemoryPerOrg+1)
}

func TestGroupedCacheConcurrentBounded(t *testing.T) {
	cache := newGroupedTTLCache[sessionKey, int](64, 8, time.Hour, nil, func(key sessionKey) string { return key.group })
	var workers sync.WaitGroup
	for worker := 0; worker < 20; worker++ {
		workers.Add(1)
		go func(orgID uint) {
			defer workers.Done()
			for index := 0; index < 200; index++ {
				key := sessionKey{fmt.Sprint(orgID), fmt.Sprint(index)}
				cache.put(key, index)
				cache.get(key)
			}
		}(uint(worker))
	}
	workers.Wait()
	require.LessOrEqual(t, len(cache.entries), 64)
	for _, group := range cache.groups {
		require.LessOrEqual(t, group.Len(), 8)
	}
}

func TestGroupedCacheClampsNonPositiveGroupLimit(t *testing.T) {
	for _, limit := range []int{0, -1} {
		cache := newGroupedTTLCache[string, int](4, limit, time.Minute, nil, func(key string) string { return "group" })
		cache.put("first", 1)
		value, found := cache.get("first")
		require.True(t, found)
		require.Equal(t, 1, value)
		cache.put("second", 2)
		require.Len(t, cache.entries, 1)
		_, found = cache.get("first")
		require.False(t, found)
	}
}

func TestSessionMemoryOrganizationlessCallersHaveSeparateBuckets(t *testing.T) {
	memory := newSessionMemory(nil)
	protected := []sessionRef{
		refOf(Subject{UserID: 1, APIKeyID: "other-key"}, "protected", []string{"first"}),
		refOf(Subject{UserID: 2, APIKeyID: "key"}, "protected", []string{"first"}),
		refOf(Subject{OrganizationID: 1, UserID: 1, APIKeyID: "key"}, "protected", []string{"first"}),
	}
	for _, ref := range protected {
		memory.record(ref, sessionTurn{model: "retained"})
	}
	for index := 0; index < sessionMemoryPerOrg*2; index++ {
		ref := refOf(Subject{UserID: 1, APIKeyID: "key"}, fmt.Sprint(index), []string{"first"})
		memory.record(ref, sessionTurn{model: "churn"})
	}
	for _, ref := range protected {
		ref.turn = "next"
		previous := memory.previous(ref)
		require.NotNil(t, previous)
		require.Equal(t, "retained", previous.model)
	}
	require.Len(t, memory.entries.entries, sessionMemoryPerOrg+len(protected))
}
