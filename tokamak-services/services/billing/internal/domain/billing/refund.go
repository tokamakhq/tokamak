package billing

import (
	"strings"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// RefundRequest is the input to LG-22's eligibility test.
//
// Note which fields are INPUTS and which are not. LG-24a forbids taking the
// grant's settled spend from the caller: a caller that can supply its own
// "settled spend" can supply zero, which turns the strongest refund condition
// into a request parameter. So `Lot` is the lot as read under the wallet lock,
// and R2 is evaluated from its own `SpendAllocations` column. Active
// authorization holds and refund reservations legitimately remain inputs,
// because they live on `credit_authorizations` and `refund_orders` rather than
// on the lot.
type RefundRequest struct {
	Now time.Time
	// Lot as read under the wallet lock — not a caller-supplied summary.
	Lot Grant
	// ActiveAuthorizationHolds is the amount held against this lot by ACTIVE or
	// STRANDED authorizations (R3).
	ActiveAuthorizationHolds money.Amount
	// ActiveRefundReservations is the amount held by in-flight refund orders
	// (R4).
	ActiveRefundReservations money.Amount
	// RequestedAmount must equal the lot's entire remaining principal (R5):
	// refunds are full-only in v1, partial refunds are phase 2.
	RequestedAmount money.Amount
	WalletFrozen    bool
	OutstandingDebt money.Amount
	// DepositDebtRepaidAmount is the snapshot LG-11 wrote on the originating
	// deposit. R8/LG-23: a deposit that repaid ANY debt is PERMANENTLY
	// ineligible, because part of that money was consumed the instant it landed
	// — it discharged an obligation, it was not parked as unused credit.
	DepositDebtRepaidAmount money.Amount
}

// CheckRefundEligibility returns the failing LG-22 condition codes, empty when
// the refund is admissible.
//
// It delegates to the projection so the eight conditions cannot drift, and it
// is here (rather than only in B4b) because the refund-after-debt rule is a
// plan r5 implementer note: encode it in ADR-3, in `refund_orders` eligibility
// AND in tests, not only in the parity matrix. B2 owns the first and the third.
//
// The amounts fed to the projection come from the lot itself, which is what
// makes R2 unfalsifiable by a caller (LG-24a).
func CheckRefundEligibility(r RefundRequest) []string {
	// LG-24b: if the lot's own totals cannot be computed — an overflowed or
	// corrupt lot — the refund is REFUSED rather than falling through to
	// "eligible". Fail-closed is the only safe default for an operation that
	// moves money out.
	if _, err := r.Lot.ComputeRemaining(); err != nil {
		return []string{"grant_totals_uncomputable"}
	}
	var expiresAt, refundableUntil int64
	if r.Lot.ExpiresAt != nil {
		expiresAt = r.Lot.ExpiresAt.Unix()
	}
	if r.Lot.RefundableUntil != nil {
		refundableUntil = r.Lot.RefundableUntil.Unix()
	}
	return billingcontract.CheckRefundEligibility(billingcontract.RefundRequest{
		NowUnix: r.Now.Unix(),
		Lot: billingcontract.GrantLot{
			ID:                    r.Lot.GrantID,
			Kind:                  string(r.Lot.Kind),
			Original:              r.Lot.Original.Protocol(),
			SpendAllocations:      r.Lot.SpendAllocations.Protocol(),
			Refunds:               r.Lot.Refunds.Protocol(),
			Expiries:              r.Lot.Expiries.Protocol(),
			RevocationAllocations: r.Lot.RevocationAllocations.Protocol(),
			MergeTransfersOut:     r.Lot.MergeTransfersOut.Protocol(),
			Restorations:          r.Lot.Restorations.Protocol(),
			SpendPriority:         r.Lot.SpendPriority,
			ExpiresAtUnix:         expiresAt,
			CreatedAtUnix:         r.Lot.CreatedAt.Unix(),
			RefundableUntilUnix:   refundableUntil,
		},
		ActiveAuthorizationHolds: r.ActiveAuthorizationHolds.Protocol(),
		ActiveRefundReservations: r.ActiveRefundReservations.Protocol(),
		RequestedAmount:          r.RequestedAmount.Protocol(),
		WalletFrozen:             r.WalletFrozen,
		OutstandingDebt:          r.OutstandingDebt.Protocol(),
		DepositDebtRepaidAmount:  r.DepositDebtRepaidAmount.Protocol(),
	})
}

// RefundAdmission is the WHOLE refund decision: LG-22's eight lot-and-wallet
// conditions plus B4b's four deposit-level ones.
//
// It is one struct with one evaluator because the two halves are asked at the same
// instant, under the same wallet lock, about the same request — and splitting them
// across two call sites is how a caller ends up performing one and forgetting the
// other. Every field is a fact read under the lock; nothing here is derived from a
// caller's summary (LG-24a).
type RefundAdmission struct {
	// Deposit is the purchase, as locked. Its `debt_repaid_amount` feeds LG-23 and
	// its quote is what the provider request's amount has to equal.
	Deposit Deposit
	// Lot is the credit lot, as locked.
	Lot Grant
	// ActiveAuthorizationHolds and ActiveRefundReservations are R3 and R4: they
	// live on `credit_authorizations` and `refund_orders`, so they legitimately
	// arrive as inputs.
	ActiveAuthorizationHolds money.Amount
	ActiveRefundReservations money.Amount
	// RequestedAmount and RequestedAmountMinor are the caller's REQUEST — compared,
	// never used.
	RequestedAmount      money.Amount
	RequestedAmountMinor int64
	WalletFrozen         bool
	OutstandingDebt      money.Amount
	Now                  time.Time
}

// CheckRefundAdmission returns every failed condition, in a stable order: the
// ADR's R0–R8 first, then B4b's deposit-level narrowings, then the lot's
// provenance.
//
// Every condition is evaluated even after one has failed, which is LG-22's own
// requirement and not a stylistic choice: a customer told the first reason fixes it
// and asks again, and a support engineer needs the whole answer in one exchange.
func CheckRefundAdmission(a RefundAdmission) []string {
	failed := CheckRefundEligibility(RefundRequest{
		Now:                      a.Now,
		Lot:                      a.Lot,
		ActiveAuthorizationHolds: a.ActiveAuthorizationHolds,
		ActiveRefundReservations: a.ActiveRefundReservations,
		RequestedAmount:          a.RequestedAmount,
		WalletFrozen:             a.WalletFrozen,
		OutstandingDebt:          a.OutstandingDebt,
		DepositDebtRepaidAmount:  a.Deposit.DebtRepaidAmount,
	})
	failed = append(failed,
		CheckRefundDepositConditions(a.Deposit, a.RequestedAmount, a.RequestedAmountMinor)...)

	// B4b-5: the lot must be the one this deposit CREATED. `source_key` is the
	// deposit id for a purchased lot (LG-9), and the check exists because a refund
	// against a lot the deposit merely mentions — a restitution grant naming the
	// repaying deposit, for instance — would refund one dispute's compensation
	// through another purchase's window.
	if a.Lot.SourceKey != a.Deposit.DepositID || a.Lot.Kind != GrantPurchased {
		failed = append(failed, RefundB4bGrantBelongsDeposit)
	}
	return failed
}

// CheckRefundWalletConditions returns the wallet-and-deposit conditions that
// stay evaluable when the deposit created no lot: R6 (frozen), R7 (outstanding
// debt) and R8 (this deposit repaid debt on arrival). R3 is deliberately absent
// — a hold is held against a GRANT, and a deposit with no lot has, by
// construction, nothing a hold could be held against.
//
// The thresholds mirror the projection's CheckRefundEligibility exactly, because
// two evaluations of one rule that can disagree is how a refusal names the wrong
// code.
func CheckRefundWalletConditions(frozen bool, outstandingDebt, depositDebtRepaid money.Amount) []string {
	var failed []string
	if frozen {
		failed = append(failed, billingcontract.RefundR6NotFrozen)
	}
	if !outstandingDebt.IsZero() {
		failed = append(failed, billingcontract.RefundR7NoDebt)
	}
	if !depositDebtRepaid.IsZero() {
		failed = append(failed, billingcontract.RefundR8NoDebtRepayment)
	}
	return failed
}

// CheckRefundDepositConditions returns B4b's DEPOSIT-level narrowings — the ones
// evaluable from the locked deposit alone, with no lot in hand.
//
// It is exported, and split out of [CheckRefundAdmission], because the reservation
// has one path where the lot genuinely does not exist: a deposit that never
// credited created no purchased lot to reserve. Answering that path with "no lot"
// and nothing else is what made the earlier version report ONE reason for a
// deposit that had several — and the missing ones are the actionable ones (a
// deposit with no charge bound needs reconciling, not refunding).
func CheckRefundDepositConditions(dep Deposit, requested money.Amount, requestedMinor int64) []string {
	var failed []string
	// B4b-1: there has to be a principal to give back. An uncredited deposit's
	// money is either still at the provider or was never taken, and neither is
	// something a `refund_debit` can describe.
	if !dep.CreditedPrincipal.IsPositive() {
		failed = append(failed, RefundB4bDepositCredited)
	}
	// B4b-2: PRISTINE. A deposit whose money has already partly gone back has no
	// launch rule for its remainder — LG-27 leaves fee and tax treatment to finance,
	// and refunding "whatever is left of the lot" is a partial refund of a purchase
	// dressed as a full one. `reversible_exposure` is the database's own
	// credited − refunded − reversed + compensated, so this is one comparison rather
	// than three.
	if dep.ReversibleExposure != dep.CreditedPrincipal {
		failed = append(failed, RefundB4bDepositNotReversed)
	}
	// B4b-3: the amount we send the provider is the deposit's OWN quoted principal,
	// so the lot's remaining value, the caller's request and the quote must be one
	// figure. A drift between them is a state no single number describes, and the
	// provider request body is already fixed by the time anything could reconcile
	// them.
	if requested != dep.Quote.PrincipalAmount ||
		requestedMinor != dep.Quote.PrincipalMinor ||
		requestedMinor <= 0 {
		failed = append(failed, RefundB4bAmountEqualsQuote)
	}
	// B4b-4: the deposit must name a CHARGE. It used to be an application-layer
	// short-circuit that ran before the reservation and returned this code on its
	// own, which made it the one refund condition that could not appear beside the
	// others — so an admin refunding a frozen wallet's uncharged deposit was told
	// about the charge, fixed nothing, and asked again. It belongs here for the
	// reason every other condition does: the whole answer, evaluated against rows
	// read under one lock.
	//
	// And it is load-bearing rather than tidy. The charge is the object the entire
	// crash-recovery procedure re-reads, so an order that could not name one would
	// have no way to answer "did the refund happen" and no safe action available at
	// all.
	if strings.TrimSpace(dep.ProviderChargeID) == "" {
		failed = append(failed, RefundB4bDepositHasCharge)
	}
	return failed
}
