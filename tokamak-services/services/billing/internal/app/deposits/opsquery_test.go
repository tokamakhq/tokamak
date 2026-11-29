package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestOpsAgeFilterIsAppliedBeforeTheLimit is the query an operator runs when
// something is wrong, and it has to answer the question they actually asked.
//
// The sweep and the ops listing want DIFFERENT orderings, and conflating them
// silently loses the old rows:
//
//   - the SWEEP asks "what is due?" and orders by `next_reconcile_at`, because
//     that is the work queue.
//   - an OPERATOR asks "what is stuck?" and needs oldest-first by `created_at`,
//     because age is the symptom.
//
// A per-deposit exponential backoff makes those orderings actively opposed: the
// oldest deposit has failed the most times, so it has the LARGEST
// `next_reconcile_at` and sorts LAST. Take a `LIMIT` in sweep order over a
// backlog of young deposits and the old ones fall off the end — and then an
// age filter applied afterwards, in Go, returns an empty list. Which reads as
// "nothing is stuck".
//
// So the age cutoff has to be in the SQL, before the limit.
func TestOpsAgeFilterIsAppliedBeforeTheLimit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB701)

	// One genuinely old deposit, created first and then aged.
	old := h.create(t, subject, "op-ancient", "25.00")
	h.advance(48 * time.Hour)
	// Push its backoff far out, exactly as repeated reconcile failures would, so
	// it sorts LAST in sweep order.
	if err := h.store.RecordReconcileOutcome(context.Background(), old.DepositID,
		9, h.now.Add(12*time.Hour), "provider unreachable"); err != nil {
		t.Fatal(err)
	}

	// A crowd of young deposits, all due sooner than the old one.
	const young = 12
	for i := 0; i < young; i++ {
		h.create(t, subject, "op-young-"+string(rune('a'+i)), "5.00")
	}

	cutoff := 24 * time.Hour

	// The operator's query: everything older than a day, with a limit SMALLER
	// than the young crowd. In sweep order the old deposit is beyond the limit.
	got, err := h.store.ListNonterminalDeposits(context.Background(), billing.DepositSweepQuery{
		CreatedBefore: h.now.Add(-cutoff),
		OldestFirst:   true,
		Limit:         5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("the age-filtered listing returned %d deposits, want exactly the 1 old one "+
			"(a limit taken in sweep order would have returned 0)", len(got))
	}
	if got[0].DepositID != old.DepositID {
		t.Errorf("returned deposit %s, want the old %s", got[0].DepositID, old.DepositID)
	}

	// And with no age filter the same query still sees everything, so the filter
	// is a filter and not a permanent narrowing.
	all, err := h.store.ListNonterminalDeposits(context.Background(), billing.DepositSweepQuery{
		OldestFirst: true, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != young+1 {
		t.Errorf("the unfiltered listing returned %d deposits, want %d", len(all), young+1)
	}
	// Oldest first, so the aged deposit leads.
	if all[0].DepositID != old.DepositID {
		t.Errorf("oldest-first ordering put %s first, want %s", all[0].DepositID, old.DepositID)
	}
}

// TestSweepOrderingIsUnchanged pins the other half: the sweep still walks its
// own queue in backoff order, so the ops ordering has not been imposed on it.
//
// It matters because the two share one query. A sweep that walked oldest-first
// would spend every pass re-reading the deposit whose backoff says not yet,
// while newly due ones waited behind it.
func TestSweepOrderingIsUnchanged(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB702)

	first := h.create(t, subject, "op-first", "25.00")
	h.advance(time.Hour)
	second := h.create(t, subject, "op-second", "25.00")

	// The older deposit is pushed far out; the newer one is due now.
	if err := h.store.RecordReconcileOutcome(context.Background(), first.DepositID,
		5, h.now.Add(6*time.Hour), "backing off"); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.ListNonterminalDeposits(context.Background(), billing.DepositSweepQuery{
		DueBefore: h.now, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DepositID != second.DepositID {
		t.Fatalf("the sweep should see only the due deposit %s, got %d rows", second.DepositID, len(got))
	}
}
