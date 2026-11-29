package deposits

import (
	"context"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Recovery: the paths that exist because a crash, a lost response or a bounded
// window left a deposit somewhere no ordinary settlement can finish.
//
// They are separated from the settlement command deliberately. Everything in
// settle.go answers "is this payment real, and has it been credited"; everything
// here answers "what is safe to DO about a deposit whose provider state we do
// not have" — and the two questions have different failure modes. A mistake in
// the first credits the wrong money; a mistake in the second CREATES a way to
// pay, or hands an operator a button that changes nothing.
//
// Three rules hold across the whole file:
//
//   - only the SWEEP may create a checkout session, and only for a deposit that
//     never had one. No event and no operator action can.
//   - a re-drive presents the PERSISTED request body under the PERSISTED
//     idempotency key, or it does not happen at all.
//   - a deposit leaves the parked state only when verified evidence arrives, and
//     it leaves it in the same transaction that accounts for the money.

// ReconcileNow is the OPERATOR's re-read, and it is the recovery path for the two
// states the machine deliberately will not resolve on its own: a parked deposit,
// and a payment that settled after its grace window closed.
//
// Neither is reachable by waiting, and a manual close is not a substitute — a
// close records that a human stopped asking, credits nothing, and turns a
// recoverable payment into an abandoned one with paperwork. This asks the
// provider, right now, ignoring every backoff and window, and credits if the
// money is there.
//
// # Why it takes a candidate session
//
// EVERY automatic park originates from a deposit with no recorded checkout
// session — that is the condition that makes a re-drive unsafe in the first
// place. So a re-read that could only ever look at the deposit's own recorded
// object would refuse every parked deposit for exactly the reason it was parked,
// and the operator would learn nothing. "No session recorded" is a fact about
// OUR row, not about the provider: the whole premise of the ambiguous-success
// case is that a session may well exist there with its response lost.
//
// What an operator can do that no automatic path can is FIND it — in the Stripe
// dashboard, by customer, by amount, by time — and that is what this parameter
// carries. The candidate is not TRUSTED: it is re-read through our own credential
// and has to prove itself with the product binding before anything is bound or
// credited (see [Service.settleCandidateSession]).
//
// It cannot CREATE, with or without a candidate. An operator asking about a
// payment is not authorising a new payable session.
func (s *Service) ReconcileNow(ctx context.Context, depositID string, offered billing.ReconcileCandidate) (billing.Deposit, error) {
	dep, err := s.store.ReadDeposit(ctx, depositID)
	if err != nil {
		return billing.Deposit{}, err
	}
	candidate := strings.TrimSpace(offered.SessionID)
	candidateIntent := strings.TrimSpace(offered.PaymentIntentID)
	if candidate != "" && candidateIntent != "" {
		return dep, billing.ErrInvalidRequest("offer either checkout_session_id or provider_payment_id, not both")
	}
	if s.expectsPaymentIntent(dep) {
		// An intent-anchored deposit has no session to recover. A candidate session
		// offered for one is a category error, refused rather than ignored.
		if candidate != "" {
			return dep, billing.ErrInvalidRequest("deposit " + depositID + " is anchored on a payment " +
				"intent; it takes no checkout_session_id (supply provider_payment_id)")
		}
		if dep.ProviderPaymentID != "" {
			// The deposit already owns an intent, so a candidate can only agree with
			// it (see the session branch below for why).
			if candidateIntent != "" {
				if perr := provenanceAgrees(dep, billing.ProviderPaymentFacts{
					PaymentIntentID: candidateIntent, Source: "ops:operator-supplied-intent",
				}); perr != nil {
					return dep, perr
				}
			}
			return s.reconcileExisting(ctx, dep)
		}
		if candidateIntent != "" {
			return s.settleCandidateIntent(ctx, dep, candidateIntent)
		}
		if dep.Parked() {
			// Parked with no intent: a create whose response was lost, on a provider
			// whose idempotency retention does not make a re-drive safe (MP-10). Only
			// an intent the operator found at the provider can move it.
			return dep, &billing.ProtocolError{
				Code: billing.CodeOperatorReview, Status: http.StatusConflict,
				Message: "deposit " + depositID + " has no recorded payment intent, so there is nothing " +
					"to re-read; find the intent at the provider (by customer, amount, time and the " +
					"merchant order id, which is the deposit id) and supply its id as provider_payment_id. " +
					"The deposit stays parked until one verifies.",
				Rule: "B3-candidate-intent", Alert: billingcontract.AlertNone,
			}
		}
		// Not parked and no intent: the ordinary re-drive under the persisted key,
		// which parks it if the provider's window does not allow one.
		return s.redriveCheckout(ctx, dep)
	}
	if candidateIntent != "" {
		return dep, billing.ErrInvalidRequest("deposit " + depositID + " is anchored on a hosted checkout " +
			"session; it takes no provider_payment_id (supply checkout_session_id)")
	}
	if dep.ProviderSessionID != "" {
		// The deposit already owns an object, so a candidate can only agree with
		// it. One that disagrees is the same hazard as a payload that disagrees and
		// gets the same refusal — an operator typing an id is no more authoritative
		// than a webhook carrying one.
		if perr := provenanceAgrees(dep, billing.ProviderPaymentFacts{
			CheckoutSessionID: candidate, Source: "ops:operator-supplied-session",
		}); perr != nil {
			return dep, perr
		}
		return s.reconcileExisting(ctx, dep)
	}
	if candidate == "" {
		return dep, &billing.ProtocolError{
			Code: billing.CodeOperatorReview, Status: http.StatusConflict,
			Message: "deposit " + depositID + " has no recorded checkout session, so there is " +
				"nothing to re-read; find the session at the provider (by customer, amount and " +
				"time — a crashed create may have left one whose response we lost) and supply its " +
				"id as checkout_session_id. The deposit stays parked until one verifies.",
			Rule: "B3-candidate-session", Alert: billingcontract.AlertNone,
		}
	}
	return s.settleCandidateSession(ctx, dep, candidate)
}

// settleCandidateSession recovers a parked, session-less deposit from a provider
// object an operator found during review.
//
// # What has to be true before anything is written
//
// The candidate arrives as a bare id typed by a human, which is the weakest
// provenance in the system — weaker than a signed webhook. So it proves itself
// the way a metadata-only claim does:
//
//  1. it is RE-READ through the configured provider credential, so the object and
//     its money are in the account we control;
//  2. it carries the PRODUCT BINDING for THIS deposit — the HMAC over (deposit,
//     subject, gross, quote version) written at session creation. This replaces
//     the convergence requirement the metadata path uses and this deposit cannot
//     satisfy: with no recorded object to converge on, the tag is the only thing
//     left that a foreign object cannot produce. A mistyped id, another deposit's
//     session and another product's session are all refused by it;
//  3. it passes the ordinary verification with no tolerance — authoritative paid
//     status, exact amount, currency, both livemode flags, subject, deposit id,
//     and no refund or dispute.
//
// Only then is anything written, and the write is ONE transaction: the settlement
// command binds the verified session, clears the park and credits the ledger
// together (see the store's SettleDeposit). Any failure at any step leaves the
// deposit exactly as it was — parked, uncredited, unbound — because a half-done
// recovery is worse than none: a session bound to a deposit whose payment nobody
// confirmed is a provenance claim with nothing behind it.
func (s *Service) settleCandidateSession(
	ctx context.Context, dep billing.Deposit, sessionID string,
) (billing.Deposit, error) {
	refuse := func(reason, label string) (billing.Deposit, error) {
		s.metrics.CandidateSessions.WithLabelValues(label).Inc()
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("candidate_session_id", sessionID).
			Str("reason", reason).
			Msg("refusing an operator-supplied checkout session; the deposit stays parked")
		return dep, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "checkout session " + sessionID + " cannot be attached to deposit " +
				dep.DepositID + ": " + reason + ". The deposit stays parked.",
			Rule: "B3-candidate-session", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	s.metrics.CandidateSessions.WithLabelValues("attempted").Inc()
	if !s.binder.Enabled() {
		return refuse("no deposit binding secret is configured, so a session this deposit has no "+
			"record of cannot be proved to belong to it "+
			"(set TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS)", "no_secret")
	}

	provider, perr := s.providerFor(dep)
	if perr != nil {
		return dep, perr
	}
	if !provider.Capabilities().HostedSessions {
		return refuse("this deposit's provider has no hosted session object; supply its payment intent "+
			"id as provider_payment_id instead", "no_sessions")
	}
	confirmed, err := provider.ReadPayment(ctx, sessionID)
	if err != nil {
		// A provider failure is not a verdict. It is retryable, the deposit stays
		// parked either way, and the operator can simply ask again.
		return dep, err
	}
	if !s.binder.Verify(billing.BindingOf(dep), confirmed.Binding) {
		return refuse("it carries no valid product binding for this deposit, amount and quote "+
			"version, so it is not a session we created for it", "binding_invalid")
	}
	confirmed.Source = "ops:operator-supplied-session"

	res, cerr := s.creditDeposit(ctx, dep, confirmed)
	if cerr != nil {
		// Includes every verification refusal and the UNIQUE violation for a
		// session already bound to another deposit. Nothing was written.
		return dep, cerr
	}
	if res.Skipped {
		// Verified as ours, and not paid. There is nothing to recover: the customer
		// never completed it. The deposit stays parked and the operator's remaining
		// verb is the audited close — which is the correct one, because no money
		// exists to account for.
		return refuse("the provider reports it as unsettled, so there is no payment to "+
			"recover; close the deposit instead", "not_paid")
	}
	s.metrics.CandidateSessions.WithLabelValues("recovered").Inc()
	log.Warn().
		Str("deposit_id", dep.DepositID).
		Str("checkout_session_id", sessionID).
		Str("credited", res.Deposit.CreditedPrincipal.String()).
		Msg("recovered a parked deposit from an operator-supplied checkout session: binding " +
			"verified, payment confirmed, session bound, park cleared and ledger credited")
	return res.Deposit, nil
}

// settleCandidateIntent recovers a parked, intent-less deposit from a payment
// intent an operator found at the provider (plan §5.5).
//
// The proof is the one the candidate-session path demands — re-read through our
// own credential, the product binding for THIS deposit in the object's metadata,
// then the ordinary exact verification — with ONE deliberate difference: a
// candidate intent that verifies but is UNPAID is BOUND (intent stamped, park
// cleared) rather than refused. Binding is what lets the abandonment path cancel
// it at the provider after the checkout TTL, and what lets a payment that lands
// on it later be credited; a session, by contrast, cannot be cancelled by us and
// expires on its own, which is why the session path refuses an unpaid one.
func (s *Service) settleCandidateIntent(
	ctx context.Context, dep billing.Deposit, intentID string,
) (billing.Deposit, error) {
	refuse := func(reason, label string) (billing.Deposit, error) {
		s.metrics.CandidateSessions.WithLabelValues(label).Inc()
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("candidate_payment_intent_id", intentID).
			Str("reason", reason).
			Msg("refusing an operator-supplied payment intent; the deposit stays parked")
		return dep, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "payment intent " + intentID + " cannot be attached to deposit " +
				dep.DepositID + ": " + reason + ". The deposit stays as it was.",
			Rule: "B3-candidate-intent", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	s.metrics.CandidateSessions.WithLabelValues("attempted").Inc()
	if !s.binder.Enabled() {
		return refuse("no deposit binding secret is configured, so an intent this deposit has no "+
			"record of cannot be proved to belong to it "+
			"(set TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS)", "no_secret")
	}
	provider, perr := s.providerFor(dep)
	if perr != nil {
		return dep, perr
	}
	facts, err := provider.ReadPaymentIntent(ctx, intentID)
	if err != nil {
		// A provider failure is not a verdict; the deposit stays as it was and the
		// operator can ask again.
		return dep, err
	}
	if facts.PaymentIntentID != intentID {
		return refuse("the provider answered a read of "+intentID+" with intent "+facts.PaymentIntentID, "identity")
	}
	if facts.Provider != "" && facts.Provider != dep.Provider {
		return refuse("it belongs to payment provider "+string(facts.Provider)+", not "+string(dep.Provider), "provider")
	}
	if !s.binder.Verify(billing.BindingOf(dep), facts.Binding) {
		return refuse("it carries no valid product binding for this deposit, amount and quote "+
			"version, so it is not an intent we created for it", "binding_invalid")
	}
	facts.Source = "ops:operator-supplied-intent"
	if facts.Paid {
		res, cerr := s.creditDeposit(ctx, dep, facts)
		if cerr != nil {
			return dep, cerr
		}
		if !res.Skipped {
			s.metrics.CandidateSessions.WithLabelValues("recovered").Inc()
			log.Warn().
				Str("deposit_id", dep.DepositID).
				Str("payment_intent_id", intentID).
				Str("credited", res.Deposit.CreditedPrincipal.String()).
				Msg("recovered a parked deposit from an operator-supplied payment intent: binding " +
					"verified, payment confirmed, intent bound, park cleared and ledger credited")
			return res.Deposit, nil
		}
	}
	// Verified as ours and not (yet) paid: BIND it. The exact checks a credit would
	// make, made now, so a wrong-amount intent is never bound to this deposit.
	if facts.AmountTotalMinor != dep.Quote.GrossMinor || !strings.EqualFold(facts.Currency, dep.Quote.Currency) ||
		facts.Livemode != dep.Livemode {
		return refuse("its amount, currency or livemode disagrees with this deposit's quote", "quote_mismatch")
	}
	status := statusFromFacts(facts)
	if status == billing.PaymentSucceeded {
		status = billing.PaymentProcessing
	}
	updated, aerr := s.store.AdvanceDeposit(ctx, billing.AdvanceDepositCommand{
		DepositID:          dep.DepositID,
		To:                 status,
		ProviderPaymentID:  intentID,
		ProviderCustomerID: facts.CustomerID,
		ClearPark:          true,
		// THE ROW MUST NAME THIS INTENT, atomically with the bind and the park
		// clear: a second verified candidate — a retried reconcile, two operators,
		// a concurrent recovery — loses to the intent bound first and the store
		// changes NOTHING for it, answering the B3-provenance refusal that names
		// both intents and the possible second payment. Checked in the statement
		// rather than after it, because a refusal issued after the update would
		// describe a park that had already been cleared.
		PaymentIDMustAgree: true,
		Now:                s.now(),
	})
	if aerr != nil {
		pe := billing.AsProtocolError(aerr)
		if pe != nil && pe.Code == billing.CodeVerificationFailed && pe.Rule == "B3-provenance" {
			s.metrics.CandidateSessions.WithLabelValues("refused_bound_elsewhere").Inc()
			return updated, aerr
		}
		if pe == nil || pe.Code != billing.CodeDepositTerminal {
			return dep, aerr
		}
		// Terminal-refused and (by the predicate) bound to THIS intent: the deposit
		// already moved on from it (a webhook credited or cancelled it). Nothing
		// to bind.
		return updated, nil
	}
	if updated.ProviderPaymentID != intentID {
		// Unreachable with PaymentIDMustAgree; kept as the invariant's statement.
		return updated, billing.ErrInternal("the candidate bind returned a row naming another payment intent", nil)
	}
	s.metrics.CandidateSessions.WithLabelValues("bound").Inc()
	log.Warn().
		Str("deposit_id", dep.DepositID).
		Str("payment_intent_id", intentID).
		Str("status", string(status)).
		Msg("bound an operator-supplied payment intent to a parked deposit: binding verified, not paid; " +
			"the park is cleared so the sweep can credit a later payment or cancel it after the checkout TTL")
	return updated, nil
}

// expectsPaymentIntent says whether a deposit's provider object is (or, when
// nothing is recorded yet, will be) a payment intent rather than a hosted
// session. The RECORDED anchor decides when there is one; a deposit whose create
// lost its response records none, and for it the kind and the provider decide —
// an Elements purchase, and any purchase at a provider with no hosted sessions
// (Airwallex), mint intents; a hosted checkout at a session provider mints a
// session. Without this, an intent-less deposit fell into the session branch and
// the operator's candidate intent (plan §5.5) could never reach it.
func (s *Service) expectsPaymentIntent(dep billing.Deposit) bool {
	if kind := dep.Anchor().Kind; kind != "" {
		return kind == billing.AnchorPaymentIntent
	}
	if dep.Kind == billing.DepositKindElements {
		return true
	}
	if p, err := s.providerFor(dep); err == nil && !p.Capabilities().HostedSessions {
		return true
	}
	return false
}

// redriveCheckout re-creates a session for a deposit that never got one.
func (s *Service) redriveCheckout(ctx context.Context, dep billing.Deposit) (billing.Deposit, error) {
	if err := s.redriveAllowed(ctx, dep); err != nil {
		return dep, err
	}
	op, err := s.purchaseOperationFor(ctx, dep)
	if err != nil {
		return dep, err
	}
	// The kind decides which create is re-driven; both present the PERSISTED
	// body under the PERSISTED key.
	if dep.Kind.AnchoredOnPaymentIntent() {
		_, _, err = s.startPaymentIntent(ctx, billing.PurchaseResult{Operation: op, Deposit: dep})
	} else {
		_, err = s.startCheckout(ctx, billing.PurchaseResult{Operation: op, Deposit: dep})
	}
	if err != nil {
		// A re-drive that cannot present a byte-identical body is not retryable,
		// so it is parked rather than looped on. Every other provider failure
		// (a timeout, a 5xx) stays retryable and is left to the backoff.
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeOperatorReview {
			return s.park(ctx, dep, pe.Message, err)
		}
		return dep, err
	}
	return s.store.ReadDeposit(ctx, dep.DepositID)
}

// park hands a deposit to an operator and makes the alert an EVENT.
//
// The previous shape refused, logged and left the row in the sweep, so the same
// unsafe decision was re-made and the same page re-fired on every pass — every
// fifteen minutes, about a condition only a human could change. An alert that
// repeats forever is an alert that gets filtered, which is how the loudest
// possible failure becomes invisible.
//
// So the state is recorded, the sweeps stop visiting it (the eligibility query
// excludes `parked_at IS NOT NULL`), and the log fires once — on the transition.
// The returned error is still the terminal one, so the caller records the
// outcome; the deposit just will not come back on its own.
func (s *Service) park(ctx context.Context, dep billing.Deposit, reason string, cause error) (billing.Deposit, error) {
	parked, parkedNow, perr := s.store.ParkDeposit(ctx, billing.ParkDepositCommand{
		DepositID: dep.DepositID, Reason: reason, Now: s.now(),
	})
	if perr != nil {
		// Could not record the park. Return the ORIGINAL cause — the park is
		// bookkeeping, and reporting a storage failure would hide why the deposit
		// stopped in the first place.
		log.Error().Err(perr).Str("deposit_id", dep.DepositID).
			Msg("could not park the deposit; it will be revisited and refuse again")
		return dep, cause
	}
	if parkedNow {
		s.metrics.RedrivesParked.Inc()
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("billing_subject_id", dep.SubjectID).
			Str("reason", reason).
			Msg("deposit parked for operator review: no safe automatic action remains " +
				"(POST /internal/v1/ops/deposits/<id>/reconcile to re-read the provider)")
	}
	return parked, cause
}

// redriveAllowed decides whether re-presenting the persisted provider
// idempotency key is still SAFE.
//
// The persisted key is what makes a crashed session create recoverable: the
// retry presents the same key and the provider replays its own answer instead of
// creating a second session. That guarantee has an expiry, though, and it is the
// PROVIDER's — Stripe keeps an idempotency key for 24 hours. Past it the key is
// just a string, and the "retry" becomes an unconditional create.
//
// The failure that makes this worth a gate is specific. Suppose the original
// create actually SUCCEEDED and the crash happened before the response was
// recorded. Inside the window a re-drive returns that same session, and
// everything converges. Past the window it creates a SECOND live session for one
// deposit — two chances to pay — and the deposit's session column is write-once,
// so a customer who pays on whichever session did not get recorded presents a
// session id that disagrees with the bound one. The verification refuses, and
// the money is taken with no credit. A retry that looks like recovery is the
// worst possible shape for that bug.
//
// So past the window the machine stops and PARKS the deposit: it leaves every
// automatic sweep, the page fires once on entry rather than on every pass, and
// an operator resolves it with the audited re-read action (or a close, if the
// payment turns out never to have happened).
//
// Note what is NOT gated: the interactive first create. A fresh purchase writes
// its deposit and calls the provider within milliseconds, so the window is only
// ever consulted for a RE-drive.
func (s *Service) redriveAllowed(ctx context.Context, dep billing.Deposit) error {
	provider, perr := s.providerFor(dep)
	if perr != nil {
		return perr
	}
	// The PROVIDER's window (MP-10), declared by its adapter. Zero means the
	// retention is undocumented, and an undocumented window is no window: the
	// deposit parks on the first ambiguous failure rather than being re-driven
	// on a guess about how long the provider remembers.
	policy := provider.IdempotencyPolicy()
	age := s.now().Sub(dep.CreatedAt)
	if policy.ReDriveAllowed(age) {
		return nil
	}
	window := "undocumented for " + string(provider.Name())
	if policy.RetentionWindow > 0 {
		window = policy.RetentionWindow.String()
	}
	reason := "no provider object was recorded and the deposit is past the provider's " +
		"idempotency retention (" + window + "), so re-creating one could leave two " +
		"payable sessions on one deposit"
	refusal := &billing.ProtocolError{
		Code: billing.CodeOperatorReview, Status: http.StatusConflict,
		Message: "deposit " + dep.DepositID + " has no provider object and is past the " +
			"provider's idempotency retention window (" + window + "), so re-creating one could " +
			"produce a second payable session for the same deposit; it needs an operator verdict",
		Rule: "B3-redrive-window", Alert: billingcontract.AlertPage,
		// Terminal: waiting does not help, and every further attempt would make
		// the same unsafe decision.
		Terminal: true,
	}
	_, err := s.park(ctx, dep, reason, refusal)
	return err
}

// purchaseOperationFor recovers the persisted Stripe idempotency key.
//
// The key is what makes a re-drive safe, so it is read from the row rather than
// recomputed — even though [billing.CheckoutIdempotencyKey] would give
// the same string today. Recomputing it would mean a future change to the
// derivation silently orphans every in-flight deposit's Stripe idempotency
// space, and that is the failure mode the column exists to prevent.
func (s *Service) purchaseOperationFor(ctx context.Context, dep billing.Deposit) (billing.PurchaseOperation, error) {
	reader, ok := s.store.(purchaseReader)
	if !ok {
		key := billing.CheckoutIdempotencyKey(dep.DepositID)
		if dep.Kind.AnchoredOnPaymentIntent() {
			key = billing.PaymentIntentIdempotencyKey(dep.DepositID)
		}
		return billing.PurchaseOperation{DepositID: dep.DepositID, ProviderIdempotencyKey: key}, nil
	}
	return reader.ReadPurchaseOperationByDeposit(ctx, dep.DepositID)
}

type purchaseReader interface {
	ReadPurchaseOperationByDeposit(ctx context.Context, depositID string) (billing.PurchaseOperation, error)
}
