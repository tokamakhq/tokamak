package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"testing"

	authdatabase "tokamak/auth/internal/infrastructure/database"
)

// openTestStore provisions a throwaway schema on the Postgres referenced by
// TOKAMAK_AUTH_TEST_DB_DSN, runs the real auth migrations into it, and
// returns a Store bound to it. The schema is dropped on cleanup, so parallel
// packages and repeated runs never collide. Tests calling this are skipped
// when the env var is unset — plain `go test ./...` needs no infrastructure.
//
// Local example:
//
//	TOKAMAK_AUTH_TEST_DB_DSN=postgres://tokamak_user:pass@localhost:5432/tokamak_db?sslmode=disable
func openTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed store test")
	}

	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := "auth_test_" + hex.EncodeToString(raw)

	ctx := context.Background()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("run auth migrations into %s: %v", schema, err)
	}
	t.Cleanup(func() { dropTestSchema(t, dsn, schema) })

	store, err := OpenStore(ctx, StoreConfig{
		DSN:              dsn,
		Schema:           schema,
		JWTSecret:        "test-signing-secret",
		JWTIssuer:        "tokamak-auth",
		EncryptionSecret: "0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = store.db.Close() })
	return store
}

// insertBypassingBindingGuard fabricates an api_keys row that the PB-4 insert
// guard forbids — a pre-migration unbound row, or a shape (intent + binding
// together) that has no legitimate producer at all.
//
// It has to suspend trg_auth_api_key_requires_binding to do it, and that is the
// point rather than an inconvenience. The schema closes these shapes at
// the database layer, so they CANNOT be created by any normal path — including
// a test. Anything that wants one is either simulating history or constructing
// a state to prove a later guard catches, and this helper is the single place
// that says so out loud.
//
// The trigger is re-enabled on the way out even if the insert fails, so one
// fixture cannot silently disarm the guard for the rest of a test.
func insertBypassingBindingGuard(t *testing.T, store *Store, insert func() error) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx,
		`ALTER TABLE api_keys DISABLE TRIGGER trg_auth_api_key_requires_binding`); err != nil {
		t.Fatalf("disable binding guard: %v", err)
	}
	defer func() {
		if _, err := store.db.ExecContext(ctx,
			`ALTER TABLE api_keys ENABLE TRIGGER trg_auth_api_key_requires_binding`); err != nil {
			t.Fatalf("re-enable binding guard: %v", err)
		}
	}()
	if err := insert(); err != nil {
		t.Fatalf("insert pre-migration api key: %v", err)
	}
}

func dropTestSchema(t *testing.T, dsn, schema string) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Logf("cleanup: open db: %v", err)
		return
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)); err != nil {
		t.Logf("cleanup: drop schema %s: %v", schema, err)
	}
}
