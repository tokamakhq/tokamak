package deposits

import (
	"context"
	"net/http"
	"strconv"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The refund saga's crash recovery: we asked, and we never learned the answer
// (plan §5 row B4b).
//
// Split from refundorders.go on the seam the saga itself draws. That file is the
// happy path plus the state machine; this one is the single question "what does the
// charge say, and which of the four safe actions does that license" — which is the
// part that has to be right when the money has already moved and nothing local
// records it.
//
// # Why the settled refunds are not the whole snapshot
//
// The first version of this decided from `charge.SucceededRefunds()` and
// `charge.AmountRefundedMinor`. Both count SETTLED refunds only, and a refund can be
// created `pending`:
//
//	create a `pending` refund   → the refund object exists at the provider
//	                              amount_refunded is still 0
//	                              the settled-refund list is still empty
//	lose the response           → our order is PROVIDER_REQUESTED, unbound
//	recover from those two facts → "nothing happened", so create again
//
// Inside the provider's idempotency retention that is harmless: the same key
// replays the same answer and no second refund object appears. Past it the key is
// forgotten, the "retry" is an unconditional create, and the customer gets their
// money back twice. So the defect was invisible in every test that ran inside the
// window — which is every test — and its trigger was a clock.
//
// The fix is to read the COMPLETE list, at every status, and let a nonterminal
// candidate BLOCK the create even when nothing can bind it. Blocking cannot
// deadlock: what unblocks it is the provider making that refund terminal, which
// does not depend on us. The reservation stays in the meantime, which is correct —
// the credit must not be spendable while a refund of it may be in flight.
//
// Blocking is also NOT the answer when waiting cannot end, and that distinction
// took a second review to draw: two unclaimed settled refunds of our amount are
// permanently ambiguous, so an order that blocked on a pending third one would
// hold its reservation forever AND keep B4a from reversing money that has
// demonstrably already gone back (B4a defers while any order on the deposit holds
// a reservation). So ambiguity among the settled outranks the block; see
// candidatesOnCharge.
//
// # Two residuals, recorded rather than hidden
//
//   - TIME OF CHECK TO TIME OF USE. A foreign refund created between our
//     ReadCharge and our RefundPayment is not visible to this procedure. What
//     bounds it is the provider's own refusal to refund more than the charge holds
//     (`charge_already_refunded`, which converges) plus the idempotency key on our
//     own request; what is NOT bounded is a partial foreign refund landing in that
//     window and leaving our full refund creatable. The result is accounted for —
//     each object gets its own effect or reversal — but the ORDER of the two is
//     luck, and closing the window needs a provider guarantee this port cannot
//     express.
//   - AN INDEFINITELY PENDING PROVIDER REFUND holds a reservation indefinitely.
//     That is the correct answer to "the money may be in flight", and the escape is
//     the age gauges: RefundOldestInFlight and RefundReservedAmount are aggregates
//     over exactly these orders, so unspendable customer credit shows up with an
//     age rather than silently. What is still owed is an audited operator verb to
//     cancel a reservation the provider will never resolve; today that needs a
//     direct store call.

// refundCandidates is what a charge says about ONE order.
//
// "Candidate" means a refund object on our charge, for our exact amount, that no
// order already claims. Each half of that is load-bearing:
//
//   - exactly our amount, because adopting a refund of a different figure would
//     bind a movement of one amount to a `refund_debit` of another;
//   - unclaimed, because a refund object belongs to at most one order (a UNIQUE
//     index says so), and adopting one twice is how two orders would each write an
//     effect for one movement of money.
type refundCandidates struct {
	charge billing.ProviderChargeFacts
	// adopt is a candidate this order may BIND, with hasAdopt set. Either it carries
	// our own order tag (definitive) or it is the single unambiguous unclaimed
	// SETTLED candidate.
	adopt    billing.ProviderRefund
	hasAdopt bool
	// blocking is an unclaimed NONTERMINAL candidate carrying no evidence of whose
	// it is. It may be this order's lost create, so nothing may be created while it
	// stands — but nothing may be bound to it either, because "same charge, same
	// amount, still in flight" is also exactly what a dashboard refund issued a
	// second ago looks like.
	blocking    billing.ProviderRefund
	hasBlocking bool
}

// recoverUnboundOrder resolves the ambiguous crash: we asked, and we never learned
// the answer.
//
// The CHARGE is the authority, for the reason B3 gives about every stored payload —
// it is the object the money actually moved against, and it is the only thing that
// can distinguish "the create never happened" from "it happened and the response was
// lost". See the file header for the four answers.
func (s *Service) recoverUnboundOrder(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput, source string,
) (billing.RefundOrder, bool, error) {
	found, err := s.candidatesOnCharge(ctx, order, in)
	if err != nil {
		return order, false, err
	}
	if found.hasAdopt {
		s.metrics.Refunds.WithLabelValues("recovered_lost_response").Inc()
		log.Warn().
			Str("refund_order_id", order.RefundOrderID).
			Str("provider_refund_id", found.adopt.RefundID).
			Str("provider_status", found.adopt.Status).
			Str("source", source).
			Msg("a refund whose response we lost was found at the provider and adopted")
		return s.bindAndApply(ctx, order, in, found, source)
	}
	if found.hasBlocking {
		// THE CREATE IS OFF THE TABLE and so is the bind. See the file header: this
		// refund may be ours with its response lost, or somebody else's issued a moment
		// ago, and the two are indistinguishable from here. What is NOT ambiguous is
		// that creating another refund of the same amount on the same charge could
		// duplicate it — so the order keeps its reservation and waits for the provider
		// to make that refund terminal, at which point one of the other three answers
		// applies.
		s.metrics.Refunds.WithLabelValues("awaiting_provider_refund").Inc()
		return order, false, refundAwaitsProviderRefund(order, found.blocking)
	}
	if found.charge.AmountRefundedMinor == 0 {
		// Nothing has gone back AND no in-flight candidate exists, so the create
		// definitively did not happen — which makes re-presenting the request safe
		// regardless of the provider's idempotency retention. Inside the retention
		// window it is doubly safe (the provider replays its own answer); outside it,
		// the charge is the reason it is safe at all.
		stamped, merr := s.refunds.MarkRefundRequested(ctx, billing.RefundOrderStepCommand{
			RefundOrderID: order.RefundOrderID, Now: s.now(),
		})
		if merr != nil {
			return order, false, merr
		}
		s.metrics.Refunds.WithLabelValues("redriven").Inc()
		return s.askProvider(ctx, stamped, in, source)
	}
	// Money HAS gone back and none of it is ours. Our order did not refund anything,
	// so it fails and hands the credit back — and B4a's external-refund path reverses
	// whatever did. Failing rather than waiting is the point: a waiting order holds a
	// reservation, and a reservation is exactly what makes that reversal undecidable.
	failed, ferr := s.failRefundOrder(ctx, order,
		"charge "+in.ChargeID+" reports "+strconv.FormatInt(found.charge.AmountRefundedMinor, 10)+
			" already refunded and no unclaimed refund object of "+
			strconv.FormatInt(in.AmountMinor, 10)+" matches this order", source)
	if ferr != nil {
		return order, false, ferr
	}
	s.metrics.Refunds.WithLabelValues("superseded_by_other_refund").Inc()
	return failed, false, nil
}

// convergeOnExistingRefund is the `charge_already_refunded` path.
//
// It is the same decision procedure as [Service.recoverUnboundOrder] minus the
// re-drive branch: the provider has just told us it will not refund again, so
// "create" is off the table and the answers are "bind the object that is ours",
// "wait for an in-flight one to resolve" and "somebody else refunded this, we did
// not".
func (s *Service) convergeOnExistingRefund(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput,
	source, why string,
) (billing.RefundOrder, bool, error) {
	found, err := s.candidatesOnCharge(ctx, order, in)
	if err != nil {
		return order, false, err
	}
	if found.hasAdopt {
		s.metrics.Refunds.WithLabelValues("converged_already_refunded").Inc()
		log.Warn().
			Str("refund_order_id", order.RefundOrderID).
			Str("provider_refund_id", found.adopt.RefundID).
			Str("provider_status", found.adopt.Status).
			Str("source", source).
			Msg(why + "; converged on the existing refund object")
		return s.bindAndApply(ctx, order, in, found, source)
	}
	if found.hasBlocking {
		s.metrics.Refunds.WithLabelValues("awaiting_provider_refund").Inc()
		return order, false, refundAwaitsProviderRefund(order, found.blocking)
	}
	failed, ferr := s.failRefundOrder(ctx, order,
		why+", and no unclaimed refund object of "+strconv.FormatInt(in.AmountMinor, 10)+
			" matches this order (the charge reports "+
			strconv.FormatInt(found.charge.AmountRefundedMinor, 10)+" refunded)", source)
	if ferr != nil {
		return order, false, ferr
	}
	s.metrics.Refunds.WithLabelValues("superseded_by_other_refund").Inc()
	return failed, false, nil
}

// bindAndApply verifies an ADOPTED refund and then binds it.
//
// The verification is not a formality here. An adopted refund is one this process
// never asked for in this attempt, so it has had no other check at all — and it is
// about to become the object a `refund_debit` names. It gets the same
// amount/currency/charge/band comparison the create's own answer gets, with the
// charge and band taken from the charge we just read.
func (s *Service) bindAndApply(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput,
	found refundCandidates, source string,
) (billing.RefundOrder, bool, error) {
	provider, perr := s.providerNamed(order.Provider)
	if perr != nil {
		return order, false, perr
	}
	if err := providerIdentity(provider, &found.adopt.Provider, "a refund"); err != nil {
		return order, false, err
	}
	if verr := verifyRefundAnswer(order, in, billing.ProviderRefundResult{
		Refund:   found.adopt,
		ChargeID: found.charge.ChargeID,
		IntentID: found.charge.IntentID,
		Livemode: found.charge.Livemode,
	}, provider.Livemode()); verr != nil {
		return order, false, verr
	}
	bound, berr := s.refunds.BindProviderRefund(ctx, billing.BindProviderRefundCommand{
		RefundOrderID:    order.RefundOrderID,
		ProviderRefundID: found.adopt.Key(),
		Status:           found.adopt.Status,
		State:            found.adopt.State,
		Now:              s.now(),
	})
	if berr != nil {
		return order, false, berr
	}
	return s.applyRefundStatus(ctx, bound, found.adopt, source)
}

// refundAwaitsProviderRefund is the refusal that holds an order still while a
// refund that might be its own is in flight.
//
// RETRYABLE and a WARNING rather than a page: the resolution needs no human, it
// needs the provider to finish the refund it is already processing, and the resume
// sweep asks again on its own cadence. The in-flight gauges are what escalate if it
// never resolves — an order stuck here holds a reservation, so it shows up as
// unspendable customer credit with an age, which is the signal an operator can act
// on.
func refundAwaitsProviderRefund(order billing.RefundOrder, refund billing.ProviderRefund) error {
	return &billing.ProtocolError{
		Code: billing.CodeRefundOrderAwaitsProviderRefund, Status: http.StatusConflict,
		Message: "refund order " + order.RefundOrderID + " cannot be resolved yet: the charge " +
			"carries refund " + refund.RefundID + " for exactly this order's amount with status " +
			refund.Status + ", which may be this order's own create with a lost response. " +
			"Creating another would refund the customer twice and binding this one would claim a " +
			"refund that may be somebody else's, so the reservation stands until the provider " +
			"settles or fails it",
		Rule: "B4b-redrive", Alert: billingcontract.AlertWarn, Retryable: true,
	}
}

// candidatesOnCharge asks the provider what is on the charge and classifies every
// refund object against this order.
//
// AMBIGUITY IS NOT OURS, and the rule has two halves that pull in opposite
// directions:
//
//   - two unclaimed SETTLED candidates cannot be told apart, so neither is adopted
//     and the caller takes the supersede path — which releases the reservation and
//     lets B4a account for both as external refunds. That is exact: each gets its
//     own reversal keyed on its own refund id.
//   - an unclaimed NONTERMINAL candidate is not adopted either, but it does NOT
//     release anything. It blocks, because the mistake it prevents is creating a
//     second refund rather than mis-attributing an existing one, and that mistake
//     is the expensive one.
//
// A candidate carrying our own order tag skips both rules; see
// billing.RefundOrderMetadataKey for why the tag is allowed to decide in that
// direction only.
func (s *Service) candidatesOnCharge(
	ctx context.Context, order billing.RefundOrder, in billing.RefundPaymentInput,
) (refundCandidates, error) {
	if in.ChargeID == "" {
		// Unreachable for an order this binary created (the locked admission refuses a
		// deposit with no bound charge), asserted because the alternative is guessing
		// about money that has already left.
		return refundCandidates{}, billing.ErrRefundOrderNeedsOperator(order.RefundOrderID,
			"it names no charge, so the provider cannot be asked whether the refund happened")
	}
	provider, perr := s.providerNamed(order.Provider)
	if perr != nil {
		return refundCandidates{}, perr
	}
	charge, err := provider.ReadCharge(ctx, in.ChargeID)
	if err != nil {
		return refundCandidates{}, err
	}
	if err := providerIdentity(provider, &charge.Provider, "a charge"); err != nil {
		return refundCandidates{}, err
	}
	out := refundCandidates{charge: charge}
	if charge.ChargeID != in.ChargeID {
		return out, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the provider returned charge " + charge.ChargeID + " for a read of " + in.ChargeID,
			Rule:    "B4b-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if charge.Livemode != provider.Livemode() {
		return out, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "charge " + charge.ChargeID + " is livemode=" + boolStr(charge.Livemode) +
				" but this process is livemode=" + boolStr(provider.Livemode()),
			Rule: "B4b-band", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	// The enumeration has to be COMPLETE. A truncated list can make an existing
	// refund of ours look absent, which is the one mistake that leads to creating a
	// second one — so a partial answer is a retryable refusal, never a short list.
	if verr := validateRefundSnapshot(charge); verr != nil {
		return out, verr
	}

	orders, oerr := s.refunds.RefundOrdersForDeposit(ctx, order.DepositID)
	if oerr != nil {
		return out, oerr
	}
	claimed := make(map[string]bool, len(orders))
	for _, o := range orders {
		if o.ProviderRefundID != "" {
			claimed[o.ProviderRefundID] = true
		}
	}

	// THE TAG IS READ BEFORE THE AMOUNT FILTER, and the order of those two lines is
	// load-bearing.
	//
	// Filtering by amount first meant a refund carrying THIS ORDER's tag but a
	// different figure was skipped entirely — treated as somebody else's — and with
	// the charge otherwise quiet the recovery went on to create a second refund. It
	// is the one shape where the amount disagreeing is not evidence that the refund
	// is foreign: the tag says the provider made it from our request, so a
	// disagreement about the money is a disagreement we have to stop for rather than
	// look past.
	var tagged, mistagged, settled []billing.ProviderRefund
	for _, r := range charge.Refunds {
		if r.Provider == "" {
			r.Provider = charge.Provider
		}
		if r.Provider != charge.Provider {
			return refundCandidates{}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "charge " + charge.ChargeID + " lists refund " + r.RefundID + " belonging to provider " + string(r.Provider),
				Rule:    "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		if r.RefundID == "" || claimed[r.Key()] {
			continue
		}
		if r.NamesRefundOrder(order.RefundOrderID) {
			if r.AmountMinor != in.AmountMinor {
				mistagged = append(mistagged, r)
				continue
			}
			tagged = append(tagged, r)
			continue
		}
		if r.AmountMinor != in.AmountMinor {
			// A foreign refund of a DIFFERENT figure is not a candidate, in flight or
			// not, and deliberately does not block. A $1 pending refund an operator
			// issued in the dashboard would otherwise freeze a $25 order indefinitely,
			// and it cannot be this order's own create: our request names one amount and
			// the provider either honours it or refuses. What protects us if the
			// provider ever adjusts an amount is the tag branch above, not this one.
			continue
		}
		switch {
		case r.SucceededStatus():
			settled = append(settled, r)
		case !r.TerminalStatus():
			// Note the DEFAULT: an unrecognised status counts as in flight. "I do not
			// know what this status means" must never license a create.
			out.blocking, out.hasBlocking = r, true
		}
	}
	if len(mistagged) > 0 {
		return out, billing.ErrRefundOrderNeedsOperator(order.RefundOrderID,
			"the charge carries refund "+mistagged[0].RefundID+" tagged with this order for "+
				strconv.FormatInt(mistagged[0].AmountMinor, 10)+" while the order reserved "+
				strconv.FormatInt(in.AmountMinor, 10)+
				"; a refund the provider made from our own request disagrees with it about the "+
				"money, and neither settling it nor creating another is safe on a guess")
	}
	switch {
	case len(tagged) == 1:
		out.adopt, out.hasAdopt = tagged[0], true
	case len(tagged) > 1:
		// Two refund objects both tagged with this one order is a state nothing here
		// can produce: the order is created once, the tag is derived from its id, and
		// the create is presented under one idempotency key. Reaching it means a second
		// refund of this amount already went out under our name, and choosing which one
		// the ledger accounts for is not a decision a machine should make silently.
		return out, billing.ErrRefundOrderNeedsOperator(order.RefundOrderID,
			"the charge carries "+strconv.Itoa(len(tagged))+" refund objects tagged with this "+
				"order, so more of the customer's money has gone back than this order can account for")
	case len(settled) == 1:
		// A definite settled refund of our amount outranks a blocking one: it resolves
		// the order now, and anything else in flight becomes B4a's business.
		out.adopt, out.hasAdopt = settled[0], true
		out.hasBlocking = false
	case len(settled) > 1:
		// AMBIGUITY OUTRANKS THE BLOCK.
		//
		// Two unclaimed settled refunds of our amount cannot be told apart, so neither
		// is adopted and the caller takes the supersede path — which releases the
		// reservation and lets B4a give each one its own reversal. Leaving the block in
		// place instead would hold that reservation forever AND keep B4a from
		// reconciling money that has demonstrably already gone back, because B4a defers
		// while any order on the deposit holds a reservation. Waiting is only safe when
		// waiting can end.
		//
		// UNREACHABLE TODAY, and worth saying so rather than implying a test exists:
		// refunds are full-only, so two refunds of the whole principal cannot fit on
		// one charge and `validateRefundSnapshot` refuses the arithmetic before the
		// classification is reached. The branch is here because that stops being true
		// the moment partial refunds land (plan D6), and because the ORDER of these
		// cases is the part that would be wrong by default.
		out.hasBlocking = false
	}
	return out, nil
}
