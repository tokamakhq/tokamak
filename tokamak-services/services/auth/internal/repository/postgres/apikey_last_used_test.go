package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
)

func TestLastUsedDebouncerClaimsOncePerInterval(t *testing.T) {
	d := newLastUsedDebouncer(8)
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	if !d.claim("k1", t0, 5*time.Minute) {
		t.Fatal("first validation of a key must stamp")
	}
	if d.claim("k1", t0.Add(4*time.Minute+59*time.Second), 5*time.Minute) {
		t.Fatal("a second validation inside the interval must not stamp")
	}
	if !d.claim("k2", t0.Add(time.Second), 5*time.Minute) {
		t.Fatal("another key is independent")
	}
	if !d.claim("k1", t0.Add(5*time.Minute), 5*time.Minute) {
		t.Fatal("a validation once the interval has passed must stamp again")
	}
	// A clock that stepped backwards must not suppress writes forever.
	if !d.claim("k1", t0.Add(-time.Hour), 5*time.Minute) {
		t.Fatal("a backwards clock step must stamp")
	}
	d.forget("k2")
	if !d.claim("k2", t0.Add(2*time.Second), 5*time.Minute) {
		t.Fatal("a forgotten key (failed write) must be retried")
	}
}

func TestLastUsedDebouncerIsBounded(t *testing.T) {
	d := newLastUsedDebouncer(4)
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		d.claim(fmt.Sprintf("k%d", i), t0, 5*time.Minute)
		if n := d.len(); n > 4 {
			t.Fatalf("map grew to %d entries past its bound of 4", n)
		}
	}
	// Expired entries are reclaimed before live ones are dropped.
	d = newLastUsedDebouncer(2)
	d.claim("old", t0, time.Minute)
	d.claim("live", t0.Add(50*time.Second), time.Minute)
	d.claim("new", t0.Add(61*time.Second), time.Minute)
	if d.claim("live", t0.Add(62*time.Second), time.Minute) {
		t.Fatal("a live entry was dropped while an expired one could be reclaimed")
	}
}

// TestValidateAPIKeyDebouncesLastUsedAt is the DB-backed contract: the first
// accepted validation stamps, repeats inside the interval do not write, a
// stamp another replica made recently is not rewritten, an old stamp is
// refreshed, and a refused credential is never stamped.
func TestValidateAPIKeyDebouncesLastUsedAt(t *testing.T) {
	store := openTestStore(t)
	store.lastUsedInterval = 5 * time.Minute
	store.lastUsed = newLastUsedDebouncer(lastUsedMaxKeys)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-last-used-1", "last-used@example.com")

	const rawKey = "sk_test_last_used_debounce"
	id := seedClassedAPIKey(t, store, uid, rawKey, string(apikey.KindInference))

	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
		t.Fatalf("ValidateAPIKey = (%v, %v)", ok, err)
	}
	first := lastUsedAt(t, store, id)
	if first == nil {
		t.Fatal("the first accepted validation did not stamp last_used_at")
	}
	xmin := rowVersion(t, store, id)
	for i := 0; i < 20; i++ {
		if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
			t.Fatalf("repeat ValidateAPIKey = (%v, %v)", ok, err)
		}
	}
	if after := lastUsedAt(t, store, id); after == nil || !after.Equal(*first) {
		t.Fatalf("repeats inside the interval moved last_used_at: %v -> %v", first, after)
	}
	if got := rowVersion(t, store, id); got != xmin {
		t.Fatalf("repeats inside the interval rewrote the row (xmin %s -> %s)", xmin, got)
	}

	// Another replica (an empty process map) stamped it moments ago: the
	// conditional UPDATE matches nothing and writes no tuple.
	store.lastUsed = newLastUsedDebouncer(lastUsedMaxKeys)
	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
		t.Fatalf("ValidateAPIKey on a fresh replica = (%v, %v)", ok, err)
	}
	if got := rowVersion(t, store, id); got != xmin {
		t.Fatalf("a fresh replica rewrote a recent stamp (xmin %s -> %s)", xmin, got)
	}

	// A stamp older than the interval is refreshed.
	if _, err := store.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = now() - interval '10 minutes' WHERE id::text = $1`, id); err != nil {
		t.Fatal(err)
	}
	old := lastUsedAt(t, store, id)
	store.lastUsed = newLastUsedDebouncer(lastUsedMaxKeys)
	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
		t.Fatalf("ValidateAPIKey = (%v, %v)", ok, err)
	}
	if refreshed := lastUsedAt(t, store, id); refreshed == nil || !refreshed.After(*old) {
		t.Fatalf("an expired stamp was not refreshed: %v -> %v", old, refreshed)
	}

	// A refused (disabled) key is never stamped, even with an empty map.
	if _, err := store.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = NULL WHERE id::text = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.SetAPIKeyDisabled(ctx, id, true); err != nil || !ok {
		t.Fatalf("disable: (%v, %v)", ok, err)
	}
	store.lastUsed = newLastUsedDebouncer(lastUsedMaxKeys)
	if _, ok, _ := store.ValidateAPIKey(ctx, rawKey); ok {
		t.Fatal("disabled key resolved")
	}
	if used := lastUsedAt(t, store, id); used != nil {
		t.Fatalf("a refused attempt stamped last_used_at = %v", used)
	}

	// Interval 0 restores the write on every validation.
	if _, ok, err := store.SetAPIKeyDisabled(ctx, id, false); err != nil || !ok {
		t.Fatalf("enable: (%v, %v)", ok, err)
	}
	store.lastUsedInterval = 0
	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
		t.Fatalf("ValidateAPIKey = (%v, %v)", ok, err)
	}
	v1 := rowVersion(t, store, id)
	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); err != nil || !ok {
		t.Fatalf("ValidateAPIKey = (%v, %v)", ok, err)
	}
	if rowVersion(t, store, id) == v1 {
		t.Fatal("interval 0 must write on every validation")
	}
}

// rowVersion is the row's xmin: it changes exactly when a new tuple is written.
func rowVersion(t *testing.T, store *Store, id string) string {
	t.Helper()
	var out string
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT xmin::text FROM api_keys WHERE id::text = $1`, id).Scan(&out); err != nil {
		t.Fatalf("read xmin: %v", err)
	}
	return out
}
