package stripegw

import (
	"context"
	"errors"
	"strings"
	"time"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// The dispute and refund reads (B4a).
//
// Everything here is an AUTHORITATIVE read. B3 established the rule and B4a
// needs it more, not less: a stored payload says what was true when the provider
// sent it, and a dispute's status is precisely the field that moves afterwards.
// An event asserting `needs_response` can arrive — or be redelivered, or be
// replayed by an operator — long after the dispute was won, and a money effect
// taken from those bytes would debit a customer whose funds the bank has already
// given back.
//
// So the payload's job is to name an object, and this file's job is to say what
// that object is NOW.

// DisputeStatusToState maps Stripe's dispute status onto our state machine.
//
// The mapping is many-to-one in exactly one place — the two inquiry statuses
// collapse into WARNING, because neither withdraws money and the difference has
// no ledger consequence — and one-to-one everywhere else, because each of the
// three terminal verdicts implies a different ledger action.
//
// An UNRECOGNISED status returns the empty state, and the caller refuses. There
// is deliberately no default:
//
//   - defaulting to an inquiry state would skip the debit, so money would leave
//     the account and the ledger would record nothing;
//   - defaulting to a live-dispute state would debit a customer for an inquiry.
//
// A status this binary does not know is a Stripe API evolution, which is a code
// change with a review — the same conclusion the package doc reaches about a
// major SDK bump.
func DisputeStatusToState(status string) billing.DisputeState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(stripe.DisputeStatusWarningNeedsResponse), string(stripe.DisputeStatusWarningUnderReview):
		return billing.DisputeWarning
	case string(stripe.DisputeStatusWarningClosed):
		return billing.DisputeWarningClosed
	case string(stripe.DisputeStatusNeedsResponse):
		return billing.DisputeNeedsResponse
	case string(stripe.DisputeStatusUnderReview):
		return billing.DisputeUnderReview
	case string(stripe.DisputeStatusWon):
		return billing.DisputeWon
	case string(stripe.DisputeStatusLost):
		return billing.DisputeLost
	case string(stripe.DisputeStatusPrevented):
		return billing.DisputePrevented
	}
	return ""
}

// ReadDispute retrieves one dispute and the charge it is against.
//
// `charge` is EXPANDED, and that is load-bearing rather than an optimisation: a
// dispute object carries no metadata of ours — we never create one — so the only
// place `tokamak_deposit_id` and the product binding can come from is the
// charge's own metadata, inherited from `payment_intent_data.metadata` at session
// creation. Without the expansion a dispute on a deposit whose charge id we never
// bound would be unattributable, which is the one outcome B4a treats as a page.
func (g *Gateway) ReadDispute(ctx context.Context, disputeID string) (billing.ProviderDisputeFacts, error) {
	if strings.TrimSpace(disputeID) == "" {
		return billing.ProviderDisputeFacts{}, errors.New("stripegw: a dispute id is required")
	}
	d, err := g.client.V1Disputes.Retrieve(ctx, disputeID, &stripe.DisputeRetrieveParams{
		Expand: []*string{stripe.String("charge"), stripe.String("payment_intent")},
	})
	if err != nil {
		return billing.ProviderDisputeFacts{}, providerError("retrieve dispute", err)
	}
	facts := factsFromDispute(d)
	facts.Source = "reconcile:dispute.retrieve"
	return facts, nil
}

// ListChargeDisputes returns every dispute the provider holds against a charge.
//
// It exists for the path that knows a charge is disputed and not WHICH dispute
// did it: a `charge.disputed = true` on a re-read of a deposit's payment. Stripe
// puts no dispute list on a charge object, so the only way from a charge to its
// disputes is this query.
//
// The iterator auto-pages, and the error is yielded as the last item rather than
// returned — so a partial list is never mistaken for a complete one: the first
// error aborts and nothing is returned.
func (g *Gateway) ListChargeDisputes(ctx context.Context, chargeID string) (billing.ProviderDisputeListing, error) {
	if strings.TrimSpace(chargeID) == "" {
		return billing.ProviderDisputeListing{}, errors.New("stripegw: a charge id is required")
	}
	var out []billing.ProviderDisputeFacts
	for d, err := range g.client.V1Disputes.List(ctx, &stripe.DisputeListParams{
		Charge: stripe.String(chargeID),
		Expand: []*string{stripe.String("data.charge")},
	}) {
		if err != nil {
			return billing.ProviderDisputeListing{}, providerError("list charge disputes", err)
		}
		facts := factsFromDispute(d)
		facts.Source = "reconcile:dispute.list"
		out = append(out, facts)
	}
	// The iterator auto-pages to the end or yields an error, so a returned list
	// is by construction complete.
	return billing.ProviderDisputeListing{Disputes: out, Complete: true}, nil
}

// ReadRefund reads ONE refund object, for the notification that names nothing
// else. See billing.PaymentProvider.ReadRefund.
//
// The charge and the payment intent are the fields being fetched for, so both are
// read as expandable ids: a refund created against a payment intent carries the
// intent even when its `charge` is null, and that intent is a unique column of
// ours.
func (g *Gateway) ReadRefund(ctx context.Context, refundID string) (billing.ProviderRefundFacts, error) {
	if strings.TrimSpace(refundID) == "" {
		return billing.ProviderRefundFacts{}, errors.New("stripegw: a refund id is required")
	}
	r, err := g.client.V1Refunds.Retrieve(ctx, refundID, &stripe.RefundRetrieveParams{})
	if err != nil {
		return billing.ProviderRefundFacts{}, providerError("read refund", err)
	}
	out := billing.ProviderRefundFacts{
		Provider: billing.ProviderStripe,
		Refund:   refundToDomain(r),
		Source:   "reconcile:refund.retrieve",
		// The CONFIGURED CREDENTIAL's band as the floor, overridden by the charge's
		// own when the response expanded one. Never the zero value: B4b's settlement
		// verifier compares this field unconditionally, and a default-false would read
		// as "test mode" on a live refund whose `charge` simply was not expanded.
		Livemode: g.Livemode(),
	}
	if r.Charge != nil {
		out.ChargeID = r.Charge.ID
		// Only an EXPANDED charge may override the credential's band: unexpanded,
		// `charge` is an ID-only stub whose zero-value Livemode would read a live
		// answer as test mode. `Created` is the expansion proof (see refund.go).
		if r.Charge.Created != 0 {
			out.Livemode = r.Charge.Livemode
		}
	}
	if r.PaymentIntent != nil {
		out.IntentID = r.PaymentIntent.ID
	}
	return out, nil
}

// ReadCharge is the authoritative read of a charge's current money state, with
// EVERY refund enumerated.
//
// The refunds are listed through their own paged endpoint rather than read off the
// charge's embedded list, and that is a correctness requirement rather than a
// preference. A charge object carries only the most recent page of refunds, so a
// charge refunded many times reports a TRUNCATED list — and a caller that summed
// it would under-count the money that went back, while a caller that refused it
// would refuse forever, because no number of re-reads can make an embedded page
// complete. Listing auto-pages, so the answer is either whole or an error.
//
// `RefundsComplete` is therefore true whenever the enumeration finished. It stays
// on the port because the port cannot promise which provider a future
// implementation talks to, and "I could not see all of it" has to remain
// expressible.
func (g *Gateway) ReadCharge(ctx context.Context, chargeID string) (billing.ProviderChargeFacts, error) {
	if strings.TrimSpace(chargeID) == "" {
		return billing.ProviderChargeFacts{}, errors.New("stripegw: a charge id is required")
	}
	ch, err := g.client.V1Charges.Retrieve(ctx, chargeID, &stripe.ChargeRetrieveParams{
		Expand: []*string{
			stripe.String("balance_transaction"),
			stripe.String("payment_intent"),
			stripe.String("customer"),
		},
	})
	if err != nil {
		return billing.ProviderChargeFacts{}, providerError("retrieve charge", err)
	}
	facts := factsFromCharge(ch)
	facts.Source = "reconcile:charge.retrieve"

	// The refunds, all of them. The iterator yields its error as the last item, so
	// a partial page followed by a failure returns NOTHING rather than a list that
	// looks complete.
	facts.Refunds = nil
	facts.RefundsComplete = false
	for r, lerr := range g.client.V1Refunds.List(ctx, &stripe.RefundListParams{
		Charge: stripe.String(chargeID),
	}) {
		if lerr != nil {
			return billing.ProviderChargeFacts{}, providerError("list charge refunds", lerr)
		}
		facts.Refunds = append(facts.Refunds, refundToDomain(r))
	}
	facts.RefundsComplete = true
	return facts, nil
}

// factsFromDispute projects the SDK object onto the domain's facts.
//
// Every expandable field is nil-guarded. This is not defensive style: an
// unexpanded `charge` is the normal shape of a webhook payload, and a bare `.ID`
// on it panics.
func factsFromDispute(d *stripe.Dispute) billing.ProviderDisputeFacts {
	if d == nil {
		return billing.ProviderDisputeFacts{}
	}
	f := billing.ProviderDisputeFacts{
		Provider:    billing.ProviderStripe,
		DisputeID:   d.ID,
		Status:      string(d.Status),
		State:       DisputeStatusToState(string(d.Status)),
		Reason:      string(d.Reason),
		AmountMinor: d.Amount,
		Currency:    strings.ToUpper(string(d.Currency)),
		Livemode:    d.Livemode,
	}
	if d.Created != 0 {
		f.OpenedAt = time.Unix(d.Created, 0).UTC()
	}
	if d.EvidenceDetails != nil && d.EvidenceDetails.DueBy != 0 {
		due := time.Unix(d.EvidenceDetails.DueBy, 0).UTC()
		f.EvidenceDue = &due
	}
	if d.PaymentIntent != nil {
		f.IntentID = d.PaymentIntent.ID
	}
	if ch := d.Charge; ch != nil {
		f.ChargeID = ch.ID
		// The charge's metadata, which is OURS: written into
		// `payment_intent_data.metadata` at session creation precisely so a refund
		// or dispute event — which carries no session — can still name its deposit.
		f.DepositID = ch.Metadata["tokamak_deposit_id"]
		f.SubjectID = ch.Metadata["tokamak_billing_subject_id"]
		f.Binding = ch.Metadata[billing.BindingMetadataKey]
		if f.IntentID == "" && ch.PaymentIntent != nil {
			f.IntentID = ch.PaymentIntent.ID
		}
	}
	return f
}

func factsFromCharge(ch *stripe.Charge) billing.ProviderChargeFacts {
	if ch == nil {
		return billing.ProviderChargeFacts{}
	}
	f := billing.ProviderChargeFacts{
		Provider:            billing.ProviderStripe,
		ChargeID:            ch.ID,
		AmountMinor:         ch.Amount,
		AmountRefundedMinor: ch.AmountRefunded,
		Refunded:            ch.Refunded,
		Disputed:            ch.Disputed,
		Currency:            strings.ToUpper(string(ch.Currency)),
		Livemode:            ch.Livemode,
		DepositID:           ch.Metadata["tokamak_deposit_id"],
		SubjectID:           ch.Metadata["tokamak_billing_subject_id"],
		Binding:             ch.Metadata[billing.BindingMetadataKey],
		// An absent refund list is COMPLETE: a charge with no refunds has nothing
		// truncated. Defaulting to incomplete would refuse every un-refunded
		// charge.
		RefundsComplete: true,
	}
	if ch.PaymentIntent != nil {
		f.IntentID = ch.PaymentIntent.ID
	}
	if ch.Customer != nil {
		f.CustomerID = ch.Customer.ID
	}
	if ch.BalanceTransaction != nil {
		f.BalanceTransactionID = ch.BalanceTransaction.ID
	}
	// The charge's own embedded refund list is deliberately IGNORED: it is one
	// page, and [Gateway.ReadCharge] enumerates the refunds through their own
	// endpoint instead. Reading both would give two answers to one question, and
	// the truncated one would win whenever the charge object happened to be
	// expanded.
	return f
}

func refundToDomain(r *stripe.Refund) billing.ProviderRefund {
	if r == nil {
		return billing.ProviderRefund{}
	}
	out := billing.ProviderRefund{
		Provider:    billing.ProviderStripe,
		RefundID:    r.ID,
		AmountMinor: r.Amount,
		Currency:    strings.ToUpper(string(r.Currency)),
		Status:      strings.ToLower(string(r.Status)),
		State:       RefundStatusToState(string(r.Status)),
		Reason:      string(r.Reason),
		// The refund's METADATA travels, because our own creates tag themselves with
		// their order id and B4b's crash recovery reads that tag back — it is what
		// distinguishes a refund we created and lost the response to from one somebody
		// else issued for the same amount. Copied rather than aliased so nothing
		// downstream can mutate the SDK's map.
		Metadata: copyMetadata(r.Metadata),
	}
	if r.Created != 0 {
		out.Created = time.Unix(r.Created, 0).UTC()
	}
	return out
}

// RefundStatusToState maps Stripe's refund status onto the domain's mapped
// state (MP-7). Exactly four words map; EVERYTHING ELSE returns the empty
// state, which every predicate treats as still in flight — "I do not recognise
// this status" must never license a second create or a settlement.
func RefundStatusToState(status string) billing.RefundState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "succeeded":
		return billing.RefundSucceeded
	case "pending", "requires_action":
		return billing.RefundPending
	case "failed":
		return billing.RefundFailed
	case "canceled", "cancelled":
		return billing.RefundCanceled
	}
	return ""
}

func copyMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
