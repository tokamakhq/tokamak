package config

import "testing"

// TestSharedReturnsSameInstance guards the process-wide config identity:
// run.go and every wire injector must observe the exact same *Config, or
// admin overrides applied at boot land on an instance the serving path
// never reads (the bug this invariant was added for).
func TestSharedReturnsSameInstance(t *testing.T) {
	// The only env var Load requires (notEmpty) — everything else defaults.
	t.Setenv("DB_POSTGRESQL_WRITE_DSN", "postgres://test:test@localhost:5432/test")

	a, err := Shared()
	if err != nil {
		t.Fatalf("Shared() error: %v", err)
	}
	b, err := Shared()
	if err != nil {
		t.Fatalf("Shared() second call error: %v", err)
	}
	if a != b {
		t.Fatal("Shared() returned different instances across calls")
	}
	if got := GetGlobal(); got != a {
		t.Fatal("GetGlobal() diverged from Shared() — globalConfig must point at the shared instance")
	}
}
