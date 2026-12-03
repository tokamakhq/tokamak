package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// Concurrent seeds of one token converge: whichever registers it, every
// caller asking for the same grant succeeds (the losers re-validate after the
// unique conflict) and exactly one row exists. A different grant, a revoked
// token and an expired token are still refused.
func TestSeedServiceTokenConcurrent(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_seed_" + hex.EncodeToString(raw)
	t.Setenv("TOKAMAK_AUTH_DB_DSN", dsn)
	t.Setenv("TOKAMAK_AUTH_DB_SCHEMA", schema)
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("TOKAMAK_LOCAL_SERVICE_TOKEN", "svc_"+strings.Repeat("t", 40))
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		_ = db.Close()
	})
	if _, err := runOut("migrate"); err != nil {
		t.Fatal(err)
	}

	const n = 8
	errs := make([]error, n)
	outs := make([]string, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			outs[i], errs[i] = runOut("seed-service-token", "--name", "tokamak-core", "--scopes", "provider:read,provider:write")
		}(i)
	}
	close(start)
	wg.Wait()
	registered := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("seed %d: %v", i, errs[i])
		}
		if strings.HasPrefix(outs[i], "registered") {
			registered++
		} else if !strings.Contains(outs[i], "already registered") {
			t.Fatalf("seed %d: unexpected output %q", i, outs[i])
		}
	}
	var rows int
	if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %q.service_tokens`, schema)).Scan(&rows); err != nil || rows != 1 || registered != 1 {
		t.Fatalf("one token, registered once: rows=%d registered=%d %v", rows, registered, err)
	}

	// The same token with a different grant is still refused.
	if _, err := runOut("seed-service-token", "--name", "tokamak-core", "--scopes", "provider:read"); err == nil || !strings.Contains(err.Error(), "supply a new token") {
		t.Fatalf("a mismatched grant is refused: %v", err)
	}
	// Expired and revoked are refused too, never revived.
	for _, stmt := range []string{
		`UPDATE %q.service_tokens SET expires_at = now() - interval '1 minute'`,
		`UPDATE %q.service_tokens SET expires_at = now() + interval '1 day', revoked_at = now()`,
	} {
		if _, err := db.Exec(fmt.Sprintf(stmt, schema)); err != nil {
			t.Fatal(err)
		}
		if _, err := runOut("seed-service-token", "--name", "tokamak-core", "--scopes", "provider:read,provider:write"); err == nil || !strings.Contains(err.Error(), "not usable") {
			t.Fatalf("an unusable token is refused: %v", err)
		}
	}
}
