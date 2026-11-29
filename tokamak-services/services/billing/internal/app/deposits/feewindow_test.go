package deposits_test

import (
	"context"
	"strings"
	"testing"
)

// The fee-window overlap rule under CONCURRENCY.
//
// the schema enforced "no overlapping windows per currency" with a BEFORE trigger
// that read the other rows. That is correct single-threaded and unsound in
// parallel: in READ COMMITTED each statement's snapshot is taken before it waits
// for anything, so two transactions inserting overlapping windows for one
// currency each see a table without the other's row and both commit. The rule
// then holds in the code that checks it and not in the data — and the data is
// what prices a purchase.
//
// the schema replaces it with an exclusion constraint, which is the same predicate
// enforced by the index that answers it. There is no window because there is no
// separate read.

// TestConcurrentOverlappingFeeWindowsCannotBothCommit is the two-connection
// proof. It cannot be written against a single connection, which is exactly why
// the trigger version passed every test it had.
func TestConcurrentOverlappingFeeWindowsCannotBothCommit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pool := h.pool(t)

	// Retire the seeded open-ended USD schedule so the two racers below are
	// competing over an empty span rather than against it. (Two OPEN-ended rows
	// were already impossible — the partial unique index covers that case — and
	// this test is about the finite windows it does not.)
	if _, err := pool.Exec(ctx,
		`UPDATE fee_schedules SET effective_to = '2026-01-01' WHERE fee_schedule_id = 'launch-usd-v1'`); err != nil {
		t.Fatalf("retire the seeded schedule: %v", err)
	}

	insert := `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, effective_to, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ($1, $2, 'USD', $3, $4, 0.06, 80, 500, 2500000, 2, 'half_up')`

	// Two SEPARATE connections, each in its own transaction, inserting windows
	// that overlap each other: [2026-06, 2027-06) and [2027-01, 2028-01).
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	second, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }()

	if _, err := first.Exec(ctx, insert, "race-usd-a", 2, "2026-06-01", "2027-06-01"); err != nil {
		t.Fatalf("the first insert must succeed: %v", err)
	}

	// The second insert overlaps the first's uncommitted range. With an exclusion
	// constraint it BLOCKS on the index entry rather than reading a snapshot that
	// does not contain it — so it is run in a goroutine and its verdict arrives
	// after the first transaction resolves.
	verdict := make(chan error, 1)
	go func() {
		_, e := second.Exec(ctx, insert, "race-usd-b", 3, "2027-01-01", "2028-01-01")
		verdict <- e
	}()

	if err := first.Commit(ctx); err != nil {
		t.Fatalf("commit the first: %v", err)
	}
	serr := <-verdict
	if serr == nil {
		t.Fatal("both concurrent inserts were accepted; the overlap rule is not enforced by the data")
	}
	if !strings.Contains(strings.ToLower(serr.Error()), "fee_schedules_no_overlap") {
		t.Errorf("the refusal should name the exclusion constraint, got: %v", serr)
	}

	// Exactly one of the two exists, and pricing is therefore deterministic.
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM fee_schedules WHERE fee_schedule_id IN ('race-usd-a','race-usd-b')`).
		Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d of the two racing schedules committed, want exactly 1", n)
	}
}

// TestAbuttingFeeWindowsAreStillAllowed is the control: the constraint refuses
// OVERLAP, not succession. Half-open [from, to) means a successor starting
// exactly where its predecessor ended is the supported shape, and a rule that
// rejected it would make every schedule change require a gap in pricing.
func TestAbuttingFeeWindowsAreStillAllowed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pool := h.pool(t)

	if _, err := pool.Exec(ctx,
		`UPDATE fee_schedules SET effective_to = '2027-01-01' WHERE fee_schedule_id = 'launch-usd-v1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('abut-usd-v2', 2, 'USD', '2027-01-01', 0.06, 80, 500, 2500000, 2, 'half_up')`); err != nil {
		t.Fatalf("an abutting successor must be permitted: %v", err)
	}
	// A GAP is permitted too — ActiveFeeSchedule refuses rather than defaulting
	// when nothing covers an instant, which is the fail-closed behaviour a gap
	// needs. There is no fail-closed reading of two applicable prices.
	if _, err := pool.Exec(ctx, `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, effective_to, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('gap-eur-v1', 1, 'EUR', '2030-01-01', '2031-01-01', 0.05, 100, 500, 1000000, 2, 'ceil')`); err != nil {
		t.Fatalf("a gapped window in another currency must be permitted: %v", err)
	}
}
