package claudepool

import (
	"context"
	"errors"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/claudepool"
)

// RedisAffinityStore shares the Claude Pool's credential affinity across core
// replicas, so every turn of a session reaches the
// same pooled account whichever replica serves it.
//
// It never fails a request. Reads and writes carry a short deadline; a read
// Redis cannot answer falls back to this process's own copy, and every write
// lands in that copy too, so a Redis outage degrades to the per-process
// affinity core had before, not to an error. Keys are the hex HMAC the pool
// already derived (domain/sessionrouting); no raw session id or user id is
// stored.
type RedisAffinityStore struct {
	client  goredis.UniversalClient
	local   *claudepool.MemoryAffinityStore
	timeout time.Duration
	// writes caps the background Redis writes in flight. When Redis is slow
	// every write holds its slot for the full timeout; past the cap a write is
	// dropped (the local copy already holds it), not queued behind the rest.
	writes chan struct{}
}

// maxAffinityWritesInFlight bounds the fire-and-forget writes per replica.
const maxAffinityWritesInFlight = 64

// RedisAffinityPrefix namespaces the keys. The version lets a future key
// change start clean instead of reading the old space.
const RedisAffinityPrefix = "tokamak:claudepool:affinity:v1:"

// redisAffinityTimeout bounds one Redis call on the request path. Affinity is
// an optimisation: past this, the local copy answers.
const redisAffinityTimeout = 25 * time.Millisecond

// NewRedisAffinityStore wraps client. A nil client yields nil, which the pool
// treats as "use the per-process store".
func NewRedisAffinityStore(client goredis.UniversalClient) *RedisAffinityStore {
	if client == nil {
		return nil
	}
	return &RedisAffinityStore{client: client, local: claudepool.NewMemoryAffinityStore(), timeout: redisAffinityTimeout,
		writes: make(chan struct{}, maxAffinityWritesInFlight)}
}

// Get implements claudepool.AffinityStore.
func (s *RedisAffinityStore) Get(ctx context.Context, key string) (int64, bool) {
	cctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	v, err := s.client.Get(cctx, RedisAffinityPrefix+key).Result()
	if errors.Is(err, goredis.Nil) {
		// Redis has nothing, but this replica may: its own write can still be
		// in flight, or have been dropped by a Redis blip. The local copy
		// only ever holds this replica's writes under the same TTL, so it is
		// never older than an entry Redis already expired.
		return s.local.Get(ctx, key)
	}
	if err != nil {
		log.Debug().Err(err).Msg("[claudepool] affinity read from redis failed; using this replica's copy")
		return s.local.Get(ctx, key)
	}
	id, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// Set implements claudepool.AffinityStore. The Redis write runs off the
// request path; the local copy is written first, synchronously.
func (s *RedisAffinityStore) Set(ctx context.Context, key string, credID int64, ttl time.Duration) {
	s.local.Set(ctx, key, credID, ttl)
	select {
	case s.writes <- struct{}{}:
	default:
		log.Debug().Msg("[claudepool] affinity writes to redis backed up; kept on this replica only")
		return
	}
	go func() {
		defer func() { <-s.writes }()
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
		defer cancel()
		if err := s.client.Set(cctx, RedisAffinityPrefix+key, strconv.FormatInt(credID, 10), ttl).Err(); err != nil {
			log.Debug().Err(err).Msg("[claudepool] affinity write to redis failed; kept on this replica only")
		}
	}()
}

var _ claudepool.AffinityStore = (*RedisAffinityStore)(nil)
