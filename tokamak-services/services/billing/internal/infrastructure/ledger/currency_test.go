package ledger

import (
	"context"
	"testing"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// TestAuthorizeCarriesItsCurrencyOnIssueAndOnReplay is the second billing-side
// blocker C1 recorded.
//
// Core validates the granted ceiling against the currency it asked for and FAILS
// CLOSED without one, so an answer that omits it refuses the admission. The
// REPLAY half matters as much as the issue: AZ-12 makes a replayed Authorize
// answer with the stored result, and core's grant predicate — a 2xx whose
// resulting state still holds a reservation — matches that answer too. So a lost
// response, which is the exact case idempotency exists for, must not produce a
// 503 on the retry.
func TestAuthorizeCarriesItsCurrencyOnIssueAndOnReplay(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5704)
	h.deposit(t, subject, "dep-currency", "100", nil)

	cmd := billing.AuthorizeCommand{
		ChargeEventID:  "ce-currency-1",
		SubjectID:      subject,
		MaxAmount:      money.MustParse("7.5"),
		Currency:       "USD",
		PricingVersion: "pv-1",
		OperationEpoch: fixedNow,
		OpID:           "op-currency-1",
		Now:            fixedNow,
	}
	issued, err := h.store.Authorize(ctx, cmd)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	requireCode(t, issued, 200, billingcontract.CodeAuthorized)
	if issued.Currency != "USD" {
		t.Fatalf("the grant states currency %q; core fails closed on a ceiling it cannot "+
			"denominate", issued.Currency)
	}
	if issued.Reserved != money.MustParse("7.5") {
		t.Fatalf("reserved = %s, want the full ceiling", issued.Reserved)
	}

	// The same operation again — a transport retry after a lost response.
	replay, err := h.store.Authorize(ctx, cmd)
	if err != nil {
		t.Fatalf("replay authorize: %v", err)
	}
	// AZ-12: the retry is answered from the row that already exists and writes
	// nothing new. What this pins is that the ANSWER is the same grant, in the
	// same currency, for the same live hold — and that its state still HOLDS a
	// reservation, which is precisely the predicate core uses to decide an answer
	// is a grant it may dispatch against.
	requireCode(t, replay, 200, billingcontract.CodeStoredResult)
	if !replay.State.HoldsReservation() {
		t.Fatalf("the replay answers state %q, which reserves nothing", replay.State)
	}
	if replay.Currency != "USD" {
		t.Fatalf("the replayed grant states currency %q; a stored result IS a grant and core "+
			"validates it the same way", replay.Currency)
	}
	if replay.Reserved != money.MustParse("7.5") {
		t.Fatalf("the replayed grant reserves %s, want 7.5; a non-positive ceiling is one core "+
			"refuses as bounding nothing (AZ-27), so the retry of a granted hold would 503",
			replay.Reserved)
	}
	if replay.State != issued.State {
		t.Fatalf("replay state %q != issued state %q", replay.State, issued.State)
	}
}

// TestResolvedAuthorizationReportsNoLiveHold pins the other direction of the same
// field: `reserved` is the LIVE hold, so a captured authorization reports zero.
//
// It matters because the replay fix re-derives the figure from the allocations: a
// version that summed every allocation, released or not, would report a resolved
// row as still holding money.
func TestResolvedAuthorizationReportsNoLiveHold(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5705)
	h.deposit(t, subject, "dep-resolved", "100", nil)
	h.authorize(t, subject, "ce-resolved", "9")
	h.resolve(t, "ce-resolved", captureEnvelope("ex-resolved", "4", "9", 1))

	after, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
		ChargeEventID:  "ce-resolved",
		SubjectID:      subject,
		MaxAmount:      money.MustParse("9"),
		Currency:       "USD",
		PricingVersion: "pv-1",
		OperationEpoch: fixedNow,
		OpID:           "op-resolved-replay",
		Now:            fixedNow,
	})
	if err != nil {
		t.Fatalf("authorize over a captured row: %v", err)
	}
	if !after.Reserved.IsZero() {
		t.Fatalf("a captured authorization reports reserved = %s; the hold was released, so the "+
			"truthful answer is zero", after.Reserved)
	}
	if after.Currency != "USD" {
		t.Fatalf("currency = %q, want the stored one", after.Currency)
	}
}

// TestResolveAnswersNoLiveHold pins the SAME field on the operation that
// RELEASES the hold, which is where re-deriving it naively went wrong.
//
// The truthful-state answer is built from the PRE-operation row — the row as it
// was when the transaction opened — so an accepted Resolve still sees its
// allocations at that point. Reporting them would answer `state: CAPTURED`
// alongside a live reservation the same transaction has just released, a response
// contradicting the wallet returned with it. The guard is on the RESULTING state:
// only ACTIVE and STRANDED still hold anything.
func TestResolveAnswersNoLiveHold(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0x5708)
	h.deposit(t, subject, "dep-resolve-hold", "100", nil)

	for _, tc := range []struct {
		name   string
		charge string
		env    func(id string) billing.Resolution
	}{
		{"capture", "ce-live-capture", func(id string) billing.Resolution {
			return captureEnvelope("ex-"+id, "4", "9", 1)
		}},
		{"release", "ce-live-release", func(id string) billing.Resolution {
			return releaseEnvelope("ex-"+id, "9", 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.authorize(t, subject, tc.charge, "9")
			out := h.resolve(t, tc.charge, tc.env(tc.charge))
			if out.HTTPStatus >= 400 {
				t.Fatalf("resolve refused: %d %s (%s)", out.HTTPStatus, out.Code, out.Problem)
			}
			if !out.Reserved.IsZero() {
				t.Fatalf("%s answered state %s with reserved = %s; the transaction released the "+
					"hold, so the answer contradicts the wallet it is returned with",
					tc.name, out.State, out.Reserved)
			}
		})
	}

	// A STRANDED hold, by contrast, IS still standing (AZ-1: stranded is ACTIVE
	// with an alarm attached), so the answer must keep reporting it.
	h.authorize(t, subject, "ce-live-strand", "9")
	stranded := h.strand(t, "ce-live-strand")
	if stranded.HTTPStatus >= 400 {
		t.Fatalf("strand refused: %d %s", stranded.HTTPStatus, stranded.Code)
	}
	if stranded.Reserved != money.MustParse("9") {
		t.Fatalf("a stranded authorization reports reserved = %s; the hold deliberately stays "+
			"(AZ-1, AZ-9)", stranded.Reserved)
	}

	// And a REFUSED operation leaves the row exactly as it was (AZ-6b), so the
	// live hold it still carries must still be reported.
	refused := h.cancel(t, "ce-live-strand")
	if refused.HTTPStatus < 400 {
		t.Fatalf("a cancel over STRANDED must be refused (AZ-9), got %d %s",
			refused.HTTPStatus, refused.Code)
	}
	if refused.Reserved != money.MustParse("9") {
		t.Fatalf("the refusal reports reserved = %s; AZ-6b leaves the row untouched, so the "+
			"hold is still live", refused.Reserved)
	}
}
