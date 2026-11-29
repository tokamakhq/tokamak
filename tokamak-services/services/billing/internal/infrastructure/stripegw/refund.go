package stripegw

import (
	"context"
	"errors"
	"strings"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// Our own refunds, provider half (B4b).
//
// This is the second — and last — call in this service that moves money at the
// provider, and the only one that moves it OUT. Everything B3 established about
// the first one applies here and is worth restating, because the failure modes are
// the more expensive direction:
//
//   - the IDEMPOTENCY KEY is mandatory and is derived from the refund ORDER, and
//     the body it is presented with is the one persisted before the first attempt.
//     A key with a recomputed body is rejected exactly when the first attempt
//     succeeded and its response was lost, which is the one case a retry cannot
//     resolve on its own.
//   - the AMOUNT is explicit. A Stripe refund with no `amount` refunds the whole
//     charge — principal, platform fee and tax — and the fee is not refundable at
//     launch (plan D4). Omitting it would give the customer back money that was
//     consideration for a service already rendered, silently.
//   - `charge_already_refunded` is a SUCCESS. An operator refunding in the
//     dashboard first, and a re-drive past the provider's idempotency retention,
//     both land there; reporting either as an outage makes the saga retry a
//     completed refund forever. It comes back as a result rather than an error, and
//     the CALLER converges — because the caller is the side that knows which refund
//     objects its own orders already own.
//
// What is deliberately NOT here: any decision about which existing refund object a
// converging order should adopt. That needs the refund-order registry, which lives
// on the other side of the port (R1: infrastructure reports provider facts, the
// application decides what they mean).

// RefundPayment issues a refund of a deposit's principal. See
// billing.PaymentProvider.RefundPayment.
func (g *Gateway) RefundPayment(
	ctx context.Context, in billing.RefundPaymentInput,
) (billing.ProviderRefundResult, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// A refund with no idempotency key is a refund that can happen twice. It is
		// refused rather than tolerated, the same way a keyless customer or session
		// create is: the whole recovery story rests on the key, so its absence is a
		// programming error and must fail loudly at the call site.
		return billing.ProviderRefundResult{}, errors.New(
			"stripegw: refusing to refund without an idempotency key")
	}
	if in.AmountMinor <= 0 {
		// An absent or non-positive amount means "refund the whole charge" to Stripe,
		// which is the gross. Refused here so the fee can never leave by omission.
		return billing.ProviderRefundResult{}, errors.New(
			"stripegw: a refund amount must be positive and explicit; an implicit refund would " +
				"return the gross charge including the platform fee")
	}
	charge := strings.TrimSpace(in.ChargeID)
	intent := strings.TrimSpace(in.PaymentIntentID)
	if charge == "" && intent == "" {
		return billing.ProviderRefundResult{}, errors.New(
			"stripegw: a refund needs either a charge or a payment intent to refund")
	}

	params := &stripe.RefundCreateParams{
		Amount: stripe.Int64(in.AmountMinor),
		// Metadata for a HUMAN reading the Stripe dashboard, and — for the order tag
		// specifically — the evidence crash recovery reads back to tell "the refund I
		// created and lost the response to" from "a refund somebody else issued for
		// the same amount". See billing.RefundOrderMetadataKey for the limits on what
		// that tag is allowed to decide.
		//
		// It is part of the request BODY, so both values have to be deterministic for
		// a given order — and both are, because the order id and the deposit id are
		// fixed before the first attempt.
		Metadata: map[string]string{
			billing.RefundOrderMetadataKey: in.RefundOrderID,
			"tokamak_deposit_id":           in.DepositID,
		},
	}
	// The CHARGE when we have it; see billing.RefundPaymentInput for why the
	// preference is the inverse of the donor's.
	if charge != "" {
		params.Charge = stripe.String(charge)
	} else {
		params.PaymentIntent = stripe.String(intent)
	}
	if reason := strings.TrimSpace(in.Reason); reason != "" {
		params.Reason = stripe.String(reason)
	}
	params.SetIdempotencyKey(in.IdempotencyKey)

	r, err := g.client.V1Refunds.Create(ctx, params)
	if err == nil {
		if r == nil || r.ID == "" {
			return billing.ProviderRefundResult{}, errors.New("stripegw: refund create returned no id")
		}
		out := g.refundResultOf(r)
		out.Source = "refund:create"
		return out, nil
	}

	// ALREADY REFUNDED IS NOT A FAILURE. See the file header.
	var serr *stripe.Error
	if errors.As(err, &serr) && serr.Code == stripe.ErrorCodeChargeAlreadyRefunded {
		return billing.ProviderRefundResult{
			Refund:          billing.ProviderRefund{Provider: billing.ProviderStripe},
			AlreadyRefunded: true,
			ChargeID:        charge,
			IntentID:        intent,
			Livemode:        g.Livemode(),
			Source:          "refund:already_refunded",
		}, nil
	}
	return billing.ProviderRefundResult{}, providerError("create refund", err)
}

// refundResultOf projects the SDK object onto the port's result.
//
// The band comes from the CHARGE when the response expanded one and from the
// CONFIGURED CREDENTIAL otherwise — never from the zero value, and that is the
// correction. A refund object does not carry `livemode` in every API version and
// `charge` is expandable, so an unexpanded response used to yield `Livemode:
// false`; the verifier's band comparison was therefore written as "only if a
// charge came back", which is a check that switches itself off in exactly the
// response shape it cannot otherwise vouch for. Filling the field from the
// credential we actually called with makes the comparison meaningful in both
// shapes: a live credential answering with an unexpanded refund now agrees with a
// live process instead of silently reading as test mode.
func (g *Gateway) refundResultOf(r *stripe.Refund) billing.ProviderRefundResult {
	out := billing.ProviderRefundResult{
		Refund:   refundToDomain(r),
		Livemode: g.Livemode(),
	}
	if r == nil {
		return out
	}
	if r.Charge != nil {
		out.ChargeID = r.Charge.ID
		// The CHARGE's own band when we can see it: it is the stronger statement (the
		// object the money moved against), and a disagreement with the credential is
		// precisely what the verifier exists to refuse.
		//
		// "See it" means EXPANDED. `charge` is an expandable field, and unexpanded it
		// arrives as an ID-only stub — a non-nil *stripe.Charge whose every other
		// field is the zero value, `Livemode` included. Overriding the credential's
		// band with that zero value made a live credential's answer read as test
		// mode, a false cross-band refusal that strands a bound refund. `Created` is
		// the expansion proof: every materialized charge has one, no stub does.
		if r.Charge.Created != 0 {
			out.Livemode = r.Charge.Livemode
		}
	}
	if r.PaymentIntent != nil {
		out.IntentID = r.PaymentIntent.ID
	}
	return out
}
