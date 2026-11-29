package billing

import (
	"encoding/json"
	"strconv"
	"strings"
)

// The refund order's PERSISTED PROVIDER REQUEST (B4b).
//
// Split from refundorder.go on the seam the saga itself draws. That file is the
// order's state machine and its persistence port; this one is the single subject
// of "the bytes we will present to the provider, and everything they have to agree
// with before they are stored or replayed".
//
// The discipline is B3's `purchase_operations.provider_request`, applied to the
// second money-moving provider call this service makes, plus the check B3 did not
// need: a checkout create's body describes money coming IN and is reconciled by
// the settlement that follows it, while a refund's body describes money going OUT
// against a lot that is already reserved. So a refund body that disagrees with its
// order is not a request that will fail — it is two movements of money, one at the
// provider and one in the ledger, that will each look correct on its own.

// ── The persisted provider request, and what it has to agree with ───────────

// RefundOrderMetadataKey is the provider-metadata key our own refund creates
// carry, naming the order that created them.
//
// It is written for HUMANS reading the provider dashboard AND read back by the
// crash-recovery procedure, and the second use needs its limits stated. It is not
// identity: anyone with dashboard access to the same account could put this value
// on a refund of their own. What it is is EVIDENCE, and it is only ever consulted
// in the conservative direction — a nonterminal refund on our charge, for our
// exact amount, carrying our order id, is BOUND rather than duplicated. Being
// wrong about that adopts somebody else's refund; being wrong the other way
// refunds the customer twice.
const RefundOrderMetadataKey = "tokamak_refund_order_id"

// RefundReasonRequestedByCustomer is the ONLY provider refund reason this service
// ever sends.
//
// `fraudulent` is the one it must never send, and not because it is inaccurate:
// the provider adds the card to its block lists when it sees it, which is a
// decision about a PERSON rather than about a payment, and it is not one an admin
// refund verb gets to make implicitly. `duplicate` is merely unused.
//
// It is a constant rather than a literal at the call site because two places have
// to agree on it — the app that builds the request body and the reservation that
// verifies the body before storing it — and a reason bound to the idempotency key
// but compared against nothing is a field a caller can choose freely.
const RefundReasonRequestedByCustomer = "requested_by_customer"

// RefundRequestBinding is the set of facts a persisted provider refund request
// must agree with EXACTLY, taken from the order row.
//
// It exists because "the body is valid JSON" and "the body's key matches the row's
// key" were the only two things anything checked, and neither notices the failure
// that matters: a body that would ask the provider to move a different amount, or
// to move it against a different charge, than the row the ledger will reconcile
// against. Both movements would then be individually well-formed and mutually
// inconsistent, and the reconciliation that discovers it happens after the money
// has left.
type RefundRequestBinding struct {
	RefundOrderID string
	DepositID     string
	AmountMinor   int64
	Currency      string
	// Reason is the provider's own enum, and it is bound for a reason that is not
	// about money at all. `fraudulent` has a SIDE EFFECT — it adds the card to the
	// provider's block lists — so it is a decision about a person rather than about
	// a payment, and this service never sends it. Leaving the field uncompared meant
	// a caller could persist a body carrying it: the amount, the charge and the key
	// would all agree, the refund would be correct to the cent, and a customer would
	// quietly be unable to pay with that card again. It is part of the request BODY
	// and therefore part of what the idempotency key is bound to, so it is as
	// immutable as the amount and gets the same treatment.
	Reason         string
	IdempotencyKey string
}

// DecodeRefundRequest decodes a persisted provider refund request and refuses
// unless every field the ORDER ROW also carries agrees with it.
//
// A missing or unparseable body is a REFUSAL, not a reason to rebuild it. The
// whole point is that the bytes are the ones the first attempt used; rebuilding
// them presents the provider a key it remembers with a body it never saw, which is
// rejected in precisely the ambiguous-success case the key exists for.
//
// The comparison is over the ROW's fields only. The charge and the payment intent
// are not columns of `refund_orders`, so they are asserted by
// [RefundPaymentInput.AgreesWithDeposit] at the one point a locked deposit is in
// hand — the reservation, which is also the only place the body is ever written.
func DecodeRefundRequest(body []byte, want RefundRequestBinding) (RefundPaymentInput, error) {
	if len(body) == 0 {
		return RefundPaymentInput{}, ErrRefundOrderNeedsOperator(want.RefundOrderID,
			"it has no persisted provider request, so no attempt could present the provider a "+
				"byte-identical body under the same idempotency key")
	}
	var in RefundPaymentInput
	if err := json.Unmarshal(body, &in); err != nil {
		return RefundPaymentInput{}, ErrInternal(
			"decode the persisted provider refund request for order "+want.RefundOrderID, err)
	}
	disagree := func(field, got, expected string) error {
		// An INVARIANT rather than a bad request: the body and the row are written by
		// one statement, so a disagreement is corruption or a caller regression, never
		// something the caller can correct by asking differently.
		return ErrInvariant("B4b-request-binding",
			"refund order "+want.RefundOrderID+"'s persisted provider request names "+field+" "+
				got+" while the order names "+expected+
				"; a request and a ledger effect that disagree about the money are two movements")
	}
	if in.RefundOrderID != want.RefundOrderID {
		return RefundPaymentInput{}, disagree("refund order", in.RefundOrderID, want.RefundOrderID)
	}
	if in.DepositID != want.DepositID {
		return RefundPaymentInput{}, disagree("deposit", in.DepositID, want.DepositID)
	}
	if in.AmountMinor != want.AmountMinor {
		return RefundPaymentInput{}, disagree("amount",
			strconv.FormatInt(in.AmountMinor, 10), strconv.FormatInt(want.AmountMinor, 10))
	}
	if !strings.EqualFold(in.Currency, want.Currency) {
		return RefundPaymentInput{}, disagree("currency", in.Currency, want.Currency)
	}
	if in.Reason != want.Reason {
		return RefundPaymentInput{}, disagree("provider reason",
			quoteOrNone(in.Reason), quoteOrNone(want.Reason))
	}
	if in.IdempotencyKey != want.IdempotencyKey {
		return RefundPaymentInput{}, disagree("idempotency key", in.IdempotencyKey, want.IdempotencyKey)
	}
	return in, nil
}

// AgreesWithDeposit is the RESERVATION's additional assertion: the provider
// objects the body names must be the ones the LOCKED deposit owns.
//
// It runs under the wallet lock, against the deposit row the whole admission
// decision was made from, and it is the check that would have caught a caller
// assembling deposit A's order around deposit B's charge — a shape in which every
// other check passes, the provider moves money on somebody else's payment, and the
// `refund_debit` lands on this deposit's lot.
func (in RefundPaymentInput) AgreesWithDeposit(dep Deposit) error {
	disagree := func(field, got, expected string) error {
		return ErrInvariant("B4b-request-binding",
			"refund order "+in.RefundOrderID+"'s provider request names "+field+" "+got+
				" while deposit "+dep.DepositID+" owns "+expected)
	}
	if dep.ProviderChargeID == "" {
		// Unreachable: the admission refuses a deposit with no charge before the body
		// is ever verified. Asserted because the consequence of getting here is a
		// refund request whose crash recovery has nothing to re-read.
		return ErrInvariant("B4b-request-binding",
			"deposit "+dep.DepositID+" has no charge bound and cannot carry a refund request")
	}
	if in.ChargeID != dep.ProviderChargeID {
		return disagree("charge", quoteOrNone(in.ChargeID), dep.ProviderChargeID)
	}
	if in.PaymentIntentID != dep.ProviderPaymentID {
		return disagree("payment intent",
			quoteOrNone(in.PaymentIntentID), quoteOrNone(dep.ProviderPaymentID))
	}
	return nil
}

// quoteOrNone renders an empty provider id as a word rather than as nothing, so a
// refusal about a missing id does not read as a refusal about a blank one.
func quoteOrNone(v string) string {
	if v == "" {
		return "(none)"
	}
	return v
}
