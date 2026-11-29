package delegation

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// RedisRevocation is a RevocationChecker backed by Redis.
//
// NOT WIRED, and not the checker core runs. The strict checker is
// serviceauth.SnapshotRevocation over core's own delegation_revocations table
// — see infrastructure.ProvideRevocationChecker in internal/infra/revocation_provider.go,
// and the billing revocation design for why that backing store was chosen over this one: no environment provisions Redis for
// the Tokamak band, billing has no Redis client at all, and a separate store
// adds a failure domain able to take authentication down while the service is
// otherwise healthy. This type is kept because a push-based revocation design
// would want it; delete it if that design is ruled out.
//
// It tracks the jti of every minted token plus an explicit revocation set;
// lookups read from the revocation set.
//
// The package never imports Redis from `services/pkg/authz/delegation`
// — verifiers receive a `RevocationChecker` interface and don't care
// about the storage. Plan §5.4 calls out this split explicitly.
type RedisRevocation struct {
	client *redis.Client
	prefix string
}

// NewRedisRevocation wires the checker against a Redis client.
// Keys live under "<prefix>:revoked:<jti>"; defaultTTL on Revoke is
// the token's MaxTTLSeconds so entries expire on their own.
func NewRedisRevocation(client *redis.Client, prefix string) *RedisRevocation {
	if prefix == "" {
		prefix = "tokamak:authz:delegation"
	}
	return &RedisRevocation{client: client, prefix: prefix}
}

// IsRevoked reports whether the given jti has been revoked.
// Errors are wrapped — callers (verifiers) treat any error as
// unavailable and fail closed (plan §5.4).
func (r *RedisRevocation) IsRevoked(jti string) (bool, error) {
	if jti == "" {
		return false, errors.New("delegation.RedisRevocation: empty jti")
	}
	if r.client == nil {
		return false, errors.New("delegation.RedisRevocation: redis client unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	val, err := r.client.Exists(ctx, r.key(jti)).Result()
	if err != nil {
		return false, err
	}
	return val > 0, nil
}

// Revoke marks a jti as revoked. The entry expires after MaxTTLSeconds
// so the set self-cleans without manual GC.
func (r *RedisRevocation) Revoke(jti string) error {
	if jti == "" {
		return errors.New("delegation.RedisRevocation: empty jti")
	}
	if r.client == nil {
		return errors.New("delegation.RedisRevocation: redis client unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	return r.client.Set(ctx, r.key(jti), "1", time.Duration(pkgdelegation.MaxTTLSeconds)*time.Second).Err()
}

func (r *RedisRevocation) key(jti string) string {
	return r.prefix + ":revoked:" + jti
}

// MemoryRevocation is an in-memory RevocationChecker for TESTS. It is no longer
// bound in ProviderSet: it was core's production checker by accident, and since
// nothing ever wrote to it, it was a checker that structurally could not refuse
// anything. NEVER use it outside a test — the set disappears on restart.
type MemoryRevocation struct {
	mu  sync.RWMutex
	set map[string]struct{}
}

// NewMemoryRevocation builds an empty in-memory checker.
func NewMemoryRevocation() *MemoryRevocation {
	return &MemoryRevocation{set: map[string]struct{}{}}
}

// IsRevoked implements pkgdelegation.RevocationChecker.
func (m *MemoryRevocation) IsRevoked(jti string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.set[jti]
	return ok, nil
}

// Revoke marks a jti as revoked.
func (m *MemoryRevocation) Revoke(jti string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.set[jti] = struct{}{}
}

// Compile-time assertions both checkers conform to the verifier interface.
var (
	_ pkgdelegation.RevocationChecker = (*RedisRevocation)(nil)
	_ pkgdelegation.RevocationChecker = (*MemoryRevocation)(nil)
)
