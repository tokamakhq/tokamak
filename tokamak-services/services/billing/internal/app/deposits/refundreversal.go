package deposits

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Dashboard refunds, and the B3 gate relaxation they made possible (plan §5 row
// B4a).
//
// Split from disputes.go at the ECONOMIC EVENT, which is the same seam the ledger
// layer uses and not a line count. A chargeback is money the provider took while
// we argue about it; a refund is money we agreed to give back. They share the
// reversal shape and the attribution helpers, and nothing else: their own keys,
// their own aggregate on the deposit, and only one of them freezes a wallet.
//
// What they also share is the authority discipline, and it is the reason both files
// are worth reading before changing either: the payload NAMES an object, the
// provider is re-read before any money effect, provenance is checked under the
// wallet lock, and a withdrawal we cannot place is refused and recorded rather
// than applied to a guess.

// refundChargeID resolves the charge whose refunds this event is about.
//
// `charge.refunded` always names one. `charge.refund.updated` may not — a refund
// object's `charge` is nullable — and filing such an event as "nothing to do"
// leaves the credit spendable for money that has gone back to the customer, which
// is the one outcome this whole flow exists to prevent. So there are three
// answers, tried in order of authority:
//
//  1. the charge the event itself names;
//  2. the charge the PROVIDER says the refund is against, read from the refund
//     object. A thin payload is a serialization choice, not a fact about the
//     money, and the provider will answer if asked;
//  3. the charge the DEPOSIT owns, found through the refund's payment intent —
//     one of our own unique columns.
//
// A refund none of the three can place resolves to nothing, and the refusal says
// so rather than pretending it was handled.
func (s *Service) refundChargeID(
	ctx context.Context, provider billing.PaymentProvider, class billing.EventClassification,
) (string, error) {
	if class.ChargeID != "" {
		return class.ChargeID, nil
	}
	unresolvable := func(detail string) error {
		s.metrics.ExternalRefunds.WithLabelValues("unresolvable").Inc()
		log.Error().
			Str("refund_id", class.RefundID).
			Str("payment_intent_id", class.PaymentIntentID).
			Msg("a refund notification names no charge we can re-read; refusing and recording it")
		return &billing.ProtocolError{
			Code: billing.CodeDisputeUnattributable, Status: http.StatusConflict,
			Message: "refund " + class.RefundID + " names no charge: " + detail,
			Rule:    "B4a-attribution", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	intentID := class.PaymentIntentID
	if class.RefundID != "" {
		// ASK THE PROVIDER. This is a re-read of the object the event is about, so it
		// is the same discipline every other money path here follows — and it is the
		// difference between refusing a withdrawal because a payload was thin and
		// refusing one because the provider itself cannot place it.
		facts, err := provider.ReadRefund(ctx, class.RefundID)
		if err != nil {
			return "", err
		}
		if err := providerIdentity(provider, &facts.Refund.Provider, "a refund"); err != nil {
			return "", err
		}
		if facts.Refund.RefundID != class.RefundID {
			return "", &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "a read of refund " + class.RefundID + " returned refund " + facts.Refund.RefundID,
				Rule:    "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		if facts.ChargeID != "" {
			return facts.ChargeID, nil
		}
		if facts.IntentID != "" {
			intentID = facts.IntentID
		}
	}
	if intentID == "" {
		return "", unresolvable("and no payment intent either, so there is nothing to resolve it through")
	}
	resolved, how, rerr := s.resolveDeposit(ctx, billing.ProviderPaymentFacts{
		Provider:        provider.Name(),
		PaymentIntentID: intentID,
		Source:          "webhook:charge.refund.updated",
	})
	if rerr != nil {
		pe := billing.AsProtocolError(rerr)
		if pe != nil && pe.Code == billing.CodeDepositNotFound {
			return "", unresolvable("its payment intent " + intentID +
				" resolves to no deposit of ours")
		}
		return "", rerr
	}
	if how != resolvedByProviderID {
		// Only our OWN unique columns may stand in for a charge id here. A
		// metadata-only attribution has nothing to converge on yet — the charge is
		// precisely what is missing — so it cannot be the thing that supplies it.
		return "", unresolvable("only a provider id of ours may substitute for the missing charge")
	}
	if resolved.Provider != provider.Name() {
		return "", unresolvable("deposit " + resolved.DepositID + " belongs to provider " +
			string(resolved.Provider) + ", not " + string(provider.Name()))
	}
	if resolved.ProviderChargeID == "" {
		return "", unresolvable("deposit " + resolved.DepositID +
			" has no charge recorded, so there is no provider object to re-read")
	}
	return resolved.ProviderChargeID, nil
}

// handleRefundEvent runs one refund notification through the external-refund
// settlement.
//
// The event names a CHARGE (or a payment intent that leads to one); the refund
// objects come from the authoritative enumeration, which is also the only way to
// see a second refund that landed while this event was queued.
func (s *Service) handleRefundEvent(
	ctx context.Context, provider billing.PaymentProvider, ev billing.PaymentEvent, class billing.EventClassification,
) error {
	chargeID, err := s.refundChargeID(ctx, provider, class)
	if err != nil {
		return err
	}
	charge, err := provider.ReadCharge(ctx, chargeID)
	if err != nil {
		return err
	}
	if err := providerIdentity(provider, &charge.Provider, "a charge"); err != nil {
		return err
	}
	if charge.ChargeID != chargeID {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the provider returned charge " + charge.ChargeID + " for a read of " + chargeID,
			Rule:    "B4a-verify", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if charge.Livemode != provider.Livemode() {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "charge " + charge.ChargeID + " is livemode=" + boolStr(charge.Livemode) +
				" but this process is livemode=" + boolStr(provider.Livemode()),
			Rule: "B4a-band", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if class.PaymentIntentID != "" && charge.IntentID != "" &&
		class.PaymentIntentID != charge.IntentID {
		// The payload's OTHER id, compared. A charge that belongs to a different
		// payment intent than the event said is somebody else's object, and the
		// charge id alone would not have noticed.
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the event says charge " + charge.ChargeID + " belongs to intent " +
				class.PaymentIntentID + ", the provider says " + charge.IntentID,
			Rule: "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if err := chargeCarriesRefund(charge, class.RefundID); err != nil {
		return err
	}

	dep, err := s.attributeReversal(ctx, reversalAttribution{
		kind:       "refund",
		providerID: charge.ChargeID,
		provider:   charge.Provider,
		chargeID:   charge.ChargeID,
		intentID:   charge.IntentID,
		depositID:  charge.DepositID,
		subjectID:  charge.SubjectID,
		binding:    charge.Binding,
		source:     "webhook:" + ev.EventType,
	})
	if err != nil {
		return err
	}

	// OUR OWN orders first (B4b's claim pass): a `charge.refunded` is often our
	// refund settling, and it must write its `refund_debit` — the payload
	// `InternalRefundExists` reads — before the loop below decides what is
	// external. An error is the event's error; the inbox retries.
	if err := s.driveDepositRefundOrders(ctx, dep.DepositID, "webhook:"+ev.EventType); err != nil {
		return err
	}
	out, err := s.reverseExternalRefunds(ctx, dep, charge)
	if err != nil {
		return err
	}
	out.DepositID = dep.DepositID
	s.metrics.ExternalRefunds.WithLabelValues(string(out.Outcome)).Inc()
	return s.store.FinishInboxEvent(ctx, ev.Claim(), out, s.now())
}

// chargeCarriesRefund closes the loop between the refund the EVENT named and the
// charge whose refunds we are about to act on.
//
// It matters most on the path that resolved the charge indirectly. `refundChargeID`
// answers "which charge does this deposit own" through the refund's payment intent,
// and a payment intent can in principle carry more than one charge — so a refund
// against a sibling charge would otherwise be answered by enumerating a DIFFERENT
// charge's refunds, finding nothing to do, and filing the event as handled. The
// withdrawal would be lost silently, which is the one failure mode this whole flow
// exists to prevent.
//
// All statuses count, `pending` included: the question is whether the charge owns
// this refund object, not whether the money has settled.
//
// RETRYABLE, because the two innocent readings are indistinguishable from here — a
// list that has not caught up with the notification heals on the next attempt, and
// a genuine mismatch pages and stays visible after the backoff ceiling, which is
// what B4a does with every unattributable withdrawal.
func chargeCarriesRefund(charge billing.ProviderChargeFacts, refundID string) error {
	if refundID == "" {
		// `charge.refunded` names no refund object; the charge IS the subject.
		return nil
	}
	for _, r := range charge.Refunds {
		if r.RefundID == refundID {
			return nil
		}
	}
	return &billing.ProtocolError{
		Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
		Message: "refund " + refundID + " is not among the refunds of charge " + charge.ChargeID,
		Rule:    "B4a-provenance", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// reverseExternalRefunds applies one reversal per SETTLED provider refund object
// that is not already accounted for.
//
// Per object rather than per charge because that is where money actually moved:
// Stripe permits several partial refunds on one charge, and a per-charge key would
// present the same ledger effect with a different amount on the second one — which
// LG-7 refuses, correctly, as a divergent financial statement.
func (s *Service) reverseExternalRefunds(
	ctx context.Context, dep billing.Deposit, charge billing.ProviderChargeFacts,
) (billing.InboxResult, error) {
	out := billing.InboxResult{
		SettlementCommand: billing.ExternalRefundCommand(charge.ChargeID),
		Outcome:           billing.OutcomeRefundNotSettled,
		Detail:            "no settled refund on this charge",
	}
	// COMPLETENESS AND CONSISTENCY, inside the shared routine rather than at one
	// caller.
	//
	// Both checks used to live in `handleRefundEvent`, which left the gate
	// reconciliation — the other caller — free to reverse a truncated first page
	// and then finish its event, permanently omitting the older refunds. A check
	// that only one of two callers performs is not a check.
	if err := validateRefundSnapshot(charge); err != nil {
		return billing.InboxResult{}, err
	}
	settled := charge.SucceededRefunds()
	if len(settled) == 0 {
		// Every settled refund is accounted for and none exists: the refunds on this
		// charge are `pending` (an ACH return, a bank that takes days) or `failed`.
		// Taking credit back for one would be taking it back for money the customer
		// has not received, and `charge.refund.updated` will bring us back here when
		// it settles.
		out.SettlementCommand = ""
		return out, nil
	}
	// AGGREGATED, not last-write-wins.
	//
	// One charge can carry several settled refunds with DIFFERENT dispositions: one
	// of ours, one a human issued in the dashboard, a third that found no exposure
	// because a chargeback had already taken it. The first version assigned
	// `Outcome` and `Detail` on every iteration, so the inbox row recorded whichever
	// refund the provider happened to list last and the other two left no trace.
	// That row is the only durable account of what this event did, so it reports the
	// strongest money effect as the outcome and one note per refund as the detail.
	//
	// AND RUN TO COMPLETION. One refund that cannot be decided yet must not take
	// the rest of the charge's refunds with it — see [deferredRefund] for which
	// errors that applies to and, more importantly, which it does not.

	// The in-flight half of "ours, not external": a BOUND but unsettled order has
	// no ledger effect for InternalRefundExists to read, and its refund object must
	// still not be reversed here — the money it names is already reserved against
	// the lot, and reversing it would account for the same movement twice.
	claimed, cerr := s.claimedRefundIDs(ctx, dep.DepositID)
	if cerr != nil {
		return billing.InboxResult{}, cerr
	}
	var (
		notes                       []string
		reversals, mine, noExposure int
		deferred                    *billing.ProtocolError
		deferrals                   int
	)
	for _, r := range settled {
		if r.Provider == "" {
			r.Provider = charge.Provider
		}
		if r.Provider != charge.Provider {
			return billing.InboxResult{}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "charge " + charge.ChargeID + " lists refund " + r.RefundID + " belonging to provider " + string(r.Provider),
				Rule:    "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		// Keys are provider-QUALIFIED (MP-3): the order's bound id, the ledger
		// payload and the settlement registry all hold the key.
		if claimed[r.Key()] {
			mine++
			notes = append(notes, r.RefundID+": claimed by our own refund order")
			continue
		}
		// OUR OWN refunds are not external. B4b's saga writes its provider refund
		// key into the `refund_debit` effect's payload, and this is the query that
		// reads it — without which B4b's refunds would be reversed a second time
		// here, as though a human had issued them in the dashboard.
		internal, err := s.disputes.InternalRefundExists(ctx, r.Key())
		if err != nil {
			return billing.InboxResult{}, err
		}
		if internal {
			mine++
			notes = append(notes, r.RefundID+": issued by our own refund flow")
			continue
		}
		res, err := s.disputes.ApplyExternalRefund(ctx, billing.ExternalRefundApplyCommand{
			DepositID: dep.DepositID,
			Charge:    charge,
			Refund:    r,
			Now:       s.now(),
		})
		if err != nil {
			wait := deferredRefund(err)
			if wait == nil {
				// NOT a wait. Abort the whole batch — see [deferredRefund].
				return billing.InboxResult{}, err
			}
			deferrals++
			if deferred == nil {
				deferred = wait
			}
			notes = append(notes, r.RefundID+": deferred until a dispute verdict decides its split")
			continue
		}
		if !res.Plan.Reversal.IsPositive() {
			// Nothing left to take back: an earlier chargeback or refund already took
			// the exposure. This is the "no double-count" property holding, and it is
			// not an error.
			//
			// The whole refund IS platform loss here, and it is now counted — which it
			// was not, for as long as there was nothing to key the count on.
			//
			// There is no ledger effect for this outcome (LG-7a forbids a zero-amount
			// row), so an unanchored Add would inflate the total by one refund per
			// redelivery, and a loss figure that grows with retry volume is worse than
			// an incomplete one. `Settled` is that anchor: the store writes the refund's
			// settlement row in the same transaction and reports it true exactly once
			// per provider refund object, so a redelivery takes the replay path and
			// adds nothing.
			if res.Settled {
				s.metrics.ExternalRefundLoss.Add(amountFloat(res.Plan.PlatformLoss))
			}
			noExposure++
			notes = append(notes, r.RefundID+": no remaining reversible exposure")
			continue
		}
		if res.Applied {
			// The loss counter moves ONLY when this call was the one that applied the
			// reversal. `res.Plan` is computed on every pass, including a redelivery
			// whose effect was a duplicate, so an unguarded Add would inflate the
			// platform-loss total by one refund per redelivery — and a loss figure
			// that grows with retry volume is worse than no figure at all.
			// On the EXTERNAL-REFUND loss counter, not the dispute one. Both figures
			// are realized platform loss, and adding them together makes a week of
			// generous dashboard refunds read as a chargeback surge on the one
			// dashboard an operator looks at during an incident.
			if res.Plan.PlatformLoss.IsPositive() {
				s.metrics.ExternalRefundLoss.Add(amountFloat(res.Plan.PlatformLoss))
			}
		}
		reversals++
		note := r.RefundID + ": reversed " + res.Plan.Reversal.String()
		if !res.Applied {
			note += " (already applied)"
		}
		notes = append(notes, note)
		log.Warn().
			Str("deposit_id", dep.DepositID).
			Str("billing_subject_id", dep.SubjectID).
			Str("charge_id", charge.ChargeID).
			Str("refund_id", r.RefundID).
			Str("reversed", res.Plan.Reversal.String()).
			Str("platform_loss", res.Plan.PlatformLoss.String()).
			Str("debt_created", res.Reversal.DebtCreated.String()).
			Bool("applied_now", res.Applied).
			Msg("reversed a refund issued outside our refund flow")
	}
	if deferred != nil {
		// The batch is INCOMPLETE, so the event is not finished — the refusal is
		// returned and the inbox holds the event `failed` and retryable, exactly as it
		// did when the first deferral aborted the loop. What changed is that the
		// refunds this charge COULD decide are decided now instead of waiting behind
		// the one it could not.
		//
		// The original refusal is carried through rather than rebuilt: it holds the
		// `BlockedOnDepositID` the verdict wakeup names its rows by, the retry floor's
		// code, and the alert level. Only the message grows, because `last_error` is
		// the durable record of a failed event and "one refund is waiting" reads very
		// differently from "one refund is waiting and two were reversed".
		return billing.InboxResult{}, deferredWithProgress(deferred, deferrals, reversals, notes)
	}
	// PRECEDENCE, strongest money effect first. A charge whose refunds were one of
	// ours and one from the dashboard is an EXTERNAL REVERSAL event; reporting it as
	// `internal_refund` because ours sorted last is how a reversal goes unnoticed.
	switch {
	case reversals > 0:
		out.Outcome = billing.OutcomeExternalRefundReversed
	case noExposure > 0:
		out.Outcome = billing.OutcomeExternalRefundNoExposure
	case mine > 0:
		out.Outcome = billing.OutcomeInternalRefund
	}
	out.Detail = strings.Join(notes, "; ")
	if reversals == 0 {
		// NO external effect exists, so nothing may name one. The command key is the
		// audit trail's claim that a ledger effect with that source id was written;
		// leaving it on a row whose refunds were all ours, or all already covered by an
		// earlier reversal, makes the trail assert an effect nobody can find.
		out.SettlementCommand = ""
	}
	return out, nil
}

// deferredRefund reports whether one refund's failure is a WAIT the rest of the
// batch may safely be processed past, returning it when it is and nil otherwise.
//
// The allowed set has exactly one member, `refund_awaits_dispute`, and it is a
// CLOSED whitelist rather than a blacklist so that any refusal added later
// defaults to aborting the batch. Getting this the other way round is how "keep
// going" quietly becomes "ignore".
//
// # Why that one is safe to continue past
//
// It is not a failure at all. The ledger says so in three ways: it is
// `AlertNone`, it is `Retryable`, and it carries a `BlockedOnDepositID` so the
// transaction that produces the verdict can wake the event. It means "the split
// between revoked credit and platform loss is not decidable yet", and the only
// thing that changes the answer is a dispute closing. Nothing about the OTHER
// refunds on the charge depends on it: each one is planned against the deposit's
// exposure as read under the wallet lock at its own moment, and the same guard is
// re-evaluated for each. A refund small enough to fit inside the undisputed
// exposure is decidable whatever is happening to a larger sibling, and the
// batch-abort was denying it that decision purely because of where the provider
// happened to list it.
//
// # Why everything else must abort
//
//   - PROVENANCE and BAND (`verification_failed`, `refund_currency_mismatch`,
//     `refund_livemode_mismatch`). These say the CHARGE FACTS are not trustworthy
//     — wrong currency, wrong livemode, a deposit that disagrees about the charge.
//     Every remaining refund in this batch is planned from that same snapshot, so
//     continuing would apply money effects on a basis we have just refused. This
//     is the "does not swallow a failure that must abort" case, and it is the
//     reason the whitelist is by code rather than by `Retryable`: a provenance
//     refusal can be retryable too.
//   - INVARIANT and INTERNAL. A broken invariant or an unreachable database is
//     not a fact about one refund object, and the next call would fail the same
//     way — slower, and with more half-applied state to explain.
//   - A CANCELLED CONTEXT, which arrives as a plain error and therefore falls
//     straight through to the abort.
func deferredRefund(err error) *billing.ProtocolError {
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != billing.CodeRefundAwaitsDispute {
		return nil
	}
	return pe
}

// deferredWithProgress restates a deferral with what the rest of the batch
// managed to do, without changing anything the inbox routes on.
//
// The copy is deliberate: every field the wait depends on — the code the retry
// floor keys off, `BlockedOnDepositID`, `Retryable`, `Alert` — is preserved by
// value, and only `Message` is extended. Building a fresh error here would be the
// obvious shortcut and would silently drop the wakeup id, which is precisely the
// field whose absence turns a verdict-driven wakeup back into a six-hour timer.
func deferredWithProgress(
	pe *billing.ProtocolError, deferrals, reversals int, notes []string,
) *billing.ProtocolError {
	out := *pe
	out.Message += "; " + strconv.Itoa(deferrals) + " of " + strconv.Itoa(len(notes)) +
		" refunds on this charge are waiting and " + strconv.Itoa(reversals) +
		" were reversed now (" + strings.Join(notes, "; ") + ")"
	return &out
}

// reversalAttribution is one attribution attempt's inputs, named so the two
// callers cannot pass them in a different order.
// validateRefundSnapshot refuses a charge whose refund list does not account for
// the money the charge says went back.
//
// Two failures, one refusal, and the second is the easier to miss:
//
//   - INCOMPLETE. `RefundsComplete` false means we did not see all of them, and a
//     reversal of what we did see would leave the rest unaccounted for with
//     nothing recording that anything was missing.
//   - INCONSISTENT. `amount_refunded = 100` with settled refunds summing to 50 is
//     a snapshot mid-flight. Reversing the 50 and finishing the event loses the
//     other 50 unless another event happens to arrive — and the earlier version
//     of this check only caught the special case of a sum of ZERO, which made a
//     partial mismatch the quiet one.
//
// Both are RETRYABLE: a just-created refund can lag its charge by a moment, and a
// re-read resolves it. Refusing is the only honest answer while it does not.
func validateRefundSnapshot(charge billing.ProviderChargeFacts) error {
	refuse := func(detail string) error {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "charge " + charge.ChargeID + ": " + detail,
			Rule:    "B4a-refund-consistency", Alert: billingcontract.AlertPage, Retryable: true,
		}
	}
	if !charge.RefundsComplete {
		return refuse("its refunds could not be enumerated in full, and reversing part of them " +
			"would leave the rest unaccounted for")
	}
	var settled int64
	seen := make(map[string]bool, len(charge.Refunds))
	for _, r := range charge.Refunds {
		if r.RefundID == "" {
			return refuse("it carries a refund with no id, which no ledger effect could be keyed on")
		}
		if seen[r.RefundID] {
			return refuse("it lists refund " + r.RefundID + " twice")
		}
		seen[r.RefundID] = true
		if r.AmountMinor < 0 {
			return refuse("refund " + r.RefundID + " carries a negative amount")
		}
		if !r.SucceededStatus() {
			continue
		}
		if !strings.EqualFold(r.Currency, charge.Currency) {
			return refuse("refund " + r.RefundID + " is in " + r.Currency +
				" but the charge is in " + charge.Currency)
		}
		next := settled + r.AmountMinor
		if next < settled {
			return refuse("its settled refunds overflow an int64, which no real charge does")
		}
		settled = next
	}
	if settled != charge.AmountRefundedMinor {
		return refuse("it reports " + strconv.FormatInt(charge.AmountRefundedMinor, 10) +
			" refunded and its settled refund objects sum to " + strconv.FormatInt(settled, 10) +
			"; the snapshot does not account for the money it says went back")
	}
	if charge.AmountRefundedMinor > charge.AmountMinor && charge.AmountMinor > 0 {
		return refuse("it reports more refunded than it ever charged")
	}
	return nil
}

// reconsiderRestoredExposure re-runs the external-refund reconciliation when a
// compensation has just put exposure back.
//
// # The ordering hole this closes
//
// A dispute and a refund can both hit one charge, and the reversal each can take
// is capped by the deposit's remaining exposure. So the ORDER decided the outcome:
//
//	dispute debits 100      → exposure 0
//	refund arrives          → nothing left to take; recorded, no effect
//	dispute is WON          → LG-13 restores the lots, exposure back to 100
//	                          ...and the refund is still unapplied, forever
//
// The customer then holds the credit AND the money on their card. Nothing came
// back to fix it, because the refund's event was answered 200 and Stripe does not
// redeliver a success.
//
// The claim is not lost, though — it is the DISCREPANCY between what the provider
// says was refunded and what the deposit records — so the repair is to look again
// at the moment the exposure changes. That is here: right after a compensation,
// outside the transaction (a provider read is not allowed inside one), through the
// same settlement path a webhook would have used.
//
// A crash between the compensation and this read leaves the discrepancy standing
// rather than resolved; the next read of that charge — a redelivery, the ops
// reconcile verb, another dispute event — finds it. What is closed is the case
// where nothing ever looks again.
func (s *Service) reconsiderRestoredExposure(
	ctx context.Context, dep billing.Deposit, res billing.SettleDisputeResult,
) error {
	// GATED ON THE DISPUTE'S DURABLE STATE, not on whether THIS call did the
	// compensating.
	//
	// `res.Compensated` is true only on the transaction that first stamps
	// `compensated_at`. This function deliberately runs OUTSIDE that transaction —
	// it reads the provider, which cannot happen inside one — so a transient
	// failure here (a Stripe hiccup on ReadCharge, say) leaves the compensation
	// durably committed and the repair undone. The retry then sees
	// `current.Compensated()` already true, gets `Compensated: false` back, and
	// this function no-ops FOREVER.
	//
	// Nothing else picks it up either: the dispute is WON/LOST with
	// `debit_settled_at` set by then, so it has already dropped out of
	// `ListDisputesForReread`'s candidate set and the sweep never revisits it. The
	// customer keeps both the wallet credit and the refunded card money, with no
	// automatic path back — which is the opposite of what this function's own
	// docstring promises about the next read of that charge finding it.
	//
	// `Compensated()` is the durable fact, so a redelivery repairs. The work is
	// idempotent to repeat: a charge with no refund returns immediately below, and
	// `reverseExternalRefunds` is keyed per refund object (LG-7).
	if !res.Dispute.Compensated() || res.Dispute.ChargeID == "" {
		return nil
	}
	provider, err := s.providerFor(dep)
	if err != nil {
		return err
	}
	charge, err := provider.ReadCharge(ctx, res.Dispute.ChargeID)
	if err != nil {
		return err
	}
	if err := providerIdentity(provider, &charge.Provider, "a charge"); err != nil {
		return err
	}
	if charge.AmountRefundedMinor == 0 {
		return nil
	}
	// Re-read the deposit: the compensation moved its aggregates, and the plan the
	// reconciliation makes is capped by them.
	fresh, ferr := s.store.ReadDeposit(ctx, dep.DepositID)
	if ferr != nil {
		return ferr
	}
	out, rerr := s.reverseExternalRefunds(ctx, fresh, charge)
	if rerr != nil {
		return rerr
	}
	if out.Outcome == billing.OutcomeExternalRefundReversed {
		log.Warn().
			Str("dispute_id", res.Dispute.DisputeID).
			Str("deposit_id", dep.DepositID).
			Str("charge_id", charge.ChargeID).
			Str("detail", out.Detail).
			Msg("a compensation restored exposure that an earlier refund had found empty; " +
				"the refund is now applied")
	}
	return nil
}

// reconcileChargeReversals is the B3 gate relaxation (plan §5 B4a deliverable 4).
//
// # The state it exists for
//
// B3's settlement verifies an authoritative re-read with no tolerance, and two of
// its checks are `amount_refunded = 0` and `disputed = false`. That is exactly
// right for a deposit that has NOT been credited: crediting a payment the
// provider has already taken back would mint spendable credit for money that is
// gone. But the same check fires on a deposit that WAS credited and has since been
// refunded or charged back, and there the verdict is wrong in a specific way: the
// credit is not in question, the reversal is, and the answer to "the money came
// back" is now a modelled ledger operation rather than a page.
//
// So: for a CREDITED deposit whose only disagreements are the two reversal flags,
// the settlement asks this function instead of refusing. It returns a description
// of what it found, and it is idempotent because the settlements it calls are —
//
//   - a reversal that already exists is a duplicate ledger effect and a
//     `debit_settled_at` that is already stamped, so the call writes nothing and
//     reports the stored figures (quiet success);
//   - one that does not exist is created through the same dispute or
//     external-refund settlement command a webhook would have used.
//
// It does NOT pre-check existence and skip. That was the first shape, and it lost
// the repair it exists to perform: a dispute whose debit landed and whose CLOSURE
// event went missing would be skipped as "already reversed" and never
// compensated.
//
// What it deliberately does NOT do is absorb every disagreement. An amount that
// does not match the quote, a livemode that does not match the band, a charge that
// is not ours: those are still terminal refusals with a page, because none of them
// has a modelled resolution. The relaxation is for the MODELLED case only.
func (s *Service) reconcileChargeReversals(
	ctx context.Context, dep billing.Deposit, facts billing.ProviderPaymentFacts,
) (string, error) {
	if dep.ProviderChargeID == "" && facts.ChargeID == "" {
		// Nothing to reconcile against. Refusing is the honest answer: the flags say
		// money moved and we cannot name the object it moved on.
		return "", &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "deposit " + dep.DepositID + " reports a refund or dispute with no charge " +
				"recorded, so the reversal cannot be identified",
			Rule: "B4a-gate", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	chargeID := dep.ProviderChargeID
	if chargeID == "" {
		chargeID = facts.ChargeID
	}
	provider, err := s.providerFor(dep)
	if err != nil {
		return "", err
	}
	var notes []string
	if facts.AmountRefundedMinor > 0 {
		charge, err := provider.ReadCharge(ctx, chargeID)
		if err != nil {
			return "", err
		}
		if err := providerIdentity(provider, &charge.Provider, "a charge"); err != nil {
			return "", err
		}
		res, rerr := s.reverseExternalRefunds(ctx, dep, charge)
		if rerr != nil {
			return "", rerr
		}
		notes = append(notes, "refund: "+res.Detail)
	}
	if facts.Disputed {
		// The charge says it is disputed and carries no dispute id — Stripe puts no
		// dispute list on a charge — so the disputes are queried and each one is
		// settled through the ordinary path.
		listing, err := provider.ListChargeDisputes(ctx, chargeID)
		if err != nil {
			return "", err
		}
		if !listing.Complete {
			// An incomplete listing is never acted on as if it were whole (plan
			// §5.7): a dispute the paging did not reach would be a debit nobody
			// applies. Retryable, because the next attempt may complete.
			return "", &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "the dispute list for charge " + chargeID + " could not be enumerated in full",
				Rule:    "B4a-gate", Alert: billingcontract.AlertPage, Retryable: true,
			}
		}
		list := listing.Disputes
		if len(list) == 0 {
			return "", &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "charge " + chargeID + " reports itself disputed and the provider lists no " +
					"dispute for it",
				Rule: "B4a-gate", Alert: billingcontract.AlertPage, Retryable: true,
			}
		}
		for _, d := range list {
			// The provider's own list filter, VERIFIED. A list queried by charge that
			// answers with a dispute against a different charge is a provider or bridge
			// inconsistency, and settling it would move money on an object this
			// reconciliation never asked about.
			if d.ChargeID != "" && d.ChargeID != chargeID {
				return "", &billing.ProtocolError{
					Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
					Message: "the dispute list for charge " + chargeID + " returned dispute " +
						d.DisputeID + ", which names charge " + d.ChargeID,
					Rule: "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
				}
			}
			// EVERY listed dispute goes through the ordinary settlement, including
			// ones whose debit we already hold.
			//
			// Skipping the already-reversed ones (an earlier version asked
			// `ReversalApplied` first) looks like an optimisation and loses work: a
			// dispute whose debit landed and whose CLOSURE webhook was the one that
			// went missing would be skipped here and never compensated. Every step
			// inside the settlement is idempotent, so re-running it costs one
			// transaction and can only move the row forward.
			if err := providerIdentity(provider, &d.Provider, "a dispute"); err != nil {
				return "", err
			}
			res, serr := s.settleDispute(ctx, dep, d, nil)
			if serr != nil {
				return "", serr
			}
			if rerr := s.reconsiderRestoredExposure(ctx, dep, res); rerr != nil {
				return "", rerr
			}
			notes = append(notes, "dispute "+d.DisputeID+": "+string(disputeOutcome(res, d).Outcome))
		}
	}
	if len(notes) == 0 {
		return "", nil
	}
	return strings.Join(notes, "; "), nil
}
