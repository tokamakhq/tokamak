package deposits

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Saved cards (plan P2).
//
// Stripe is the authority on which cards a customer holds; this service keeps a
// projection so it can answer two questions the provider cannot — whose wallet a
// card belongs to, and which card the auto top-up job may charge. So every read
// RECONCILES the projection against the provider's list first, and every write
// goes to the provider first and to the projection second: a projection that
// disagrees with the provider is corrected by the next read, while a provider
// that disagrees with the projection is a card the job charges that the customer
// removed.

// paymentMethodPortMissing is the 503 for a deployment whose store predates
// the current schema.
func paymentMethodPortMissing() error {
	return &billing.ProtocolError{
		Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "saved cards need the payment-method port, which this store does not implement",
		Rule:    "P2-wiring", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// SetupIntentResponse is what POST /v1/billing/payment-methods/setup-intents
// answers.
type SetupIntentResponse struct {
	SetupIntentID string `json:"setup_intent_id"`
	ClientSecret  string `json:"client_secret"`
	// Provider names the adapter the browser has to drive for this setup (MP-11).
	Provider string `json:"provider"`
	// CustomerID is the provider customer the setup belongs to. The Airwallex
	// drop-in needs it beside the customer's client secret in recurring mode;
	// Stripe's Payment Element does not, and it is empty when unknown.
	CustomerID string `json:"customer_id,omitempty"`
	Replayed   bool   `json:"replayed"`
}

// CreateSetupIntent starts saving a card: the browser confirms the intent with
// Stripe.js, and `setup_intent.succeeded` (or the next list read) records the
// card here.
//
// Idempotent on (subject, client key): a retry answers 200 with the SAME intent,
// re-read from the provider. The claim is written BEFORE the provider is called,
// so a crash between the two is recovered by presenting the persisted key again.
func (s *Service) CreateSetupIntent(ctx context.Context, subjectID, clientOpKey, email string) (SetupIntentResponse, error) {
	if s.paymentMethods == nil {
		return SetupIntentResponse{}, paymentMethodPortMissing()
	}
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return SetupIntentResponse{}, err
	}
	key := strings.TrimSpace(clientOpKey)
	if key == "" {
		return SetupIntentResponse{}, billing.ErrInvalidRequest(
			"client_operation_key is required: without it a retried request is indistinguishable from a second setup")
	}
	if len(key) > 255 {
		return SetupIntentResponse{}, billing.ErrInvalidRequest("client_operation_key must be at most 255 characters")
	}
	wallet, err := s.walletOf(ctx, subjectID)
	if err != nil {
		return SetupIntentResponse{}, err
	}
	// A card is saved at the DEFAULT provider (MP-5): a setup names no card, so
	// nothing else can decide. The claim records the provider, so a replay reads
	// the stored setup back from the adapter that created it.
	provider, err := s.defaultProvider()
	if err != nil {
		return SetupIntentResponse{}, err
	}
	// The claim first, so the persisted idempotency key exists before anything
	// external happens. A replay reads the stored intent back from the provider.
	claim, replayed, err := s.paymentMethods.ClaimSetupIntent(ctx, subjectID, key, provider.Name(),
		billing.SetupIntentIdempotencyKey(wallet.WalletID, key), s.now())
	if err != nil {
		return SetupIntentResponse{}, err
	}
	if claim.Provider != "" && claim.Provider != provider.Name() {
		// The default changed since the claim was written. The claim's provider
		// wins: its idempotency key was presented there.
		if provider, err = s.providerNamed(claim.Provider); err != nil {
			return SetupIntentResponse{}, err
		}
	}
	if claim.SetupIntentID != "" {
		si, rerr := provider.ReadSetupIntent(ctx, claim.SetupIntentID)
		if rerr != nil {
			return SetupIntentResponse{}, rerr
		}
		return SetupIntentResponse{SetupIntentID: si.ID, ClientSecret: si.ClientSecret, CustomerID: si.CustomerID,
			Provider: string(provider.Name()), Replayed: true}, nil
	}
	// An UNBOUND claim: the first attempt, or a retry after an ambiguous one
	// (MP-10, plan §5.5). After the attempt bound, outside the provider's
	// documented window, the claim is CLOSED rather than parked — a setup is a
	// browser interaction with a fresh client key each time, so there is nothing
	// to recover and the client is told to start a new one.
	if claim.Closed(provider.IdempotencyPolicy(), s.now()) {
		return SetupIntentResponse{}, billing.ErrSetupClosed(key)
	}
	customerID, err := s.bindCustomer(ctx, provider, subjectID, claim.WalletID, strings.TrimSpace(email))
	if err != nil {
		return SetupIntentResponse{}, err
	}
	// The PERSISTED body when there is one, or this attempt's, persisted before
	// the call: a retry presents the provider the bytes the first attempt used
	// under the same key, never a rebuilt body.
	in := billing.CreateSetupIntentInput{
		WalletID:       claim.WalletID,
		SubjectID:      subjectID,
		CustomerID:     customerID,
		IdempotencyKey: claim.ProviderIdempotencyKey,
	}
	if len(claim.ProviderRequest) > 0 {
		if uerr := json.Unmarshal(claim.ProviderRequest, &in); uerr != nil {
			return SetupIntentResponse{}, billing.ErrInternal("decode the persisted setup request", uerr)
		}
	} else {
		body, merr := json.Marshal(in)
		if merr != nil {
			return SetupIntentResponse{}, billing.ErrInternal("encode the setup request", merr)
		}
		if perr := s.paymentMethods.PersistSetupRequest(ctx, subjectID, key, body,
			sentKeyFor(provider, in.IdempotencyKey)); perr != nil {
			return SetupIntentResponse{}, perr
		}
	}
	// A retry after an ambiguous create first asks the provider for a setup
	// carrying our operation tag and adopts it, before presenting anything.
	if claim.Attempts > 0 {
		if lookup, ok := provider.(setupLookup); ok {
			found, ok, lerr := lookup.LookupSetup(ctx, customerID, claim.ProviderIdempotencyKey)
			if lerr != nil {
				return SetupIntentResponse{}, lerr
			}
			if ok && found.ID != "" {
				if serr := s.paymentMethods.StampSetupIntent(ctx, subjectID, key, found.ID); serr != nil {
					return SetupIntentResponse{}, serr
				}
				return SetupIntentResponse{SetupIntentID: found.ID, ClientSecret: found.ClientSecret, CustomerID: found.CustomerID,
					Provider: string(provider.Name()), Replayed: true}, nil
			}
		}
	}
	// The attempt is counted BEFORE the call, so a crash mid-call counts.
	if _, aerr := s.paymentMethods.RecordSetupAttempt(ctx, subjectID, key); aerr != nil {
		return SetupIntentResponse{}, aerr
	}
	si, err := provider.CreateSetupIntent(ctx, in)
	if err != nil {
		return SetupIntentResponse{}, err
	}
	if serr := s.paymentMethods.StampSetupIntent(ctx, subjectID, key, si.ID); serr != nil {
		log.Warn().Err(serr).Str("billing_subject_id", subjectID).
			Msg("could not record the setup intent id; a replay will re-present the idempotency key")
	}
	return SetupIntentResponse{SetupIntentID: si.ID, ClientSecret: si.ClientSecret, CustomerID: si.CustomerID,
		Provider: string(provider.Name()), Replayed: replayed}, nil
}

// setupLookup is the optional adapter surface for a provider that can list a
// customer's setups (consents) and recognise ours by the operation tag it wrote
// (plan §5.5). A provider without it re-presents the persisted body.
type setupLookup interface {
	LookupSetup(ctx context.Context, customerID, idempotencyKey string) (billing.SetupIntent, bool, error)
}

// ListPaymentMethods answers from the providers, reconciling the projection on
// the way — PER (provider, customer) (plan §5.8). A wallet with no customer at
// any provider has no cards and asks nobody.
//
// Each configured provider that holds a customer for the wallet is asked in
// turn, and the snapshot handed to the store is filtered to THAT provider's
// cards, so a provider whose listing fails (or is unavailable) leaves ITS cards
// exactly as they were while the other provider's listing still reconciles. The
// failure is returned if any bound provider could not be read. The response
// cannot claim a complete, current listing while one provider is unavailable.
func (s *Service) ListPaymentMethods(ctx context.Context, subjectID string) ([]billing.PaymentMethod, error) {
	if s.paymentMethods == nil {
		return nil, paymentMethodPortMissing()
	}
	customers, err := s.customersOf(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	if len(customers) == 0 {
		return []billing.PaymentMethod{}, nil
	}
	// The projection's attached set is read BEFORE any provider is asked, and
	// only those rows may be detached by the reconcile below: a card the webhook
	// records while a provider's list is in flight is absent from that list
	// without having been removed, and detaching it would be final. See the
	// store's ReconcilePaymentMethods for the full sequence.
	known, err := s.paymentMethods.ListPaymentMethods(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	var (
		attached  []billing.PaymentMethod
		asked     int
		firstErr  error
		anyFailed bool
	)
	names := make([]billing.ProviderName, 0, len(customers))
	for name := range customers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		customerID := customers[name]
		if customerID == "" {
			continue
		}
		provider, perr := s.providerNamed(name)
		if perr != nil {
			anyFailed = true
			if firstErr == nil {
				firstErr = perr
			}
			log.Warn().Err(perr).Str("billing_subject_id", subjectID).Str("provider", string(name)).
				Msg("skipping a provider's card reconciliation; its cards are left as they were")
			continue
		}
		knownIDs := make([]string, 0, len(known))
		for _, k := range known {
			if k.Provider == name {
				knownIDs = append(knownIDs, k.ProviderPaymentMethodID)
			}
		}
		cards, lerr := provider.ListPaymentMethods(ctx, customerID)
		if lerr != nil {
			anyFailed = true
			if firstErr == nil {
				firstErr = lerr
			}
			log.Warn().Err(lerr).Str("billing_subject_id", subjectID).Str("provider", string(name)).
				Msg("a provider's card listing failed; its cards are left as they were")
			continue
		}
		for i := range cards {
			if err := providerIdentity(provider, &cards[i].Provider, "a saved card"); err != nil {
				return nil, err
			}
		}
		out, rerr := s.paymentMethods.ReconcilePaymentMethods(ctx, subjectID, name, cards, knownIDs, s.now())
		if rerr != nil {
			return nil, rerr
		}
		// ReconcilePaymentMethods returns the wallet's complete cross-provider
		// list after reconciling this provider, not just this provider's cards.
		// Replace the previous snapshot; appending would duplicate other cards.
		attached = out
		asked++
	}
	if anyFailed {
		return nil, firstErr
	}
	if asked == 0 {
		return s.paymentMethods.ListPaymentMethods(ctx, subjectID)
	}
	return attached, nil
}

// SetDefaultPaymentMethod makes one of the subject's cards the default, at the
// provider first (only when ProviderDefaultCard is supported) and here second.
// Airwallex has no provider mirror. A failed local write after a Stripe mirror
// can leave its cosmetic default stale; auto top-up reads only our local row.
func (s *Service) SetDefaultPaymentMethod(ctx context.Context, subjectID, paymentMethodID string) (billing.PaymentMethod, error) {
	if s.paymentMethods == nil {
		return billing.PaymentMethod{}, paymentMethodPortMissing()
	}
	pm, err := s.paymentMethods.ReadPaymentMethod(ctx, subjectID, paymentMethodID)
	if err != nil {
		return billing.PaymentMethod{}, err
	}
	if !pm.Attached() {
		return billing.PaymentMethod{}, billing.ErrSelfServeConflict("payment method " + paymentMethodID + " is detached")
	}
	if err := s.mirrorProviderDefault(ctx, subjectID, pm); err != nil {
		return billing.PaymentMethod{}, err
	}
	return s.paymentMethods.SetDefaultPaymentMethod(ctx, subjectID, paymentMethodID, s.now())
}

// mirrorProviderDefault mirrors OUR default onto the card's provider customer,
// when that provider has a customer-level default at all (MP-13). Tokamak's own
// `payment_methods.is_default` is what the job reads either way.
func (s *Service) mirrorProviderDefault(ctx context.Context, subjectID string, pm billing.PaymentMethod) error {
	provider, err := s.providerNamed(pm.Provider)
	if err != nil {
		return err
	}
	if !provider.Capabilities().ProviderDefaultCard {
		return nil
	}
	customers, err := s.customersOf(ctx, subjectID)
	if err != nil {
		return err
	}
	customerID := customers[pm.Provider]
	if customerID == "" {
		return nil
	}
	return provider.SetCustomerDefaultPaymentMethod(ctx, customerID, pm.ProviderPaymentMethodID)
}

// DetachPaymentMethod removes a card: the rule check first (so a refused detach
// never reaches the provider), then the provider, then the projection — the
// store runs all three under a per-subject card lock and records the detach
// under the wallet lock only AFTER the provider answered, so a refused or failed
// detach leaves both sides as they were and a successful one leaves them
// agreeing, without the wallet's money lock ever being held across the call.
func (s *Service) DetachPaymentMethod(ctx context.Context, subjectID, paymentMethodID string) (billing.DetachResult, error) {
	if s.paymentMethods == nil {
		return billing.DetachResult{}, paymentMethodPortMissing()
	}
	pm, err := s.paymentMethods.ReadPaymentMethod(ctx, subjectID, paymentMethodID)
	if err != nil {
		return billing.DetachResult{}, err
	}
	if !pm.Attached() {
		return billing.DetachResult{Detached: pm}, nil
	}
	// The last-card rule, checked before anything is written or asked. The store
	// re-checks it under the wallet lock and that copy is the authoritative one;
	// this is the early, loud copy that spares the common refusal a transaction.
	if s.autoTopup != nil {
		policy, perr := s.autoTopup.ReadAutoTopup(ctx, subjectID)
		if perr != nil {
			return billing.DetachResult{}, perr
		}
		cards, lerr := s.paymentMethods.ListPaymentMethods(ctx, subjectID)
		if lerr != nil {
			return billing.DetachResult{}, lerr
		}
		if policy.Enabled && len(cards) <= 1 {
			return billing.DetachResult{}, billing.ErrSelfServeConflict(
				"this is the only saved card and auto top-up is enabled; disable auto top-up " +
					"or add another card before removing it")
		}
	}
	// The provider is detached by the store, under its card lock: see the
	// port's contract. Doing it here first meant two racing DELETEs on a
	// two-card wallet both reached the provider and only one reached the
	// projection.
	//
	// The card lock is held across the provider call, and that window is
	// bounded here so a hung provider cannot hold up the customer's next card
	// change indefinitely. It is NOT the wallet row lock: deposits,
	// purchases, authorizations and auto top-up claims on the wallet proceed
	// while the provider answers. The other half of the window is a LOCAL write
	// failing AFTER the provider has detached: the row says attached for a card
	// the provider no longer holds, and the caller sees an error. That state is
	// self-healing — the provider's `payment_method.detached` webhook and the
	// next list read's reconcile both mark the row detached — and it is the
	// right direction to be wrong in: an attached-looking card that cannot be
	// charged fails a charge loudly, where a detached-looking card the provider
	// still held would have charged silently.
	provider, err := s.providerNamed(pm.Provider)
	if err != nil {
		return billing.DetachResult{}, err
	}
	res, err := s.paymentMethods.DetachPaymentMethod(ctx, subjectID, paymentMethodID, s.now(),
		func(ctx context.Context, providerPaymentMethodID string) error {
			ctx, cancel := context.WithTimeout(ctx, providerDetachTimeout)
			defer cancel()
			return provider.DetachPaymentMethod(ctx, providerPaymentMethodID)
		})
	if err != nil {
		return billing.DetachResult{}, err
	}
	if res.PromotedDefault != nil {
		if perr := s.mirrorProviderDefault(ctx, subjectID, *res.PromotedDefault); perr != nil {
			log.Warn().Err(perr).Str("billing_subject_id", subjectID).
				Msg("could not mirror the promoted default card onto the provider customer")
		}
	}
	return res, nil
}

// providerDetachTimeout bounds the provider call the store makes while holding
// the subject's card lock. Ten seconds is several times a healthy detach and a
// small fraction of what a hung transport would otherwise hold that lock for.
const providerDetachTimeout = 10 * time.Second

// providerCustomerReader is the per-provider customer binding read
// (`wallet_provider_customers`, plan §6). Discovered on the concrete store; a
// store that predates the table answers from the wallet's Stripe mirror column.
type providerCustomerReader interface {
	ReadProviderCustomers(ctx context.Context, subjectID string) (map[billing.ProviderName]string, error)
}

// customersOf reads the wallet's bound customers, one per provider, without
// creating any.
func (s *Service) customersOf(ctx context.Context, subjectID string) (map[billing.ProviderName]string, error) {
	if r, ok := s.store.(providerCustomerReader); ok {
		return r.ReadProviderCustomers(ctx, subjectID)
	}
	w, err := s.walletOf(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	out := map[billing.ProviderName]string{}
	if w.StripeCustomerID != "" {
		out[billing.ProviderStripe] = w.StripeCustomerID
	}
	return out, nil
}

// walletOf reads the wallet through the store's wallet reader, which the
// concrete store has and the B3 fakes do not.
func (s *Service) walletOf(ctx context.Context, subjectID string) (billing.Wallet, error) {
	reader, ok := s.store.(interface {
		ReadWallet(context.Context, string) (billing.Wallet, error)
	})
	if !ok {
		return billing.Wallet{}, billing.ErrInternal("the deposit store cannot read wallets", nil)
	}
	return reader.ReadWallet(ctx, subjectID)
}

// handlePaymentMethodEvent is the drain's P2 branch: a setup intent that
// succeeded, or a card that was detached.
//
// Both RE-READ the provider rather than trusting the payload, and both resolve
// the wallet through the customer id we bound — never through metadata. A card
// whose customer is not one of ours is somebody else's product on the same
// account and is recorded as unattributed, exactly as a foreign payment is.
func (s *Service) handlePaymentMethodEvent(
	ctx context.Context, provider billing.PaymentProvider, ev billing.PaymentEvent, class billing.EventClassification,
) error {
	if s.paymentMethods == nil {
		return &billing.ProtocolError{
			Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
			Message: "event " + ev.ProviderEventID + " (" + ev.EventType + ") needs the payment-method " +
				"port, which this store does not implement",
			Rule: "P2-wiring", Alert: billingcontract.AlertPage, Retryable: true,
		}
	}
	// The drain switches on the DOMAIN's action, never on a provider event name
	// (MP-6).
	switch class.PaymentMethodAction {
	case billing.PaymentMethodDetach:
		return s.handlePaymentMethodDetach(ctx, provider, ev, class)
	case billing.PaymentMethodAttach:
	default:
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "event " + ev.ProviderEventID + " (" + ev.EventType + ") is a payment-method event " +
				"with no attach/detach action, which the adapter should have decided",
			Rule: "MP-6", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}

	// attach: re-read the setup, then the card it attached.
	si, err := provider.ReadSetupIntent(ctx, class.SetupIntentID)
	if err != nil {
		return err
	}
	if si.Livemode != provider.Livemode() {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "setup intent " + si.ID + " is livemode=" + boolStr(si.Livemode) +
				" but this process is livemode=" + boolStr(provider.Livemode()),
			Rule: "B3-band", Terminal: true,
		}
	}
	if si.PaymentMethodID == "" || !si.Succeeded() {
		s.metrics.InboxProcessed.WithLabelValues("ignored").Inc()
		return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeIgnored,
			Detail: "setup intent " + si.ID + " reports status " + si.Status + " with no payment method"})
	}
	card, err := provider.ReadPaymentMethod(ctx, si.PaymentMethodID)
	if err != nil {
		return err
	}
	if err := providerIdentity(provider, &card.Provider, "a saved card"); err != nil {
		return err
	}
	customerID := card.CustomerID
	if customerID == "" {
		customerID = si.CustomerID
	}
	if customerID == "" {
		customerID = class.CustomerID
	}
	subjectID, err := s.paymentMethods.ReadSubjectByProviderCustomer(ctx, provider.Name(), customerID)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeWalletNotFound {
			s.metrics.InboxProcessed.WithLabelValues("unattributed").Inc()
			return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeUnattributed,
				Detail: "customer " + customerID + " is not bound to any wallet"})
		}
		return err
	}
	pm, created, err := s.paymentMethods.UpsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
		SubjectID: subjectID, Card: card, MakeDefaultIfFirst: true, Now: s.now(),
	})
	if err != nil {
		return err
	}
	if created && pm.IsDefault && provider.Capabilities().ProviderDefaultCard {
		// Mirror the first card onto the customer so the dashboard agrees with us.
		if perr := provider.SetCustomerDefaultPaymentMethod(ctx, customerID, pm.ProviderPaymentMethodID); perr != nil {
			log.Warn().Err(perr).Str("billing_subject_id", subjectID).
				Msg("could not mirror the first saved card as the provider default")
		}
	}
	s.metrics.InboxProcessed.WithLabelValues("status_recorded").Inc()
	detail := "recorded payment method " + pm.PaymentMethodID
	if !created {
		detail = "payment method " + pm.PaymentMethodID + " was already recorded"
	}
	return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeStatusRecorded, Detail: detail})
}

// handlePaymentMethodDetach marks the card the event names detached.
//
// When the event names the chargeable handle we store (a Stripe `pm_` id, an
// Airwallex consent id) the row is marked directly. When it names an id we do
// NOT store (an Airwallex `mtd_` payment method), the adapter has set
// CustomerID and the affected consents are resolved through the provider — the
// customer is first resolved to OUR wallet through the binding we wrote, each
// consent is re-read, and only one the authoritative read reports gone is
// marked; the event's own claim is never enough (plan §5.3).
func (s *Service) handlePaymentMethodDetach(
	ctx context.Context, provider billing.PaymentProvider, ev billing.PaymentEvent, class billing.EventClassification,
) error {
	if class.PaymentMethodID == "" {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "event " + ev.ProviderEventID + " asks to detach a payment method and names none",
			Rule:    "MP-6", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	pm, found, err := s.paymentMethods.MarkPaymentMethodDetached(ctx, provider.Name(), class.PaymentMethodID, s.now())
	if err != nil {
		return err
	}
	if found {
		s.metrics.InboxProcessed.WithLabelValues("status_recorded").Inc()
		return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeStatusRecorded,
			Detail: "marked payment method " + pm.PaymentMethodID + " detached"})
	}
	resolver, ok := provider.(detachedMethodResolver)
	if !ok || class.CustomerID == "" {
		s.metrics.InboxProcessed.WithLabelValues("unattributed").Inc()
		return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeUnattributed,
			Detail: "payment method " + class.PaymentMethodID + " was never recorded here"})
	}
	// The customer we do not hold is an unattributed event, as today.
	subjectID, err := s.paymentMethods.ReadSubjectByProviderCustomer(ctx, provider.Name(), class.CustomerID)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeWalletNotFound {
			s.metrics.InboxProcessed.WithLabelValues("unattributed").Inc()
			return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeUnattributed,
				Detail: "customer " + class.CustomerID + " is not bound to any wallet"})
		}
		return err
	}
	handles, err := resolver.ChargeableHandlesForDetachedMethod(ctx, class.CustomerID, class.PaymentMethodID)
	if err != nil {
		return err
	}
	var marked []string
	for _, handle := range handles {
		card, rerr := provider.ReadPaymentMethod(ctx, handle)
		if rerr != nil {
			return rerr
		}
		if card.Usable || card.ID != "" {
			// A present but unusable consent (PAUSED/PENDING/REQUIRES_*) stays
			// attached. Only the authoritative gone signal (empty ID, unusable)
			// permits detachment; the event's claim alone is not enough.
			continue
		}
		if _, ok, merr := s.paymentMethods.MarkPaymentMethodDetached(ctx, provider.Name(), handle, s.now()); merr != nil {
			return merr
		} else if ok {
			marked = append(marked, handle)
		}
	}
	if len(marked) == 0 {
		s.metrics.InboxProcessed.WithLabelValues("ignored").Inc()
		return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeIgnored,
			Detail: "no chargeable handle of wallet " + subjectID + " is reported gone for method " + class.PaymentMethodID})
	}
	s.metrics.InboxProcessed.WithLabelValues("status_recorded").Inc()
	return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeStatusRecorded,
		Detail: "marked " + strings.Join(marked, ", ") + " detached"})
}

// detachedMethodResolver is the optional adapter surface for a provider whose
// detach event names an id this service does not store (plan §5.3).
type detachedMethodResolver interface {
	// ChargeableHandlesForDetachedMethod lists the chargeable handles (consents)
	// of a customer that are backed by the named provider payment method.
	ChargeableHandlesForDetachedMethod(ctx context.Context, customerID, paymentMethodID string) ([]string, error)
}
