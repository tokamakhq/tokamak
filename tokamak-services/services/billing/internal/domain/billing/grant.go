package billing

import (
	"errors"
	"sort"
	"time"

	"tokamak/billing/internal/domain/money"
)

// GrantKind is the closed set of lot kinds. spend_priority is configured per
// kind (LG-10), which is what makes "promotional credit before purchased
// credit" a policy value rather than a hard-coded ordering.
type GrantKind string

const (
	GrantPurchased    GrantKind = "purchased"
	GrantPromotional  GrantKind = "promotional"
	GrantManualCredit GrantKind = "manual_credit"
	// GrantCorrectionCredit is LG-14's replacement lot: a restoration whose
	// original lot is no longer available. The customer must not lose money
	// because our correction was late.
	GrantCorrectionCredit GrantKind = "correction_credit"
	// GrantDebtRepaymentRestoration is LG-13 step 4: money the customer
	// actually paid, handed back after a won dispute.
	GrantDebtRepaymentRestoration GrantKind = "debt_repayment_restoration"
	// GrantMergeTransfer is LG-28c's destination lot, one per SOURCE lot so
	// each lot's terms survive the subject boundary.
	GrantMergeTransfer GrantKind = "merge_transfer"
)

// AllGrantKinds is the closed set.
func AllGrantKinds() []GrantKind {
	return []GrantKind{
		GrantPurchased, GrantPromotional, GrantManualCredit,
		GrantCorrectionCredit, GrantDebtRepaymentRestoration, GrantMergeTransfer,
	}
}

// RefundEligibleKind reports whether a lot of this kind may ever carry a
// refundable_until. LG-13/LG-14/LG-28d: a restitution, a correction credit and
// a transferred lot are not unused purchases, so the 24h unused-refund window
// does not apply to them. Mirrored as a table CHECK in the schema.
func (k GrantKind) RefundEligibleKind() bool {
	return k == GrantPurchased || k == GrantPromotional
}

// DefaultSpendPriority is the LG-10 priority per kind. Lower sorts first.
//
// Promotional credit is spent before purchased credit (the customer-favourable
// choice: the money that is likeliest to lapse goes first), and the
// non-purchase credits sit between them because they are also
// use-it-or-lose-it. Purchased credit is last because it is the only kind the
// customer paid cash for, and the only kind a refund can ever reach.
//
// It is a FUNCTION of the kind rather than a constant on the lot so that a
// policy change is one edit; the value is snapshotted onto the lot at creation
// so a later policy change never re-orders money that is already banked.
func DefaultSpendPriority(kind GrantKind) int {
	switch kind {
	case GrantPromotional:
		return 10
	case GrantCorrectionCredit:
		return 20
	case GrantDebtRepaymentRestoration:
		return 30
	case GrantManualCredit:
		return 40
	case GrantMergeTransfer:
		return 50
	case GrantPurchased:
		return 100
	default:
		// An unknown kind must not silently sort first and spend a customer's
		// cash ahead of their promotional credit.
		return 1000
	}
}

// RefundReservationState is the lot-level refund lock of LG-25: the grant is
// marked REFUND_PENDING under the wallet lock BEFORE any call to Stripe.
type RefundReservationState string

const (
	RefundReservationNone    RefundReservationState = "NONE"
	RefundReservationPending RefundReservationState = "REFUND_PENDING"
	RefundReservationDone    RefundReservationState = "REFUNDED"
)

// Grant is one credit lot.
//
// Every subtractive quantity is a separate ADDITIVE column (LG-2), and
// `Restorations` is additive too rather than decrementing `SpendAllocations`.
// That is why `Remaining` can exceed `Original`, which every reader must expect:
// `spend_allocations` stays the record of what was actually charged, and a
// downward correction adds to `restorations` instead of rewriting history.
type Grant struct {
	GrantID     string
	WalletID    string
	OrgPublicID string
	Kind        GrantKind
	// SourceKey is the natural key of whatever created the lot. UNIQUE in the
	// schema, and therefore the idempotency primitive for grant creation.
	SourceKey string

	Original              money.Amount
	SpendAllocations      money.Amount
	Refunds               money.Amount
	Expiries              money.Amount
	RevocationAllocations money.Amount
	MergeTransfersOut     money.Amount
	Restorations          money.Amount
	Remaining             money.Amount

	SpendPriority   int
	ExpiresAt       *time.Time
	RefundableUntil *time.Time

	RefundReservation RefundReservationState
	Provenance        map[string]any
	OriginalLotID     string
	ExpiryExtended    bool
	// CountsAsPurchasedPrincipal records whether this lot's `original` moved the
	// wallet's `purchased_principal` aggregate. It is stored on the lot so a
	// CreateGrant replay can COMPARE it (LG-7): a retry asserting a different
	// aggregate movement is a different financial statement, and one that lives
	// only on the request cannot be compared against anything.
	CountsAsPurchasedPrincipal bool

	CreatedAt time.Time
}

// ErrGrantArithmetic marks a lot whose columns cannot be reduced to a
// remaining figure. LG-24b: fail closed rather than falling through to a
// plausible-looking number.
var ErrGrantArithmetic = errors.New("billing: grant allocation columns do not reduce")

// ComputeRemaining is LG-2, evaluated with checked arithmetic:
//
//	remaining = original - spend - refunds - expiries
//	          - revocations - merge_transfers_out + restorations
//
// The stored `Remaining` column exists so the allocation planner reads one
// value under the lock; this function is what every write recomputes it from,
// and the schema pins the equality as a table CHECK so the two can never
// disagree.
func (g Grant) ComputeRemaining() (money.Amount, error) {
	// LG-I2 first: every additive column is >= 0, and `original` is positive.
	// Without this a NEGATIVE subtrahend would INCREASE the remaining balance —
	// the equation would still "hold" and the lot would silently gain value.
	// The table CHECKs forbid it in storage; this makes the pure function
	// equally strict, so a caller cannot construct a lot in memory that the
	// planner would then spend from.
	if !g.Original.IsPositive() {
		return 0, ErrGrantArithmetic
	}
	for _, col := range []money.Amount{
		g.SpendAllocations, g.Refunds, g.Expiries,
		g.RevocationAllocations, g.MergeTransfersOut, g.Restorations,
	} {
		if col.IsNegative() {
			return 0, ErrGrantArithmetic
		}
	}
	acc := g.Original
	for _, sub := range []money.Amount{
		g.SpendAllocations, g.Refunds, g.Expiries,
		g.RevocationAllocations, g.MergeTransfersOut,
	} {
		var err error
		if acc, err = money.Sub(acc, sub); err != nil {
			return 0, ErrGrantArithmetic
		}
	}
	acc, err := money.Add(acc, g.Restorations)
	if err != nil {
		return 0, ErrGrantArithmetic
	}
	// LG-2: `0 <= remaining` at all times. A negative result is a corrupt lot,
	// not a small one, and returning it would let the planner treat the deficit
	// as headroom on the next lot.
	if acc.IsNegative() {
		return 0, ErrGrantArithmetic
	}
	return acc, nil
}

// Expired reports whether the lot's term has elapsed at `now`. A lot with no
// expiry never expires.
func (g Grant) Expired(now time.Time) bool {
	return g.ExpiresAt != nil && !now.Before(*g.ExpiresAt)
}

// Available reports whether a restoration may be applied to this lot in place,
// which is LG-14a's explicit availability input. A lot that is expired, fully
// refunded, or itself revoked is NOT available and the restoration is
// redirected to a replacement grant — the planner cannot infer this, because
// availability is a fact about CURRENT wallet state.
func (g Grant) Available(now time.Time) bool {
	if g.Expired(now) {
		return false
	}
	if g.RefundReservation == RefundReservationDone {
		return false
	}
	// The DISPOSAL columns, summed — not each compared to `original` on its own.
	//
	// Two defects are closed together here. `merge_transfers_out` was absent
	// entirely, so a lot whose value had wholly left for another subject (LG-28c:
	// its own column, never `expiries`, because the money still EXISTS elsewhere)
	// read as a valid restoration target while a wholly-refunded one did not.
	// And the per-column form could not see a lot disposed of by MORE THAN ONE
	// mechanism: original 10 with revocation 4 and merge_transfers_out 6 has an
	// LG-2 remaining of exactly zero, yet neither column reaches 10 on its own,
	// so it was judged available on the strength of a lot that holds nothing.
	// corrections.go (loadUnavailableLots) and compensation.go use this as the
	// SOLE oracle for restoring value in place.
	//
	// `spend_allocations` is deliberately NOT a disposal. A spent lot is exactly
	// what LG-18 restores INTO — ADR-0003 example 5 refills g5 after it was fully
	// consumed — so counting spend here would break downward corrections
	// outright. Refunds, expiries, revocations and merge transfers are different:
	// none is reversible in place, which is what LG-14 means by a lot that "is no
	// longer available".
	//
	// LG-24b: fail CLOSED when the sum does not reduce. An unavailable verdict
	// redirects the restoration to a replacement grant (LG-14), so the customer
	// keeps the money either way; treating a lot whose arithmetic is already
	// broken as available would put value back into it.
	var disposed money.Amount
	for _, col := range []money.Amount{
		g.Refunds, g.Expiries, g.RevocationAllocations, g.MergeTransfersOut,
	} {
		if col.IsNegative() {
			return false
		}
		sum, err := money.Add(disposed, col)
		if err != nil {
			return false
		}
		disposed = sum
	}
	return disposed < g.Original
}

// Allocation is one lot's share of a plan.
type Allocation struct {
	GrantID string
	Ordinal int
	Amount  money.Amount
}

// ErrInsufficientCredit means the lots could not cover the requested amount.
// It is the confirmed-insufficiency signal AZ-30 maps to 402 — as opposed to
// any unavailability, which maps to 503.
var ErrInsufficientCredit = errors.New("billing: insufficient available credit")

// SortAllocationOrder puts lots in LG-10's total order:
//
//	(spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC)
//
// The order is TOTAL, which is the point: `created_at` then `grant_id` make it
// impossible for two concurrent allocations under the wallet lock to produce
// different plans, so LG-I13 ("every allocation plan is a deterministic
// function of (wallet state, amount)") holds without depending on the caller's
// iteration order or on the database's row order.
//
// `expires_at ASC NULLS LAST` spends soonest-expiring money first, which is the
// customer-favourable choice.
func SortAllocationOrder(lots []Grant) []Grant {
	out := make([]Grant, len(lots))
	copy(out, lots)
	sort.SliceStable(out, func(i, j int) bool { return lessInAllocationOrder(out[i], out[j]) })
	return out
}

func lessInAllocationOrder(a, b Grant) bool {
	if a.SpendPriority != b.SpendPriority {
		return a.SpendPriority < b.SpendPriority
	}
	// NULLS LAST: a lot with no expiry sorts after every lot that has one.
	switch {
	case a.ExpiresAt == nil && b.ExpiresAt != nil:
		return false
	case a.ExpiresAt != nil && b.ExpiresAt == nil:
		return true
	case a.ExpiresAt != nil && b.ExpiresAt != nil && !a.ExpiresAt.Equal(*b.ExpiresAt):
		return a.ExpiresAt.Before(*b.ExpiresAt)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.GrantID < b.GrantID
}

// PlanAllocation allocates `amount` across `lots` in LG-10 order.
//
// `holds` maps grant_id to the amount already held against that lot by ACTIVE
// or STRANDED authorizations and by refund reservations. A hold is not a debit,
// so it does not reduce `Remaining` (LG-3) — but it must reduce what a NEW
// allocation may take, or two concurrent authorizations would each be issued
// against the same money and `reserved <= Σ grant_remaining` (LG-I3) would
// break. Passing holds in rather than deriving them here keeps the planner a
// pure function of its inputs.
//
// It refuses rather than partially allocating: a hold for less than the
// requested ceiling is not a smaller authorization, it is an authorization for
// an amount nobody asked for.
func PlanAllocation(lots []Grant, holds map[string]money.Amount, amount money.Amount) ([]Allocation, error) {
	if amount.IsNegative() {
		return nil, errors.New("billing: allocation amount must be non-negative")
	}
	if amount.IsZero() {
		return nil, nil
	}
	// The hold map is VALIDATED, not trusted. A negative hold would increase the
	// free amount and let an authorization exceed what the lot holds; a hold
	// larger than the lot is corrupt state, and letting it fall through to
	// "this lot has nothing free" would report a wallet whose state is UNKNOWN as
	// a confirmed insufficiency — a 402 telling the customer to buy credits for
	// a problem that is ours (AZ-30/AZ-31 keep those two answers apart).
	for id, held := range holds {
		if held.IsNegative() {
			return nil, ErrGrantArithmetic
		}
		_ = id
	}
	ordered := SortAllocationOrder(lots)
	remaining := amount
	plan := make([]Allocation, 0, len(ordered))
	for i, lot := range ordered {
		if !remaining.IsPositive() {
			break
		}
		held := holds[lot.GrantID]
		if held > lot.Remaining {
			return nil, ErrGrantArithmetic
		}
		free, err := money.Sub(lot.Remaining, held)
		if err != nil {
			return nil, ErrGrantArithmetic
		}
		if !free.IsPositive() {
			continue
		}
		take := money.Min(free, remaining)
		plan = append(plan, Allocation{GrantID: lot.GrantID, Ordinal: i, Amount: take})
		if remaining, err = money.Sub(remaining, take); err != nil {
			return nil, ErrGrantArithmetic
		}
	}
	if remaining.IsPositive() {
		return nil, ErrInsufficientCredit
	}
	return plan, nil
}
