package deposits_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestHistoryIsEveryPurchaseAndNotTheSweepsBacKlog.
//
// The ops query and the customer's history look superficially like the same
// listing, and they are complements. `ListNonterminalDeposits` selects on the
// SWEEP's eligibility — what the reconciler still has to ask the provider about
// — so a purchase that succeeded and was credited is exactly what it excludes.
// Building the customer surface on it would have produced a history that is
// emptiest when everything has worked, which is the worst possible failure mode
// for a screen a customer opens to check that their money arrived.
func TestHistoryIsEveryPurchaseAndNotTheSweepsBacklog(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xD201)

	settled := h.create(t, subject, "hist-settled", "25.00")
	sess := h.stripe.pay(settled.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_hist_1", sess, false))
	h.assertCreditedOnce(t, subject, settled.DepositID, "25.00")

	pending := h.create(t, subject, "hist-pending", "5.00")

	sweep, err := h.store.ListNonterminalDeposits(context.Background(),
		billing.DepositSweepQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if idsOf(sweep)[settled.DepositID] {
		t.Fatal("precondition: the sweep should have nothing left to ask about a " +
			"credited deposit; the rest of this test is about that gap")
	}

	history, err := h.store.ListDepositsBySubject(context.Background(),
		billing.DepositHistoryQuery{SubjectID: subject})
	if err != nil {
		t.Fatal(err)
	}
	got := idsOf(history)
	if !got[settled.DepositID] {
		t.Error("a credited purchase is the MAIN thing a history has to show")
	}
	if !got[pending.DepositID] {
		t.Error("and an in-flight one has to be there too")
	}
	if len(history) != 2 {
		t.Errorf("history has %d rows, want exactly the two this subject made", len(history))
	}
	// The credited row carries the figures support reads.
	for _, d := range history {
		if d.DepositID != settled.DepositID {
			continue
		}
		if d.CreditedPrincipal.IsZero() {
			t.Error("the credited principal must survive the list projection")
		}
		if d.Quote.ScheduleID == "" || d.Quote.Currency == "" {
			t.Error("the fee quote must survive it too; it is what the customer agreed to")
		}
	}
}

// TestHistoryNeverCrossesSubjects.
//
// The scoping is the subject and there is no query option that widens it. This
// is the assertion that a future filter cannot be written past the scope,
// because the scope is the query's own required field.
func TestHistoryNeverCrossesSubjects(t *testing.T) {
	h := newHarness(t)
	mine := h.subject(t, 0xD202)
	theirs := h.subject(t, 0xD203)

	ours := h.create(t, mine, "hist-mine", "5.00")
	notOurs := h.create(t, theirs, "hist-theirs", "5.00")

	got, err := h.store.ListDepositsBySubject(context.Background(),
		billing.DepositHistoryQuery{SubjectID: mine, Limit: billing.MaxDepositHistoryPage})
	if err != nil {
		t.Fatal(err)
	}
	ids := idsOf(got)
	if !ids[ours.DepositID] {
		t.Error("our own purchase is missing")
	}
	if ids[notOurs.DepositID] {
		t.Fatal("another subject's purchase reached this history")
	}

	// An empty subject is refused rather than answered, because the answer would
	// be every org's purchases.
	if _, err := h.store.ListDepositsBySubject(context.Background(),
		billing.DepositHistoryQuery{}); err == nil {
		t.Fatal("an unscoped history query must be refused, not answered")
	}
}

// TestHistoryPagesWithoutRepeatingOrSkipping.
//
// Against the real index and the real ORDER BY. The tie-break on `deposit_id`
// matters here in a way a fake cannot show: these rows are created in a tight
// loop, so several genuinely share a `created_at`, and a cursor that carried only
// the timestamp would either loop on them forever or lose one.
func TestHistoryPagesWithoutRepeatingOrSkipping(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xD204)

	const total = 7
	for i := 0; i < total; i++ {
		h.create(t, subject, fmt.Sprintf("hist-page-%d", i), "5.00")
	}

	seen := map[string]int{}
	q := billing.DepositHistoryQuery{SubjectID: subject, Limit: 2}
	for page := 0; page < total+2; page++ {
		got, err := h.store.ListDepositsBySubject(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range got {
			seen[d.DepositID]++
		}
		if len(got) < q.PageSize() {
			break
		}
		last := got[len(got)-1]
		q.Before, q.BeforeID = last.CreatedAt, last.DepositID
	}

	if len(seen) != total {
		t.Fatalf("paged over %d distinct deposits, want %d: %v", len(seen), total, seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("deposit %s appeared %d times", id, n)
		}
	}
}

// TestHistoryClampsThePageSize keeps one org's history from being a way to ask
// the table for a full scan.
func TestHistoryClampsThePageSize(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xD205)
	for i := 0; i < 3; i++ {
		h.create(t, subject, fmt.Sprintf("hist-clamp-%d", i), "5.00")
	}

	for _, limit := range []int{0, -1, billing.MaxDepositHistoryPage + 1, 1_000_000} {
		q := billing.DepositHistoryQuery{SubjectID: subject, Limit: limit}
		if q.PageSize() != billing.DefaultDepositHistoryPage {
			t.Errorf("limit %d resolves to %d, want the default %d",
				limit, q.PageSize(), billing.DefaultDepositHistoryPage)
		}
		got, err := h.store.ListDepositsBySubject(context.Background(), q)
		if err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
		if len(got) != 3 {
			t.Errorf("limit %d returned %d rows, want the 3 that exist", limit, len(got))
		}
	}
}

// TestHistoryRefusesAMalformedCursor.
//
// A cursor id that is not a deposit id would otherwise reach Postgres as a bad
// uuid cast. Silently restarting the page from the newest row instead reads to a
// customer as their history repeating itself — the exact thing this endpoint is
// opened to rule out.
func TestHistoryRefusesAMalformedCursor(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xD206)
	h.create(t, subject, "hist-cursor", "5.00")

	_, err := h.store.ListDepositsBySubject(context.Background(), billing.DepositHistoryQuery{
		SubjectID: subject,
		Before:    time.Now().UTC(),
		BeforeID:  "not-a-deposit-id",
	})
	if err == nil {
		t.Fatal("a malformed cursor must be refused, not silently restarted")
	}
}

func idsOf(ds []billing.Deposit) map[string]bool {
	out := make(map[string]bool, len(ds))
	for _, d := range ds {
		out[d.DepositID] = true
	}
	return out
}
