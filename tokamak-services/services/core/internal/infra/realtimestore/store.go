// Package realtimestore holds the shared state the realtime handlers keep
// across replicas: single-use ephemeral tokens, the open WebRTC calls and the
// lease naming which replica settles each call (handlers/realtime). Redis when
// REDIS_URL is set; a per-process map otherwise, which is correct for one
// replica only.
package realtimestore

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/config"
	redisinfra "tokamak/core/internal/infra/redis"
)

// New builds the store for cfg: Redis when REDIS_URL is set and reachable,
// the in-process map otherwise (logged, because a multi-replica deployment
// needs Redis for tokens minted on one replica to open a session on another).
func New(cfg *config.Config) Store {
	if cfg != nil && strings.TrimSpace(cfg.RedisURL) != "" {
		client, err := redisinfra.NewUniversalClient(cfg)
		if err == nil && client != nil {
			return &redisStore{client: client}
		}
		log.Warn().Err(err).Msg("[realtime] redis unavailable; ephemeral tokens and WebRTC call leases stay per replica")
	} else {
		log.Info().Msg("[realtime] REDIS_URL unset; ephemeral tokens and WebRTC call leases are per replica")
	}
	return NewMemory()
}

// Store is the small shared state realtime needs across replicas: the
// single-use ephemeral tokens (client_secrets), the open WebRTC calls and the
// lease that says which replica settles each call. Redis when REDIS_URL is
// set; otherwise a per-process map, which is correct for one replica only.
type Store interface {
	// SetNX writes value under key only when nothing is there.
	SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	Set(ctx context.Context, key, value string, ttl time.Duration) error
	Get(ctx context.Context, key string) (string, bool, error)
	// GetDel reads and removes in one step, which is what makes a token
	// single use.
	GetDel(ctx context.Context, key string) (string, bool, error)
	Del(ctx context.Context, key string) error
	// Renew extends key's TTL only while it still holds owner.
	Renew(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	// Swap sets key to value, with ttl, only while it holds old — in one
	// step, so two callers swapping the same old value cannot both win.
	Swap(ctx context.Context, key, old, value string, ttl time.Duration) (bool, error)
	// Release deletes key only while it still holds owner.
	Release(ctx context.Context, key, owner string) error
	// Keys lists the keys under prefix.
	Keys(ctx context.Context, prefix string) ([]string, error)
}

const storeTimeout = 2 * time.Second

type redisStore struct {
	client goredis.UniversalClient
}

func (s *redisStore) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
}

func (s *redisStore) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.SetNX(cctx, key, value, ttl).Result()
}

func (s *redisStore) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.Set(cctx, key, value, ttl).Err()
}

func (s *redisStore) Get(ctx context.Context, key string) (string, bool, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	v, err := s.client.Get(cctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *redisStore) GetDel(ctx context.Context, key string) (string, bool, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	v, err := s.client.GetDel(cctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *redisStore) Del(ctx context.Context, key string) error {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.Del(cctx, key).Err()
}

var renewScript = goredis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) else return 0 end`)

var swapScript = goredis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3]) return 1 else return 0 end`)

var releaseScript = goredis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`)

func (s *redisStore) Renew(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	n, err := renewScript.Run(cctx, s.client, []string{key}, owner, ttl.Milliseconds()).Int()
	return n == 1, err
}

func (s *redisStore) Swap(ctx context.Context, key, old, value string, ttl time.Duration) (bool, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	n, err := swapScript.Run(cctx, s.client, []string{key}, old, value, ttl.Milliseconds()).Int()
	return n == 1, err
}

func (s *redisStore) Release(ctx context.Context, key, owner string) error {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return releaseScript.Run(cctx, s.client, []string{key}, owner).Err()
}

// Keys scans for prefix. On a cluster, SCAN walks one node only, so every
// master is scanned: the sweeper must see calls stored on any shard.
func (s *redisStore) Keys(ctx context.Context, prefix string) ([]string, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	scan := func(ctx context.Context, c goredis.UniversalClient) ([]string, error) {
		var out []string
		iter := c.Scan(ctx, 0, prefix+"*", 200).Iterator()
		for iter.Next(ctx) {
			out = append(out, iter.Val())
		}
		return out, iter.Err()
	}
	cluster, ok := s.client.(*goredis.ClusterClient)
	if !ok {
		return scan(cctx, s.client)
	}
	var mu sync.Mutex
	var out []string
	err := cluster.ForEachMaster(cctx, func(ctx context.Context, node *goredis.Client) error {
		keys, err := scan(ctx, node)
		mu.Lock()
		out = append(out, keys...)
		mu.Unlock()
		return err
	})
	return out, err
}

// memoryStore is the single-replica fallback.
type memoryStore struct {
	mu    sync.Mutex
	items map[string]memoryItem
	now   func() time.Time
}

type memoryItem struct {
	value   string
	expires time.Time
}

// NewMemory is the single-replica store: correct only while one core
// replica serves realtime.
func NewMemory() Store {
	return &memoryStore{items: map[string]memoryItem{}, now: time.Now}
}

func (s *memoryStore) live(key string) (memoryItem, bool) {
	it, ok := s.items[key]
	if !ok {
		return memoryItem{}, false
	}
	if !it.expires.IsZero() && !s.now().Before(it.expires) {
		delete(s.items, key)
		return memoryItem{}, false
	}
	return it, true
}

func (s *memoryStore) expiry(ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return s.now().Add(ttl)
}

func (s *memoryStore) SetNX(_ context.Context, key, value string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.live(key); ok {
		return false, nil
	}
	s.items[key] = memoryItem{value: value, expires: s.expiry(ttl)}
	return true, nil
}

func (s *memoryStore) Set(_ context.Context, key, value string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[key] = memoryItem{value: value, expires: s.expiry(ttl)}
	return nil
}

func (s *memoryStore) Get(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.live(key)
	return it.value, ok, nil
}

func (s *memoryStore) GetDel(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.live(key)
	delete(s.items, key)
	return it.value, ok, nil
}

func (s *memoryStore) Del(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, key)
	return nil
}

func (s *memoryStore) Renew(_ context.Context, key, owner string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.live(key)
	if !ok || it.value != owner {
		return false, nil
	}
	it.expires = s.expiry(ttl)
	s.items[key] = it
	return true, nil
}

func (s *memoryStore) Swap(_ context.Context, key, old, value string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.live(key)
	if !ok || it.value != old {
		return false, nil
	}
	s.items[key] = memoryItem{value: value, expires: s.expiry(ttl)}
	return true, nil
}

func (s *memoryStore) Release(_ context.Context, key, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if it, ok := s.live(key); ok && it.value == owner {
		delete(s.items, key)
	}
	return nil
}

func (s *memoryStore) Keys(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.items {
		if _, ok := s.live(k); ok && strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}
