package billing

import (
	"errors"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ActivationState is the plan §4.8 per-org activation state machine. Billing is
// authoritative; core caches with versioned pushes and a `valid_until` on every
// entry.
type ActivationState string

const (
	ActivationDisabled     ActivationState = "DISABLED"
	ActivationShadow       ActivationState = "SHADOW"
	ActivationEnforcing    ActivationState = "ENFORCING"
	ActivationEnforced     ActivationState = "ENFORCED"
	ActivationPausedClosed ActivationState = "PAUSED_CLOSED"
)

// AllActivationStates is the closed set.
func AllActivationStates() []ActivationState {
	return []ActivationState{
		ActivationDisabled, ActivationShadow, ActivationEnforcing,
		ActivationEnforced, ActivationPausedClosed,
	}
}

// Wallet is the per-subject money account. Its aggregates are MATERIALIZED
// under the wallet lock rather than recomputed per read, with one deliberate
// exception: `available` (LG-4) has no column, because a stored `available` is
// two writers on one number and the classic drift bug. It is computed by
// [Wallet.Available] on read.
type Wallet struct {
	WalletID         string
	OrgPublicID      string
	StripeCustomerID string

	ActivationState       ActivationState
	ActivationEpoch       int64
	ActivationEffectiveAt *time.Time

	FrozenAt     *time.Time
	FrozenReason string
	// FreezeEpoch is the monotone counter of AZ-34. Every freeze, unfreeze and
	// debt-crossing transition bumps it, which invalidates every outstanding
	// status lease with a lower epoch without having to reach its holders.
	FreezeEpoch int64

	Version int64

	LedgerBalance          money.Amount
	GrantRemainingTotal    money.Amount
	OutstandingDebt        money.Amount
	ReservedAuthorizations money.Amount
	ReservedRefunds        money.Amount

	// PurchasedPrincipal and LifetimeSettledSpend are DECIMAL STRINGS, not
	// money.Amount, and that is deliberate.
	//
	// They are display-only: nothing computes with them and no invariant
	// mentions them. But unlike every other figure here they grow WITHOUT BOUND,
	// so putting them through an int64 capped at ~$9.2M would eventually break
	// the wallet entirely — the aggregate UPDATE would succeed and the scan that
	// follows it would fail, rolling back every operation on that wallet
	// forever. numeric(24,12) holds them exactly; Go passes them through
	// untouched and the credits surface renders them verbatim.
	PurchasedPrincipal   string
	LifetimeSettledSpend string

	TombstonedAt    *time.Time
	TombstoneReason string

	// The auto top-up policy (P2). Configuration a customer set and the job
	// enforces; none of it is a money aggregate and none enters the invariants.
	AutoTopupEnabled        bool
	AutoTopupThreshold      money.Amount
	AutoTopupAmount         money.Amount
	AutoTopupFailures       int
	AutoTopupDisabledReason string
	AutoTopupLastAt         *time.Time
	AutoTopupLastDepositID  string

	UpdatedAt time.Time
}

// Frozen reports whether the wallet is frozen (a dispute is active).
func (w Wallet) Frozen() bool { return w.FrozenAt != nil }

// InDebt is AZ-32's debt predicate: outstanding debt, or a negative balance.
//
// It is a method rather than an inline test because two things have to agree on
// it exactly — the status a lease publishes, and the transition that bumps
// `freeze_epoch` to invalidate outstanding leases (AZ-34). Two spellings would
// eventually disagree, and the direction they would disagree in is a lease that
// still says OK for a subject that owes money.
func (w Wallet) InDebt() bool {
	return w.OutstandingDebt.IsPositive() || w.LedgerBalance.IsNegative()
}

// Tombstoned reports whether the wallet's subject reached a terminal lifecycle
// state. The wallet itself is never deleted (BS-8).
func (w Wallet) Tombstoned() bool { return w.TombstonedAt != nil }

// Reserved is LG-3: active credit-authorization holds plus active refund
// reservations. Holds are grant-allocated and are NOT ledger effects — a hold
// moves no money.
func (w Wallet) Reserved() (money.Amount, error) {
	return money.Add(w.ReservedAuthorizations, w.ReservedRefunds)
}

// Available is LG-4: max(0, ledger_balance - reserved), computed on read.
func (w Wallet) Available() (money.Amount, error) {
	reserved, err := w.Reserved()
	if err != nil {
		return 0, err
	}
	net, err := money.Sub(w.LedgerBalance, reserved)
	if err != nil {
		return 0, err
	}
	return money.Max(0, net), nil
}

// AdmissionStatus projects the wallet onto AZ-32's status vocabulary — the
// admission-relevant fact a status lease carries.
//
// Order matters: FROZEN outranks IN_DEBT because a frozen wallet refuses free
// traffic too, whereas the debt answer is what tells a caller that funding will
// fix it.
func (w Wallet) AdmissionStatus() billingcontract.SubjectStatus {
	switch {
	case w.Frozen():
		return billingcontract.SubjectStatusFrozen
	case w.InDebt():
		return billingcontract.SubjectStatusInDebt
	default:
		return billingcontract.SubjectStatusOK
	}
}

// ErrInvariantViolation wraps a failed LG-1..LG-4 assertion. LG-21 makes the
// identity a runtime PRECONDITION, not a nightly report: a violation aborts the
// transaction that would have caused it.
var ErrInvariantViolation = errors.New("billing: wallet invariant violated")

// InvariantFailure names the rule and the arithmetic that failed.
type InvariantFailure struct {
	Rule    string
	Message string
}

func (f InvariantFailure) Error() string { return f.Rule + ": " + f.Message }

// CheckInvariants asserts LG-1 through LG-4 and LG-I2/LG-I3 over a wallet's
// materialized aggregates. It is called inside every mutating transaction
// before commit (LG-21).
//
// This is deliberately a second line of defence rather than the only one: the
// same three equations are also table CHECK constraints, so
// a bug in this function cannot commit a broken wallet and a bug in the SQL
// cannot either. Money code is the one place where two independent checks of
// the same fact is a feature.
func (w Wallet) CheckInvariants() []InvariantFailure {
	var out []InvariantFailure

	// LG-I2: every account has its declared range.
	for _, f := range []struct {
		rule, name string
		v          money.Amount
	}{
		{"LG-I2", "grant_remaining_total", w.GrantRemainingTotal},
		{"LG-I2", "outstanding_debt", w.OutstandingDebt},
		{"LG-I2", "reserved_authorizations", w.ReservedAuthorizations},
		{"LG-I2", "reserved_refunds", w.ReservedRefunds},
	} {
		if f.v.IsNegative() {
			out = append(out, InvariantFailure{f.rule, f.name + " is negative: " + f.v.String()})
		}
	}

	// LG-1 / LG-I1: the ledger identity.
	want, err := money.Sub(w.GrantRemainingTotal, w.OutstandingDebt)
	if err != nil {
		out = append(out, InvariantFailure{"LG-I2", "grant_remaining_total - outstanding_debt overflowed"})
		return out
	}
	if want != w.LedgerBalance {
		out = append(out, InvariantFailure{"LG-1",
			"ledger_balance " + w.LedgerBalance.String() +
				" != grant_remaining_total - outstanding_debt = " + want.String()})
	}

	// LG-I3: reserved <= sum of grant remaining.
	reserved, err := w.Reserved()
	if err != nil {
		out = append(out, InvariantFailure{"LG-I2", "reserved total overflowed"})
		return out
	}
	if reserved > w.GrantRemainingTotal {
		out = append(out, InvariantFailure{"LG-I3",
			"reserved " + reserved.String() + " exceeds grant_remaining_total " + w.GrantRemainingTotal.String()})
	}

	// LG-4/LG-I4: available is computed and never negative. Asserted here as
	// well as computed, because the only way this can fail is an arithmetic
	// overflow in the computation itself.
	if _, err := w.Available(); err != nil {
		out = append(out, InvariantFailure{"LG-I4", "available computation overflowed"})
	}
	return out
}
