package ledger

import (
	"context"
	"testing"
	"time"
)

// LiveDelegationRevocations is on the authentication path and its failure mode
// is a boot-time refusal: SnapshotRevocation's first load is synchronous and
// fatal, so a column name or type this query gets wrong takes the service down
// on deploy rather than failing a request.
//
// SnapshotRevocation's own tests use a fake loader, and the migration test runs
// the same SQL text through database/sql. Neither exercises THIS function
// through pgx against the real schema — which is the only thing that catches a
// scan-target mismatch. Hence a DB-backed test.
func TestLiveDelegationRevocationsReadsThroughPgx(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Empty set on a fresh schema: no rows, and crucially no error. An error
	// here is what refuses the boot.
	got, err := h.store.LiveDelegationRevocations(ctx)
	if err != nil {
		t.Fatalf("empty set: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("fresh schema should hold no revocations, got %v", got)
	}

	pool := h.rawPool(t)
	insert := func(jti string, expires time.Duration) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO delegation_revocations (jti, expires_at) VALUES ($1, now() + $2::interval)`,
			jti, expires.String()); err != nil {
			t.Fatalf("insert %s: %v", jti, err)
		}
	}
	insert("live-1", time.Minute)
	insert("live-2", 5*time.Minute)
	insert("expired-1", -time.Second)

	got, err = h.store.LiveDelegationRevocations(ctx)
	if err != nil {
		t.Fatalf("populated set: %v", err)
	}
	seen := map[string]bool{}
	for _, j := range got {
		seen[j] = true
	}
	if !seen["live-1"] || !seen["live-2"] {
		t.Fatalf("live revocations missing from %v", got)
	}
	// The filter is the reason the whole design works: an unbounded set could
	// not be held in memory and refreshed every two seconds.
	if seen["expired-1"] {
		t.Fatalf("expired revocation must not be returned, got %v", got)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly the two live rows, got %v", got)
	}
}
