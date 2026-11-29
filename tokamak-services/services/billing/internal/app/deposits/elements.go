package deposits

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The intent-anchored purchase (plan P2): the in-page card form and the auto
// top-up job.
//
// It is the same five-step flow as [Service.Create]'s Checkout path with one
// substitution — a PaymentIntent for a Checkout session — and every property the
// Checkout path argues for holds here for the same reasons:
//
//   - the deposit is durable BEFORE the provider is contacted;
//   - the provider request is persisted with the claim and replayed VERBATIM;
//   - the idempotency key is derived from the deposit, in its own namespace;
//   - the intent id is stamped write-once and is the object every settlement
//     re-reads.
//
// What is genuinely new is a create that can be a CHARGE (a saved card, confirmed
// in the call) and therefore a create that can be DECLINED. A decline is not a
// provider failure: the intent exists, it is the deposit's anchor, and the
// deposit records the provider's verdict as FAILED with the provider's own code.
// The customer starts a new purchase with a new key; the auto top-up job counts
// the decline towards the policy's failure limit.

// resolveKind decides how a purchase request is created, and resolves the saved
// card the request names to THE PROVIDER'S OWN id for it.
//
// TWO IDENTIFIER SPACES REACH THIS FUNCTION, and conflating them was a 404 on a
// card that plainly existed. Every customer-facing route addresses a saved card
// by our `payment_method_id` — the list publishes it, the set-default and detach
// routes take it in the path — so that is what a browser sends in a purchase.
// The auto top-up job, reading the wallet's default card server-side, passes the
// provider's `pm_…` id instead. Both are legitimate; the two spaces are disjoint
// by construction (a UUID versus a `pm_` prefix), so both are accepted and each
// resolves to the same row. What leaves here is always the provider's id,
// because that is the only one the provider will accept.
//
// It also decides the PROVIDER (MP-5): a purchase that names a saved card is
// created on that card's provider — the card belongs to a customer and the
// customer belongs to a provider — and every other purchase goes to the
// deployment default. The auto top-up job passes the default card's provider
// explicitly, because it reads the card server-side.
// The kind, card ID, and provider are valid only when err is nil; callers must
// return an error before using any of those values.
func (s *Service) resolveKind(
	ctx context.Context, req CreateRequest,
) (billing.DepositKind, string, billing.PaymentProvider, error) {
	if req.Kind == billing.DepositKindAutoTopup {
		// The job's charge needs no browser and therefore no publishable key. It
		// reads the card off the wallet, so ownership is not in question here.
		if req.PaymentMethodID == "" {
			return "", "", nil, billing.ErrInternal("an auto top-up deposit needs a saved payment method", nil)
		}
		// The card's provider (MP-5). The job names it from the candidate row; a
		// caller that did not is answered from the wallet's own card, which also
		// proves the wallet holds it.
		card, err := s.resolveOwnedCard(ctx, req.SubjectID, req.PaymentMethodID)
		if err != nil {
			return "", "", nil, err
		}
		if req.Provider != "" && req.Provider != card.Provider {
			// The candidate row named one provider and the wallet's card another:
			// a stale candidate, refused rather than charged at either (MP-4).
			return "", "", nil, billing.ErrInvalidRequest("auto top-up names provider " + string(req.Provider) +
				" but the wallet's card lives at " + string(card.Provider))
		}
		provider, err := s.providerNamed(card.Provider)
		if err != nil {
			return "", "", nil, err
		}
		// ALWAYS the card's provider handle: the job may name the card by either
		// id, and the provider is charged with its own.
		return billing.DepositKindAutoTopup, card.ProviderPaymentMethodID, provider, nil
	}
	if req.Kind != "" && req.Kind != billing.DepositKindCheckout && req.Kind != billing.DepositKindElements {
		return "", "", nil, billing.ErrInvalidRequest("unknown deposit kind " + string(req.Kind))
	}
	if req.Provider != "" {
		// Reading C (a caller-chosen provider) is deferred; the field is the job's.
		return "", "", nil, billing.ErrInvalidRequest("a purchase request does not choose its payment provider")
	}
	mode := s.cfg.CardEntry
	if raw := strings.TrimSpace(req.Mode); raw != "" {
		m, ok := billing.ParseCardEntryMode(raw)
		if !ok {
			return "", "", nil, billing.ErrInvalidRequest("mode must be \"elements\" or \"checkout\"")
		}
		mode = m
	}
	if mode == billing.CardEntryCheckout {
		if req.PaymentMethodID != "" || req.SavePaymentMethod {
			return "", "", nil, billing.ErrInvalidRequest(
				"payment_method_id and save_payment_method are elements-mode fields; a hosted checkout " +
					"collects its own card")
		}
		provider, err := s.defaultProvider()
		if err != nil {
			return "", "", nil, err
		}
		if !provider.Capabilities().ServerMintedCheckoutURL {
			// A provider with no server-minted URL launches its hosted page from the
			// browser, through its client SDK, exactly as Elements does — so its
			// client half has to be configured for this mode too (MP-11), or the
			// checkout it mints could never be launched.
			if err := s.assertClientConfigured(provider); err != nil {
				return "", "", nil, err
			}
		}
		return billing.DepositKindCheckout, "", provider, nil
	}
	if req.PaymentMethodID == "" {
		provider, err := s.defaultProvider()
		if err != nil {
			return "", "", nil, err
		}
		if err := s.assertClientConfigured(provider); err != nil {
			return "", "", nil, err
		}
		if req.SavePaymentMethod && !provider.Capabilities().SaveCardDuringPayment {
			// Plan §5.8 / §10 Q4: refused at request validation with a clear
			// message until the provider's consent-on-confirm shape is confirmed.
			return "", "", nil, billing.ErrInvalidRequest(
				"save_payment_method is not supported for payment provider " + string(provider.Name()) +
					"; save the card through the setup flow instead")
		}
		return billing.DepositKindElements, "", provider, nil
	}
	if req.SavePaymentMethod {
		return "", "", nil, billing.ErrInvalidRequest(
			"save_payment_method cannot be combined with a saved payment_method_id")
	}
	// The card has to be one of THIS subject's saved cards. The provider would
	// refuse a foreign one anyway (it belongs to another customer), but the
	// refusal here is a 404 that says so, and it never sends a foreign id to the
	// provider at all.
	card, err := s.resolveOwnedCard(ctx, req.SubjectID, req.PaymentMethodID)
	if err != nil {
		return "", "", nil, err
	}
	provider, err := s.providerNamed(card.Provider)
	if err != nil {
		return "", "", nil, err
	}
	if err := s.assertClientConfigured(provider); err != nil {
		return "", "", nil, err
	}
	return billing.DepositKindElements, card.ProviderPaymentMethodID, provider, nil
}

// assertClientConfigured refuses an in-page purchase on a provider whose browser
// half is not configured (MP-11: the config route publishes per-provider client
// configuration, and a provider with none cannot have its intents confirmed).
// The refusal is 503 `card_entry_unavailable`, the same answer as before the
// second provider existed.
func (s *Service) assertClientConfigured(provider billing.PaymentProvider) error {
	if s.cfg.ClientConfigured == nil || !s.cfg.ClientConfigured(provider.Name()) {
		return billing.ErrCardEntryUnavailable()
	}
	return nil
}

// assertCardUsable refuses a charge against a saved card the provider still
// holds but will not charge (plan §5.8: a paused or unverified consent stays
// attached and is refused with `card_unusable`). Only a provider whose cards
// CAN be paused is asked; for the others the projection's "attached" is the
// whole answer and no provider read is spent before the charge.
func (s *Service) assertCardUsable(ctx context.Context, provider billing.PaymentProvider, providerCardID string) error {
	if providerCardID == "" || !provider.Capabilities().PausableCards {
		return nil
	}
	card, err := provider.ReadPaymentMethod(ctx, providerCardID)
	if err != nil {
		return err
	}
	if !card.Usable {
		return billing.ErrCardUnusable(providerCardID)
	}
	return nil
}

// resolveOwnedCard finds one of the subject's saved cards by EITHER identifier —
// our `payment_method_id` or the provider's `pm_…` — and refuses anything the
// subject does not hold. The two spaces are disjoint, so matching both is
// unambiguous; see resolveKind for why both arrive here.
func (s *Service) resolveOwnedCard(
	ctx context.Context, subjectID, id string,
) (billing.PaymentMethod, error) {
	if s.paymentMethods == nil {
		return billing.PaymentMethod{}, billing.ErrPaymentMethodNotFound(id)
	}
	cards, err := s.paymentMethods.ListPaymentMethods(ctx, subjectID)
	if err != nil {
		return billing.PaymentMethod{}, err
	}
	// Tokamak's own id first: it is unique by construction. A PROVIDER handle is
	// unique only per (provider, id) (MP-2), so a bare one is accepted only when
	// exactly one of the subject's cards carries it; two providers issuing the
	// same opaque handle is refused rather than charged at whichever came first.
	var matches []billing.PaymentMethod
	for _, c := range cards {
		if c.PaymentMethodID == id {
			matches = []billing.PaymentMethod{c}
			break
		}
		if c.ProviderPaymentMethodID != "" && c.ProviderPaymentMethodID == id {
			matches = append(matches, c)
		}
	}
	if len(matches) > 1 {
		return billing.PaymentMethod{}, billing.ErrInvalidRequest("payment method " + id +
			" is ambiguous: more than one saved card carries that provider id; use the card's payment_method_id")
	}
	if len(matches) == 1 && matches[0].ProviderPaymentMethodID != "" {
		return matches[0], nil
	}
	// A row with no provider id cannot be charged, and sending an empty payment
	// method to the provider would create an unconfirmable intent.
	return billing.PaymentMethod{}, billing.ErrPaymentMethodNotFound(id)
}

// createIntentDeposit is [Service.Create]'s intent-anchored half: claim, then
// create, then answer.
func (s *Service) createIntentDeposit(
	ctx context.Context, req CreateRequest, provider billing.PaymentProvider, kind billing.DepositKind,
	key, currency string, schedule billing.FeeSchedule, principalMinor int64, quote billing.FeeQuote, now time.Time,
) (CreateResponse, error) {
	// A saved card the provider will not charge is refused BEFORE the claim, so
	// no deposit row is written for a purchase that cannot proceed.
	if err := s.assertCardUsable(ctx, provider, strings.TrimSpace(req.PaymentMethodID)); err != nil {
		return CreateResponse{}, err
	}
	depositID := uuid.NewString()
	// The provider request, built BEFORE the claim and persisted with it, exactly
	// as the Checkout path does. Everything in it is fixed by the quote or by this
	// request; nothing comes from a clock or from configuration.
	in := billing.CreatePaymentIntentInput{
		DepositID:      depositID,
		SubjectID:      req.SubjectID,
		GrossMinor:     quote.GrossMinor,
		Currency:       quote.Currency,
		PrincipalMinor: quote.PrincipalMinor,
		FeeMinor:       quote.FeeMinor,
		Description:    checkoutDescription,
		IdempotencyKey: billing.PaymentIntentIdempotencyKey(depositID),
		Binding: s.binder.Sign(billing.DepositBinding{
			DepositID:    depositID,
			SubjectID:    req.SubjectID,
			GrossMinor:   quote.GrossMinor,
			QuoteVersion: quote.ScheduleID,
		}),
		PaymentMethodID:  strings.TrimSpace(req.PaymentMethodID),
		SaveForFutureUse: req.SavePaymentMethod,
		OffSession:       req.OffSession,
		CustomerEmail:    strings.TrimSpace(req.PrincipalEmail),
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return CreateResponse{}, billing.ErrInternal("encode the provider request", err)
	}
	// No callback token: there is no redirect leg. The browser learns the outcome
	// from Stripe.js and the deposit read, both authenticated.
	claimed, err := s.store.CreatePurchase(ctx, billing.CreatePurchaseCommand{
		SubjectID:   req.SubjectID,
		ClientOpKey: key,
		// The self-serve terms, not just the money: a retry under this key that
		// names a different card, or asks to keep it, is a different request and
		// must be the store's 409 — not a replay whose card then fails to match.
		RequestHash: billing.HashPurchaseRequestTerms(billing.PurchaseRequestTerms{
			Currency:          currency,
			PrincipalMinor:    principalMinor,
			Kind:              kind,
			PaymentMethodID:   in.PaymentMethodID,
			SavePaymentMethod: in.SaveForFutureUse,
			OffSession:        in.OffSession,
		}),
		DepositID:                  depositID,
		Provider:                   provider.Name(),
		ProviderIdempotencyKey:     in.IdempotencyKey,
		ProviderIdempotencyKeySent: sentKeyFor(provider, in.IdempotencyKey),
		ProviderRequest:            raw,
		Kind:                       kind,
		Quote:                      quote,
		ReviewedQuoteID:            req.ReviewedQuoteID,
		Livemode:                   provider.Livemode(),
		CreditExpiresAt:            s.creditExpiry(now),
		CreditRefundableUntil:      ptrTime(now.Add(s.cfg.RefundWindow)),
		Now:                        now,
	})
	if err != nil {
		return CreateResponse{}, err
	}
	if claimed.Replayed {
		return s.replayResponse(ctx, claimed)
	}
	pi, dep, err := s.startPaymentIntent(ctx, claimed)
	if err != nil {
		// The deposit stays CREATED and durable; the sweep re-drives it under the
		// same key and the same body.
		return CreateResponse{}, err
	}
	out := intentCreateResponse(dep, pi, schedule.MinorUnitScale)
	body, merr := json.Marshal(out) //nolint:gosec // G117: the stored purchase response keeps the Stripe client_secret so a replay can resume the browser confirmation; it is a one-intent capability, not an account credential
	if merr != nil {
		return CreateResponse{}, billing.ErrInternal("encode purchase response", merr)
	}
	if serr := s.store.StampPurchaseResponse(ctx, claimed.Operation.ID, body); serr != nil {
		log.Warn().Err(serr).Str("deposit_id", depositID).
			Msg("could not store the purchase response; a replay will be answered from the deposit row")
	}
	return out, nil
}

// intentCreateResponse renders the answer for an intent-anchored deposit.
func intentCreateResponse(dep billing.Deposit, pi billing.PaymentIntent, scale int) CreateResponse {
	return CreateResponse{
		DepositID:       dep.DepositID,
		Status:          string(dep.PaymentStatus),
		Provider:        string(dep.Provider),
		Quote:           quoteToDTO(dep.Quote, scale),
		DepositKind:     string(dep.Kind),
		PaymentIntentID: pi.ID,
		ClientSecret:    pi.ClientSecret,
		RequiresAction:  pi.RequiresAction(),
		FailureCode:     dep.FailureCode,
		FailureMessage:  dep.FailureMessage,
	}
}

// startPaymentIntent binds the customer and creates the intent from the
// PERSISTED request, then records the provider's answer on the deposit.
//
// Nothing about the body is recomputed (see startCheckout for why), and the
// customer id is the one field resolved at call time, for the same exhaustive
// reason: the customer create precedes the intent create under its own
// deterministic key.
//
// The status transition is the ordinary monotone one. A create that SETTLED in
// the call (a confirmed saved card) is stamped PROCESSING and then credited
// through the settlement command's authoritative re-read — never through an
// AdvanceDeposit to SUCCEEDED, which the store refuses, and never from the create
// response's own figures.
func (s *Service) startPaymentIntent(ctx context.Context, claimed billing.PurchaseResult) (billing.PaymentIntent, billing.Deposit, error) {
	dep := claimed.Deposit
	provider, err := s.providerFor(dep)
	if err != nil {
		return billing.PaymentIntent{}, dep, err
	}
	in, err := persistedPaymentIntentInput(claimed.Operation)
	if err != nil {
		return billing.PaymentIntent{}, dep, err
	}
	customerID, err := s.bindCustomer(ctx, provider, dep.SubjectID, dep.WalletID, in.CustomerEmail)
	if err != nil {
		return billing.PaymentIntent{}, dep, err
	}
	in.CustomerID = customerID
	// MP-15: a provider that confirms in a SECOND call needs the intent stamped
	// and the confirm request persisted between the two, and this binary can only
	// do that on a store that persists confirm requests. Refused BEFORE the
	// create, so no unbound intent is ever minted on a store that cannot record
	// the confirm it would need.
	separateConfirm := provider.Capabilities().SeparateConfirm && in.PaymentMethodID != ""
	confirms, hasConfirms := s.store.(confirmRequestStore)
	if separateConfirm && !hasConfirms {
		return billing.PaymentIntent{}, dep, &billing.ProtocolError{
			Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
			Message: "payment provider " + string(provider.Name()) + " confirms a saved-card charge in a " +
				"second call, and this store cannot persist the confirm request that makes a crash " +
				"between the two recoverable",
			Rule: "MP-15", Alert: billingcontract.AlertPage, Retryable: true,
		}
	}
	pi, err := provider.CreatePaymentIntent(ctx, in)
	if err != nil {
		return billing.PaymentIntent{}, dep, err
	}
	// The provider's own view is checked against the quote BEFORE the intent is
	// recorded, exactly as the session is.
	if pi.AmountMinor != dep.Quote.GrossMinor ||
		!strings.EqualFold(pi.Currency, dep.Quote.Currency) ||
		pi.Livemode != dep.Livemode ||
		(pi.Provider != "" && pi.Provider != dep.Provider) {
		return billing.PaymentIntent{}, dep, billing.ErrInternal(
			"the provider created a payment intent that disagrees with the quote for deposit "+
				dep.DepositID, nil)
	}
	if separateConfirm && !pi.Declined {
		pi, err = s.confirmSeparately(ctx, provider, confirms, claimed, in, customerID, pi)
		if err != nil {
			return billing.PaymentIntent{}, dep, err
		}
	}

	cmd := billing.AdvanceDepositCommand{
		DepositID:          dep.DepositID,
		ProviderCustomerID: customerID,
		ProviderPaymentID:  pi.ID,
		Now:                s.now(),
	}
	switch {
	case pi.Declined:
		cmd.To = billing.PaymentFailed
		cmd.FailureCode = pi.FailureCode
		cmd.FailureMessage = pi.FailureMessage
	default:
		cmd.To = pi.PaymentStatus()
		if cmd.To == billing.PaymentSucceeded {
			cmd.To = billing.PaymentProcessing
		}
	}
	updated, err := s.store.AdvanceDeposit(ctx, cmd)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe == nil || pe.Code != billing.CodeDepositTerminal {
			return billing.PaymentIntent{}, dep, err
		}
		// A webhook beat us; the deposit is already further along, and the intent
		// id is stamped by the settlement path too.
		log.Info().Str("deposit_id", dep.DepositID).
			Msg("payment intent recorded after the payment already advanced the deposit")
		// WHAT FLOWS ON MUST BE A DEPOSIT, not the zero value a refused advance
		// leaves in `updated`. Before this re-read the declined branch answered
		// with an empty deposit_id and an empty payment status, and the succeeded
		// branch handed reconcileExisting an empty deposit whose park attempts
		// were nonsense. The row the webhook produced is the truth; the claimed
		// deposit is the fallback if even that read fails.
		updated = dep
		if fresh, rerr := s.store.ReadDeposit(ctx, dep.DepositID); rerr != nil {
			log.Warn().Err(rerr).Str("deposit_id", dep.DepositID).
				Msg("could not re-read the deposit the webhook advanced; answering with the claimed row")
		} else {
			updated = fresh
		}
	}
	if pi.Declined {
		log.Warn().Str("deposit_id", dep.DepositID).Str("failure_code", pi.FailureCode).
			Str("kind", string(dep.Kind)).Msg("the provider declined the card; the deposit is FAILED")
		return pi, updated, nil
	}
	if pi.Succeeded() {
		// Credit NOW through the settlement command, so a saved-card purchase or an
		// auto top-up shows its balance without waiting for the webhook. Best
		// effort: the webhook and the sweep still guarantee the credit.
		if credited, cerr := s.reconcileExisting(ctx, updated); cerr != nil {
			log.Warn().Err(cerr).Str("deposit_id", dep.DepositID).
				Msg("the payment intent settled but the immediate credit failed; the webhook and the sweep still will")
		} else {
			updated = credited
		}
	}
	return pi, updated, nil
}

// confirmRequestStore is the MP-15 half of the purchase store: it persists the
// confirm request BEFORE the confirm call, so a crash between create and confirm
// leaves a bound intent with a recorded, replayable confirm. Discovered on the
// concrete store; a store that predates the column refuses two-step providers
// (see startPaymentIntent).
type confirmRequestStore interface {
	// PersistConfirmRequest records the confirm body and the key the adapter will
	// present, once, on the purchase operation. A second call with a different
	// body is refused: the body is bound to the key.
	PersistConfirmRequest(ctx context.Context, purchaseOperationID string, request []byte, keySent string) error
}

// confirmSeparately is MP-15's second step: persist the confirm request (which
// includes the created intent ID), bind that ID to the deposit, then confirm.
//
// Persisting first closes the gap where an anchored intent had no durable next
// step and could silently wait out the checkout TTL. Before the anchor commits,
// an interrupted create follows ordinary unbound recovery; after it commits,
// the recorded confirm makes an unknown outcome visible to the ambiguity guard.
// Neither path automatically re-confirms outside a documented idempotency window.
func (s *Service) confirmSeparately(
	ctx context.Context, provider billing.PaymentProvider, confirms confirmRequestStore,
	claimed billing.PurchaseResult, in billing.CreatePaymentIntentInput, customerID string,
	created billing.PaymentIntent,
) (billing.PaymentIntent, error) {
	dep := claimed.Deposit
	confirm := billing.ConfirmPaymentIntentInput{
		DepositID:       dep.DepositID,
		PaymentIntentID: created.ID,
		PaymentMethodID: in.PaymentMethodID,
		OffSession:      in.OffSession,
		IdempotencyKey:  billing.ConfirmIdempotencyKey(dep.DepositID),
	}
	body, err := json.Marshal(confirm)
	if err != nil {
		return billing.PaymentIntent{}, billing.ErrInternal("encode the confirm request", err)
	}
	if err := confirms.PersistConfirmRequest(ctx, claimed.Operation.ID, body,
		sentKeyFor(provider, confirm.IdempotencyKey)); err != nil {
		return billing.PaymentIntent{}, err
	}
	if _, err := s.store.AdvanceDeposit(ctx, billing.AdvanceDepositCommand{
		DepositID:          dep.DepositID,
		To:                 billing.PaymentCheckoutCreated,
		ProviderCustomerID: customerID,
		ProviderPaymentID:  created.ID,
		Now:                s.now(),
	}); err != nil {
		pe := billing.AsProtocolError(err)
		if pe == nil || pe.Code != billing.CodeDepositTerminal {
			return billing.PaymentIntent{}, err
		}
		// The stamp was refused as non-monotone: something moved the deposit while
		// the intent was being created. A confirm is a CHARGE, so it is not sent
		// against a deposit that is no longer awaiting one — a webhook may have
		// failed or cancelled it, or a concurrent path may already have confirmed.
		// The unconfirmed intent is answered as it is and the caller's own stamp
		// re-reads the row; nothing is charged twice.
		fresh, rerr := s.store.ReadDeposit(ctx, dep.DepositID)
		if rerr != nil {
			return billing.PaymentIntent{}, rerr
		}
		if fresh.PaymentStatus != billing.PaymentCheckoutCreated || fresh.ProviderPaymentID != created.ID {
			log.Warn().Str("deposit_id", dep.DepositID).Str("payment_status", string(fresh.PaymentStatus)).
				Str("bound_payment_id", fresh.ProviderPaymentID).
				Msg("the deposit moved before its saved-card confirm was sent; the confirm is NOT sent")
			return created, nil
		}
	}
	confirmed, err := provider.ConfirmPaymentIntent(ctx, confirm)
	if err != nil {
		return billing.PaymentIntent{}, err
	}
	if err := providerIdentity(provider, &confirmed.Provider, "a confirmed payment intent"); err != nil {
		return billing.PaymentIntent{}, err
	}
	if confirmed.ID != created.ID {
		return billing.PaymentIntent{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "confirming payment intent " + created.ID + " answered intent " + confirmed.ID,
			Rule:    "MP-15", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	// The client secret is minted by the create, not the confirm.
	if confirmed.ClientSecret == "" {
		confirmed.ClientSecret = created.ClientSecret
	}
	return confirmed, nil
}

// sentKeyFor derives the key an adapter will present when its limit is shorter
// than ours (MP-10). Empty when the key is sent unchanged.
func sentKeyFor(provider billing.PaymentProvider, key string) string {
	if d, ok := provider.(interface{ DerivedIdempotencyKey(string) string }); ok {
		if sent := d.DerivedIdempotencyKey(key); sent != key {
			return sent
		}
	}
	return ""
}

// persistedPaymentIntentInput decodes the request body material the claim
// stored. Same contract as persistedCheckoutInput: missing or unparseable is a
// REFUSAL, never a reason to rebuild it.
func persistedPaymentIntentInput(op billing.PurchaseOperation) (billing.CreatePaymentIntentInput, error) {
	if len(op.ProviderRequest) == 0 {
		return billing.CreatePaymentIntentInput{}, &billing.ProtocolError{
			Code: billing.CodeOperatorReview, Status: http.StatusConflict,
			Message: "deposit " + op.DepositID + " has no persisted provider request, so a re-drive " +
				"could not present the provider a byte-identical body under the same idempotency key",
			Rule: "B3-redrive-body", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	var in billing.CreatePaymentIntentInput
	if err := json.Unmarshal(op.ProviderRequest, &in); err != nil {
		return billing.CreatePaymentIntentInput{}, billing.ErrInternal(
			"decode the persisted provider request for deposit "+op.DepositID, err)
	}
	return in, nil
}

// abandonStaleIntent cancels, AT THE PROVIDER, an intent the customer never
// confirmed once the session TTL has passed, and returns the provider's word
// afterwards. Every other shape of facts is returned untouched.
//
// It exists because an intent has no expiry of its own: an abandoned in-page
// purchase sits `requires_payment_method` forever, and the sweep — which visits
// every nonterminal deposit until the provider's last word — would visit it
// forever. A session expires; an intent has to be told to.
//
// A cancel that fails (the intent settled between the read and the cancel, a
// transport error) is logged and the ORIGINAL read stands: the next pass
// re-reads and decides again. Nothing here writes a terminal status locally.
func (s *Service) abandonStaleIntent(ctx context.Context, dep billing.Deposit, facts billing.ProviderPaymentFacts) billing.ProviderPaymentFacts {
	// By the ROW's anchor, not the kind: a hosted-page deposit on a provider with
	// no session object is intent-anchored too, and its intent does not expire on
	// a TTL we set either (plan §5.2).
	if !dep.AnchoredOnPaymentIntent() || facts.Paid {
		return facts
	}
	switch facts.Status {
	case billing.PaymentCheckoutCreated, billing.PaymentRequiresAction:
	default:
		return facts
	}
	if s.now().Sub(dep.CreatedAt) < s.cfg.CheckoutSessionTTL {
		return facts
	}
	provider, perr := s.providerFor(dep)
	if perr != nil {
		log.Warn().Err(perr).Str("deposit_id", dep.DepositID).
			Msg("could not resolve the provider to cancel an abandoned payment intent")
		return facts
	}
	cancelled, err := provider.CancelPaymentIntent(ctx, dep.ProviderPaymentID)
	if err != nil {
		log.Warn().Err(err).Str("deposit_id", dep.DepositID).
			Msg("could not cancel an abandoned payment intent; the sweep will try again")
		return facts
	}
	log.Info().Str("deposit_id", dep.DepositID).Str("payment_intent_id", dep.ProviderPaymentID).
		Dur("age", s.now().Sub(dep.CreatedAt)).
		Msg("cancelled an abandoned payment intent at the provider")
	return cancelled
}
