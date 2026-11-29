// Package redis builds a shared redis.UniversalClient from the
// REDIS_* environment variables and exposes timeout-wrapped helpers on
// top of it. Ported from services/platform/app/infrastructure/cache/redis.go;
// adapted to tokamak's config.Config + zerolog idioms.
//
// REDIS_MODE selects the topology:
//
//   - "single"   (default): connects to the first address in REDIS_URL.
//   - "sentinel": REDIS_SENTINEL_MASTER_NAME identifies the master; all
//     addresses in REDIS_URL are treated as sentinels.
//   - "cluster":  every address in REDIS_URL is a cluster node; DB is
//     forced to 0 because Redis Cluster does not support multiple DBs.
//
// REDIS_URL is a comma-separated list of host:port pairs (NOT a
// redis:// URL — the legacy per-cache *_REDIS_URL still uses that form
// via redis.ParseURL).
package redis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/extra/redisotel/v9"
	goredis "github.com/redis/go-redis/v9"

	"tokamak/core/internal/config"
)

// Instrument attaches OpenTelemetry tracing hooks to a redis client so
// each command becomes a CLIENT span (db.system=redis). Gated on
// OTEL_ENABLED to keep the hot path untouched when tracing is off.
// Best-effort: a hook failure never breaks the client. Safe on nil.
//
// Exported so the per-cache backends that build their own client from a
// legacy *_REDIS_URL (trustplanecache) can instrument it too.
func Instrument(c goredis.UniversalClient) {
	if c == nil || !otelEnabled() {
		return
	}
	_ = redisotel.InstrumentTracing(c)
}

func otelEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_ENABLED"))) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// Client wraps redis.UniversalClient with timeout helpers. Callers that
// need lower-level access (Pub/Sub, SCAN, pipelines) use Universal().
type Client struct {
	client goredis.UniversalClient
}

// New builds the shared client from cfg. Returns (nil, nil) when
// REDIS_URL is unset — callers treat that as "Redis disabled" and pick
// an in-memory or no-op backend.
//
// On a configured-but-unreachable Redis, New returns a non-nil error
// so the caller can fall back instead of holding a broken client.
func New(cfg *config.Config) (*Client, error) {
	if cfg == nil {
		return nil, nil
	}
	url := strings.TrimSpace(cfg.RedisURL)
	if url == "" {
		return nil, nil
	}

	opts, err := buildOptions(cfg, url)
	if err != nil {
		return nil, err
	}

	c := goredis.NewUniversalClient(opts)
	Instrument(c)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &Client{client: c}, nil
}

// NewUniversalClient is exposed for callers that already manage their
// own *Client wrapper (e.g. the per-cache backends) and only need the
// raw UniversalClient with the same pool/retry/timeout settings.
func NewUniversalClient(cfg *config.Config) (goredis.UniversalClient, error) {
	if cfg == nil {
		return nil, nil
	}
	url := strings.TrimSpace(cfg.RedisURL)
	if url == "" {
		return nil, nil
	}
	opts, err := buildOptions(cfg, url)
	if err != nil {
		return nil, err
	}
	c := goredis.NewUniversalClient(opts)
	Instrument(c)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return c, nil
}

func buildOptions(cfg *config.Config, url string) (*goredis.UniversalOptions, error) {
	// A single redis:// or rediss:// URL (the form .env.shared.example and
	// the per-cache *_REDIS_URL variables use) is parsed as a URL rather than
	// dialled as a literal "host:port": its address, password, DB and TLS
	// come from the URL, and the REDIS_* pool settings still apply.
	if lower := strings.ToLower(strings.TrimSpace(url)); strings.HasPrefix(lower, "redis://") || strings.HasPrefix(lower, "rediss://") {
		parsed, err := goredis.ParseURL(strings.TrimSpace(url))
		if err != nil {
			return nil, fmt.Errorf("invalid REDIS_URL: %w", err)
		}
		password := parsed.Password
		if password == "" {
			password = cfg.RedisPassword
		}
		return &goredis.UniversalOptions{
			Addrs:           []string{parsed.Addr},
			Username:        parsed.Username,
			Password:        password,
			DB:              parsed.DB,
			TLSConfig:       parsed.TLSConfig,
			PoolSize:        cfg.RedisPoolSize,
			MinIdleConns:    cfg.RedisMinIdleConns,
			MaxRetries:      3,
			MinRetryBackoff: 8 * time.Millisecond,
			MaxRetryBackoff: 512 * time.Millisecond,
			DialTimeout:     5 * time.Second,
			ReadTimeout:     3 * time.Second,
			WriteTimeout:    3 * time.Second,
			PoolTimeout:     4 * time.Second,
		}, nil
	}
	addrs := splitAddrs(url)
	db := cfg.RedisDB
	masterName := ""

	switch strings.ToLower(strings.TrimSpace(cfg.RedisMode)) {
	case "cluster":
		// Redis Cluster requires DB 0; silently coerce so a stale env
		// var doesn't sink the boot.
		db = 0
	case "sentinel":
		masterName = strings.TrimSpace(cfg.RedisSentinelMasterName)
		if masterName == "" {
			return nil, errors.New("REDIS_SENTINEL_MASTER_NAME is required when REDIS_MODE=sentinel")
		}
	case "single", "":
		if len(addrs) > 1 {
			addrs = addrs[:1]
		}
	default:
		return nil, fmt.Errorf("invalid REDIS_MODE %q: expected single, sentinel or cluster", cfg.RedisMode)
	}

	return &goredis.UniversalOptions{
		Addrs:            addrs,
		Password:         cfg.RedisPassword,
		DB:               db,
		MasterName:       masterName,
		SentinelPassword: cfg.RedisSentinelPassword,
		PoolSize:         cfg.RedisPoolSize,
		MinIdleConns:     cfg.RedisMinIdleConns,
		MaxRetries:       3,
		MinRetryBackoff:  8 * time.Millisecond,
		MaxRetryBackoff:  512 * time.Millisecond,
		DialTimeout:      5 * time.Second,
		ReadTimeout:      3 * time.Second,
		WriteTimeout:     3 * time.Second,
		PoolTimeout:      4 * time.Second,
	}, nil
}

func splitAddrs(url string) []string {
	parts := strings.Split(url, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Universal returns the underlying UniversalClient for callers that
// need access beyond the timeout helpers (Pub/Sub, SCAN, pipelines).
func (r *Client) Universal() goredis.UniversalClient {
	if r == nil {
		return nil
	}
	return r.client
}

// SetWithTimeout writes key with both a redis-side expiration and a
// per-call deadline.
func (r *Client) SetWithTimeout(ctx context.Context, key, value string, expiration, timeout time.Duration) error {
	if r == nil || r.client == nil {
		return errors.New("redis client not configured")
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.client.Set(timeoutCtx, key, value, expiration).Err()
}

// GetWithTimeout reads key with a per-call deadline. A missing key
// returns ("", nil); the caller distinguishes miss from error by
// checking both fields.
func (r *Client) GetWithTimeout(ctx context.Context, key string, timeout time.Duration) (string, error) {
	if r == nil || r.client == nil {
		return "", errors.New("redis client not configured")
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	val, err := r.client.Get(timeoutCtx, key).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return "", nil
		}
		return "", err
	}
	return val, nil
}

// DeleteKeyWithTimeout deletes key with a per-call deadline.
func (r *Client) DeleteKeyWithTimeout(ctx context.Context, key string, timeout time.Duration) error {
	if r == nil || r.client == nil {
		return errors.New("redis client not configured")
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.client.Del(timeoutCtx, key).Err()
}

// IncrWithTimeout atomically increments key and returns the new value
// with a per-call deadline.
func (r *Client) IncrWithTimeout(ctx context.Context, key string, timeout time.Duration) (int64, error) {
	if r == nil || r.client == nil {
		return 0, errors.New("redis client not configured")
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.client.Incr(timeoutCtx, key).Result()
}

// Close releases the underlying connection pool. Safe to call on a nil
// receiver or unbuilt client.
func (r *Client) Close() error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Close()
}
