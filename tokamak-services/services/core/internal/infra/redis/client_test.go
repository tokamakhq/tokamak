package redis

import (
	"testing"

	"tokamak/core/internal/config"
)

// REDIS_URL in the redis:// form (.env.shared.example) must be parsed as a
// URL, not dialled as the literal address "redis://redis:6379/0".
func TestBuildOptionsAcceptsARedisURL(t *testing.T) {
	cfg := &config.Config{RedisPoolSize: 7, RedisMinIdleConns: 1, RedisPassword: "from-env"}
	opts, err := buildOptions(cfg, "redis://redis:6379/3")
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Addrs) != 1 || opts.Addrs[0] != "redis:6379" || opts.DB != 3 || opts.PoolSize != 7 {
		t.Fatalf("redis:// URL parsed as %+v", opts)
	}
	if opts.Password != "from-env" {
		t.Fatal("REDIS_PASSWORD applies when the URL carries none")
	}
	opts, err = buildOptions(cfg, "rediss://user:pw@cache.internal:6380/0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Addrs[0] != "cache.internal:6380" || opts.Password != "pw" || opts.Username != "user" || opts.TLSConfig == nil {
		t.Fatalf("rediss:// URL parsed as %+v", opts)
	}
	if _, err := buildOptions(cfg, "redis://host:6379/notadb"); err == nil {
		t.Fatal("a malformed URL must be refused")
	}
	// The host:port list form is unchanged.
	opts, err = buildOptions(&config.Config{RedisMode: "single"}, "a:6379, b:6379")
	if err != nil || len(opts.Addrs) != 1 || opts.Addrs[0] != "a:6379" {
		t.Fatalf("host:port form: %+v %v", opts, err)
	}
}
