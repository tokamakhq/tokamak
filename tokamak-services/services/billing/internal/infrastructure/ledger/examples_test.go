package ledger

import (
	"context"
	"math/rand"
	"sync"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// The ADR-0003 §8 worked examples, as integration fixtures.
//
// The ADR works all five out with numbers because "an equation that has never
// been evaluated is a hypothesis". These tests evaluate them against the real
// schema, transition by transition, asserting the SAME table the ADR prints —
// including its LG-1 column, which assertBalances re-derives from the rows.

// TestExample1PartialSpendChargeback: dep-1 principal 100, of which 30 was
// spent, then the whole 100 is charged back.
//
// The point is LG-12's scoping: the chargeback first revokes the deposit's OWN
// unspent 70, and only the already-spent 30 becomes debt. A reversal that swept
// any available lot would destroy the provenance a won dispute needs.
func TestExample1PartialSpendChargeback(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 101)

	// T1 — dep-1 credited.
	h.deposit(t, subject, "dep-1", "100", nil)
	h.assertBalances(t, subject, "100", "100", "0", "0")

	// T2 — capture 30.
	h.authorize(t, subject, "ce-1", "30")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "30", "30", 1))
	h.assertBalances(t, subject, "70", "70", "0", "0")

	// T3 — chargeback 100.
	res, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Revoked != money.MustParse("70") {
		t.Fatalf("revoked %s, want 70 (the deposit's own unspent value)", res.Revoked)
	}
	if res.DebtCreated != money.MustParse("30") {
		t.Fatalf("debt created %s, want 30 (only the already-spent portion)", res.DebtCreated)
	}
	h.assertBalances(t, subject, "-30", "0", "30", "0")

	// Plan §4.7: a dispute freezes the wallet — paid AND free traffic blocked.
	w := h.wallet(t, subject)
	if !w.Frozen() {
		t.Fatal("a chargeback must freeze the wallet")
	}
	if w.FreezeEpoch == 0 {
		t.Fatal("a freeze must bump freeze_epoch (AZ-34), or outstanding status leases stay valid")
	}
	avail, _ := w.Available()
	if !avail.IsZero() {
		t.Fatalf("available = %s, want 0", avail)
	}
}

// TestExample2DepositAfterDebt continues example 1: dep-2 principal 50 arrives
// against 30 of debt, so r = 30 and g = 20.
//
// The ADR is explicit that this writes TWO effects, not one, so the ledger
// itself records that 30 of this deposit went to debt (LG-9) — and that the
// deposit is PERMANENTLY refund-ineligible afterwards (LG-23).
func TestExample2DepositAfterDebt(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 102)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "30")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "30", "30", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	h.assertBalances(t, subject, "-30", "0", "30", "0")

	refundable := fixedNow.Add(24 * time.Hour)
	res := h.deposit(t, subject, "dep-2", "50", &refundable)
	if res.DebtRepaid != money.MustParse("30") || res.Spendable != money.MustParse("20") {
		t.Fatalf("split = %s / %s, want 30 / 20", res.DebtRepaid, res.Spendable)
	}
	h.assertBalances(t, subject, "20", "20", "0", "0")

	// LG-9: two effects, both keyed on the deposit id.
	if n := h.countEffects(t, "debt_repayment", "dep-2"); n != 1 {
		t.Fatalf("%d debt_repayment effects for dep-2, want 1", n)
	}
	if n := h.countEffects(t, "deposit_credit", "dep-2"); n != 1 {
		t.Fatalf("%d deposit_credit effects for dep-2, want 1", n)
	}

	// LG-22 R8 / LG-23: the deposit is refund-ineligible even though the lot it
	// created is entirely unspent and inside its window. Part of that money was
	// consumed the instant it landed — it discharged an obligation.
	lots := h.grantByKind(t, subject, billing.GrantPurchased)
	var dep2Lot billing.Grant
	for _, l := range lots {
		if l.SourceKey == "dep-2" {
			dep2Lot = l
		}
	}
	if dep2Lot.GrantID == "" {
		t.Fatal("no lot for dep-2")
	}
	failed := billing.CheckRefundEligibility(billing.RefundRequest{
		Now:                     fixedNow,
		Lot:                     dep2Lot,
		RequestedAmount:         dep2Lot.Remaining,
		DepositDebtRepaidAmount: res.DebtRepaid,
	})
	if !containsString(failed, billingcontract.RefundR8NoDebtRepayment) {
		t.Fatalf("dep-2 must be refund-ineligible (LG-23), failed conditions = %v", failed)
	}

	// purchased_principal counts the WHOLE principal, including the part that
	// discharged the obligation: 100 + 50.
	if w := h.wallet(t, subject); w.PurchasedPrincipal != money.MustParse("150").String() {
		t.Fatalf("purchased_principal = %s, want 150", w.PurchasedPrincipal)
	}
}

// TestDebtOnlyDepositReplayDoesNotMintCredit is the regression test for a
// free-money bug that per-effect idempotency could not see.
//
// Take principal P into a wallet owing exactly D = P. The first delivery splits
// to (repaid P, spendable 0) and — because LG-9 omits a zero leg — writes ONLY
// the `debt_repayment` effect, clearing the debt. The identical retry then
// re-reads the debt as ZERO, splits to (repaid 0, spendable P), finds no
// `deposit_credit` effect for the deposit (the first delivery never wrote one),
// inserts one, and mints a grant lot for P. The customer gets P for free, and
// LG-1 holds at every step so nothing downstream notices.
//
// The fix is to decide idempotency on the DEPOSIT, from the ledger, before the
// split is recomputed from a debt figure that has since moved.
func TestDebtOnlyDepositReplayDoesNotMintCredit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 120)

	// Manufacture debt of exactly 100: a 100 deposit, all of it spent, then
	// charged back in full.
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "100")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "100", "100", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	h.assertBalances(t, subject, "-100", "0", "100", "0")

	cmd := CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-2",
		Principal: money.MustParse("100"), Now: fixedNow,
	}
	first, err := h.store.CreditDeposit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if first.DebtRepaid != money.MustParse("100") || !first.Spendable.IsZero() {
		t.Fatalf("first delivery split = %s / %s, want 100 / 0", first.DebtRepaid, first.Spendable)
	}
	h.assertBalances(t, subject, "0", "0", "0", "0")

	replay, err := h.store.CreditDeposit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Duplicate {
		t.Fatal("the retry must report itself as a duplicate")
	}
	if replay.DebtRepaid != money.MustParse("100") || !replay.Spendable.IsZero() {
		t.Fatalf("the retry reported a DIFFERENT split (%s / %s); it must answer with the stored one",
			replay.DebtRepaid, replay.Spendable)
	}
	// The whole point: no lot, no second credit, nothing moved.
	h.assertBalances(t, subject, "0", "0", "0", "0")
	if n := h.countEffects(t, "deposit_credit", "dep-2"); n != 0 {
		t.Fatalf("%d deposit_credit effects for a debt-only deposit, want 0", n)
	}
	if lots := h.grantByKind(t, subject, billing.GrantPurchased); len(lots) != 1 {
		t.Fatalf("%d purchased lots exist, want 1 (only dep-1's, now empty)", len(lots))
	}
	if w := h.wallet(t, subject); w.PurchasedPrincipal != money.MustParse("200").String() {
		t.Fatalf("purchased_principal = %s, want 200 (100 + 100, counted once)", w.PurchasedPrincipal)
	}
}

// TestCompensationIsBoundToItsOwnWallet is the regression test for the other
// critical: a dispute id is an idempotency key, never an authorization.
//
// Before the fix, every query in the compensation path filtered on the dispute
// id alone, so a command naming subject B with subject A's dispute id
// reconstructed A's provenance and restored A's value into B — and the resulting
// transaction could still satisfy LG-1 on B, so no invariant check would have
// caught it.
func TestCompensationIsBoundToItsOwnWallet(t *testing.T) {
	h := newHarness(t)
	victim := h.subject(t, 121)
	attacker := h.subject(t, 122)

	// The dispute belongs to `victim`.
	h.deposit(t, victim, "dep-1", "100", nil)
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: victim, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	before := h.wallet(t, attacker)

	// Compensating it against a DIFFERENT subject must be refused outright.
	_, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: attacker, DisputeID: "dsp-1", Now: fixedNow,
	})
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != "unknown_reversal" {
		t.Fatalf("compensating another subject's dispute = %v, want unknown_reversal", pe)
	}
	after := h.wallet(t, attacker)
	if after.LedgerBalance != before.LedgerBalance || after.GrantRemainingTotal != before.GrantRemainingTotal {
		t.Fatalf("the attacker's wallet moved from %s/%s to %s/%s",
			before.LedgerBalance, before.GrantRemainingTotal,
			after.LedgerBalance, after.GrantRemainingTotal)
	}
	h.assertInvariants(t, attacker)
	h.assertInvariants(t, victim)

	// And the rightful owner can still compensate it.
	if _, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: victim, DisputeID: "dsp-1", Now: fixedNow,
	}); err != nil {
		t.Fatalf("the owning subject must still be able to compensate: %v", err)
	}
	h.assertBalances(t, victim, "100", "100", "0", "0")
}

// TestReversalDoesNotRevokeARestitutionLot is the regression test for the LG-12
// over-match.
//
// A restitution grant records the REPAYING DEPOSIT in its provenance, because
// LG-13c makes that triple mandatory. Matching a reversal's scope on the deposit
// id ALONE therefore swept the restitution lot into a later reversal of that
// deposit — revoking money handed back for a different dispute, violating LG-I8,
// and producing the wrong revocation/debt split.
func TestReversalDoesNotRevokeARestitutionLot(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 123)

	// dsp-1 on dep-1 creates debt; dep-2 repays it; winning dsp-1 hands the
	// repaid money back as a restitution lot that NAMES dep-2.
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "100")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "100", "100", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	depExpiry := fixedNow.Add(90 * 24 * time.Hour)
	if _, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-2", Principal: money.MustParse("100"),
		ExpiresAt: &depExpiry, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	restitutions := h.grantByKind(t, subject, billing.GrantDebtRepaymentRestoration)
	if len(restitutions) != 1 || restitutions[0].Remaining != money.MustParse("100") {
		t.Fatalf("restitution lots = %+v, want one of 100", restitutions)
	}

	// Now charge dep-2 back. LG-12 scopes the revocation to dep-2's OWN lot; the
	// restitution lot merely mentions dep-2 and must be untouched.
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-2", DepositID: "dep-2",
		Amount: money.MustParse("100"), IncurredAt: fixedNow.Add(time.Hour), Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	restitutions = h.grantByKind(t, subject, billing.GrantDebtRepaymentRestoration)
	if len(restitutions) != 1 {
		t.Fatalf("%d restitution lots after the second reversal", len(restitutions))
	}
	if restitutions[0].RevocationAllocations.IsPositive() {
		t.Fatalf("the restitution lot was revoked by %s; LG-12 scopes a reversal to the deposit's OWN lots",
			restitutions[0].RevocationAllocations)
	}
	h.assertInvariants(t, subject)
}

// TestReversalReplayWithADifferentIncurredAtIsRefused pins that `incurred_at` is
// part of what makes two reversals "the same".
//
// It is what LG-11a orders repayment by, so it decides which obligation the next
// deposit pays off first. A retry that changes it is asserting a different
// position in the repayment queue for the same obligation — a divergent intent,
// which LG-7 refuses rather than absorbing as a replay.
func TestReversalReplayWithADifferentIncurredAtIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 124)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "60")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "60", "60", 1))

	apply := func(incurredAt time.Time) error {
		_, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
			SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
			Amount: money.MustParse("100"), IncurredAt: incurredAt, Now: fixedNow,
		})
		return err
	}
	if err := apply(fixedNow); err != nil {
		t.Fatal(err)
	}
	// The identical retry is a replay.
	if err := apply(fixedNow); err != nil {
		t.Fatalf("an identical retry must be a no-op: %v", err)
	}
	// A different incurred_at is not.
	err := apply(fixedNow.Add(48 * time.Hour))
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != "reversal_semantics_conflict" {
		t.Fatalf("a retry with a different incurred_at = %v, want reversal_semantics_conflict", pe)
	}
	h.assertInvariants(t, subject)
}

// TestExample3aDisputeWonBeforeRepayment: from example 1's end state, the
// dispute is won with nothing yet repaid.
//
// The net position must land exactly where T2 of example 1 left it — 100
// purchased, 30 spent, 70 spendable — so the reversal round trip leaves no
// residue.
func TestExample3aDisputeWonBeforeRepayment(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 103)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "30")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "30", "30", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RestoredInPlace != money.MustParse("70") {
		t.Fatalf("restored in place = %s, want the EXACT revocation of 70 (LG-I9)", res.RestoredInPlace)
	}
	if res.DebtReduced != money.MustParse("30") {
		t.Fatalf("debt reduced = %s, want 30", res.DebtReduced)
	}
	if len(res.Restitutions) != 0 {
		t.Fatalf("nothing was repaid, so no restitution grant is owed; got %d", len(res.Restitutions))
	}
	h.assertBalances(t, subject, "70", "70", "0", "0")
	if w := h.wallet(t, subject); w.Frozen() {
		t.Fatal("a won dispute must clear the freeze")
	}
	if n := h.countEffects(t, "reversal_compensation", "dsp-1"); n != 1 {
		t.Fatalf("%d compensation effects, want 1", n)
	}
}

// TestExample3bDisputeWonAfterRepayment is the case the ADR calls out as the one
// a naive implementation gets wrong.
//
// Naively "reversing the debt increase" would set outstanding_debt = -30,
// violating LG-5, and the 30 the customer actually paid would VANISH. LG-13
// instead reduces the debt only by the still-outstanding portion (here zero) and
// hands the repaid 30 back as a spendable restitution grant.
//
// Independent check from the ADR: the customer paid in 100 (dep-1, restored to
// us by the won dispute) + 50 (dep-2) = 150, and spent 30. They should hold 120.
func TestExample3bDisputeWonAfterRepayment(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 104)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "30")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "30", "30", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	depExpiry := fixedNow.Add(90 * 24 * time.Hour)
	if _, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-2", Principal: money.MustParse("50"),
		ExpiresAt: &depExpiry, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	h.assertBalances(t, subject, "20", "20", "0", "0")

	res, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RestoredInPlace != money.MustParse("70") {
		t.Fatalf("restored in place = %s, want 70", res.RestoredInPlace)
	}
	if !res.DebtReduced.IsZero() {
		t.Fatalf("debt reduced = %s, want 0: the obligation was already repaid, so reducing it again would drive the account negative", res.DebtReduced)
	}
	if len(res.Restitutions) != 1 {
		t.Fatalf("%d restitution grants, want exactly one per repayment record (LG-13 step 4)", len(res.Restitutions))
	}
	h.assertBalances(t, subject, "120", "120", "0", "0")

	// LG-13a: the restitution inherits the REPAYING DEPOSIT's snapshotted term,
	// exactly, because it is in the future. LG-13c: the provenance triple is
	// mandatory. LG-13/LG-28d: it is never refundable.
	restitutions := h.grantByKind(t, subject, billing.GrantDebtRepaymentRestoration)
	if len(restitutions) != 1 {
		t.Fatalf("%d restitution lots", len(restitutions))
	}
	r := restitutions[0]
	if r.Original != money.MustParse("30") {
		t.Fatalf("restitution amount = %s, want the repaid 30", r.Original)
	}
	if r.RefundableUntil != nil {
		t.Fatal("a restitution is not an unused purchase, so the 24h window must not apply (LG-13)")
	}
	if r.ExpiresAt == nil || !r.ExpiresAt.Equal(depExpiry) {
		t.Fatalf("restitution expires_at = %v, want the repaying deposit's snapshotted %v", r.ExpiresAt, depExpiry)
	}
	if r.ExpiryExtended {
		t.Fatal("a future term is preserved exactly, so it must not be marked extended")
	}
	for _, key := range []string{"dispute_id", "obligation_id", "deposit_id"} {
		if _, ok := r.Provenance[key]; !ok {
			t.Errorf("the restitution provenance triple is missing %q (LG-13c)", key)
		}
	}
}

// TestRestitutionWithAnElapsedTermIsExtended is LG-13a's third case and LG-13d.
//
// Handing back money that is already expired is not restitution. The replacement
// lifetime must be POSITIVE and the extension must be recorded: a zero lifetime
// yields a grant expiring at `now + 0`, i.e. credit the customer cannot spend,
// while the ledger identity holds perfectly and nothing downstream notices.
func TestRestitutionWithAnElapsedTermIsExtended(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 105)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "30")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "30", "30", 1))
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	elapsed := fixedNow.Add(-time.Hour)
	if _, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-2", Principal: money.MustParse("30"),
		ExpiresAt: &elapsed, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CompensateReversal(context.Background(), CompensateReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	lots := h.grantByKind(t, subject, billing.GrantDebtRepaymentRestoration)
	if len(lots) != 1 {
		t.Fatalf("%d restitution lots", len(lots))
	}
	r := lots[0]
	if !r.ExpiryExtended {
		t.Fatal("an already-elapsed term must be replaced AND recorded as extended (LG-13a)")
	}
	if r.ExpiresAt == nil || !r.ExpiresAt.After(fixedNow) {
		t.Fatalf("restitution expires_at = %v, want a future instant (LG-13d)", r.ExpiresAt)
	}
}

// TestCompensationIsIdempotent pins the effect key ('reversal_compensation',
// dispute_id).
func TestCompensationIsIdempotent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 106)
	h.deposit(t, subject, "dep-1", "100", nil)
	if _, err := h.store.ApplyReversal(context.Background(), billing.ReversalCommand{
		SubjectID: subject, DisputeID: "dsp-1", DepositID: "dep-1",
		Amount: money.MustParse("100"), IncurredAt: fixedNow, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	cmd := CompensateReversalCommand{SubjectID: subject, DisputeID: "dsp-1", Now: fixedNow}
	if _, err := h.store.CompensateReversal(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	h.assertBalances(t, subject, "100", "100", "0", "0")
	again, err := h.store.CompensateReversal(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Duplicate {
		t.Fatal("a repeated compensation must report itself as a duplicate")
	}
	h.assertBalances(t, subject, "100", "100", "0", "0")
}

// TestExample5DownwardCorrectionRestoresTheOriginalLots is the ADR's example 5,
// end to end through the late-evidence path.
//
// Independent check from the ADR: 140 paid in, true cost 35, so 105 remains —
// and g6 is restored to exactly its original 100, because the correction put the
// money back where it came from rather than into a fresh lot.
func TestExample5DownwardCorrectionRestoresTheOriginalLots(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 107)
	// g5 has the EARLIER expiry, so LG-10 allocates it first.
	earlier := fixedNow.Add(24 * time.Hour)
	later := fixedNow.Add(48 * time.Hour)
	if _, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-4", Principal: money.MustParse("40"),
		ExpiresAt: &earlier, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID: subject, DepositID: "dep-5", Principal: money.MustParse("100"),
		ExpiresAt: &later, Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	h.assertBalances(t, subject, "140", "140", "0", "0")

	// T1 — authorize 60: hold 40 from g5 + 20 from g6. `available` drops from
	// 140 to 80 while `ledger_balance` stays 140: a hold is not a debit.
	res := h.authorize(t, subject, "ce-9", "60")
	if len(res.Allocations) != 2 {
		t.Fatalf("allocations = %+v, want two lots", res.Allocations)
	}
	if res.Allocations[0].Amount != money.MustParse("40") || res.Allocations[1].Amount != money.MustParse("20") {
		t.Fatalf("hold split = %s / %s, want 40 / 20", res.Allocations[0].Amount, res.Allocations[1].Amount)
	}
	h.assertBalances(t, subject, "140", "140", "0", "60")
	w := h.wallet(t, subject)
	avail, _ := w.Available()
	if avail != money.MustParse("80") {
		t.Fatalf("available = %s, want 80", avail)
	}

	// T2 — capture 55: allocate 40 from g5 and 15 from g6, release the residual 5.
	h.resolve(t, "ce-9", captureEnvelope("ex-9", "55", "60", 1))
	h.assertBalances(t, subject, "85", "85", "0", "0")

	// T3 — late downward evidence: the true rated cost was 35, so the customer
	// is owed 20.
	out, err := h.store.ApplyLateEvidence(context.Background(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID:    "ev-1",
			ExecutionID:   "ex-9",
			ChargeEventID: "ce-9",
			RevisedRated:  money.MustParse("35"),
			LossKind:      billingcontract.LossNone,
			LossAmount:    money.Zero,
		},
		Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome.HTTPStatus != 200 {
		t.Fatalf("late evidence = %d %s: %s", out.Outcome.HTTPStatus, out.Outcome.Code, out.Outcome.Problem)
	}
	if out.Result.Obligations.IssueCustomerCredit != money.MustParse("20") {
		t.Fatalf("customer credit = %s, want 20", out.Result.Obligations.IssueCustomerCredit)
	}
	if out.CreditEffectID == "" {
		t.Fatal("the credit obligation must be DISCHARGED as a linked effect, not merely returned")
	}
	h.assertBalances(t, subject, "105", "105", "0", "0")

	// LG-18: the money went back where it came from. g6 is restored to exactly
	// its original 100.
	for _, lot := range h.grantByKind(t, subject, billing.GrantPurchased) {
		switch lot.SourceKey {
		case "dep-5":
			if lot.Remaining != money.MustParse("100") {
				t.Errorf("g6 remaining = %s, want its original 100", lot.Remaining)
			}
			if lot.Restorations != money.MustParse("15") {
				t.Errorf("g6 restorations = %s, want 15 (refilled FIRST, reverse of the spend)", lot.Restorations)
			}
		case "dep-4":
			if lot.Remaining != money.MustParse("5") {
				t.Errorf("g5 remaining = %s, want 5", lot.Remaining)
			}
			if lot.Restorations != money.MustParse("5") {
				t.Errorf("g5 restorations = %s, want 5", lot.Restorations)
			}
		}
	}
	// No lot was created: the correction restored the originals rather than
	// silently extending expiry and changing spend priority.
	if lots := h.grantByKind(t, subject, billing.GrantCorrectionCredit); len(lots) != 0 {
		t.Fatalf("%d replacement lots created, want 0 while the originals are available", len(lots))
	}
}

// TestLateEvidenceOnACappedSettlement walks AT-37h's own worked cases, which are
// the ones AT-37a exists for: direction is measured against the settled RATED
// amount, not the settled charge.
//
// Baseline: rated 80 against a ceiling of 60, so the charge is 60 and 20 is
// booked as loss. A revision to 70 is genuinely DOWNWARD — the platform's loss
// shrank from 20 to 10 — but a charge comparison reads 70 > 60 as upward and
// books a fictional new loss.
func TestLateEvidenceOnACappedSettlement(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 108)
	h.deposit(t, subject, "dep-1", "200", nil)
	h.authorize(t, subject, "ce-1", "60")

	capped := billing.Resolution{
		Kind:                    billingcontract.ResolutionCapture,
		ExecutionID:             "ex-1",
		Currency:                "USD",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		RatedActualKnown:        true,
		RatedActual:             money.MustParse("80"),
		CustomerCharge:          money.MustParse("60"),
		AuthorizedAmount:        money.MustParse("60"),
		LossKind:                billingcontract.LossRealized,
		LossAmount:              money.MustParse("20"),
		FenceToken:              1,
	}
	res := h.resolve(t, "ce-1", capped)
	requireCode(t, res, 200, billingcontract.CodeCaptured)
	// AZ-29/AT-28f: a rated cost above the ceiling is a real mispricing, so the
	// breaker trip is owed even though the capture itself is well-formed.
	if !res.Obligations.TripOverageBreaker {
		t.Fatal("a capped capture must return the breaker obligation")
	}
	if res.Obligations.RecordRealizedLoss != money.MustParse("20") {
		t.Fatalf("realized loss = %s, want 20", res.Obligations.RecordRealizedLoss)
	}
	h.assertBalances(t, subject, "140", "140", "0", "0")

	// Revision to 70: ReduceBookedLoss 10, no customer credit. AT-37e discharges
	// the reduction as an append-only linked fact, never by revising the original
	// loss record — that figure was correct for the evidence available then.
	out, err := h.store.ApplyLateEvidence(context.Background(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID: "ev-70", ExecutionID: "ex-1", ChargeEventID: "ce-1",
			RevisedRated: money.MustParse("70"),
			LossKind:     billingcontract.LossRealized,
			LossAmount:   money.MustParse("10"),
		},
		Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome.HTTPStatus != 200 {
		t.Fatalf("revision to 70 = %d %s: %s", out.Outcome.HTTPStatus, out.Outcome.Code, out.Outcome.Problem)
	}
	if out.Result.Obligations.ReduceBookedLoss != money.MustParse("10") {
		t.Fatalf("ReduceBookedLoss = %s, want 10", out.Result.Obligations.ReduceBookedLoss)
	}
	if !out.Result.Obligations.RecordRealizedLoss.IsZero() {
		t.Fatal("AT-37e: the two loss obligations are mutually exclusive on one record")
	}
	if !out.Result.Obligations.IssueCustomerCredit.IsZero() {
		t.Fatal("the customer already paid less than the corrected cost, so nothing is owed back (AT-37d)")
	}
	// No money moved: this revision only shrank the platform's recorded loss.
	h.assertBalances(t, subject, "140", "140", "0", "0")

	// Revision to 45: ReduceBookedLoss 20 AND IssueCustomerCredit 15 together —
	// AT-37k's exclusivity is between the two LOSS obligations, not between an
	// obligation and the rest of the record.
	out, err = h.store.ApplyLateEvidence(context.Background(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID: "ev-45", ExecutionID: "ex-1", ChargeEventID: "ce-1",
			RevisedRated: money.MustParse("45"),
			LossKind:     billingcontract.LossNone,
			LossAmount:   money.Zero,
		},
		Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome.HTTPStatus != 200 {
		t.Fatalf("revision to 45 = %d %s: %s", out.Outcome.HTTPStatus, out.Outcome.Code, out.Outcome.Problem)
	}
	if out.Result.Obligations.IssueCustomerCredit != money.MustParse("15") {
		t.Fatalf("customer credit = %s, want 15", out.Result.Obligations.IssueCustomerCredit)
	}
	// The cumulative loss is now zero, so the reduction is measured against the
	// 10 that stood after the previous revision, not against the original 20.
	if out.Result.Obligations.ReduceBookedLoss != money.MustParse("10") {
		t.Fatalf("ReduceBookedLoss = %s, want 10 (the delta from the CURRENT booked figure)", out.Result.Obligations.ReduceBookedLoss)
	}
	h.assertBalances(t, subject, "155", "155", "0", "0")

	// A later UPWARD revision must not claw the credit back (AT-37c).
	out, err = h.store.ApplyLateEvidence(context.Background(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID: "ev-70b", ExecutionID: "ex-1", ChargeEventID: "ce-1",
			RevisedRated: money.MustParse("70"),
			LossKind:     billingcontract.LossRealized,
			LossAmount:   money.MustParse("25"),
		},
		Now: fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome.HTTPStatus != 200 {
		t.Fatalf("later upward revision = %d %s: %s", out.Outcome.HTTPStatus, out.Outcome.Code, out.Outcome.Problem)
	}
	if !out.Result.Obligations.IssueCustomerCredit.IsZero() {
		t.Fatalf("a later upward revision moved the credit by %s; AT-37c forbids clawing it back",
			out.Result.Obligations.IssueCustomerCredit)
	}
	if out.Result.CumulativeCredit != money.MustParse("15") {
		t.Fatalf("cumulative credit = %s, want the issued 15 held", out.Result.CumulativeCredit)
	}
	// The platform absorbs the whole difference from the reduced net payment.
	if out.Result.Obligations.RecordRealizedLoss != money.MustParse("25") {
		t.Fatalf("realized loss delta = %s, want 25", out.Result.Obligations.RecordRealizedLoss)
	}
	h.assertBalances(t, subject, "155", "155", "0", "0")
}

// TestLateEvidenceReplayChangesNothing is AT-37j rule 1, and the failure it
// closes is specific: re-assigning the cumulative totals from a stored result
// makes the sequence ev1 -> ev2 -> replay(ev1) REWIND the booked loss from ev2's
// figure back to ev1's, un-booking real platform loss with no ReduceBookedLoss
// effect to account for it and no error raised.
func TestLateEvidenceReplayChangesNothing(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 109)
	h.deposit(t, subject, "dep-1", "200", nil)
	h.authorize(t, subject, "ce-1", "60")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "55", "60", 1))

	ev1 := billing.LateEvidence{
		EvidenceID: "ev-1", ExecutionID: "ex-1", ChargeEventID: "ce-1",
		RevisedRated: money.MustParse("45"),
		LossKind:     billingcontract.LossNone, LossAmount: money.Zero,
	}
	ev2 := billing.LateEvidence{
		EvidenceID: "ev-2", ExecutionID: "ex-1", ChargeEventID: "ce-1",
		RevisedRated: money.MustParse("35"),
		LossKind:     billingcontract.LossNone, LossAmount: money.Zero,
	}
	apply := func(ev billing.LateEvidence) billing.LateEvidenceCommandResult {
		out, err := h.store.ApplyLateEvidence(context.Background(),
			billing.LateEvidenceCommand{Evidence: ev, Now: fixedNow})
		if err != nil {
			t.Fatal(err)
		}
		if out.Outcome.HTTPStatus != 200 {
			t.Fatalf("evidence %s = %d %s: %s", ev.EvidenceID, out.Outcome.HTTPStatus, out.Outcome.Code, out.Outcome.Problem)
		}
		return out
	}
	apply(ev1) // credit 10 (55 - 45)
	apply(ev2) // credit a further 10 (45 -> 35)
	before := h.wallet(t, subject)

	replay, err := h.store.ApplyLateEvidence(context.Background(),
		billing.LateEvidenceCommand{Evidence: ev1, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if replay.Outcome.Code != billingcontract.CodeEvidenceStored {
		t.Fatalf("a replay = %s, want the stored result", replay.Outcome.Code)
	}
	after := h.wallet(t, subject)
	if after.LedgerBalance != before.LedgerBalance {
		t.Fatalf("a replay moved the balance from %s to %s; AT-37j rule 1 says it changes NOTHING",
			before.LedgerBalance, after.LedgerBalance)
	}
	h.assertInvariants(t, subject)
}

// TestLateEvidenceDivergentUnderAReusedKeyIsRefused is AT-37g: a reused
// idempotency key carrying a new intent is never a retry, and silently
// overwriting would replace one financial correction with another.
func TestLateEvidenceDivergentUnderAReusedKeyIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 110)
	h.deposit(t, subject, "dep-1", "200", nil)
	h.authorize(t, subject, "ce-1", "60")
	h.resolve(t, "ce-1", captureEnvelope("ex-1", "55", "60", 1))

	base := billing.LateEvidence{
		EvidenceID: "ev-1", ExecutionID: "ex-1", ChargeEventID: "ce-1",
		RevisedRated: money.MustParse("45"),
		LossKind:     billingcontract.LossNone, LossAmount: money.Zero,
	}
	if out, err := h.store.ApplyLateEvidence(context.Background(),
		billing.LateEvidenceCommand{Evidence: base, Now: fixedNow}); err != nil || out.Outcome.HTTPStatus != 200 {
		t.Fatalf("first application: %v / %+v", err, out.Outcome)
	}
	before := h.wallet(t, subject)

	divergent := base
	divergent.RevisedRated = money.MustParse("40")
	out, err := h.store.ApplyLateEvidence(context.Background(),
		billing.LateEvidenceCommand{Evidence: divergent, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome.HTTPStatus != 409 || out.Outcome.Code != billingcontract.CodeEvidenceConflict {
		t.Fatalf("a divergent resubmission = %d %s, want 409 late_evidence_conflict", out.Outcome.HTTPStatus, out.Outcome.Code)
	}
	if h.wallet(t, subject).LedgerBalance != before.LedgerBalance {
		t.Fatal("a refused correction must move nothing")
	}
}

// TestLateEvidenceIsRefusedWithoutASettledCapture pins the scope of AT-37: late
// evidence revises a SETTLED figure. After an audited RELEASE the difference is
// platform loss recorded on the attempt, not a customer-facing correction, so
// there is no baseline to correct against and the submission is refused rather
// than invented.
func TestLateEvidenceIsRefusedWithoutASettledCapture(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 111)
	h.deposit(t, subject, "dep-1", "100", nil)
	h.authorize(t, subject, "ce-1", "60")
	h.resolve(t, "ce-1", releaseEnvelope("ex-1", "60", 1))

	_, err := h.store.ApplyLateEvidence(context.Background(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID: "ev-1", ExecutionID: "ex-1", ChargeEventID: "ce-1",
			RevisedRated: money.MustParse("10"),
			LossKind:     billingcontract.LossRealized, LossAmount: money.MustParse("10"),
		},
		Now: fixedNow,
	})
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Status != 422 {
		t.Fatalf("late evidence against a released authorization = %v, want 422", pe)
	}
}

// TestEquationsHoldUnderConcurrentOperations is the §5 B2 gate's property test.
//
// Many goroutines drive a randomised mix of the typed operations against one
// wallet — deposits, authorizations, captures, releases, cancels, strands and
// expiries — and the invariants are re-derived FROM THE ROWS afterwards. The
// point is not that any individual operation succeeds (many legitimately refuse
// with 402 or a protocol conflict) but that no interleaving can leave the wallet
// in a state its own history does not support.
func TestEquationsHoldUnderConcurrentOperations(t *testing.T) {
	if testing.Short() {
		t.Skip("concurrency property test is not -short")
	}
	h := newHarness(t)
	subject := h.subject(t, 112)
	h.deposit(t, subject, "dep-seed", "1000", nil)

	const workers = 8
	const opsPerWorker = 25
	var wg sync.WaitGroup
	for wkr := 0; wkr < workers; wkr++ {
		wg.Add(1)
		go func(wkr int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(wkr) + 1))
			ctx := context.Background()
			for op := 0; op < opsPerWorker; op++ {
				ce := "ce-" + itoa(wkr) + "-" + itoa(op)
				switch rng.Intn(6) {
				case 0:
					// A deposit. Each is uniquely keyed, so none is a replay.
					_, _ = h.store.CreditDeposit(ctx, CreditDepositCommand{
						SubjectID: subject, DepositID: "dep-" + ce,
						Principal: money.MustParse("7"), Now: fixedNow,
					})
				case 1, 2:
					// Authorize then capture part of it.
					res, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
						ChargeEventID: ce, SubjectID: subject,
						MaxAmount: money.MustParse("4"), Currency: "USD", PricingVersion: "pv-1",
						OperationEpoch: fixedNow, Now: fixedNow,
					})
					if err != nil || res.HTTPStatus != 200 {
						continue
					}
					_, _ = h.store.Resolve(ctx, billing.ResolveCommand{
						ChargeEventID:  ce,
						Resolution:     captureEnvelope("ex-"+ce, "3", "4", 1),
						OperationEpoch: fixedNow, Now: fixedNow,
					})
				case 3:
					// Authorize then release.
					res, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
						ChargeEventID: ce, SubjectID: subject,
						MaxAmount: money.MustParse("4"), Currency: "USD", PricingVersion: "pv-1",
						OperationEpoch: fixedNow, Now: fixedNow,
					})
					if err != nil || res.HTTPStatus != 200 {
						continue
					}
					_, _ = h.store.Resolve(ctx, billing.ResolveCommand{
						ChargeEventID:  ce,
						Resolution:     releaseEnvelope("ex-"+ce, "4", 1),
						OperationEpoch: fixedNow, Now: fixedNow,
					})
				case 4:
					// Authorize then cancel — and sometimes cancel FIRST, which
					// exercises the tombstone path under contention.
					if rng.Intn(2) == 0 {
						_, _ = h.store.Cancel(ctx, billing.CancelCommand{
							ChargeEventID: ce, CancelReason: "race",
							NonContactProof: "never dispatched",
							OperationEpoch:  fixedNow, Now: fixedNow,
						})
					}
					_, _ = h.store.Authorize(ctx, billing.AuthorizeCommand{
						ChargeEventID: ce, SubjectID: subject,
						MaxAmount: money.MustParse("4"), Currency: "USD", PricingVersion: "pv-1",
						OperationEpoch: fixedNow, Now: fixedNow,
					})
					_, _ = h.store.Cancel(ctx, billing.CancelCommand{
						ChargeEventID: ce, CancelReason: "race",
						NonContactProof: "never dispatched",
						OperationEpoch:  fixedNow, Now: fixedNow,
					})
				case 5:
					// Authorize then strand, leaving the hold outstanding — the
					// state a naive `reserved` computation forgets about.
					res, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
						ChargeEventID: ce, SubjectID: subject,
						MaxAmount: money.MustParse("2"), Currency: "USD", PricingVersion: "pv-1",
						OperationEpoch: fixedNow, Now: fixedNow,
					})
					if err != nil || res.HTTPStatus != 200 {
						continue
					}
					_, _ = h.store.Strand(ctx, billing.StrandCommand{
						ChargeEventID: ce, StrandReason: "unknown",
						OperationEpoch: fixedNow, Now: fixedNow,
					})
				}
			}
		}(wkr)
	}
	wg.Wait()

	// The whole point: every equation holds, re-derived from the rows.
	h.assertInvariants(t, subject)

	// And the wallet must have actually done something, or the property test is
	// asserting invariants over an untouched wallet.
	w := h.wallet(t, subject)
	if w.LifetimeSettledSpend == "" || w.LifetimeSettledSpend == money.Zero.String() {
		t.Fatal("no capture landed; the property test exercised nothing")
	}
	if w.ReservedAuthorizations.IsNegative() {
		t.Fatalf("reserved went negative: %s", w.ReservedAuthorizations)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
