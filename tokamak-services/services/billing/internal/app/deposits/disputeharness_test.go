package deposits_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// B4a's harness additions. They are deliberately thin: every one of them either
// reads a row the assertions are made against, or performs the ONE sequence that
// produces a state there is no operation to create directly.

// disputeRow reads a dispute the way the ops surface does.
func (h *harness) disputeRow(t *testing.T, disputeID string) billing.Dispute {
	t.Helper()
	d, err := h.store.ReadDispute(context.Background(), disputeID)
	if err != nil {
		t.Fatalf("read dispute %s: %v", disputeID, err)
	}
	return d
}

// freezeHolds is the SET the freeze is derived from. Every "unfreeze only when the
// last dispute closes" assertion is made against this rather than against
// `frozen_at`, because the column is the materialized answer and the set is the
// reason.
func (h *harness) freezeHolds(t *testing.T, subject string) []billing.FreezeHold {
	t.Helper()
	holds, err := h.store.ListFreezeHolds(context.Background(), subject, true)
	if err != nil {
		t.Fatalf("list freeze holds for %s: %v", subject, err)
	}
	return holds
}

func (h *harness) grants(t *testing.T, subject string) []billing.Grant {
	t.Helper()
	lots, err := h.store.ListGrants(context.Background(), subject)
	if err != nil {
		t.Fatalf("list grants for %s: %v", subject, err)
	}
	return lots
}

// lotFor returns the lot a deposit created, which is the lot LG-12 revokes and
// LG-13 restores.
func (h *harness) lotFor(t *testing.T, subject, depositID string) billing.Grant {
	t.Helper()
	for _, g := range h.grants(t, subject) {
		if g.SourceKey == depositID {
			return g
		}
	}
	t.Fatalf("no lot exists for deposit %s", depositID)
	return billing.Grant{}
}

// spend captures `amount` against the wallet through the authorization protocol.
//
// It is the real sequence — authorize, then resolve with a CAPTURE — because
// `spend_allocations` is what a partial-spend chargeback is measured against, and
// a test that wrote that column directly would prove nothing about the revocation
// arithmetic.
func (h *harness) spend(t *testing.T, subject, prefix, amount string) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
		ChargeEventID: prefix + "-ce", SubjectID: subject, MaxAmount: money.MustParse(amount),
		Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
	}); err != nil {
		t.Fatalf("authorize %s for %s: %v", amount, subject, err)
	}
	if _, err := h.store.Resolve(ctx, billing.ResolveCommand{
		ChargeEventID: prefix + "-ce",
		Resolution: billing.Resolution{
			Kind: "CAPTURE", ExecutionID: prefix + "-ex", Currency: "USD",
			PricingVersion: "pv-1", SettlementPolicyVersion: "sp-1",
			RatedActualKnown: true,
			RatedActual:      money.MustParse(amount),
			CustomerCharge:   money.MustParse(amount),
			AuthorizedAmount: money.MustParse(amount),
			LossKind:         "NONE",
			FenceToken:       1,
			OccurredAt:       h.now,
		},
		OperationEpoch: h.now, Now: h.now,
	}); err != nil {
		t.Fatalf("capture %s for %s: %v", amount, subject, err)
	}
}

// creditedDeposit runs the whole purchase-and-pay sequence and returns the
// deposit id and the paid session, which is what a dispute or a refund needs to
// exist at all.
func (h *harness) creditedDeposit(t *testing.T, subject, prefix, amount string) (string, *fakeSession) {
	t.Helper()
	res := h.create(t, subject, prefix+"-key", amount)
	sess := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_"+prefix+"_paid", sess, false))
	dep := h.deposit(t, res.DepositID)
	if !dep.CreditedPrincipal.IsPositive() {
		t.Fatalf("deposit %s was not credited", res.DepositID)
	}
	return res.DepositID, sess
}

// refundEligibility runs LG-22's check the way B4b's saga will, from rows read
// here rather than from figures a caller made up (LG-24a).
func (h *harness) refundEligibility(t *testing.T, subject, depositID string) []string {
	t.Helper()
	lot := h.lotFor(t, subject, depositID)
	w := h.wallet(t, subject)
	dep := h.deposit(t, depositID)
	return billing.CheckRefundEligibility(billing.RefundRequest{
		Now:                     h.now,
		Lot:                     lot,
		RequestedAmount:         lot.Remaining,
		WalletFrozen:            w.Frozen(),
		OutstandingDebt:         w.OutstandingDebt,
		DepositDebtRepaidAmount: dep.DebtRepaidAmount,
	})
}

// recordedOutcome is what the inbox row SAYS about an event, as opposed to what
// the ledger holds.
//
// It is read in tests because it is read in production: the outcome and its detail
// are what an operator sees when they ask why an event moved no money, and a row
// that describes only the last of several refunds is a row that misleads them.
type recordedOutcome struct {
	outcome string
	detail  string
}

func (h *harness) eventOutcome(t *testing.T, eventID string) recordedOutcome {
	t.Helper()
	var got recordedOutcome
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT coalesce(outcome,''), coalesce(outcome_detail,'')
		 FROM payment_events WHERE provider_event_id = $1`, eventID).
		Scan(&got.outcome, &got.detail); err != nil {
		t.Fatal(err)
	}
	return got
}

// hasCode reports whether a refusal list contains one condition code.
func hasCode(codes []string, want string) bool {
	for _, c := range codes {
		if c == want {
			return true
		}
	}
	return false
}

// assertAmount compares a money value and says which one it was.
func assertAmount(t *testing.T, what string, got money.Amount, want string) {
	t.Helper()
	if got != money.MustParse(want) {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

// effectAmount is the SIGNED amount of the one ledger effect under a source key,
// and whether such an effect exists at all.
//
// Counting effects proves a movement happened exactly once; it does not prove it
// happened for the right FIGURE. Where a reversal's split between revoked credit
// and platform loss is the thing under test, the amount is the assertion and the
// count is not.
//
// It answers in `money.Amount` rather than the raw column text so it composes
// with [assertAmount]: `amount::text` on a numeric(24,12) renders "-50.000000000000",
// and a suite that states its figures as "50" would then be comparing strings that
// only ever agree by accident. The sign is KEPT because it is a real assertion —
// a reversal is stored negated (see `applyReversal`), and a magnitude-only helper
// would pass on an effect posted the wrong way round.
func (h *harness) effectAmount(t *testing.T, effectType, sourceID string) (money.Amount, bool) {
	t.Helper()
	var raw string
	err := h.pool(t).QueryRow(context.Background(),
		`SELECT amount::text FROM ledger_effects WHERE effect_type = $1 AND source_id = $2`,
		effectType, sourceID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	amount, perr := money.Parse(raw)
	if perr != nil {
		t.Fatalf("parse the %s effect under %s (%q): %v", effectType, sourceID, raw, perr)
	}
	return amount, true
}
