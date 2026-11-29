package deposits_test

import (
	"context"
	"testing"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The idempotency FAST PATH in `ApplyExternalRefund` is what these two tests are
// about, and it needs its own because it is a BYPASS.
//
// A refund whose `reversal` effect already exists is answered from the stored row
// rather than re-planned — re-planning against exposure that has since moved
// computes a smaller figure and presents it under the same key, which
// `appendEffect` then refuses on every redelivery forever. But `appendEffect` is
// also where every EQUALITY check on a duplicate lives, so a short-circuit past
// it skips those too unless it restates them. These pin the two it restates: the
// refund must still belong to the same deposit, and the provider must still
// report the same refund it did when we settled it.
//
// They call the store directly. The service never constructs either state — that
// is the point of them — so driving them through a webhook would be asserting
// what the fake gateway is willing to say rather than what the ledger enforces.

// externalRefund applies one provider refund object against a deposit, with the
// charge facts read from the deposit itself so the provenance, currency and
// livemode gates ahead of the fast path all pass. Those gates have their own
// tests; restating them in a fixture would only assert them twice.
func (h *harness) externalRefund(
	t *testing.T, depositID string, sess *fakeSession, refundID string, amountMinor int64,
) (billing.ExternalRefundResult, error) {
	t.Helper()
	dep := h.deposit(t, depositID)
	return h.store.ApplyExternalRefund(context.Background(), billing.ExternalRefundApplyCommand{
		DepositID: depositID,
		Charge: billing.ProviderChargeFacts{
			ChargeID:   sess.ChargeID,
			IntentID:   sess.PaymentIntentID,
			CustomerID: sess.CustomerID,
			Currency:   dep.Quote.Currency,
			Livemode:   sess.Livemode,
		},
		Refund: billing.ProviderRefund{
			RefundID: refundID, AmountMinor: amountMinor,
			Currency: dep.Quote.Currency, Status: "succeeded", State: billing.RefundSucceeded, Created: h.now,
		},
		Now: h.now,
	})
}

// TestAnExternalRefundReplayedAgainstADifferentDepositIsRefused pins LG-7's
// EQUALITY, not merely its uniqueness, on the path that bypasses it.
//
// One provider refund object belongs to one deposit. The same refund id arriving
// against a DIFFERENT deposit of the same wallet is a bridge or a provenance
// fault, and answering it from the stored row would report one deposit's
// reversal as another's — a wrong figure returned with no error at all, which is
// worse than the conflict it replaced.
func TestAnExternalRefundReplayedAgainstADifferentDepositIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4C9)
	depA, sessA := h.creditedDeposit(t, subject, "xrefa", principal100)
	depB, sessB := h.creditedDeposit(t, subject, "xrefb", principal100)

	// Settled against A: 50 of A's 100 exposure.
	res, err := h.externalRefund(t, depA, sessA, "re_b4c9", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Applied {
		t.Fatal("the first application of a refund must apply")
	}
	assertAmount(t, "the reversal A planned", res.Plan.Reversal, "50")

	// The identical retry against the SAME deposit is a replay, and is absorbed —
	// the behaviour the fast path exists for, asserted here so the refusals below
	// cannot be satisfied by simply refusing everything.
	replay, err := h.externalRefund(t, depA, sessA, "re_b4c9", 5000)
	if err != nil {
		t.Fatalf("an identical retry must be absorbed as a replay: %v", err)
	}
	if !replay.Reversal.Duplicate {
		t.Error("the retry was not reported as a duplicate")
	}
	assertAmount(t, "the replay's reported reversal", replay.Plan.Reversal, "50")
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4c9")); got != 1 {
		t.Errorf("reversal effects after the replay = %d, want 1", got)
	}

	// The same refund id against B is NOT a replay.
	_, err = h.externalRefund(t, depB, sessB, "re_b4c9", 5000)
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != "effect_semantics_conflict" {
		t.Fatalf("re_b4c9 replayed against a second deposit = %v, want effect_semantics_conflict", pe)
	}
	if pe.Alert == billingcontract.AlertNone {
		t.Error("a refund object claiming a second deposit must page: it is a provenance fault")
	}

	// And it wrote nothing. B is untouched, and A still holds the one reversal.
	depBRow := h.deposit(t, depB)
	assertAmount(t, "B's refunded_total", depBRow.RefundedTotal, "0")
	assertAmount(t, "B's reversible exposure", depBRow.ReversibleExposure, "100")
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4c9")); got != 1 {
		t.Errorf("reversal effects after the refusal = %d, want 1: a refusal writes nothing", got)
	}
	assertAmount(t, "A's refunded_total", h.deposit(t, depA).RefundedTotal, "50")
	h.assertInvariants(t)
}

// TestAProviderRevisingASettledRefundIsRefused pins EXACT amount equality on a
// settled refund, in both directions.
//
// A provider refund object is immutable once it has succeeded, so any change to
// its amount is a revision rather than a replay. The comparison is against what
// the provider reported when we settled it — recorded in
// `external_refund_settlements` — and NOT against the reversal we applied, which
// is capped by whatever exposure happened to be left and therefore says nothing
// about the refund's own size.
//
// That distinction is the whole finding. On a refund of 100 that met 50 of
// exposure, the stored reversal is 50, so a later report of 60 satisfies
// "refunded >= applied" and used to be absorbed silently — although the provider
// had just revised a settled refund from 100 down to 60. An upward revision was
// absorbed the same way, with the extra platform loss recorded nowhere.
func TestAProviderRevisingASettledRefundIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4CA)
	depositID, sess := h.creditedDeposit(t, subject, "xrefrev", principal100)

	// A dispute takes 60, leaving 40 of exposure. The refund of 100 therefore
	// splits: 40 revoked credit, 60 platform loss — and only the 40 reaches the
	// ledger, which is exactly the gap the settlement row closes.
	d := h.stripe.openDispute(sess.ID, "du_b4ca", "lost", 6000)
	h.deliver(t, disputeEvent("evt_b4ca_dispute", "charge.dispute.created", d))
	assertAmount(t, "exposure after the chargeback",
		h.deposit(t, depositID).ReversibleExposure, "40")

	first, err := h.externalRefund(t, depositID, sess, "re_b4ca", 10000)
	if err != nil {
		t.Fatal(err)
	}
	assertAmount(t, "the reversal", first.Plan.Reversal, "40")
	assertAmount(t, "the platform loss", first.Plan.PlatformLoss, "60")
	if !first.Settled {
		t.Error("the first application must report the settlement it wrote")
	}

	// The identical retry is a replay, and answers with the ORIGINAL split rather
	// than re-deriving one from exposure that has since moved.
	replay, err := h.externalRefund(t, depositID, sess, "re_b4ca", 10000)
	if err != nil {
		t.Fatalf("an identical retry must be absorbed as a replay: %v", err)
	}
	if !replay.Reversal.Duplicate {
		t.Error("the retry was not reported as a duplicate")
	}
	if replay.Settled {
		t.Error("a replay must not report itself as the call that settled the refund")
	}
	assertAmount(t, "the replay's reversal", replay.Plan.Reversal, "40")
	assertAmount(t, "the replay's platform loss", replay.Plan.PlatformLoss, "60")

	// THE FINDING. 60 is below the refund's 100 but ABOVE the 40 we reversed, so
	// the old `refunded >= applied` test accepted it.
	for _, revised := range []struct {
		name  string
		minor int64
	}{
		{"downward, but still above the applied reversal", 6000},
		{"downward, below the applied reversal", 3000},
		{"upward", 12000},
	} {
		_, err = h.externalRefund(t, depositID, sess, "re_b4ca", revised.minor)
		pe := billing.AsProtocolError(err)
		if pe == nil || pe.Code != "reversal_semantics_conflict" {
			t.Errorf("a %s revision = %v, want reversal_semantics_conflict", revised.name, pe)
			continue
		}
		if pe.Alert == billingcontract.AlertNone {
			t.Errorf("a %s revision must page: no retry can resolve it", revised.name)
		}
	}

	// None of it moved money.
	assertAmount(t, "refunded_total after the refusals",
		h.deposit(t, depositID).RefundedTotal, "40")
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4ca")); got != 1 {
		t.Errorf("reversal effects after the refusals = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestARefundThatReversedNothingIsStillARecordedSettlement pins the anchor for
// the outcome that has no ledger effect at all.
//
// When no exposure is left the whole refund is platform loss, and LG-7a forbids
// the zero-amount effect that would otherwise record it. So this refund used to
// leave NO durable trace: it could be presented again against another deposit
// without the replay check seeing it, and the loss counter had nothing
// exactly-once to count against.
func TestARefundThatReversedNothingIsStillARecordedSettlement(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4CB)
	depositID, sess := h.creditedDeposit(t, subject, "xrefzero", principal100)
	otherID, otherSess := h.creditedDeposit(t, subject, "xrefzero2", principal100)

	// A lost dispute takes the whole 100, so nothing is reversible.
	d := h.stripe.openDispute(sess.ID, "du_b4cb", "lost", 10000)
	h.deliver(t, disputeEvent("evt_b4cb_dispute", "charge.dispute.created", d))
	assertAmount(t, "exposure after the full chargeback",
		h.deposit(t, depositID).ReversibleExposure, "0")

	zero, err := h.externalRefund(t, depositID, sess, "re_b4cb", 2500)
	if err != nil {
		t.Fatal(err)
	}
	if zero.Plan.Reversal.IsPositive() {
		t.Fatalf("reversal = %s, want 0: no exposure remained", zero.Plan.Reversal)
	}
	assertAmount(t, "the platform loss", zero.Plan.PlatformLoss, "25")
	if !zero.Settled {
		t.Error("a refund that reversed nothing is still a settlement, and must say so")
	}
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4cb")); got != 0 {
		t.Errorf("reversal effects = %d, want 0: LG-7a forbids a zero-amount row", got)
	}

	// It is nevertheless REMEMBERED: a redelivery is a replay, not a fresh loss.
	again, err := h.externalRefund(t, depositID, sess, "re_b4cb", 2500)
	if err != nil {
		t.Fatalf("a redelivery must be absorbed: %v", err)
	}
	if again.Settled {
		t.Error("a redelivery must not report itself as the settling call; the loss " +
			"counter is keyed on that and would grow with retry volume")
	}
	assertAmount(t, "the replayed platform loss", again.Plan.PlatformLoss, "25")

	// And it cannot be re-attributed to a different deposit, which is precisely
	// what an effect-only check could not prevent for this outcome.
	_, err = h.externalRefund(t, otherID, otherSess, "re_b4cb", 2500)
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != "effect_semantics_conflict" {
		t.Fatalf("a fully-lost refund replayed against another deposit = %v, "+
			"want effect_semantics_conflict", pe)
	}
	// A revision of it is refused on the same rule as any other settled refund.
	_, err = h.externalRefund(t, depositID, sess, "re_b4cb", 3000)
	pe = billing.AsProtocolError(err)
	if pe == nil || pe.Code != "reversal_semantics_conflict" {
		t.Fatalf("a revised fully-lost refund = %v, want reversal_semantics_conflict", pe)
	}
	h.assertInvariants(t)
}

// TestAReconstructedSettlementIsNeverReplayAuthority pins the case described below.
//
// the schema's backfill cannot know what a pre-table refund was worth: the effect
// records the applied reversal, and whatever became platform loss was never
// written down. So a reconstructed row's `refund_amount` is a LOWER BOUND, and
// comparing equality against a lower bound proves nothing — a historical refund
// of 100 that reversed 50 is reconstructed as 50, and a provider reporting 50
// then matches exactly while the missing 50 stays unaccounted for.
//
// An equal-looking reconstructed row is therefore MORE dangerous than an unequal
// one, and the first version of this fix accepted exactly that: `Reconstructed`
// only changed the wording of the refusal when the amounts already differed. It
// now fails closed whatever the amounts say.
func TestAReconstructedSettlementIsNeverReplayAuthority(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4CC)
	depositID, sess := h.creditedDeposit(t, subject, "xrefrecon", principal100)

	// Settle a refund normally, then demote its row to the shape the backfill
	// would have produced: the reversal as the refund, no platform loss, and the
	// reconstructed flag set.
	if _, err := h.externalRefund(t, depositID, sess, "re_b4cc", 4000); err != nil {
		t.Fatal(err)
	}
	h.mustExec(t, `UPDATE external_refund_settlements
	                  SET refund_amount = reversal_amount, platform_loss = 0,
	                      reconstructed = true
	                WHERE provider_refund_id = $1`, "re_b4cc")

	// THE FINDING: the amounts now agree exactly, and it is still refused.
	_, err := h.externalRefund(t, depositID, sess, "re_b4cc", 4000)
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != "reversal_semantics_conflict" {
		t.Fatalf("a replay against a RECONSTRUCTED settlement whose amounts match = %v, "+
			"want reversal_semantics_conflict: a lower bound cannot certify a replay", pe)
	}
	if pe.Alert == billingcontract.AlertNone {
		t.Error("a reconstructed settlement needs a human, and must page")
	}
	// A differing amount is refused on the same rule, not a different one.
	_, err = h.externalRefund(t, depositID, sess, "re_b4cc", 9000)
	pe = billing.AsProtocolError(err)
	if pe == nil || pe.Code != "reversal_semantics_conflict" {
		t.Fatalf("a revision against a reconstructed settlement = %v, want "+
			"reversal_semantics_conflict", pe)
	}
	h.assertInvariants(t)
}

// TestAReversalWithNoSettlementIsRefusedRatherThanReanchored pins the cutover
// state: a `refund:` reversal effect exists, its settlement does not.
//
// the schema's backfill closes this for everything present when it runs. The window
// it cannot close is an older writer creating a reversal after the backfill's
// snapshot. Reaching the planning path in that state would mint replay authority
// out of whatever the caller reports now — and on the zero-exposure branch would
// record `reversal = 0` over a positive reversal effect.
func TestAReversalWithNoSettlementIsRefusedRatherThanReanchored(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4CD)
	depositID, sess := h.creditedDeposit(t, subject, "xrefstray", principal100)

	if _, err := h.externalRefund(t, depositID, sess, "re_b4cd", 3000); err != nil {
		t.Fatal(err)
	}
	// Delete the anchor, leaving the ledger effect behind: the cutover shape.
	h.mustExec(t, `DELETE FROM external_refund_settlements WHERE provider_refund_id = $1`,
		"re_b4cd")

	_, err := h.externalRefund(t, depositID, sess, "re_b4cd", 3000)
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != billing.CodeInternal {
		t.Fatalf("a reversal effect with no settlement = %v, want an invariant refusal: "+
			"it must not be planned again", pe)
	}
	// Nothing was re-planned and nothing was written twice.
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4cd")); got != 1 {
		t.Errorf("reversal effects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// mustExec runs a statement against the harness's schema. It exists for the two
// tests above and nothing else: both need a row shape no operation can produce —
// a backfilled settlement, and an effect whose settlement has been lost — because
// both describe states that arrive from a MIGRATION or a cutover rather than from
// this service running normally.
func (h *harness) mustExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.pool(t).Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
