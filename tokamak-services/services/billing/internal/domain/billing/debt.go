package billing

import (
	"errors"
	"sort"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// DebtSource is one OBLIGATION. Debt is an explicit account with provenance
// (LG-5), not a recomputation from a negative balance: a derivation cannot tell
// "a chargeback created a debt of $30" from "an accounting artefact made the
// balance negative", so it cannot tell a won dispute what to reverse, and it
// loses the repayment provenance LG-13 needs.
type DebtSource struct {
	DebtSourceID string
	WalletID     string
	OrgPublicID  string
	OriginKind   string
	Outstanding  money.Amount
	// IncurredAt drives LG-11a's repayment order. The oldest obligation is
	// repaid first because it is closest to a write-off deadline and is the one
	// a dispute timeline is measured from.
	IncurredAt time.Time
}

// DebtMovementKind carries the DIRECTION; the amount is always positive
// (LG-I7). A signed amount plus an unsigned kind would be two encodings of one
// fact, and a row where they disagreed would be unreconcilable.
type DebtMovementKind = billingcontract.DebtMovementKind

// Re-exported so call sites read one vocabulary.
const (
	DebtIncrease     = billingcontract.DebtIncrease
	DebtRepayment    = billingcontract.DebtRepayment
	DebtCompensation = billingcontract.DebtCompensation
	DebtMergeOut     = billingcontract.DebtMergeOut
	DebtMergeIn      = billingcontract.DebtMergeIn
)

// DebtMovement is one append-only history row.
type DebtMovement struct {
	WalletID     string
	OrgPublicID  string
	DebtSourceID string
	Kind         DebtMovementKind
	Amount       money.Amount
	SourceID     string
	// DepositID is mandatory on a repayment and forbidden elsewhere (LG-11b):
	// LG-13 must know how much of an obligation was repaid and BY WHICH
	// deposit, and an aggregate cannot answer either question.
	DepositID string
}

// ErrMalformedDebtMovement is LG-6a: a movement with an unknown or empty kind, a
// non-positive amount, or a missing source id is REFUSED, not tolerated. The
// per-source reconciliation is keyed on debt_source_id, so a row missing it
// cannot be attributed to any obligation and disappears from the only check
// that would have caught it — the malformed row makes itself invisible.
var ErrMalformedDebtMovement = errors.New("billing: malformed debt movement (LG-6a)")

// Validate enforces LG-6a by delegating to the projection's own checker, so the
// two cannot disagree about what "malformed" means.
func (m DebtMovement) Validate() error {
	problem, ok := billingcontract.DebtMovement{
		Kind:         m.Kind,
		SourceID:     m.SourceID,
		Amount:       m.Amount.Protocol(),
		DebtSourceID: m.DebtSourceID,
	}.Validate()
	if !ok {
		return &ProtocolError{
			Code: CodeInvalidRequest, Status: 422,
			Message: problem, Rule: "LG-6a", Alert: billingcontract.AlertPage,
			wrapped: ErrMalformedDebtMovement,
		}
	}
	if m.Kind == DebtRepayment && m.DepositID == "" {
		return &ProtocolError{
			Code: CodeInvalidRequest, Status: 422,
			Message: "a debt repayment must name the repaying deposit (LG-11b)",
			Rule:    "LG-11b", Alert: billingcontract.AlertPage,
			wrapped: ErrMalformedDebtMovement,
		}
	}
	if m.Kind != DebtRepayment && m.DepositID != "" {
		return &ProtocolError{
			Code: CodeInvalidRequest, Status: 422,
			Message: "only a repayment names a deposit (LG-11b)",
			Rule:    "LG-11b", Alert: billingcontract.AlertPage,
			wrapped: ErrMalformedDebtMovement,
		}
	}
	return nil
}

// SortRepaymentOrder puts obligations in LG-11a's total order:
//
//	(incurred_at ASC, debt_source_id ASC)
//
// "Repay debt first" is not a single subtraction, because a wallet can owe
// against more than one dispute at a time. debt_source_id makes the order total
// so two concurrent deposits under the wallet lock produce identical plans
// (LG-I13).
func SortRepaymentOrder(sources []DebtSource) []DebtSource {
	out := make([]DebtSource, len(sources))
	copy(out, sources)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].IncurredAt.Equal(out[j].IncurredAt) {
			return out[i].IncurredAt.Before(out[j].IncurredAt)
		}
		return out[i].DebtSourceID < out[j].DebtSourceID
	})
	return out
}

// RepaymentAllocation is one obligation's share of a deposit.
type RepaymentAllocation struct {
	DebtSourceID string
	Amount       money.Amount
}

// DepositSplit is LG-11's split of a deposit principal.
type DepositSplit struct {
	// DebtRepaid is `r = min(P, D)`, applied FIRST. It is also the trigger for
	// the refund-after-debt rule (LG-22 R8 / LG-23).
	DebtRepaid money.Amount
	// Spendable is `g = P - r`, the portion that becomes a grant lot.
	Spendable money.Amount
	// PerSource is the repayment recorded PER OBLIGATION (LG-11b), never as one
	// aggregate against "the debt".
	PerSource []RepaymentAllocation
}

// SplitDeposit applies LG-11 and LG-11a: debt is always repaid before credit is
// created, oldest obligation first.
func SplitDeposit(principal money.Amount, sources []DebtSource) (DepositSplit, error) {
	if principal.IsNegative() {
		return DepositSplit{}, ErrInvalidRequest("deposit principal must be non-negative")
	}
	remaining := principal
	var repaid money.Amount
	var per []RepaymentAllocation
	for _, s := range SortRepaymentOrder(sources) {
		if !remaining.IsPositive() {
			break
		}
		if !s.Outstanding.IsPositive() {
			continue
		}
		take := money.Min(s.Outstanding, remaining)
		per = append(per, RepaymentAllocation{DebtSourceID: s.DebtSourceID, Amount: take})
		var err error
		if repaid, err = money.Add(repaid, take); err != nil {
			return DepositSplit{}, ErrInternal("deposit repayment total overflowed", err)
		}
		if remaining, err = money.Sub(remaining, take); err != nil {
			return DepositSplit{}, ErrInternal("deposit remainder underflowed", err)
		}
	}
	return DepositSplit{DebtRepaid: repaid, Spendable: remaining, PerSource: per}, nil
}

// DebtHistory is one obligation's movement totals, for the LG-I7 / LG-I7a check.
type DebtHistory struct {
	DebtSourceID  string
	Declared      money.Amount
	Increases     money.Amount
	Repayments    money.Amount
	Compensations money.Amount
	MergeOut      money.Amount
	MergeIn       money.Amount
}

// Net is LG-I7's `D = I - P - C`, with the two merge directions folded in:
// merge_in raises an obligation on the receiving wallet, merge_out clears it on
// the losing one.
//
// A compensation REDUCES debt, so it belongs on the same side as a repayment.
// An earlier ADR draft wrote `P - C = I - D`, which is sign-wrong: it makes a
// compensated dispute appear to leave the account short by twice the
// compensation, and the natural "fix" for that failure is to stop reversing the
// debt — which is the actual money bug.
func (h DebtHistory) Net() (money.Amount, error) {
	acc, err := money.Add(h.Increases, h.MergeIn)
	if err != nil {
		return 0, err
	}
	for _, sub := range []money.Amount{h.Repayments, h.Compensations, h.MergeOut} {
		if acc, err = money.Sub(acc, sub); err != nil {
			return 0, err
		}
	}
	return acc, nil
}

// CheckDebtReconciliation is LG-I7a: reconciliation is PER SOURCE, not only in
// aggregate.
//
// An aggregate-only check is insufficient because errors cancel — two
// obligations recorded as 40 and 10 when the history says 30 and 20 still total
// 50, the aggregate passes, and LG-13 then computes the wrong compensation for
// BOTH disputes with the ledger identity intact throughout. The per-source check
// also catches an obligation repaid past zero and one declared with no history
// at all, neither of which is visible in a total.
func CheckDebtReconciliation(walletDebt money.Amount, histories []DebtHistory) []InvariantFailure {
	var out []InvariantFailure
	var total money.Amount
	for _, h := range histories {
		net, err := h.Net()
		if err != nil {
			out = append(out, InvariantFailure{"LG-I7", "debt history for " + h.DebtSourceID + " overflowed"})
			continue
		}
		if net.IsNegative() {
			out = append(out, InvariantFailure{"LG-I7a",
				"obligation " + h.DebtSourceID + " was repaid past zero: net " + net.String()})
		}
		if net != h.Declared {
			out = append(out, InvariantFailure{"LG-I7a",
				"obligation " + h.DebtSourceID + " declares " + h.Declared.String() +
					" but its history nets " + net.String()})
		}
		// LG-I6: every obligation has a recorded CAUSE. A source with no
		// increase at all nets to zero and therefore matches a zero declared
		// balance — so the equality check alone cannot see it, and an obligation
		// that exists with no reason is exactly what LG-13 would later try to
		// compensate.
		if !h.Increases.IsPositive() && !h.MergeIn.IsPositive() {
			out = append(out, InvariantFailure{"LG-I6",
				"obligation " + h.DebtSourceID + " has no recorded cause: no increase and no merge_in"})
		}
		if total, err = money.Add(total, h.Declared); err != nil {
			out = append(out, InvariantFailure{"LG-I7", "declared debt total overflowed"})
			return out
		}
	}
	if total != walletDebt {
		out = append(out, InvariantFailure{"LG-I7a",
			"outstanding_debt " + walletDebt.String() + " != sum of per-source balances " + total.String()})
	}
	return out
}

// RevocationPlan is LG-12's scoped revocation.
type RevocationPlan struct {
	// PerLot allocates against the lots created by the REVERSED DEPOSIT ONLY,
	// in reverse creation order within that deposit.
	PerLot []Allocation
	// DebtResidue is `A - Σ revoked`, which becomes outstanding_debt.
	DebtResidue money.Amount
}

// PlanRevocation applies LG-12: a reversal of `amount` against a deposit
// allocates revocation_allocations only against that deposit's own lots, in
// REVERSE creation order, and the residue becomes debt.
//
// `depositLots` MUST already be scoped to the reversed deposit. A reversal that
// reached another deposit's lots would destroy the provenance a won dispute
// needs, and would let one chargeback consume an unrelated, healthy purchase.
func PlanRevocation(depositLots []Grant, amount money.Amount) (RevocationPlan, error) {
	if amount.IsNegative() {
		return RevocationPlan{}, ErrInvalidRequest("reversal amount must be non-negative")
	}
	ordered := make([]Grant, len(depositLots))
	copy(ordered, depositLots)
	// Reverse creation order within the deposit: the newest lot the deposit
	// created is revoked first.
	sort.SliceStable(ordered, func(i, j int) bool {
		if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].CreatedAt.After(ordered[j].CreatedAt)
		}
		return ordered[i].GrantID > ordered[j].GrantID
	})
	remaining := amount
	plan := make([]Allocation, 0, len(ordered))
	for i, lot := range ordered {
		if !remaining.IsPositive() {
			break
		}
		if !lot.Remaining.IsPositive() {
			continue
		}
		take := money.Min(lot.Remaining, remaining)
		plan = append(plan, Allocation{GrantID: lot.GrantID, Ordinal: i, Amount: take})
		var err error
		if remaining, err = money.Sub(remaining, take); err != nil {
			return RevocationPlan{}, ErrInternal("revocation remainder underflowed", err)
		}
	}
	return RevocationPlan{PerLot: plan, DebtResidue: remaining}, nil
}
