package billingcontract

import (
	"errors"
	"sort"
)

// ── ADR-0003: ledger, grants, debt and refund equations ─────────────────────
//
// This file projects docs/adr/0003-ledger-grants-debt.md. Rule ids (LG-n) name
// the normative statement each declaration encodes.

// EffectType is the closed set of signed ledger effects (ADR-0003 §3).
// ledger_effects is append-only: no UPDATE, no DELETE, ever (LG-I5).
type EffectType string

const (
	EffectDepositCredit        EffectType = "deposit_credit"
	EffectDebtRepayment        EffectType = "debt_repayment"
	EffectSpendCapture         EffectType = "spend_capture"
	EffectChargeCorrectionCred EffectType = "charge_correction_credit"
	EffectRefundDebit          EffectType = "refund_debit"
	EffectExpiryDebit          EffectType = "expiry_debit"
	EffectReversal             EffectType = "reversal"
	EffectReversalCompensation EffectType = "reversal_compensation"
	EffectManualAdjustment     EffectType = "manual_adjustment"

	// A merge moves TWO independent quantities and therefore needs four
	// effects, not a debit/credit pair (LG-28). Grant value and debt travel in
	// opposite directions on the ledger: the losing subject's debt leaving is a
	// CREDIT to its balance, while the gaining subject receiving that debt is a
	// DEBIT to its own. Modelling a merge as one symmetric pair silently
	// mis-signs every merge of a subject that owes money.
	EffectMergeValueOut EffectType = "merge_value_out"
	EffectMergeValueIn  EffectType = "merge_value_in"
	EffectMergeDebtOut  EffectType = "merge_debt_out"
	EffectMergeDebtIn   EffectType = "merge_debt_in"
)

// EffectSign is the sign an effect type MUST carry. Zero means either sign is
// legal (manual adjustments only).
func (t EffectType) EffectSign() int {
	switch t {
	case EffectDepositCredit, EffectDebtRepayment, EffectChargeCorrectionCred,
		EffectReversalCompensation, EffectMergeValueIn, EffectMergeDebtOut:
		return +1
	case EffectSpendCapture, EffectRefundDebit, EffectExpiryDebit,
		EffectReversal, EffectMergeValueOut, EffectMergeDebtIn:
		return -1
	default:
		return 0
	}
}

// AllEffectTypes enumerates the closed set.
func AllEffectTypes() []EffectType {
	return []EffectType{
		EffectDepositCredit, EffectDebtRepayment, EffectSpendCapture,
		EffectChargeCorrectionCred, EffectRefundDebit, EffectExpiryDebit,
		EffectReversal, EffectReversalCompensation, EffectManualAdjustment,
		EffectMergeValueOut, EffectMergeValueIn,
		EffectMergeDebtOut, EffectMergeDebtIn,
	}
}

// IsKnownEffectType reports whether t is in the closed set. An unknown type in
// a wallet is not a harmless extra row: the invariant checker cannot know
// whether it should have moved a lot or the debt account, so it cannot verify
// LG-1 at all.
func IsKnownEffectType(t EffectType) bool {
	for _, k := range AllEffectTypes() {
		if k == t {
			return true
		}
	}
	return false
}

// Effect is one append-only ledger row. (Type, SourceID) is UNIQUE (LG-7): a
// duplicate insert with an equal payload returns the stored effect, and an
// unequal one is a 409 plus an alert.
type Effect struct {
	Type     EffectType
	SourceID string
	// Amount is signed. Its sign MUST agree with Type.EffectSign() unless the
	// type permits either.
	Amount Amount
}

// ValidateSign enforces the LG-7-adjacent shape rule: a deposit credit is
// never negative, a spend capture is never positive, and no effect is ever a
// zero-amount row (a zero effect is either a bug or a placeholder, and both
// break the one-effect-per-economic-event reconciliation of plan §4.4).
func (e Effect) ValidateSign() bool {
	if e.Amount == 0 {
		return false
	}
	want := e.Type.EffectSign()
	switch {
	case want > 0:
		return e.Amount > 0
	case want < 0:
		return e.Amount < 0
	default:
		return true
	}
}

// GrantLot projects one credit_grants row's allocation columns. Every column
// is additive, which is why grant_remaining can exceed original once
// restorations land — every reader must expect that (ADR-0003 Consequences).
type GrantLot struct {
	ID       string
	Kind     string
	Original Amount

	// SpendAllocations is the immutable historical record of what was
	// charged against this lot. A downward correction does NOT decrement it;
	// it appends to Restorations instead (LG-18).
	SpendAllocations Amount
	Refunds          Amount
	Expiries         Amount
	// RevocationAllocations may only be allocated against lots created by the
	// reversed deposit (LG-12).
	RevocationAllocations Amount
	// MergeTransfersOut is value that left this lot because its subject was
	// merged away (LG-28c). It is its OWN column, not folded into Expiries:
	// expiry means the customer's money lapsed and nobody has it, whereas a
	// merge transfer means the money still exists on another subject. Recording
	// a transfer as an expiry would make a healthy consolidation look like
	// customer money quietly evaporating, and would put it in the expiry
	// reports finance uses to measure exactly that.
	MergeTransfersOut Amount
	Restorations      Amount

	// SpendPriority, ExpiresAtUnix and CreatedAtUnix form the allocation order
	// tuple with ID (LG-10).
	SpendPriority int
	// ExpiresAtUnix of 0 means "never expires" and sorts last (NULLS LAST).
	ExpiresAtUnix int64
	CreatedAtUnix int64

	// RefundableUntilUnix of 0 means the lot is not refundable at all — which
	// is the case for restoration and correction grants (LG-13, LG-14).
	RefundableUntilUnix int64

	// ProvenanceKind and ProvenanceRef record why a derived lot exists
	// (LG-13a): which dispute, deposit or correction produced it. Empty on an
	// ordinary purchased lot.
	ProvenanceKind string
	ProvenanceRef  string
}

// AllocationColumns lists the additive columns for the non-negativity check.
func (g GrantLot) allocationColumns() []struct {
	name string
	v    Amount
} {
	return []struct {
		name string
		v    Amount
	}{
		{"original", g.Original},
		{"spend_allocations", g.SpendAllocations},
		{"refunds", g.Refunds},
		{"expiries", g.Expiries},
		{"revocation_allocations", g.RevocationAllocations},
		{"merge_transfers_out", g.MergeTransfersOut},
		{"restorations", g.Restorations},
	}
}

// Remaining implements LG-2 with checked arithmetic. A wrapped lot total would
// let the invariant checker report "balanced" on a corrupt wallet, which is the
// one arithmetic failure this package exists to catch.
func (g GrantLot) Remaining() (Amount, error) {
	acc := g.Original
	var err error
	for _, sub := range []Amount{
		g.SpendAllocations, g.Refunds, g.Expiries,
		g.RevocationAllocations, g.MergeTransfersOut,
	} {
		if acc, err = SubAmount(acc, sub); err != nil {
			return 0, err
		}
	}
	return AddAmount(acc, g.Restorations)
}

// RemainingOrZero is the ergonomic accessor for call sites that have already
// validated the lot. It returns 0 on overflow; use Remaining where the error
// matters.
func (g GrantLot) RemainingOrZero() Amount {
	v, err := g.Remaining()
	if err != nil {
		return 0
	}
	return v
}

// AllocationOrder sorts lots by the LG-10 tuple:
//
//	(spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC)
//
// The tuple is total, so two concurrent allocations under the wallet lock
// produce identical plans (LG-I13). expires_at ASC spends soonest-expiring
// money first, which is the customer-favourable choice.
func AllocationOrder(lots []GrantLot) []GrantLot {
	out := make([]GrantLot, len(lots))
	copy(out, lots)
	sort.SliceStable(out, func(i, j int) bool {
		return lessInAllocationOrder(out[i], out[j])
	})
	return out
}

func lessInAllocationOrder(a, b GrantLot) bool {
	if a.SpendPriority != b.SpendPriority {
		return a.SpendPriority < b.SpendPriority
	}
	// NULLS LAST: 0 means "never expires" and sorts after every date.
	aNull, bNull := a.ExpiresAtUnix == 0, b.ExpiresAtUnix == 0
	if aNull != bNull {
		return bNull
	}
	if !aNull && a.ExpiresAtUnix != b.ExpiresAtUnix {
		return a.ExpiresAtUnix < b.ExpiresAtUnix
	}
	if a.CreatedAtUnix != b.CreatedAtUnix {
		return a.CreatedAtUnix < b.CreatedAtUnix
	}
	return a.ID < b.ID
}

// WalletSnapshot is a wallet's money state at one instant. It is the unit the
// ledger identity is asserted over.
type WalletSnapshot struct {
	BillingSubjectID string
	Lots             []GrantLot
	// OutstandingDebt is an EXPLICIT account, never derived from a negative
	// ledger balance (LG-5). Deriving it loses the provenance a won dispute
	// needs (LG-6, LG-13).
	OutstandingDebt Amount
	// DebtBySource is the per-obligation breakdown of OutstandingDebt. LG-I7
	// is checked PER SOURCE against it, not only in aggregate: two obligations
	// whose errors cancel out would satisfy an aggregate check while making
	// LG-13 compute the wrong compensation for each of them.
	DebtBySource map[string]Amount
	// DebtHistory is the append-only record LG-I7 is checked against. Without
	// it, "outstanding_debt is 30" is an assertion nobody can audit.
	DebtHistory []DebtMovement
	// Effects is the append-only ledger.
	Effects []Effect
	// ReservedAuthorizations is the sum of ACTIVE + STRANDED holds (LG-3).
	ReservedAuthorizations Amount
	// ReservedRefunds is the sum of active refund reservations (LG-3).
	ReservedRefunds Amount
	// FrozenAtUnix of 0 means not frozen.
	FrozenAtUnix int64
	// FreezeEpoch is bumped by every freeze, unfreeze and debt-crossing
	// transition (AZ-34).
	FreezeEpoch int64
}

// DebtMovementKind classifies one entry in the debt history.
type DebtMovementKind string

const (
	// DebtIncrease is the residue of a reversal that exceeded the reversed
	// deposit's unspent lots (LG-5).
	DebtIncrease DebtMovementKind = "increase"
	// DebtRepayment is a deposit discharging debt (LG-11).
	DebtRepayment DebtMovementKind = "repayment"
	// DebtCompensation is a won dispute reversing the still-outstanding
	// portion of the debt it created (LG-13 step 2).
	DebtCompensation DebtMovementKind = "compensation"
	// DebtMergeOut and DebtMergeIn move debt between subjects (LG-28).
	DebtMergeOut DebtMovementKind = "merge_out"
	DebtMergeIn  DebtMovementKind = "merge_in"
)

// DebtMovement is one append-only debt-history row. Amount is always positive;
// the kind carries the direction.
type DebtMovement struct {
	Kind DebtMovementKind
	// SourceID is the dispute, deposit or merge that caused the movement.
	SourceID string
	Amount   Amount
	// DebtSourceID names WHICH debt this movement applies to, so a repayment
	// can be attributed to the dispute that created the obligation (LG-6).
	DebtSourceID string
}

// AllDebtMovementKinds enumerates the closed set.
func AllDebtMovementKinds() []DebtMovementKind {
	return []DebtMovementKind{
		DebtIncrease, DebtRepayment, DebtCompensation, DebtMergeOut, DebtMergeIn,
	}
}

// increasesDebt reports whether the movement adds to outstanding_debt.
func (m DebtMovement) increasesDebt() bool {
	return m.Kind == DebtIncrease || m.Kind == DebtMergeIn
}

// Validate enforces LG-6a. A malformed movement is not a cosmetic problem: the
// per-source reconciliation of LG-I7 is keyed on DebtSourceID, so a row missing
// it cannot be attributed to any obligation and silently disappears from the
// only check that would have caught it.
func (m DebtMovement) Validate() (problem string, ok bool) {
	known := false
	for _, k := range AllDebtMovementKinds() {
		if k == m.Kind {
			known = true
		}
	}
	if !known {
		return "unknown debt movement kind " + string(m.Kind), false
	}
	if m.Amount <= 0 {
		// Zero is rejected as well as negative: the kind carries the
		// direction, so a zero-amount movement asserts nothing and can only be
		// a placeholder or a bug.
		return "debt movement " + string(m.Kind) + " must have a positive amount, got " + m.Amount.String(), false
	}
	if m.SourceID == "" {
		return "debt movement " + string(m.Kind) + " must name the deposit/dispute/merge that caused it (LG-6)", false
	}
	if m.DebtSourceID == "" {
		return "debt movement " + string(m.Kind) + " must name the obligation it applies to (LG-6, LG-I7)", false
	}
	return "", true
}

// LedgerBalance is Σ signed ledger_effects, overflow-checked.
func (w WalletSnapshot) LedgerBalance() (Amount, error) {
	amounts := make([]Amount, 0, len(w.Effects))
	for _, e := range w.Effects {
		amounts = append(amounts, e.Amount)
	}
	return SumAmounts(amounts)
}

// GrantRemainingTotal is Σ grant_remaining, overflow-checked.
func (w WalletSnapshot) GrantRemainingTotal() (Amount, error) {
	var total Amount
	for _, g := range w.Lots {
		r, err := g.Remaining()
		if err != nil {
			return 0, err
		}
		if total, err = AddAmount(total, r); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Reserved implements LG-3, overflow-checked.
func (w WalletSnapshot) Reserved() (Amount, error) {
	return AddAmount(w.ReservedAuthorizations, w.ReservedRefunds)
}

// Available implements LG-4. It is computed on read and MUST NOT exist as a
// stored, independently-mutated column. A cached copy may serve display with
// an as_of and a version, and is never what admission decides on.
func (w WalletSnapshot) Available() (Amount, error) {
	balance, err := w.LedgerBalance()
	if err != nil {
		return 0, err
	}
	reserved, err := w.Reserved()
	if err != nil {
		return 0, err
	}
	v, err := SubAmount(balance, reserved)
	if err != nil {
		return 0, err
	}
	if v < 0 {
		return 0, nil
	}
	return v, nil
}

// InvariantViolation names a broken rule and shows the arithmetic.
type InvariantViolation struct {
	Rule    string
	Message string
}

// CheckInvariants asserts LG-I1 through LG-I7 over a snapshot. B2 calls the
// equivalent assertion INSIDE every transaction, before commit (LG-21): the
// identity is a runtime precondition, not a nightly report.
//
// Structural corruption is checked BEFORE the identity, because an identity
// that "holds" over duplicate lots, unknown effect types or wrapped totals is
// not evidence of anything.
func (w WalletSnapshot) CheckInvariants() []InvariantViolation {
	var out []InvariantViolation
	add := func(rule, msg string) { out = append(out, InvariantViolation{Rule: rule, Message: msg}) }

	// LG-I5 (structure): known effect types, valid signs, no duplicate
	// (effect_type, source_id).
	seenEffect := map[Effect]bool{}
	seenKey := map[string]bool{}
	for _, e := range w.Effects {
		if !IsKnownEffectType(e.Type) {
			add("LG-I5", "unknown effect type "+string(e.Type))
		}
		if !e.ValidateSign() {
			add("LG-I5", "effect "+string(e.Type)+"/"+e.SourceID+" has an invalid amount: "+e.Amount.String())
		}
		key := string(e.Type) + "\x00" + e.SourceID
		if seenKey[key] {
			add("LG-I5", "duplicate (effect_type, source_id) = ("+string(e.Type)+", "+e.SourceID+"); UNIQUE is violated")
		}
		seenKey[key] = true
		seenEffect[e] = true
	}

	// LG-I2 (structure): unique lot ids, no negative allocation column.
	seenLot := map[string]bool{}
	for _, g := range w.Lots {
		if seenLot[g.ID] {
			add("LG-I2", "duplicate grant id "+g.ID)
		}
		seenLot[g.ID] = true
		for _, c := range g.allocationColumns() {
			if c.v < 0 {
				add("LG-I2", "grant "+g.ID+" has negative "+c.name+" = "+c.v.String())
			}
		}
		r, err := g.Remaining()
		if err != nil {
			add("LG-I2", "grant "+g.ID+" remaining overflowed int64")
			continue
		}
		if r < 0 {
			add("LG-I2", "grant "+g.ID+" remaining = "+r.String()+" (< 0)")
		}
	}
	if w.OutstandingDebt < 0 {
		add("LG-I2", "outstanding_debt = "+w.OutstandingDebt.String()+" (< 0)")
	}
	if w.ReservedAuthorizations < 0 || w.ReservedRefunds < 0 {
		add("LG-I2", "a reserved total is negative")
	}

	// LG-I1: the ledger identity.
	lhs, errL := w.LedgerBalance()
	grants, errG := w.GrantRemainingTotal()
	switch {
	case errL != nil:
		add("LG-I1", "Σ ledger_effects overflowed int64")
	case errG != nil:
		add("LG-I1", "Σ grant_remaining overflowed int64")
	default:
		rhs, err := SubAmount(grants, w.OutstandingDebt)
		if err != nil {
			add("LG-I1", "Σ grant_remaining − outstanding_debt overflowed int64")
		} else if lhs != rhs {
			add("LG-I1", "Σ ledger_effects = "+lhs.String()+
				" but Σ grant_remaining − outstanding_debt = "+rhs.String())
		}
	}

	// LG-I3: reserved may not exceed the grant value backing it.
	if reserved, err := w.Reserved(); err != nil {
		add("LG-I3", "reserved total overflowed int64")
	} else if errG == nil && reserved > grants {
		add("LG-I3", "reserved = "+reserved.String()+
			" exceeds Σ grant_remaining = "+grants.String())
	}

	// LG-I7: the debt account agrees with its own history, PER SOURCE.
	//
	//   outstanding_debt = Σ increases − Σ repayments − Σ compensations
	//
	// equivalently  P + C = I − D, which is the form the ADR states. The
	// earlier P − C = I − D was sign-wrong: a compensation REDUCES debt, so it
	// belongs on the same side as a repayment.
	if len(w.DebtHistory) > 0 || w.OutstandingDebt != 0 || len(w.DebtBySource) > 0 {
		perSource := map[string]Amount{}
		malformed := false
		overflow := false
		for _, m := range w.DebtHistory {
			if problem, ok := m.Validate(); !ok {
				add("LG-I7", problem)
				malformed = true
				continue
			}
			delta := m.Amount
			if !m.increasesDebt() {
				delta = -m.Amount
			}
			sum, err := AddAmount(perSource[m.DebtSourceID], delta)
			if err != nil {
				overflow = true
				break
			}
			perSource[m.DebtSourceID] = sum
		}

		switch {
		case overflow:
			add("LG-I7", "debt history totals overflowed int64")
		case malformed:
			// Already reported; a per-source comparison against a history with
			// unattributable rows would produce misleading follow-on errors.
		default:
			var total Amount
			for src, want := range perSource {
				if want < 0 {
					add("LG-I7", "obligation "+src+" has been over-repaid: history nets to "+want.String())
				}
				got, declared := w.DebtBySource[src]
				if !declared && want != 0 {
					add("LG-I7", "obligation "+src+" nets to "+want.String()+
						" in the history but is absent from debt_by_source")
				} else if declared && got != want {
					add("LG-I7", "obligation "+src+" is recorded as "+got.String()+
						" but its history nets to "+want.String())
				}
				if sum, err := AddAmount(total, want); err != nil {
					add("LG-I7", "per-source debt totals overflowed int64")
					break
				} else {
					total = sum
				}
			}
			// Anything declared but absent from the history is equally wrong.
			for src, got := range w.DebtBySource {
				if _, seen := perSource[src]; !seen && got != 0 {
					add("LG-I7", "obligation "+src+" is recorded as "+got.String()+
						" but has no debt history")
				}
			}
			if total != w.OutstandingDebt {
				add("LG-I7", "outstanding_debt = "+w.OutstandingDebt.String()+
					" but Σ per-source debt = "+total.String())
			}
		}
	}
	return out
}

// ── Deposit split (LG-11) ───────────────────────────────────────────────────

// DebtSource is one outstanding obligation a deposit may repay. A wallet can
// carry debt from several disputes at once, so "repay debt first" is not a
// single subtraction — it needs a total order (LG-11a).
type DebtSource struct {
	// SourceID is the dispute or reversal that created the obligation.
	SourceID string
	// Outstanding is the amount still owed against this source.
	Outstanding Amount
	// IncurredAtUnix orders repayment: oldest obligation first.
	IncurredAtUnix int64
}

// DebtRepaymentOrder is the total order in which a deposit discharges multiple
// obligations (LG-11a):
//
//	(incurred_at ASC, source_id ASC)
//
// Oldest first, because the oldest obligation is the one closest to a
// write-off deadline and the one a dispute timeline is measured from. The
// source_id tiebreak makes the order total, so two concurrent deposits under
// the wallet lock produce identical repayment plans.
func DebtRepaymentOrder(sources []DebtSource) []DebtSource {
	out := make([]DebtSource, len(sources))
	copy(out, sources)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IncurredAtUnix != out[j].IncurredAtUnix {
			return out[i].IncurredAtUnix < out[j].IncurredAtUnix
		}
		return out[i].SourceID < out[j].SourceID
	})
	return out
}

// RepaymentAllocation is one obligation's share of a deposit.
type RepaymentAllocation struct {
	DebtSourceID string
	Amount       Amount
}

// DepositSplit is the result of applying LG-11: debt is always repaid before
// credit is created.
type DepositSplit struct {
	// DebtRepaid is the total applied to debt. It is snapshotted on the
	// deposit as debt_repaid_amount and is the trigger for the
	// refund-after-debt rule (LG-22 R8, LG-23).
	DebtRepaid Amount
	// Repayments attributes DebtRepaid across obligations in
	// DebtRepaymentOrder. Provenance per obligation is what makes LG-13
	// computable when only some obligations are later disputed successfully.
	Repayments []RepaymentAllocation
	// Spendable is the remainder, which becomes a new grant lot.
	Spendable Amount
}

// ErrNegativeInput rejects a negative principal or obligation. Clamping such a
// value to zero would turn a caller's sign error into a silently smaller
// deposit.
var ErrNegativeInput = errors.New("billingcontract: negative amount is not a valid input")

// SplitDeposit implements LG-11 against a single aggregate debt total. It is
// the two-argument convenience form; SplitDepositAcrossSources is the general
// one.
func SplitDeposit(principal, outstandingDebt Amount) (DepositSplit, error) {
	if principal < 0 || outstandingDebt < 0 {
		return DepositSplit{}, ErrNegativeInput
	}
	r := principal
	if outstandingDebt < r {
		r = outstandingDebt
	}
	rest, err := SubAmount(principal, r)
	if err != nil {
		return DepositSplit{}, err
	}
	return DepositSplit{DebtRepaid: r, Spendable: rest}, nil
}

// SplitDepositAcrossSources implements LG-11 plus LG-11a: it discharges
// obligations in DebtRepaymentOrder and records which obligation each portion
// paid.
func SplitDepositAcrossSources(principal Amount, sources []DebtSource) (DepositSplit, error) {
	if principal < 0 {
		return DepositSplit{}, ErrNegativeInput
	}
	remaining := principal
	var repaid Amount
	var allocs []RepaymentAllocation
	for _, s := range DebtRepaymentOrder(sources) {
		if s.Outstanding < 0 {
			return DepositSplit{}, ErrNegativeInput
		}
		if remaining == 0 || s.Outstanding == 0 {
			continue
		}
		take := s.Outstanding
		if remaining < take {
			take = remaining
		}
		allocs = append(allocs, RepaymentAllocation{DebtSourceID: s.SourceID, Amount: take})
		var err error
		if repaid, err = AddAmount(repaid, take); err != nil {
			return DepositSplit{}, err
		}
		if remaining, err = SubAmount(remaining, take); err != nil {
			return DepositSplit{}, err
		}
	}
	return DepositSplit{DebtRepaid: repaid, Repayments: allocs, Spendable: remaining}, nil
}

// Effects renders the split as the one or two ledger effects LG-9 requires, so
// that provenance survives in the ledger itself and not only in a side table.
// A zero-amount half is omitted.
func (s DepositSplit) Effects(depositID string) []Effect {
	var out []Effect
	if s.DebtRepaid > 0 {
		out = append(out, Effect{Type: EffectDebtRepayment, SourceID: depositID, Amount: s.DebtRepaid})
	}
	if s.Spendable > 0 {
		out = append(out, Effect{Type: EffectDepositCredit, SourceID: depositID, Amount: s.Spendable})
	}
	return out
}

// ── Reversal and compensation provenance (LG-6, LG-12, LG-13) ───────────────

// DebtRepaymentRecord is one deposit's contribution toward one debt. LG-13
// needs these individually, not as a sum: each repaying deposit carries its own
// expiry terms, so restituting an aggregate would have to invent terms for
// money that came from several purchases with different lifetimes.
type DebtRepaymentRecord struct {
	// DepositID is the repaying deposit.
	DepositID string
	Amount    Amount
	// ExpiresAtUnix and RefundableUntilUnix are the IMMUTABLE terms snapshotted
	// from the repaying deposit at repayment time. They are read from the
	// deposit, not from a grant lot: by the time a dispute is won, the lot that
	// deposit created may have been spent, refunded or expired away, and a
	// restitution grant must not depend on a row that no longer exists.
	ExpiresAtUnix int64
}

// ReversalProvenance is the record a won dispute needs. Without it LG-13 is
// uncomputable — which is precisely why LG-6 makes it MUST-level rather than
// an optimisation.
type ReversalProvenance struct {
	DisputeID string
	DepositID string
	// Amount is the full reversed amount A.
	Amount Amount
	// Revoked is R: the per-lot revocation allocations, keyed by grant id.
	// Scoped to the reversed deposit's own lots only (LG-12).
	Revoked map[string]Amount
	// DebtCreated is Δ = A − ΣRevoked.
	DebtCreated Amount
	// Repayments are the individual repayments made against DebtCreated.
	Repayments []DebtRepaymentRecord
}

// ObligationID names the debt this reversal created. It is the dispute id: one
// reversal creates at most one obligation, and keying the obligation on the
// dispute is what lets a repayment be attributed back to it (LG-11b).
func (p ReversalProvenance) ObligationID() string { return p.DisputeID }

// ErrProvenanceInconsistent marks a corrupt provenance record. It is an error
// rather than a clamp: a provenance that does not add up means the compensation
// cannot be computed correctly, and guessing produces a wrong customer balance
// that balances.
var ErrProvenanceInconsistent = errors.New("billingcontract: reversal provenance is internally inconsistent")

// TotalRepaid sums the individual repayment records.
func (p ReversalProvenance) TotalRepaid() (Amount, error) {
	amounts := make([]Amount, 0, len(p.Repayments))
	for _, r := range p.Repayments {
		if r.Amount < 0 {
			return 0, ErrNegativeInput
		}
		amounts = append(amounts, r.Amount)
	}
	return SumAmounts(amounts)
}

// TotalRevoked sums the per-lot revocations.
func (p ReversalProvenance) TotalRevoked() (Amount, error) {
	amounts := make([]Amount, 0, len(p.Revoked))
	for _, v := range p.Revoked {
		if v < 0 {
			return 0, ErrNegativeInput
		}
		amounts = append(amounts, v)
	}
	return SumAmounts(amounts)
}

// Validate enforces the provenance identity A = Σrevoked + debt_created and
// repaid ≤ debt_created (LG-13a).
func (p ReversalProvenance) Validate() error {
	if p.Amount < 0 || p.DebtCreated < 0 {
		return ErrNegativeInput
	}
	revoked, err := p.TotalRevoked()
	if err != nil {
		return err
	}
	sum, err := AddAmount(revoked, p.DebtCreated)
	if err != nil {
		return err
	}
	if sum != p.Amount {
		return ErrProvenanceInconsistent
	}
	repaid, err := p.TotalRepaid()
	if err != nil {
		return err
	}
	if repaid > p.DebtCreated {
		return ErrProvenanceInconsistent
	}
	return nil
}

// StillOutstanding is Δ − ρ, the portion of the created debt a compensation may
// reverse on the debt account (LG-13 step 2).
//
// It ERRORS rather than clamping when repaid exceeds the debt created. A clamp
// would hide the corruption and then hand the customer a restitution grant
// larger than the debt that ever existed — a wrong balance that balances.
func (p ReversalProvenance) StillOutstanding() (Amount, error) {
	repaid, err := p.TotalRepaid()
	if err != nil {
		return 0, err
	}
	if repaid > p.DebtCreated {
		return 0, ErrProvenanceInconsistent
	}
	return SubAmount(p.DebtCreated, repaid)
}

// RestitutionGrant is one restoration lot created for one repayment record
// (LG-13 step 3).
type RestitutionGrant struct {
	// Kind is the grant kind written on the lot.
	Kind string
	// DisputeID, ObligationID and SourceDepositID are the full provenance
	// triple (LG-13c). All three are required: the dispute says why the
	// restitution exists, the obligation says which debt was wrongly repaid,
	// and the deposit says whose money is being handed back. A grant carrying
	// only the deposit cannot be reconciled against either the dispute or the
	// obligation, which is exactly what a finance query needs to do.
	DisputeID       string
	ObligationID    string
	SourceDepositID string
	Amount          Amount
	// ExpiresAtUnix carries the repaying deposit's own terms forward. A future
	// or absent (0 = never) expiry is preserved exactly; an already-elapsed one
	// is replaced by an explicit restitution lifetime, because handing back
	// money that is already expired is not restitution.
	ExpiresAtUnix int64
	// RefundableUntilUnix is always 0: a restitution is not an unused
	// purchase, so the 24h unused-refund window does not apply (LG-13).
	RefundableUntilUnix int64
	// ExpiryExtended records that the original terms had already elapsed and
	// the restitution lifetime was applied instead.
	ExpiryExtended bool
}

// Validate enforces LG-13c: a restitution grant with incomplete provenance is
// not reconcilable and MUST NOT be created.
func (g RestitutionGrant) Validate() (problem string, ok bool) {
	if g.Kind == "" {
		return "restitution grant must carry a kind", false
	}
	if g.DisputeID == "" || g.ObligationID == "" || g.SourceDepositID == "" {
		return "restitution grant needs the full provenance triple (dispute, obligation, repaying deposit) (LG-13c)", false
	}
	if g.Amount <= 0 {
		return "restitution grant must have a positive amount", false
	}
	if g.RefundableUntilUnix != 0 {
		return "a restitution is not an unused purchase and MUST NOT be refundable (LG-13)", false
	}
	return "", true
}

// ReplacementGrant is a restoration that could not be applied to its original
// lot (LG-14). It is a full grant specification rather than a bare amount: a
// map of amounts cannot say what kind the lot is, when it expires, whether it
// is refundable, or which lot it stands in for — and a replacement lot missing
// any of those is a lot no reconciliation can trace.
type ReplacementGrant struct {
	Kind string
	// OriginalLotID is the lot this replaces, so LG-I9's per-lot exactness
	// stays checkable across the redirect.
	OriginalLotID string
	// ProvenanceKind and ProvenanceRef say why the replacement exists (a won
	// dispute, or a downward charge correction).
	ProvenanceKind string
	ProvenanceRef  string
	Amount         Amount
	// ExpiresAtUnix is now + lifetime; the original lot's own expiry is by
	// definition unusable, since unavailability is why we are here.
	ExpiresAtUnix int64
	// RefundableUntilUnix is always 0.
	RefundableUntilUnix int64
}

// Validate enforces LG-14b.
func (g ReplacementGrant) Validate() (problem string, ok bool) {
	if g.Kind == "" {
		return "replacement grant must carry a kind (LG-14b)", false
	}
	if g.OriginalLotID == "" {
		return "replacement grant must link the original lot it stands in for (LG-14b, LG-I9)", false
	}
	if g.ProvenanceKind == "" || g.ProvenanceRef == "" {
		return "replacement grant must record why it exists (LG-14b)", false
	}
	if g.Amount <= 0 {
		return "replacement grant must have a positive amount", false
	}
	if g.ExpiresAtUnix == 0 {
		return "replacement grant must carry an explicit lifetime (LG-14b)", false
	}
	if g.RefundableUntilUnix != 0 {
		return "a replacement grant is not an unused purchase and MUST NOT be refundable (LG-14)", false
	}
	return "", true
}

// CompensationPlan is what CompensateReversal must do (LG-13).
type CompensationPlan struct {
	// Restorations are the exact per-lot revocation amounts, restored in place.
	Restorations map[string]Amount
	// ReplacementGrants hold restorations whose original lot is no longer
	// available (LG-14). Each carries its own kind, lifetime, non-refundable
	// status and original-lot link, so LG-I9's per-lot exactness stays
	// checkable: restored-in-place plus redirected equals the revocation, per
	// lot.
	ReplacementGrants []ReplacementGrant
	// DebtReduction is bounded by the still-outstanding portion, so the debt
	// account is never driven negative.
	DebtReduction Amount
	// RestitutionGrants is one grant per repayment record, not one aggregate.
	RestitutionGrants []RestitutionGrant
	// Effect is the single +A reversal_compensation.
	Effect Effect
}

// TotalRestored sums restored-in-place and redirected amounts for a lot, which
// LG-I9 requires to equal that lot's revocation exactly.
func (p CompensationPlan) TotalRestored(lotID string) Amount {
	total := p.Restorations[lotID]
	for _, g := range p.ReplacementGrants {
		if g.OriginalLotID == lotID {
			total += g.Amount
		}
	}
	return total
}

// Validate checks every derived grant in the plan.
func (p CompensationPlan) Validate() (problem string, ok bool) {
	// The in-place restorations are validated too, and on the same terms as
	// ReplacementGrant.Validate applies to the redirected ones. LG-I9 asserts
	// per-LOT exactness — restored-in-place plus redirected equals that lot's
	// revocation — and an entry keyed on "" names no lot, so it can be
	// reconciled against nothing: `ReversalProvenance{Revoked: {"": amount}}`
	// produced an untraceable `Restorations[""]` that satisfied every total
	// while belonging to no lot. Refusing an unkeyed restoration here is the
	// same rule ReplacementGrant already enforces via its OriginalLotID check;
	// leaving one half unguarded made the pair inconsistent.
	//
	// Iterated over SORTED keys so a plan with several bad lots always names
	// the same one: a message that varies run to run is a message nobody can
	// write a test against.
	lots := make([]string, 0, len(p.Restorations))
	for lotID := range p.Restorations {
		lots = append(lots, lotID)
	}
	sort.Strings(lots)
	for _, lotID := range lots {
		if lotID == "" {
			return "a restoration must name the lot it restores (LG-I9): an unkeyed entry belongs to no lot and can be reconciled against no revocation", false
		}
		if p.Restorations[lotID] <= 0 {
			return "restoration for lot " + lotID + " must carry a positive amount (LG-I9)", false
		}
	}
	for _, g := range p.RestitutionGrants {
		if problem, ok := g.Validate(); !ok {
			return problem, false
		}
	}
	for _, g := range p.ReplacementGrants {
		if problem, ok := g.Validate(); !ok {
			return problem, false
		}
	}
	return "", true
}

// CompensationInput carries the availability facts PlanCompensation needs.
// LG-13 says "restore the exact revocation" and LG-14 says "never restore to an
// unavailable lot"; reconciling them requires knowing which lots are available,
// which is why this is an explicit input rather than an assumption.
type CompensationInput struct {
	Provenance ReversalProvenance
	// UnavailableLots marks lots that can no longer hold value (expired,
	// fully refunded, or themselves revoked by a different reversal).
	UnavailableLots map[string]bool
	NowUnix         int64
	// RestitutionLifetimeSeconds is the lifetime given to a LG-13 restitution
	// grant whose original term has ALREADY ELAPSED. It MUST be positive
	// whenever such a term exists (LG-13d).
	RestitutionLifetimeSeconds int64
	// StandardCreditLifetimeSeconds is the lifetime given to a LG-14
	// REPLACEMENT grant, whose original lot is unavailable and therefore has no
	// usable term to inherit. It is a separately named knob because the two
	// answer different questions — "how long should money we are handing back
	// live?" versus "how long should a substitute lot live?" — and collapsing
	// them means one policy change silently moves both.
	StandardCreditLifetimeSeconds int64
}

// requireLifetimes enforces LG-13d: a grant that needs a lifetime must be given
// a POSITIVE one.
//
// The defect this replaces was a no-op guard that read
// `if lifetime <= 0 { lifetime = 0 }` — it looked like a default and set
// nothing, so an omitted or zero lifetime produced grants expiring at
// `now + 0`: immediately-expired restitution and replacement lots. The customer
// would be handed money that was already worthless, and the ledger identity
// would hold throughout, so nothing downstream would notice.
func (in CompensationInput) requireLifetimes(needsRestitution, needsReplacement bool) error {
	if needsRestitution && in.RestitutionLifetimeSeconds <= 0 {
		return errors.New("billingcontract: a restitution grant with an elapsed original term needs a positive restitution_lifetime_seconds (LG-13d)")
	}
	if needsReplacement && in.StandardCreditLifetimeSeconds <= 0 {
		return errors.New("billingcontract: a replacement grant needs a positive standard_credit_lifetime_seconds (LG-14c)")
	}
	return nil
}

// expiryAt adds a lifetime to now with an overflow check. An unchecked addition
// on int64 seconds wraps to a NEGATIVE timestamp, which reads as "expired in
// 1969" — the same immediately-worthless grant by a different route.
func expiryAt(nowUnix, lifetimeSeconds int64) (int64, error) {
	if lifetimeSeconds <= 0 {
		return 0, errors.New("billingcontract: lifetime must be positive")
	}
	sum := nowUnix + lifetimeSeconds
	if sum < nowUnix {
		return 0, errors.New("billingcontract: expiry timestamp overflowed int64")
	}
	return sum, nil
}

// Grant kinds for the derived lots.
const (
	GrantKindDebtRepaymentRestoration = "debt_repayment_restoration"
	GrantKindCorrectionCredit         = "correction_credit"
	GrantKindManualCredit             = "manual_credit"
	GrantKindMergeTransfer            = "merge_transfer"
)

// PlanCompensation implements LG-13 and LG-14 together.
//
// The naive alternative — reversing the debt increase unconditionally — would
// drive outstanding_debt negative and silently keep money the customer paid.
// The second-order trap is restituting an aggregate: a wallet can have had its
// debt repaid by several deposits with different expiry terms, and one
// aggregate grant would have to invent a single lifetime for all of them.
func PlanCompensation(in CompensationInput) (CompensationPlan, error) {
	p := in.Provenance
	if err := p.Validate(); err != nil {
		return CompensationPlan{}, err
	}
	outstanding, err := p.StillOutstanding()
	if err != nil {
		return CompensationPlan{}, err
	}

	// Work out up front which lifetimes this plan actually needs, then demand
	// them. Validating only when a value happens to be used would let an
	// omission pass on the inputs that do not exercise it.
	needsReplacement := false
	for id, amt := range p.Revoked {
		if amt != 0 && in.UnavailableLots[id] {
			needsReplacement = true
		}
	}
	needsRestitution := false
	for _, r := range p.Repayments {
		if r.Amount != 0 && r.ExpiresAtUnix != 0 && r.ExpiresAtUnix <= in.NowUnix {
			needsRestitution = true
		}
	}
	if err := in.requireLifetimes(needsRestitution, needsReplacement); err != nil {
		return CompensationPlan{}, err
	}

	restorations := map[string]Amount{}
	var replacements []ReplacementGrant
	for id, amt := range p.Revoked {
		if amt == 0 {
			continue
		}
		if in.UnavailableLots[id] {
			expires, err := expiryAt(in.NowUnix, in.StandardCreditLifetimeSeconds)
			if err != nil {
				return CompensationPlan{}, err
			}
			replacements = append(replacements, ReplacementGrant{
				Kind:           GrantKindCorrectionCredit,
				OriginalLotID:  id,
				ProvenanceKind: "won_dispute_restoration",
				ProvenanceRef:  p.DisputeID,
				Amount:         amt,
				ExpiresAtUnix:  expires,
			})
			continue
		}
		restorations[id] = amt
	}
	sort.SliceStable(replacements, func(i, j int) bool {
		return replacements[i].OriginalLotID < replacements[j].OriginalLotID
	})

	var restitutions []RestitutionGrant
	for _, r := range p.Repayments {
		if r.Amount == 0 {
			continue
		}
		g := RestitutionGrant{
			Kind:                GrantKindDebtRepaymentRestoration,
			DisputeID:           p.DisputeID,
			ObligationID:        p.ObligationID(),
			SourceDepositID:     r.DepositID,
			Amount:              r.Amount,
			ExpiresAtUnix:       r.ExpiresAtUnix,
			RefundableUntilUnix: 0,
		}
		// A future or never-expiring term is preserved exactly. An already
		// elapsed one is replaced: restituting expired money is not
		// restitution.
		if r.ExpiresAtUnix != 0 && r.ExpiresAtUnix <= in.NowUnix {
			expires, err := expiryAt(in.NowUnix, in.RestitutionLifetimeSeconds)
			if err != nil {
				return CompensationPlan{}, err
			}
			g.ExpiresAtUnix = expires
			g.ExpiryExtended = true
		}
		restitutions = append(restitutions, g)
	}
	sort.SliceStable(restitutions, func(i, j int) bool {
		return restitutions[i].SourceDepositID < restitutions[j].SourceDepositID
	})

	plan := CompensationPlan{
		Restorations:      restorations,
		ReplacementGrants: replacements,
		DebtReduction:     outstanding,
		RestitutionGrants: restitutions,
		Effect: Effect{
			Type:     EffectReversalCompensation,
			SourceID: p.DisputeID,
			Amount:   p.Amount,
		},
	}
	if problem, ok := plan.Validate(); !ok {
		return CompensationPlan{}, errors.New("billingcontract: " + problem)
	}
	return plan, nil
}

// ── Merge and manual adjustment (LG-27, LG-28) ──────────────────────────────

// ManualAdjustmentPlan is the balancing mutation a manual adjustment MUST carry
// (LG-27). A signed effect with no stated lot/debt movement cannot satisfy
// LG-1, so the amount alone is not a complete operation.
type ManualAdjustmentPlan struct {
	AdjustmentID string
	// SignedAmount is the ledger effect's amount: positive credits, negative
	// debits.
	SignedAmount Amount
	// GrantCreated is the lot a positive adjustment creates.
	GrantCreated Amount
	// LotAllocations are the per-lot debits a negative adjustment makes, in
	// LG-10 order.
	LotAllocations map[string]Amount
	// DebtIncrease is the residue of a negative adjustment that exceeded the
	// available lots — the same shape as a reversal (LG-12).
	DebtIncrease Amount
	// Reason, Actor and Approver are preconditions, not metadata: a manual
	// movement of customer money with no named approver is not auditable.
	Reason   string
	Actor    string
	Approver string
}

// Validate enforces LG-27's preconditions AND its arithmetic (LG-27a).
//
// Checking only "credit xor debit" was insufficient: it let the signed effect
// and the balancing mutation disagree on the AMOUNT, so an adjustment could
// write a +100 effect while creating a 10 lot and still pass. That breaks LG-1
// directly, and a manual adjustment is the one operation with no upstream
// provider event to reconcile against, so nothing downstream would catch it.
func (p ManualAdjustmentPlan) Validate() (problem string, ok bool) {
	if p.AdjustmentID == "" {
		return "a manual adjustment requires an idempotency key (LG-20)", false
	}
	if p.Reason == "" || p.Actor == "" || p.Approver == "" {
		return "a manual adjustment requires a reason, an actor and a distinct approver (LG-27)", false
	}
	if p.Actor == p.Approver {
		return "the approver must differ from the actor (LG-27)", false
	}
	if p.SignedAmount == 0 {
		return "a zero-amount manual adjustment asserts nothing (LG-27a)", false
	}
	if p.GrantCreated < 0 || p.DebtIncrease < 0 {
		return "manual adjustment components must be non-negative", false
	}
	for id, v := range p.LotAllocations {
		if v < 0 {
			return "lot allocation for " + id + " must be non-negative (LG-27a)", false
		}
	}

	credit := p.GrantCreated > 0
	debit := p.DebtIncrease > 0 || len(p.LotAllocations) > 0
	if credit && debit {
		return "a manual adjustment is either a credit or a debit, never both (LG-27)", false
	}
	if !credit && !debit {
		return "a manual adjustment must state its balancing lot/debt movement (LG-27)", false
	}

	if p.SignedAmount > 0 {
		if !credit {
			return "a positive adjustment must create a grant lot, not a debit (LG-27a)", false
		}
		if p.SignedAmount != p.GrantCreated {
			return "a positive adjustment's effect (" + p.SignedAmount.String() +
				") must equal the grant it creates (" + p.GrantCreated.String() + ") (LG-27a)", false
		}
		return "", true
	}

	// Negative: |effect| must equal Σ lot allocations + debt increase.
	if !debit {
		return "a negative adjustment must allocate against lots or increase debt (LG-27a)", false
	}
	var allocated Amount
	for _, v := range p.LotAllocations {
		sum, err := AddAmount(allocated, v)
		if err != nil {
			return "lot allocations overflowed int64 (LG-27a)", false
		}
		allocated = sum
	}
	balancing, err := AddAmount(allocated, p.DebtIncrease)
	if err != nil {
		return "lot allocations plus debt increase overflowed int64 (LG-27a)", false
	}
	magnitude, err := SubAmount(0, p.SignedAmount)
	if err != nil {
		return "adjustment amount is not negatable (LG-27a)", false
	}
	if magnitude != balancing {
		return "a negative adjustment's magnitude (" + magnitude.String() +
			") must equal Σ lot allocations + debt increase (" + balancing.String() + ") (LG-27a)", false
	}
	return "", true
}

// MergePlan decomposes a merge into its two independent quantities (LG-28).
//
// Grant value and debt travel in OPPOSITE ledger directions. On the losing
// subject, value leaving is a debit while debt leaving is a credit; on the
// gaining subject the signs invert. A merge modelled as one debit/credit pair
// therefore mis-signs every merge of a subject that owes money — which is
// exactly the merge most likely to happen, since consolidating a delinquent
// org into a healthy one is a common reason to merge at all.
type MergePlan struct {
	MergeID     string
	FromSubject string
	IntoSubject string
	// ValueTransfers are the per-lot debits that empty the losing subject's
	// lots, in LG-10 order, each carrying the SOURCE LOT'S OWN TERMS forward.
	// The total is derived, not declared, so the two can never disagree.
	ValueTransfers []MergeValueTransfer
	// DebtShares are the obligations carried across, PER SOURCE.
	DebtShares []MergeDebtShare
}

// MergeValueTransfer is one source lot's value crossing to the gaining subject,
// with the terms that must survive the crossing (LG-28c).
//
// Terms are per-lot because they DIFFER per lot. Collapsing several source lots
// into one destination lot has to pick a single expiry and a single spend
// priority, and any choice is wrong for the others: taking the latest expiry
// silently extends money that was about to lapse, taking the earliest destroys
// value the customer still had, and taking "never" — the shape a naive
// aggregate produces — converts expiring promotional credit into permanent
// credit. So each source lot produces its own destination lot.
type MergeValueTransfer struct {
	SourceLotID string
	Amount      Amount
	// ExpiresAtUnix and SpendPriority are copied from the source lot, unchanged.
	// 0 expiry means never-expiring and is preserved as such.
	ExpiresAtUnix int64
	SpendPriority int
	// RefundableUntilUnix is deliberately NOT carried: a transferred lot is not
	// an unused purchase on the receiving subject, and its deposit's refund
	// window belongs to the subject that bought it (LG-28d).
	SourceProvenanceKind string
	SourceProvenanceRef  string
}

// DestinationLot renders the lot the gaining subject receives, preserving the
// source terms and recording where the value came from.
func (t MergeValueTransfer) DestinationLot(mergeID, destLotID string) GrantLot {
	return GrantLot{
		ID:            destLotID,
		Kind:          GrantKindMergeTransfer,
		Original:      t.Amount,
		ExpiresAtUnix: t.ExpiresAtUnix,
		SpendPriority: t.SpendPriority,
		// Never refundable on the receiving subject (LG-28d).
		RefundableUntilUnix: 0,
		ProvenanceKind:      GrantKindMergeTransfer,
		// The provenance names the merge AND the source lot, so a transferred
		// balance can be traced back across the subject boundary.
		ProvenanceRef: mergeID + ":" + t.SourceLotID,
	}
}

// DestinationLots renders every lot the gaining subject receives.
func (p MergePlan) DestinationLots() []GrantLot {
	out := make([]GrantLot, 0, len(p.ValueTransfers))
	for i, t := range p.ValueTransfers {
		out = append(out, t.DestinationLot(p.MergeID, p.MergeID+":lot:"+itoa(i)))
	}
	return out
}

// SourceLotDebits renders the MergeTransfersOut amount each losing lot takes.
// It is a transfer column, never Expiries (LG-28c).
func (p MergePlan) SourceLotDebits() map[string]Amount {
	out := make(map[string]Amount, len(p.ValueTransfers))
	for _, t := range p.ValueTransfers {
		out[t.SourceLotID] += t.Amount
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// MergeDebtShare is one obligation carried across a merge. Debt transfers per
// source (LG-28a), never as an aggregate: LG-11b requires every obligation to
// keep its own identity so a later won dispute can compute its compensation,
// and collapsing several obligations into one number at the subject boundary
// destroys exactly that. An aggregate would also break the per-source LG-I7
// reconciliation on the receiving wallet.
type MergeDebtShare struct {
	// DebtSourceID is the obligation, preserved unchanged across the merge.
	DebtSourceID   string
	Amount         Amount
	IncurredAtUnix int64
}

// Value is the total grant value transferred, overflow-checked.
func (p MergePlan) Value() (Amount, error) {
	var total Amount
	for _, t := range p.ValueTransfers {
		if t.Amount <= 0 {
			return 0, ErrNegativeInput
		}
		if t.SourceLotID == "" {
			return 0, ErrProvenanceInconsistent
		}
		sum, err := AddAmount(total, t.Amount)
		if err != nil {
			return 0, err
		}
		total = sum
	}
	return total, nil
}

// Debt is the total obligation transferred, overflow-checked.
func (p MergePlan) Debt() (Amount, error) {
	var total Amount
	for _, d := range p.DebtShares {
		if d.Amount <= 0 {
			return 0, ErrNegativeInput
		}
		if d.DebtSourceID == "" {
			return 0, ErrProvenanceInconsistent
		}
		sum, err := AddAmount(total, d.Amount)
		if err != nil {
			return 0, err
		}
		total = sum
	}
	return total, nil
}

// Validate enforces LG-28's preconditions.
//
// Note what is NOT here any more: an earlier draft REFUSED a merge carrying
// both value and debt, on the theory that the debt should have been repaid from
// the value first. That forbade a REACHABLE state. Revocation is scoped to the
// reversed deposit's own lots (LG-12), so a chargeback on one deposit creates
// debt while an entirely unrelated healthy deposit still holds spendable value
// — precisely the situation in worked example 4. Refusing it would leave those
// subjects unmergeable, and the four-effect decomposition exists exactly so
// both quantities can travel at once.
func (p MergePlan) Validate() (problem string, ok bool) {
	if p.MergeID == "" {
		return "a merge requires an idempotency key (LG-20)", false
	}
	if p.FromSubject == "" || p.IntoSubject == "" {
		return "a merge needs both subjects (LG-28)", false
	}
	if p.FromSubject == p.IntoSubject {
		return "a subject cannot be merged into itself (LG-28)", false
	}
	value, err := p.Value()
	if err != nil {
		return "merge value transfers are invalid: " + err.Error(), false
	}
	seenLot := map[string]bool{}
	for _, t := range p.ValueTransfers {
		if seenLot[t.SourceLotID] {
			return "source lot " + t.SourceLotID + " appears twice in the merge (LG-28c)", false
		}
		seenLot[t.SourceLotID] = true
	}
	seen := map[string]bool{}
	for _, d := range p.DebtShares {
		if d.DebtSourceID == "" {
			return "every merged obligation must keep its source id (LG-28a)", false
		}
		if seen[d.DebtSourceID] {
			return "obligation " + d.DebtSourceID + " appears twice in the merge (LG-28a)", false
		}
		seen[d.DebtSourceID] = true
		if d.Amount <= 0 {
			return "merged obligation " + d.DebtSourceID + " must carry a positive amount (LG-28a)", false
		}
	}
	debt, err := p.Debt()
	if err != nil {
		return "merge debt shares are invalid: " + err.Error(), false
	}
	if value == 0 && debt == 0 {
		return "a merge that transfers neither value nor debt is a no-op (LG-28)", false
	}
	return "", true
}

// EffectsForFrom renders the losing subject's effects.
//
// It RETURNS the arithmetic error rather than swallowing it. The earlier shape
// gated each effect on `err == nil && amount > 0`, which meant an overflowed or
// malformed share silently produced a SHORTER effect list instead of a failure:
// a merge that overflowed its value total would emit only the debt pair, LG-1
// would be asserted against a wallet whose value never moved, and the identity
// would hold on both sides of a transfer that lost the customer's money. Every
// other aggregation in this file fails loudly; these two were the exception.
func (p MergePlan) EffectsForFrom() ([]Effect, error) {
	v, d, err := p.totals()
	if err != nil {
		return nil, err
	}
	var out []Effect
	if v > 0 {
		out = append(out, Effect{EffectMergeValueOut, p.MergeID, -v})
	}
	if d > 0 {
		// Debt leaving the losing subject RAISES its balance: it owed money
		// and no longer does.
		out = append(out, Effect{EffectMergeDebtOut, p.MergeID, d})
	}
	return out, nil
}

// EffectsForInto renders the gaining subject's effects, on the same terms.
func (p MergePlan) EffectsForInto() ([]Effect, error) {
	v, d, err := p.totals()
	if err != nil {
		return nil, err
	}
	var out []Effect
	if v > 0 {
		out = append(out, Effect{EffectMergeValueIn, p.MergeID, v})
	}
	if d > 0 {
		// Debt arriving LOWERS the gaining subject's balance.
		out = append(out, Effect{EffectMergeDebtIn, p.MergeID, -d})
	}
	return out, nil
}

// totals evaluates both transferred quantities, failing on the first that does
// not reduce. One helper so the two sides of a merge can never disagree about
// whether the plan was computable.
func (p MergePlan) totals() (value, debt Amount, err error) {
	if value, err = p.Value(); err != nil {
		return 0, 0, err
	}
	if debt, err = p.Debt(); err != nil {
		return 0, 0, err
	}
	return value, debt, nil
}

// DebtMovementsForFrom renders the per-source debt history rows the merge
// writes on the losing wallet, preserving every obligation's identity (LG-28a).
func (p MergePlan) DebtMovementsForFrom() []DebtMovement {
	out := make([]DebtMovement, 0, len(p.DebtShares))
	for _, d := range p.DebtShares {
		out = append(out, DebtMovement{
			Kind: DebtMergeOut, SourceID: p.MergeID,
			Amount: d.Amount, DebtSourceID: d.DebtSourceID,
		})
	}
	return out
}

// DebtMovementsForInto is the receiving wallet's counterpart.
func (p MergePlan) DebtMovementsForInto() []DebtMovement {
	out := make([]DebtMovement, 0, len(p.DebtShares))
	for _, d := range p.DebtShares {
		out = append(out, DebtMovement{
			Kind: DebtMergeIn, SourceID: p.MergeID,
			Amount: d.Amount, DebtSourceID: d.DebtSourceID,
		})
	}
	return out
}

// ── Typed transactional operations (LG-20) ──────────────────────────────────

// LedgerOp is one of the closed set of typed operations over the single
// wallet-lock + idempotency primitive. There is no ad-hoc SQL path into a
// financial table.
type LedgerOp struct {
	Name           string
	Effects        []EffectType
	IdempotencyKey string
	// BalancingMutation names the lot/debt movement that keeps LG-1 true. An
	// operation that writes a signed effect and states no balancing mutation
	// cannot satisfy the identity, so this field is mandatory for every
	// effect-writing verb.
	BalancingMutation string
}

// LedgerOps is the ADR-0003 §6 table as data.
//
// TODO(B2): each entry gains an implementation plus a property test that runs
// it under concurrency and asserts CheckInvariants after every commit.
func LedgerOps() []LedgerOp {
	return []LedgerOp{
		{"CreditDeposit", []EffectType{EffectDebtRepayment, EffectDepositCredit}, "deposit_id",
			"debt repayments in DebtRepaymentOrder, then a new grant lot for the remainder"},
		{"ReserveAuthorization", nil, "charge_event_id",
			"grant allocations only; reservations are not ledger effects"},
		{"CaptureAuthorization", []EffectType{EffectSpendCapture}, "charge_event_id",
			"spend_allocations on the reserved lots; residual hold released"},
		{"ReleaseAuthorization", nil, "charge_event_id",
			"frees allocations; no ledger effect"},
		{"ApplyReversal", []EffectType{EffectReversal}, "dispute_id",
			"revocation_allocations on the reversed deposit's own lots, residue increases debt"},
		{"CompensateReversal", []EffectType{EffectReversalCompensation}, "dispute_id",
			"per-lot restorations (or replacement grants), debt reduction, one restitution grant per repayment"},
		{"ReserveRefund", nil, "refund_order_id",
			"refund reservation only"},
		{"SettleRefund", []EffectType{EffectRefundDebit}, "refund_order_id",
			"refunds column on the refunded lot"},
		{"CancelRefundReservation", nil, "refund_order_id",
			"frees the reservation"},
		{"ExpireGrant", []EffectType{EffectExpiryDebit}, "grant_id",
			"expiries column on the expired lot; debt is untouched"},
		{"ApplyChargeCorrection", []EffectType{EffectChargeCorrectionCred}, "correction_id",
			"restorations on the original lots in reverse allocation order"},
		{"Freeze", nil, "wallet_id+epoch",
			"bumps freeze_epoch; no money movement"},
		{"TransferOnMerge",
			[]EffectType{EffectMergeValueOut, EffectMergeValueIn, EffectMergeDebtOut, EffectMergeDebtIn},
			"merge_id",
			"per-source-lot merge_transfers_out on the loser (never expiries) plus one term-preserving destination lot each on the winner; debt moves per obligation, in the opposite ledger direction"},
		{"ManualAdjustment", []EffectType{EffectManualAdjustment}, "adjustment_id",
			"positive creates a lot; negative allocates against lots in LG-10 order with the residue increasing debt"},
	}
}

// ── Refund eligibility (LG-22, LG-23) ───────────────────────────────────────

// RefundRequest is everything the eligibility check reads.
type RefundRequest struct {
	NowUnix int64
	// Lot is the grant being refunded. Its own SpendAllocations column is
	// authoritative for R2 — the check reads the lot, never a caller-supplied
	// figure, because a caller that could pass its own "settled spend" could
	// pass zero.
	Lot GrantLot
	// ActiveAuthorizationHolds and ActiveRefundReservations are genuinely
	// external to the lot (they live on credit_authorizations and
	// refund_orders), so they remain inputs.
	ActiveAuthorizationHolds Amount
	ActiveRefundReservations Amount
	// RequestedAmount must equal the lot's entire remaining principal: the
	// launch scope is full-only, partial refunds are phase 2 (LG-22 R5).
	RequestedAmount Amount
	WalletFrozen    bool
	OutstandingDebt Amount
	// DepositDebtRepaidAmount is the LG-11 snapshot. Non-zero makes the
	// deposit PERMANENTLY refund-ineligible (LG-23) — it is not recomputed if
	// a later won dispute reverses the debt.
	DepositDebtRepaidAmount Amount
}

// RefundCondition ids from the LG-22 table.
const (
	RefundR1WithinWindow    = "R1_within_refundable_until"
	RefundR2NoSettledSpend  = "R2_zero_settled_allocations"
	RefundR3NoActiveHolds   = "R3_zero_active_authorization_holds"
	RefundR4NoRefundReserve = "R4_zero_active_refund_reservations"
	RefundR5FullOnly        = "R5_full_remaining_principal"
	RefundR6NotFrozen       = "R6_wallet_not_frozen"
	RefundR7NoDebt          = "R7_outstanding_debt_zero"
	RefundR8NoDebtRepayment = "R8_deposit_repaid_no_debt"
	// RefundArithmetic is reported when the lot's own totals do not compute,
	// which must refuse the refund rather than fall through to "eligible".
	RefundArithmetic = "R0_lot_arithmetic_invalid"
)

// CheckRefundEligibility returns the ids of every failed condition. An empty
// result means admissible. All eight conditions are evaluated so a support
// answer can name every reason at once rather than the first one.
func CheckRefundEligibility(r RefundRequest) []string {
	var failed []string

	remaining, err := r.Lot.Remaining()
	if err != nil {
		// Fail closed: an un-computable lot is not a refundable one.
		return []string{RefundArithmetic}
	}

	if r.Lot.RefundableUntilUnix == 0 || r.NowUnix > r.Lot.RefundableUntilUnix {
		failed = append(failed, RefundR1WithinWindow)
	}
	if r.Lot.SpendAllocations != 0 {
		failed = append(failed, RefundR2NoSettledSpend)
	}
	if r.ActiveAuthorizationHolds != 0 {
		failed = append(failed, RefundR3NoActiveHolds)
	}
	if r.ActiveRefundReservations != 0 {
		failed = append(failed, RefundR4NoRefundReserve)
	}
	if r.RequestedAmount != remaining || r.RequestedAmount <= 0 {
		failed = append(failed, RefundR5FullOnly)
	}
	if r.WalletFrozen {
		failed = append(failed, RefundR6NotFrozen)
	}
	if r.OutstandingDebt != 0 {
		failed = append(failed, RefundR7NoDebt)
	}
	if r.DepositDebtRepaidAmount != 0 {
		// LG-23: part of that money was consumed the instant it landed — it
		// discharged an obligation, it was never parked as unused credit.
		failed = append(failed, RefundR8NoDebtRepayment)
	}
	return failed
}

// ── Downward corrections (LG-18, LG-19) ─────────────────────────────────────

// ChargeAllocation is one lot's share of an original charge, in the order the
// charge actually consumed the lots. The order is STORED with the charge rather
// than recomputed from the current lots (LG-18a): expiry, refunds and later
// deposits all change what AllocationOrder would return today, so recomputing
// it would refill lots the charge never touched.
type ChargeAllocation struct {
	GrantID string
	Amount  Amount
	// AlreadyCorrected is the amount previously restored to this lot for this
	// charge. Cumulative caps are per lot as well as per charge (LG-19).
	AlreadyCorrected Amount
}

// CorrectionAllocation is one lot's share of a downward correction.
type CorrectionAllocation struct {
	GrantID string
	Amount  Amount
	// ToReplacementGrant is true when the original lot is unavailable
	// (expired, refunded, or revoked) and LG-14 routes the restoration to a
	// correction_credit grant instead. The customer must not lose money
	// because our correction was late.
	ToReplacementGrant bool
}

// ErrCorrectionExceedsCharge marks a correction larger than what remains
// correctable on the charge (LG-19).
var ErrCorrectionExceedsCharge = errors.New("billingcontract: correction exceeds the charge's uncorrected allocations")

// PlanDownwardCorrection allocates correctionAmount back across the lots the
// original charge consumed, in REVERSE of the stored original allocation order,
// capped per lot at that lot's uncorrected allocation for this charge (LG-18,
// LG-19).
//
// The cap is cumulative: prior corrections against the same charge are
// subtracted before this one allocates. Without that, two successive downward
// corrections of a single charge could together restore more than was ever
// charged — evidence genuinely does arrive twice, so this is a reachable bug,
// not a theoretical one.
func PlanDownwardCorrection(
	originalOrder []ChargeAllocation,
	unavailable map[string]bool,
	correctionAmount Amount,
) (plan []CorrectionAllocation, err error) {
	if correctionAmount < 0 {
		return nil, ErrNegativeInput
	}
	if correctionAmount == 0 {
		return nil, nil
	}

	var correctable Amount
	for _, a := range originalOrder {
		if a.Amount < 0 || a.AlreadyCorrected < 0 {
			return nil, ErrNegativeInput
		}
		if a.AlreadyCorrected > a.Amount {
			return nil, ErrProvenanceInconsistent
		}
		room, subErr := SubAmount(a.Amount, a.AlreadyCorrected)
		if subErr != nil {
			return nil, subErr
		}
		if correctable, subErr = AddAmount(correctable, room); subErr != nil {
			return nil, subErr
		}
	}
	if correctionAmount > correctable {
		return nil, ErrCorrectionExceedsCharge
	}

	remaining := correctionAmount
	// Reverse of the stored original order: the last lot consumed is the first
	// refilled, mirroring the spend exactly.
	for i := len(originalOrder) - 1; i >= 0 && remaining > 0; i-- {
		a := originalOrder[i]
		room, subErr := SubAmount(a.Amount, a.AlreadyCorrected)
		if subErr != nil {
			return nil, subErr
		}
		if room <= 0 {
			continue
		}
		take := room
		if remaining < take {
			take = remaining
		}
		plan = append(plan, CorrectionAllocation{
			GrantID:            a.GrantID,
			Amount:             take,
			ToReplacementGrant: unavailable[a.GrantID],
		})
		if remaining, subErr = SubAmount(remaining, take); subErr != nil {
			return nil, subErr
		}
	}
	if remaining != 0 {
		return nil, ErrCorrectionExceedsCharge
	}
	return plan, nil
}
