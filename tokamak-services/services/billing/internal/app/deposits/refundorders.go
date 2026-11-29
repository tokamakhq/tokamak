package deposits

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Our own refunds (plan §5 row B4b): full-only, unused, admin-triggered, 24h.
//
// # The shape, and why it is a saga rather than a call
//
// A refund crosses out of this process in the middle of itself, so the flow is
// four durable steps with the provider between the second and the third:
//
//  1. RESERVE — one wallet-locked transaction evaluates all twelve conditions
//     against rows read under the lock, marks the lot REFUND_PENDING and writes the
//     order PENDING. Nothing has left the building yet, so a crash here costs
//     nothing but a reservation a cancel releases.
//  2. REQUEST — the order moves to PROVIDER_REQUESTED *before* the provider is
//     contacted. This is B3's PENDING-before-provider, and the reason is the same:
//     a crash during the call must leave a row that says "we may have asked",
//     because a row that says "we were about to" would be resumed by asking again.
//  3. ASK — the persisted request body, replayed verbatim, under the persisted
//     idempotency key.
//  4. SETTLE or FAIL — one `refund_debit` and a consumed lot, or a released
//     reservation and a reason.
//
// # What resolves a crash between 2 and 4
//
// The CHARGE's COMPLETE refund list, re-read from the provider — not the
// idempotency window, not the settled refunds only, and not a local guess. Four
// answers and each one has exactly one safe action; see refundrecovery.go, which
// implements them.
//
//   - a refund object on the charge, of our amount, TAGGED with this order → it is
//     definitively ours; bind it whatever its status.
//   - an unclaimed SETTLED refund of our amount, unambiguously one → adopt it. (Any
//     refund object is claimed by at most one order, enforced by a UNIQUE index, so
//     "adopt" cannot double-count.)
//   - an unclaimed NONTERMINAL refund of our amount and no evidence of whose it is
//     → we may not create, and we may not bind. The order stays retryable until that
//     refund is terminal, which is a question the provider will answer on its own.
//   - the charge reports NOTHING refunded and holds no such candidate → the create
//     never happened, so creating is safe whatever the provider's idempotency
//     retention says.
//
// Anything else — money has gone back and none of it can be ours — FAILS the order,
// releases the reservation, and lets B4a's external-refund path reverse the refund
// somebody else issued. Failing rather than waiting is the point there: a waiting
// order holds a reservation, and a reservation makes B4a's reversal undecidable — so
// an order that parked would deadlock the very path that accounts for the money.
//
// The third answer is the one that took a review to find. `amount_refunded` on a
// charge counts SETTLED refunds only, so a refund created `pending` leaves it at
// zero — and a recovery that looked at the settled refunds and the total would see
// "nothing happened" over a refund that exists, is on its way to the customer's
// bank, and will be duplicated by a create. That was safe only inside the
// provider's idempotency retention window, i.e. it was a defect the clock hid.

// refundPortMissing is what a refund verb gets on a deployment whose store predates
// B4b's schema.
//
// RETRYABLE rather than terminal, and 503 rather than 500: the resolution is a
// deploy or a migration, and an admin pressing refund again after it lands should
// succeed rather than find a permanently-refused deposit.
func refundPortMissing(depositID string) error {
	return &billing.ProtocolError{
		Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "refunding deposit " + depositID + " needs the refund-order port, which this " +
			"store does not implement",
		Rule: "B4b-wiring", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// RefundDepositRequest is the audited operator verb's input.
type RefundDepositRequest struct {
	DepositID string
	Actor     string
	// OnBehalfOf is the human the operator acts for, as the request body named
	// them. It is stored on the order and on the audit row beside the actor —
	// never as the actor, which is the verified principal.
	OnBehalfOf string
	Reason     string
	// RequestedAmount is the decimal string an admin typed, or empty for "the whole
	// refundable principal".
	//
	// It exists so a partial request is REFUSED BY NAME rather than silently
	// widened to a full refund. A verb that ignored the amount would let an admin
	// asking to give back $10 of a $100 purchase give back all of it, and discover
	// that from the customer.
	RequestedAmount string
}

// RefundOutcome is what the verb did.
type RefundOutcome struct {
	Order  billing.RefundOrder
	Wallet billing.Wallet
	// Created is true when this call opened the order. False means an order already
	// existed — a retry, or a second admin — and this call drove it forward instead.
	Created bool
	// Settled is true when this call was the one that wrote the `refund_debit`.
	Settled bool
}

// RefundDeposit is the audited admin refund (plan §5 row B4b, the ops verb).
//
// It reserves, requests and settles in one request when the provider answers
// immediately, which is the ordinary card case. Everything else — a `pending`
// refund, a lost response, an unavailable provider — leaves a durable order the
// resume sweep finishes, and the verb says so rather than pretending to be
// synchronous.
func (s *Service) RefundDeposit(ctx context.Context, req RefundDepositRequest) (RefundOutcome, error) {
	if s.refunds == nil {
		return RefundOutcome{}, refundPortMissing(req.DepositID)
	}
	if strings.TrimSpace(req.Actor) == "" || strings.TrimSpace(req.Reason) == "" {
		return RefundOutcome{}, billing.ErrInvalidRequest(
			"actor and reason are required: a refund is a discretionary movement of a customer's " +
				"money and an unattributed one is indistinguishable from a bug")
	}
	if aerr := s.auditRefundAttempt(ctx, req); aerr != nil {
		return RefundOutcome{}, aerr
	}
	dep, err := s.store.ReadDeposit(ctx, req.DepositID)
	if err != nil {
		return RefundOutcome{}, err
	}

	// FULL-ONLY, enforced at the boundary so the refusal names the rule and the
	// figure. Deferring it to the eligibility list would answer a partial request
	// with "R5_full_remaining_principal", which is true and useless — the caller
	// needs to be told what to ask for instead.
	principal := dep.Quote.PrincipalAmount
	if raw := strings.TrimSpace(req.RequestedAmount); raw != "" {
		asked, perr := money.Parse(raw)
		if perr != nil {
			return RefundOutcome{}, billing.ErrInvalidRequest("amount: " + perr.Error())
		}
		if asked != principal {
			return RefundOutcome{}, billing.ErrRefundPartialUnsupported(asked, principal)
		}
	}

	provider, perr := s.providerFor(dep)
	if perr != nil {
		return RefundOutcome{}, perr
	}
	in := s.refundRequestFor(dep)
	body, merr := json.Marshal(in)
	if merr != nil {
		return RefundOutcome{}, billing.ErrInternal("encode the provider refund request", merr)
	}

	res, err := s.refunds.ReserveRefund(ctx, billing.ReserveRefundCommand{
		RefundOrderID:        in.RefundOrderID,
		DepositID:            dep.DepositID,
		Actor:                req.Actor,
		OnBehalfOf:           req.OnBehalfOf,
		Reason:               req.Reason,
		RequestedAmount:      principal,
		RequestedAmountMinor: dep.Quote.PrincipalMinor,
		Currency:             dep.Quote.Currency,
		ProviderRequest:      body,
		// MP-10: the key as the adapter will present it, persisted with the order.
		ProviderIdempotencyKeySent: sentKeyFor(provider, in.IdempotencyKey),
		Now:                        s.now(),
	})
	if err != nil {
		s.metrics.Refunds.WithLabelValues("refused").Inc()
		return RefundOutcome{}, err
	}
	out := RefundOutcome{Order: res.Order, Wallet: res.Wallet, Created: res.Created}
	if res.Created {
		s.metrics.Refunds.WithLabelValues("reserved").Inc()
		log.Warn().
			Str("refund_order_id", res.Order.RefundOrderID).
			Str("deposit_id", dep.DepositID).
			Str("billing_subject_id", dep.SubjectID).
			Str("amount", res.Order.Amount.String()).
			Str("actor", req.Actor).
			Str("reason", req.Reason).
			Msg("reserved a credit lot for a customer refund")
	}

	driven, settled, derr := s.driveRefundOrder(ctx, res.Order, "ops:refund")
	out.Order, out.Settled = driven, settled
	if derr != nil {
		return out, derr
	}
	return out, nil
}

// auditRefundAttempt records the operator's ATTEMPT before anything is read.
//
// Before the deposit, before eligibility, before the provider — and the ordering is
// the whole point. On this verb the REFUSED attempts are the interesting ones (an
// admin trying to refund a purchase whose credit was spent, or a deposit with no
// charge bound), and an audit written after the decision records only the attempts
// that got far enough to succeed. That leaves the ops-audit trail describing a
// clean history of a verb somebody had been pressing all afternoon.
//
// A failed audit write ABORTS the refund. An unattributable movement of a
// customer's money is the thing the row exists to prevent, so "we could not record
// who asked" is not a reason to proceed anyway.
func (s *Service) auditRefundAttempt(ctx context.Context, req RefundDepositRequest) error {
	amount := "full_refundable_principal"
	if raw := strings.TrimSpace(req.RequestedAmount); raw != "" {
		// The string the admin TYPED, unparsed. A partial request is refused a moment
		// later and the audit row is the only place the figure they asked for survives.
		amount = raw
	}
	return s.refunds.RecordRefundOpsAction(ctx, billing.RefundOpsAuditCommand{
		Action:     "deposit_refund",
		TargetID:   req.DepositID,
		Actor:      req.Actor,
		OnBehalfOf: req.OnBehalfOf,
		Reason:     req.Reason,
		Detail: map[string]any{
			"deposit_id":       req.DepositID,
			"requested_amount": amount,
			"source":           "ops:refund",
		},
		Now: s.now(),
	})
}

// refundRequestFor builds the byte-stable provider request.
//
// Every field comes from the deposit's own immutable state, which is what makes the
// body reproducible without being recomputed: the order id is minted here (so the
// idempotency key can be derived before the row exists — B3's trick, applied to the
// second money-moving call), and everything else is the quote and the bound provider
// objects.
//
// It does NOT refuse a deposit with no bound charge, and that is a deliberate
// change of hands rather than a relaxation. The refusal is real and load-bearing —
// the charge is the object the whole crash-recovery procedure re-reads, so an order
// that could not name one would have no way to answer "did the refund happen" — but
// it belongs in the locked admission with the other twelve conditions, not in front
// of them. Here it made the charge the ONE refund condition that could never be
// reported beside another, so an admin whose deposit was both unreconciled and
// whose wallet was frozen learned about one of the two. The body is assembled for
// admission; a body with no charge is refused before it is inserted or sent.
func (s *Service) refundRequestFor(dep billing.Deposit) billing.RefundPaymentInput {
	orderID := uuid.NewString()
	return billing.RefundPaymentInput{
		RefundOrderID: orderID,
		DepositID:     dep.DepositID,
		ChargeID:      dep.ProviderChargeID,
		// Carried but not preferred; see billing.RefundPaymentInput for why the charge
		// wins here and loses in the donor.
		PaymentIntentID: dep.ProviderPaymentID,
		AmountMinor:     dep.Quote.PrincipalMinor,
		Currency:        dep.Quote.Currency,
		// `requested_by_customer` and nothing else. `fraudulent` adds the card to the
		// provider's block lists, which is a decision about a person rather than about
		// a payment, and it is not one an admin refund verb gets to make implicitly.
		Reason:         billing.RefundReasonRequestedByCustomer,
		IdempotencyKey: billing.RefundIdempotencyKey(orderID),
	}
}

// driveRefundOrder moves one order as far as the provider's current answer allows.
//
// It is the ONE path from an order to its outcome, and every caller uses it: the
// operator verb, the resume sweep, and the webhook that finds a refund of ours
// already settled. A second driver would be a second place a refund can move a
// wallet, and the two would drift.
//
// It returns the order as it now stands plus whether THIS call settled it, and it
// is safe to call on a terminal order (it does nothing).
func (s *Service) driveRefundOrder(
	ctx context.Context, order billing.RefundOrder, source string,
) (billing.RefundOrder, bool, error) {
	if order.State.Terminal() {
		return order, false, nil
	}
	in, err := persistedRefundInput(order)
	if err != nil {
		return order, false, err
	}
	// ALREADY BOUND: the provider named its refund object at some point, so there is
	// nothing to create and the only question is what that object's status is now.
	if order.ProviderRefundID != "" {
		return s.settleFromProviderRefund(ctx, order, in, source)
	}
	// PROVIDER_REQUESTED with no id is the ambiguous crash. The CHARGE decides; see
	// the file header for the three answers.
	if order.State == billing.RefundOrderProviderRequested {
		return s.recoverUnboundOrder(ctx, order, in, source)
	}

	requested, merr := s.refunds.MarkRefundRequested(ctx, billing.RefundOrderStepCommand{
		RefundOrderID: order.RefundOrderID, Now: s.now(),
	})
	if merr != nil {
		return order, false, merr
	}
	return s.askProvider(ctx, requested, in, source)
}

// askProvider makes the call and routes its answer.
func (s *Service) askProvider(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput, source string,
) (billing.RefundOrder, bool, error) {
	provider, perr := s.providerNamed(order.Provider)
	if perr != nil {
		return order, false, perr
	}
	res, err := provider.RefundPayment(ctx, in)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Terminal {
			// A TERMINAL provider refusal is the one case where failing the order is
			// honest: the provider will answer identically forever, so the money did not
			// move and the customer's credit is theirs again. Anything else — a timeout,
			// a 5xx, a rate limit — leaves the order PROVIDER_REQUESTED, because "we do
			// not know" must never release a reservation whose refund may have landed.
			cancelled, cerr := s.failRefundOrder(ctx, order,
				"the payment provider refused the refund: "+pe.Message, source)
			if cerr != nil {
				return order, false, cerr
			}
			return cancelled, false, err
		}
		s.metrics.Refunds.WithLabelValues("provider_unavailable").Inc()
		return order, false, err
	}
	if res.AlreadyRefunded {
		return s.convergeOnExistingRefund(ctx, order, in, source,
			"the provider reports this charge as already refunded")
	}
	if err := providerIdentity(provider, &res.Refund.Provider, "a refund"); err != nil {
		return order, false, err
	}
	if verr := verifyRefundAnswer(order, in, res, provider.Livemode()); verr != nil {
		return order, false, verr
	}
	bound, berr := s.refunds.BindProviderRefund(ctx, billing.BindProviderRefundCommand{
		RefundOrderID:    order.RefundOrderID,
		ProviderRefundID: res.Refund.Key(),
		Status:           res.Refund.Status,
		State:            res.Refund.State,
		Now:              s.now(),
	})
	if berr != nil {
		return order, false, berr
	}
	return s.applyRefundStatus(ctx, bound, res.Refund, source)
}

// verifyRefundAnswer checks a provider refund before anything is bound to it.
//
// Same discipline as every other provider read in this service: the object we are
// handed has to be the object we asked about, in our band, for our money. A refund
// whose amount disagrees with the request is the shape that matters most — it would
// bind a movement of one figure to a `refund_debit` of another, and LG-7 would then
// fix the wrong number forever.
//
// # Why the two "only if present" guards are gone
//
// Both used to read `if res.ChargeID != "" && …`, which is a check that switches
// itself off in exactly the response shape it cannot otherwise vouch for. A create
// response whose `charge` was not expanded carried no charge id, so the provenance
// comparison was skipped and the band comparison with it — and the order settled on
// an object nothing had tied to our payment. The charge is now REQUIRED (every
// order this binary can create names one, because the admission refuses a deposit
// without one), and the band is compared unconditionally, which is possible because
// the gateway now fills `Livemode` from the configured credential when the response
// does not expand a charge. Missing provenance must not settle.
//
// It is applied to all three sources of a refund object — the create's answer, a
// refund ADOPTED off the charge during recovery, and a `ReadRefund` re-read —
// because each of them can be the last look before a `refund_debit`.
func verifyRefundAnswer(
	order billing.RefundOrder, in billing.RefundPaymentInput,
	res billing.ProviderRefundResult, livemode bool,
) error {
	refuse := func(detail string) error {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "refund order " + order.RefundOrderID + ": " + detail,
			Rule:    "B4b-verify", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if res.Refund.RefundID == "" {
		return refuse("the provider created a refund with no id, which no ledger effect could be keyed on")
	}
	if res.Refund.AmountMinor != in.AmountMinor {
		return refuse("we asked to refund " + strconv.FormatInt(in.AmountMinor, 10) +
			" and the provider refunded " + strconv.FormatInt(res.Refund.AmountMinor, 10))
	}
	if !strings.EqualFold(res.Refund.Currency, in.Currency) {
		return refuse("we asked to refund " + in.Currency + " and the provider refunded " +
			res.Refund.Currency)
	}
	if in.ChargeID == "" {
		// Unreachable for an order this binary created: the locked admission refuses a
		// deposit with no charge bound, so no request body can omit one. Asserted
		// because the alternative is settling against an object with no provenance.
		return refuse("the persisted request names no charge, so nothing ties this refund to " +
			"the payment it is supposed to reverse")
	}
	if res.ChargeID == "" {
		// MISSING PROVENANCE DOES NOT SETTLE. An answer that expands no charge is a
		// serialization choice of the provider's, and it may be an ordinary one — but
		// it leaves nothing tying this refund object to the payment we are reversing,
		// and the next step writes a `refund_debit`. The order stays in flight and the
		// recovery path, which reads the charge itself, resolves it.
		return refuse("the provider's answer names no charge, so nothing ties this refund object " +
			"to charge " + in.ChargeID)
	}
	if res.ChargeID != in.ChargeID {
		return refuse("the refund is against charge " + res.ChargeID + ", not " + in.ChargeID)
	}
	if res.Livemode != livemode {
		return refuse("the refund's charge is livemode=" + boolStr(res.Livemode) +
			" but this process is livemode=" + boolStr(livemode))
	}
	return nil
}

// settleFromProviderRefund re-reads the bound refund object and applies whatever
// its CURRENT status calls for.
//
// The re-read is not optional and it is not an optimisation. A refund can be
// created `pending` and settle days later (an ACH return, a bank that takes its
// time) or fail outright, and the status we were handed when we created it says
// nothing about which. This is the same "the payload names an object, the re-read
// decides" rule B4a applies to disputes, and a refund's status is exactly as prone
// to having moved.
func (s *Service) settleFromProviderRefund(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput, source string,
) (billing.RefundOrder, bool, error) {
	provider, perr := s.providerNamed(order.Provider)
	if perr != nil {
		return order, false, perr
	}
	// The bound id is the QUALIFIED key (MP-3); the adapter is asked with the
	// bare id and its answer is re-qualified before it is compared.
	_, bareRefundID := billing.SplitProviderKey(order.ProviderRefundID)
	facts, err := provider.ReadRefund(ctx, bareRefundID)
	if err != nil {
		return order, false, err
	}
	if err := providerIdentity(provider, &facts.Refund.Provider, "a refund"); err != nil {
		return order, false, err
	}
	if facts.Refund.Key() != order.ProviderRefundID {
		return order, false, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "a read of refund " + order.ProviderRefundID + " returned refund " +
				facts.Refund.Key(),
			Rule: "B4b-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	// THE FULL VERIFIER, on the re-read too. The id matching is necessary and not
	// sufficient: this read is the last look before a `refund_debit`, so it gets the
	// same amount/currency/charge/band comparison the create's answer gets.
	if verr := verifyRefundAnswer(order, in, billing.ProviderRefundResult{
		Refund:   facts.Refund,
		ChargeID: facts.ChargeID,
		IntentID: facts.IntentID,
		Livemode: facts.Livemode,
	}, provider.Livemode()); verr != nil {
		return order, false, verr
	}
	// THE NEWEST STATUS IS PERSISTED BEFORE IT IS ACTED ON.
	//
	// Re-binding the SAME id with the fresh status is a no-op on the write-once
	// column and an update on `provider_refund_status`, which is the column an
	// operator compares against the provider's dashboard. Without this the row kept
	// whatever status the create returned forever: a refund created `pending` that
	// later failed left a row still reading `pending`, and the only trace of the
	// change was the failure reason on an order the sweep had already cancelled.
	rebound, berr := s.refunds.BindProviderRefund(ctx, billing.BindProviderRefundCommand{
		RefundOrderID:    order.RefundOrderID,
		ProviderRefundID: facts.Refund.Key(),
		Status:           facts.Refund.Status,
		State:            facts.Refund.State,
		Now:              s.now(),
	})
	if berr != nil {
		return order, false, berr
	}
	return s.applyRefundStatus(ctx, rebound, facts.Refund, source)
}

// applyRefundStatus is the one place a provider refund state becomes an action.
//
// It switches on the MAPPED state (MP-7). An UNMAPPED state is refused, never
// defaulted — the same rule the dispute bridge follows and for the same reason,
// doubled here because both defaults are wrong in an expensive direction:
// treating an unknown status as settled writes a `refund_debit` for money that
// may not have moved, and treating it as failed releases a reservation for money
// that may have.
func (s *Service) applyRefundStatus(
	ctx context.Context, order billing.RefundOrder, refund billing.ProviderRefund, source string,
) (billing.RefundOrder, bool, error) {
	switch refund.State {
	case billing.RefundSucceeded:
		res, err := s.refunds.SettleRefund(ctx, billing.SettleRefundCommand{
			RefundOrderID:    order.RefundOrderID,
			ProviderRefundID: refund.Key(),
			ProviderStatus:   refund.Status,
			ProviderState:    refund.State,
			Audit:            s.machineRefundAudit(order, source, auditRefundSweepSettled),
			Now:              s.now(),
		})
		if err != nil {
			return order, false, err
		}
		if res.Applied {
			s.metrics.Refunds.WithLabelValues("settled").Inc()
			log.Warn().
				Str("refund_order_id", res.Order.RefundOrderID).
				Str("deposit_id", res.Order.DepositID).
				Str("billing_subject_id", res.Order.SubjectID).
				Str("provider_refund_id", refund.RefundID).
				Str("amount", res.Order.Amount.String()).
				Str("actor", res.Order.Actor).
				Str("source", source).
				Msg("refunded a customer's unused credit and consumed the lot")
		} else {
			s.metrics.Refunds.WithLabelValues("settle_replayed").Inc()
		}
		return res.Order, res.Applied, nil

	case billing.RefundPending:
		// The money has NOT moved yet. The order stays in flight with its refund id
		// bound, and either `charge.refund.updated` or the resume sweep finishes it —
		// which is why the reservation stays too: the credit must not be spendable
		// while a refund of it is on its way to the customer's bank.
		s.metrics.Refunds.WithLabelValues("provider_pending").Inc()
		log.Info().
			Str("refund_order_id", order.RefundOrderID).
			Str("provider_refund_id", refund.RefundID).
			Str("provider_status", refund.Status).
			Msg("a refund is with the provider and has not settled; the lot stays reserved")
		return order, false, nil

	case billing.RefundFailed, billing.RefundCanceled:
		cancelled, err := s.failRefundOrder(ctx, order,
			"the provider reports refund "+refund.RefundID+" as "+refund.Status, source)
		if err != nil {
			return order, false, err
		}
		return cancelled, false, nil
	}
	return order, false, &billing.ProtocolError{
		Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
		Message: "the provider reports refund " + refund.RefundID + " with status " + refund.Status +
			", which this binary does not know how to interpret; neither settling nor releasing " +
			"the reservation is safe on a guess",
		Rule: "B4b-status", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// failRefundOrder releases the reservation and records why.
func (s *Service) failRefundOrder(
	ctx context.Context, order billing.RefundOrder, reason, source string,
) (billing.RefundOrder, error) {
	res, err := s.refunds.CancelRefundReservation(ctx, billing.CancelRefundCommand{
		RefundOrderID: order.RefundOrderID,
		Reason:        reason,
		Audit:         s.machineRefundAudit(order, source, auditRefundSweepFailed),
		Now:           s.now(),
	})
	if err != nil {
		return order, err
	}
	if res.Applied {
		s.metrics.Refunds.WithLabelValues("failed").Inc()
		log.Warn().
			Str("refund_order_id", res.Order.RefundOrderID).
			Str("deposit_id", res.Order.DepositID).
			Str("billing_subject_id", res.Order.SubjectID).
			Str("released", res.Reserved.String()).
			Str("reason", reason).
			Str("source", source).
			Msg("a refund order failed; the reservation is released and the credit is the customer's")
	}
	return res.Order, nil
}

// The two audit actions a MACHINE-initiated step can write. They are separate
// because the row is the only durable record of what a machine decided about a
// customer's money, and one name for both outcomes made that record wrong: a
// `refund_sweep_settled` was filed over every order the sweep CANCELLED, so the
// trail asserted a settlement for a refund the provider had refused and whose
// reservation had just been released.
//
// There is deliberately no third action for the neutral pass. A machine that looked
// and found nothing to do writes nothing — the audit row is written inside the
// settling or cancelling transaction and only when it applied, so "still pending"
// leaves no row rather than a row saying nothing happened.
const (
	auditRefundSweepSettled = "refund_sweep_settled"
	auditRefundSweepFailed  = "refund_sweep_failed"
)

// machineRefundAudit is the audit intent a MACHINE-initiated step carries.
//
// The operator verb passes nil, because its own request was already audited before
// the deposit was even read and a second row would say the same thing twice. The
// sweep and the webhook pass one, because nothing else would record that a machine,
// rather than a human, resolved this order — and a row written on a second
// connection after the commit is lost in exactly the case that matters.
func (s *Service) machineRefundAudit(
	order billing.RefundOrder, source, action string,
) *billing.RefundOpsAuditCommand {
	if strings.HasPrefix(source, "ops:") {
		return nil
	}
	outcome := "settled it from the provider's current state"
	if action == auditRefundSweepFailed {
		outcome = "released its reservation because the provider will not settle it"
	}
	return &billing.RefundOpsAuditCommand{
		Action:   action,
		TargetID: order.RefundOrderID,
		Actor:    "system:" + strings.TrimPrefix(source, "webhook:"),
		Reason:   "a machine " + outcome + " (" + source + ")",
		Detail:   map[string]any{"source": source, "deposit_id": order.DepositID},
		Now:      s.now(),
	}
}

// persistedRefundInput decodes the request body the reservation stored before the
// first provider call, and RE-ASSERTS it against the row it came from.
//
// A missing or unparseable one is a REFUSAL, not a reason to rebuild it. The whole
// point is that the bytes are the ones the first attempt used; rebuilding them
// presents the provider a key it remembers with a body it never saw, which is
// rejected in precisely the ambiguous-success case the key exists for.
//
// The re-assertion is defence in depth, and it is cheap. The reservation verified
// every one of these fields against the LOCKED deposit before storing them, and the
// guard trigger makes `provider_request` immutable afterwards — so a disagreement
// found here is a row written before that check existed, or one written by hand
// during an incident. Either way the answer is to refuse rather than to present the
// provider a request the ledger will not match.
func persistedRefundInput(order billing.RefundOrder) (billing.RefundPaymentInput, error) {
	return billing.DecodeRefundRequest(order.ProviderRequest, billing.RefundRequestBinding{
		RefundOrderID:  order.RefundOrderID,
		DepositID:      order.DepositID,
		AmountMinor:    order.AmountMinor,
		Currency:       order.Currency,
		Reason:         billing.RefundReasonRequestedByCustomer,
		IdempotencyKey: order.ProviderIdempotencyKey,
	})
}
