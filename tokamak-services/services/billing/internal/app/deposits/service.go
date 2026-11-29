package deposits

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Config is the deposit flow's configuration.
type Config struct {
	// ReturnBaseURL is where a Checkout session sends the customer's browser
	// back. Billing owns it; the CLIENT DOES NOT SUPPLY IT.
	//
	// That is a security decision, not an ergonomic one: a client-supplied
	// success/cancel URL on a route that also mints a capability token is an
	// open redirect that leaks the capability in the Referer of whatever page
	// the attacker names. The donor took URLs from its own config for the same
	// reason (`depositReturnURL` builds them from `publicBaseURL`).
	ReturnBaseURL string
	// AppReturnURL, when set, is where the callback leg forwards the browser
	// after it has recorded the outcome. Empty means the callback answers JSON,
	// which is the right default while D1's web UI does not exist yet.
	AppReturnURL string
	// CreditLifetime is how long a purchased grant lot lives (plan §2.3: 365d
	// parity).
	//
	// ZERO takes the 365-day default; a NEGATIVE value means "never expires".
	// Zero cannot mean never, because zero is what an unset environment variable
	// produces and "the operator forgot to configure expiry" must not silently
	// become "these credits are perpetual" — that is a decision, and it should
	// have to be typed.
	CreditLifetime time.Duration
	// RefundWindow is LG-22 R1's unused-refund window (24h at launch).
	RefundWindow time.Duration
	// CallbackTokenTTL bounds the redirect capability.
	CallbackTokenTTL time.Duration
	// CheckoutSessionTTL bounds the hosted session.
	CheckoutSessionTTL time.Duration
	// Currency is the only currency this deployment sells credit in.
	Currency string
	// TerminalGrace is how long the full sweep keeps revisiting a
	// negative-terminal, uncredited deposit in case the payment settles late
	// (see [billing.Deposit.InTerminalGrace]).
	//
	// ZERO takes the 72-hour default; a NEGATIVE value DISABLES the revisit.
	// Zero cannot mean "disabled" for the same reason it cannot elsewhere in this
	// struct: zero is what an unset environment variable produces, and
	// "the operator forgot to configure the window" must not silently become
	// "abandon every late payment".
	TerminalGrace time.Duration
	// BindingSecrets key the HMAC product binding written into the provider's
	// metadata at session creation and verified on a metadata-only recovery
	// ([billing.DepositBinder]).
	//
	// A LIST so a rotation can be deployed in two steps: the first entry mints,
	// every entry verifies. EMPTY is a supported configuration and it disables
	// metadata-only recovery — the deposit surface still works, because
	// resolution through our own unique provider ids does not need a binding, and
	// an event that can only be attributed through metadata is refused instead of
	// credited on the strength of values a foreign caller can write.
	//
	// Rotating the minting secret changes the Stripe request body for NEW
	// sessions, and a Stripe idempotency key is bound to the body — so an
	// in-flight deposit whose session create crashed before it was recorded
	// cannot be re-driven across a rotation. Keep both secrets configured and
	// rotate when the nonterminal queue is quiet.
	BindingSecrets []string

	// CardEntry is the deployment's DEFAULT card-entry surface (P2): the in-page
	// form (`elements`) or the hosted session (`checkout`). A purchase request
	// may name either explicitly. Empty takes `elements`.
	CardEntry billing.CardEntryMode
	// ClientConfigured says whether a browser can actually confirm what the named
	// provider mints: Stripe's Elements need the publishable key, Airwallex's
	// drop-in needs only the environment. Without it an Elements purchase on that
	// provider is refused 503 rather than minting an intent nobody can pay. Nil
	// FAILS CLOSED — no provider is browser-ready — so a composition that forgot
	// it cannot mint intents nobody can confirm (MP-12).
	ClientConfigured func(billing.ProviderName) bool
	// AutoTopupMaxFailures is the consecutive-decline count at which a wallet's
	// auto top-up policy is switched off. Zero takes 2.
	AutoTopupMaxFailures int
}

// withDefaults fills the values that have a safe default and leaves the ones
// that do not — `ReturnBaseURL` has no default, and [New] refuses without it.
func (c Config) withDefaults() Config {
	if c.CreditLifetime == 0 {
		c.CreditLifetime = 365 * 24 * time.Hour
	}
	if c.RefundWindow == 0 {
		c.RefundWindow = 24 * time.Hour
	}
	if c.CallbackTokenTTL == 0 {
		c.CallbackTokenTTL = 48 * time.Hour
	}
	if c.CheckoutSessionTTL == 0 {
		c.CheckoutSessionTTL = time.Hour
	}
	if c.Currency == "" {
		c.Currency = "USD"
	}
	if c.TerminalGrace == 0 {
		c.TerminalGrace = billing.DefaultTerminalGrace
	}
	if c.CardEntry == "" {
		c.CardEntry = billing.CardEntryElements
	}
	// For a Config built in code with the field left unset. The environment
	// path never reaches this branch with a zero: selfServeConfig.validate
	// refuses TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES below 1 at boot, so an
	// operator's explicit value is never coerced here.
	if c.AutoTopupMaxFailures <= 0 {
		c.AutoTopupMaxFailures = 2
	}
	return c
}

// Service is the deposit flow.
type Service struct {
	store billing.DepositStore
	// providers is the registry of configured adapters (MP-1). Every provider
	// call resolves its adapter from the ROW's provider — the deposit's, the
	// dispute's, the refund order's, the card's, the inbox event's — never from
	// a default (MP-4). New purchases go to the registry's default unless a saved
	// card decides otherwise (MP-5).
	providers *billing.ProviderRegistry
	// disputes is B4a's port. It is OPTIONAL at construction and nil when the
	// store does not implement it, which is what keeps B3's own tests — and any
	// deployment on an older schema — able to build the service: a nil port makes
	// a dispute event a recorded refusal rather than a panic.
	disputes billing.DisputeStore
	// refunds is B4b's port, discovered like disputes: nil on a store that
	// predates the refund-order schema, in which case the refund verbs answer a
	// retryable 503 rather than panicking.
	refunds billing.RefundStore
	// paymentMethods, autoTopup and subjectKind are P2's ports, discovered like
	// the two above. Nil leaves the saved-card and auto top-up verbs answering
	// 503 and prices every subject against the `any` fee schedule.
	paymentMethods billing.PaymentMethodStore
	autoTopup      billing.AutoTopupStore
	subjectKind    billing.SubjectKindReader
	cfg            Config
	binder         billing.DepositBinder
	metrics        *Metrics
	now            func() time.Time
}

// New builds the service, refusing a configuration that cannot produce a safe
// checkout.
func New(store billing.DepositStore, providers *billing.ProviderRegistry, cfg Config, metrics *Metrics, now func() time.Time) (*Service, error) {
	if store == nil || providers == nil || providers.Len() == 0 {
		return nil, billing.ErrInternal("the deposit flow needs a store and at least one payment provider", nil)
	}
	cfg = cfg.withDefaults()
	base := strings.TrimRight(strings.TrimSpace(cfg.ReturnBaseURL), "/")
	if base == "" {
		return nil, billing.ErrInternal(
			"TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL is required: a Checkout session needs a "+
				"success and cancel URL, and billing will not take one from the client", nil)
	}
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return nil, billing.ErrInternal("the checkout return base URL must be absolute", nil)
	}
	cfg.ReturnBaseURL = base
	// The app return URL is the browser's destination AFTER the callback — the
	// unauthenticated leg — so it gets the same scheme check as the base URL.
	// A non-http(s) value here would be handed to the browser as a redirect
	// target on every success and cancel callback; it is refused at boot, where
	// the operator who set it is looking, rather than followed at click time.
	// Empty stays allowed: the callback then answers JSON instead of redirecting.
	if app := strings.TrimRight(strings.TrimSpace(cfg.AppReturnURL), "/"); app != "" {
		if !strings.HasPrefix(app, "https://") && !strings.HasPrefix(app, "http://") {
			return nil, billing.ErrInternal("the checkout app return URL must be absolute (http or https)", nil)
		}
		cfg.AppReturnURL = app
	} else {
		cfg.AppReturnURL = ""
	}
	// The callback capability MUST outlive the session it guards. A token that
	// expires while a session is still payable produces a customer who paid and
	// then hit a dead link — the money is fine (the webhook credits it) but the
	// experience is indistinguishable from a lost payment.
	if cfg.CallbackTokenTTL <= cfg.CheckoutSessionTTL {
		return nil, billing.ErrInternal(
			"the checkout callback token TTL must exceed the checkout session TTL", nil)
	}
	if metrics == nil {
		metrics = NewMetrics()
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	// A malformed binding secret is a BOOT failure, not a per-settlement one. A
	// secret too short to rely on is worse than none configured, because the
	// deployment looks protected.
	binder, err := billing.NewDepositBinder(cfg.BindingSecrets)
	if err != nil {
		return nil, err
	}
	if !binder.Enabled() {
		log.Warn().Msg("TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS unset; a provider event that can " +
			"only be attributed through metadata will be REFUSED rather than credited")
	}
	svc := &Service{
		store: store, providers: providers, cfg: cfg,
		binder: binder, metrics: metrics, now: now,
	}
	// B4a's port is discovered rather than injected, for the same reason
	// `depositResolver` is: the dispute methods exist on the one concrete store and
	// have no business on the port a B3 test fake has to implement in full. A fake
	// that omits them yields a service that records dispute events as refusals,
	// which is the correct degraded behaviour and not a crash.
	if ds, ok := store.(billing.DisputeStore); ok {
		svc.disputes = ds
	} else {
		log.Warn().Msg("the deposit store does not implement the dispute port; " +
			"dispute and dashboard-refund events will be recorded and refused")
	}
	// Plan §5.7's watermark port is discovered the same way. Without it the
	// discovery pass is a silent no-op, so the absence is SAID at boot: a binary
	// upgraded ahead of its store would otherwise run with lost dispute webhooks
	// undiscovered and no signal beyond an absent metric.
	if _, ok := store.(billing.DisputeDiscoveryStore); !ok {
		log.Warn().Msg("the deposit store does not implement the dispute discovery port; " +
			"the dispute discovery pass (plan §5.7) is disabled")
	}
	// B4b's port is discovered the same way and for the same reason. A store
	// without it yields a service whose refund verbs answer 503 refundPortMissing
	// — a deploy-ordering statement, not a crash.
	if rs, ok := store.(billing.RefundStore); ok {
		svc.refunds = rs
	} else {
		log.Warn().Msg("the deposit store does not implement the refund-order port; " +
			"the admin refund verb will answer 503 until the B4b schema is deployed")
	}
	svc.paymentMethods, _ = store.(billing.PaymentMethodStore)
	svc.autoTopup, _ = store.(billing.AutoTopupStore)
	svc.subjectKind, _ = store.(billing.SubjectKindReader)
	if svc.paymentMethods == nil || svc.autoTopup == nil {
		log.Warn().Msg("the deposit store does not implement the saved-card / auto top-up ports; " +
			"those verbs will answer 503 and the auto top-up job will not run")
	}
	return svc, nil
}

// CreateRequest is one deposit request.
type CreateRequest struct {
	SubjectID string
	// ClientOpKey is REQUIRED (plan §5 B3). A purchase endpoint without a
	// mandatory client key cannot distinguish a retry from a second purchase, so
	// a network blip becomes a double charge.
	ClientOpKey string
	// ReviewedQuoteID is optional for compatibility with existing clients.
	ReviewedQuoteID string
	// Amount is the credit the customer buys, as a decimal string. It must be
	// cent-aligned (plan D4) and inside the schedule's bounds.
	Amount   string
	Currency string

	// Mode names the card-entry surface (`elements` | `checkout`); empty takes
	// the deployment default (P2).
	Mode string
	// PaymentMethodID is a saved card's PROVIDER id. Elements mode only: the
	// intent is confirmed against it in the create call.
	PaymentMethodID string
	// SavePaymentMethod asks the provider to keep the card the customer enters,
	// for the auto top-up job.
	SavePaymentMethod bool
	// PrincipalEmail comes from the delegation claims and is passed to the
	// customer create so Stripe's receipts reach the customer. It is the ONLY
	// principal field the customer carries: the customer body is bound to its
	// idempotency key and persisted with the deposit (see bindCustomer), so a
	// field here has to be stored and re-presented on every re-drive. A name was
	// declared beside the email for a while and never threaded through — a
	// receipt reaches its reader by the address alone — so it is gone rather
	// than left promising a customer name Stripe never received.
	PrincipalEmail string

	// Kind is set ONLY by the auto top-up job (DepositKindAutoTopup). The HTTP
	// layer never sets it; a customer request derives its kind from Mode.
	Kind billing.DepositKind
	// Provider is set ONLY by the auto top-up job, from the default card's
	// provider. A customer request never names one (reading C of the plan is
	// deferred): the SERVICE decides — the saved card's provider when one is
	// named, the deployment default otherwise (MP-5).
	Provider billing.ProviderName
	// OffSession marks the job's charge: no customer present, so a challenge is a
	// decline.
	OffSession bool
}

// CreateResponse is what the endpoint answers.
type CreateResponse struct {
	DepositID string `json:"deposit_id"`
	Status    string `json:"status"`
	// Provider names the adapter this purchase was created on (MP-11). The
	// browser picks its payment adapter from THIS field, never from the config's
	// default: the default can change between the config read and the purchase,
	// and a saved card decides the provider on its own.
	Provider    string `json:"provider"`
	CheckoutURL string `json:"checkout_url"`
	// HostedLaunch is populated for a hosted purchase on a provider whose page
	// the BROWSER launches (no server-minted URL); CheckoutURL is then empty.
	HostedLaunch *billing.HostedLaunch `json:"hosted_launch,omitempty"`
	SessionID    string                `json:"checkout_session_id"`
	Quote        quoteDTO              `json:"quote"`
	Replayed     bool                  `json:"replayed"`
	ExpiresAt    *time.Time            `json:"checkout_expires_at,omitempty"`
	// CallbackToken is returned exactly once, on the FIRST create only. A replay
	// cannot return it because only its hash was stored — which is the whole
	// point of storing a hash.
	CallbackToken string `json:"callback_token,omitempty"`

	// The P2 fields. DepositKind is always present; the rest are populated for an
	// intent-anchored deposit and empty for a Checkout one.
	DepositKind     string `json:"deposit_kind"`
	PaymentIntentID string `json:"payment_intent_id"`
	// ClientSecret is what the browser hands Stripe.js to confirm the intent. It
	// IS replayed (unlike the callback token): it is a capability to PAY this one
	// deposit, not to spend or to read anything.
	ClientSecret string `json:"client_secret,omitempty"`
	// RequiresAction is true when the customer has to complete a challenge (3DS)
	// before the payment can settle.
	RequiresAction bool `json:"requires_action"`
	// FailureCode / FailureMessage are the provider's decline, when a confirmed
	// intent was refused. The deposit is FAILED and a new purchase needs a new key.
	FailureCode    string `json:"failure_code,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`
}

type quoteDTO struct {
	FeeScheduleID string `json:"fee_schedule_id"`
	Currency      string `json:"currency"`
	// The decimal-string forms are what a client renders. The minor-unit
	// integers travel beside them because they are what the provider actually
	// charged, and a client reconciling against a Stripe receipt needs the
	// integer rather than a decimal it has to re-round.
	Principal      string `json:"principal"`
	Fee            string `json:"fee"`
	Tax            string `json:"tax"`
	Gross          string `json:"gross"`
	PrincipalMinor int64  `json:"principal_minor"`
	FeeMinor       int64  `json:"fee_minor"`
	TaxMinor       int64  `json:"tax_minor"`
	GrossMinor     int64  `json:"gross_minor"`
}

// Create runs the whole purchase flow of plan §4.5.
//
// The ORDER is the design, and every step is durable before the next one can
// have an external effect:
//
//  1. price the purchase against the effective fee schedule (a refusal here
//     has cost nothing);
//  2. claim the client key AND write the deposit CREATED with its immutable
//     quote, in one transaction — the donor's PENDING-before-provider, with
//     the client-idempotency claim folded into the same transaction so a lost
//     claim cannot leave an orphan deposit;
//  3. bind the wallet's Stripe customer, serialized per wallet, under the
//     deterministic key;
//  4. create the hosted Checkout session under a deposit-derived idempotency
//     key;
//  5. advance to CHECKOUT_CREATED and store the response.
//
// A crash anywhere from (2) on leaves a durable deposit the reconcile sweep will
// finish. A crash between (2) and (4) leaves a CREATED deposit with no session —
// which the donor could never recover from, because its scanner skipped rows
// with a blank external id and its webhook resolved by external id, so the row
// stayed PENDING forever (its own comment: "or forever, if the transaction had no
// externalId yet"). Here the sweep visits every nonterminal deposit regardless of
// whether it has a session, and a retry with the same client key re-drives step
// (4) against the same Stripe idempotency key.
func (s *Service) Create(ctx context.Context, req CreateRequest) (CreateResponse, error) {
	if err := billing.ValidateSubjectID(req.SubjectID); err != nil {
		return CreateResponse{}, err
	}
	key := strings.TrimSpace(req.ClientOpKey)
	if key == "" {
		return CreateResponse{}, billing.ErrInvalidRequest(
			"client_operation_key is required: without it a retried request is indistinguishable from a second purchase")
	}
	if len(key) > 255 {
		return CreateResponse{}, billing.ErrInvalidRequest("client_operation_key must be at most 255 characters")
	}
	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = s.cfg.Currency
	}
	if currency != s.cfg.Currency {
		return CreateResponse{}, billing.ErrInvalidRequest(
			"this deployment sells credit in " + s.cfg.Currency + " only")
	}

	now := s.now()
	kind, providerCardID, provider, err := s.resolveKind(ctx, req)
	if err != nil {
		return CreateResponse{}, err
	}
	// resolveKind answers with the PROVIDER'S id for the card the request named,
	// whichever identifier the caller used, and with the ADAPTER the purchase is
	// created on (MP-5). Everything downstream — the persisted request body, the
	// create — speaks to that provider, and its name is persisted on the deposit
	// at claim time so every later step reads it from the row.
	req.PaymentMethodID = providerCardID
	schedule, principalMinor, quote, err := s.quoteFor(ctx, req.SubjectID, currency, req.Amount, now)
	if err != nil {
		return CreateResponse{}, err
	}
	if kind.AnchoredOnPaymentIntent() {
		return s.createIntentDeposit(ctx, req, provider, kind, key, currency, schedule, principalMinor, quote, now)
	}

	token, tokenHash, err := billing.NewCapabilityToken()
	if err != nil {
		return CreateResponse{}, err
	}
	tokenExpires := now.Add(s.cfg.CallbackTokenTTL)
	depositID := uuid.NewString()

	// The provider request is built HERE, before the claim, and persisted with
	// it. Everything in it is either fixed by the quote or derived from this
	// instant's configuration — the session expiry, the return URLs, the product
	// binding tag — and every one of those would differ on a later retry. Since a
	// Stripe idempotency key is bound to the request BODY, a recomputed body is a
	// rejected retry, and the rejection lands in the one case the key exists for:
	// the first create succeeded and its response was lost.
	//
	// The customer id is the single field filled at call time; see
	// [Service.startCheckout] for why that one is safe.
	checkout := billing.CreateCheckoutInput{
		DepositID:      depositID,
		SubjectID:      req.SubjectID,
		GrossMinor:     quote.GrossMinor,
		Currency:       quote.Currency,
		PrincipalMinor: quote.PrincipalMinor,
		FeeMinor:       quote.FeeMinor,
		Description:    checkoutDescription,
		SuccessURL:     s.successURLFor(provider.Capabilities(), depositID),
		CancelURL:      s.cancelURL(depositID),
		IdempotencyKey: billing.CheckoutIdempotencyKey(depositID),
		Binding: s.binder.Sign(billing.DepositBinding{
			DepositID:    depositID,
			SubjectID:    req.SubjectID,
			GrossMinor:   quote.GrossMinor,
			QuoteVersion: quote.ScheduleID,
		}),
		ExpiresAt:     now.Add(s.cfg.CheckoutSessionTTL),
		CustomerEmail: strings.TrimSpace(req.PrincipalEmail),
	}
	rawCheckout, err := json.Marshal(checkout)
	if err != nil {
		return CreateResponse{}, billing.ErrInternal("encode the provider request", err)
	}

	claim := billing.CreatePurchaseCommand{
		SubjectID:                  req.SubjectID,
		ClientOpKey:                key,
		RequestHash:                billing.HashPurchaseRequest(currency, principalMinor),
		DepositID:                  depositID,
		Provider:                   provider.Name(),
		ProviderIdempotencyKey:     billing.CheckoutIdempotencyKey(depositID),
		ProviderIdempotencyKeySent: sentKeyFor(provider, billing.CheckoutIdempotencyKey(depositID)),
		ProviderRequest:            rawCheckout,
		Kind:                       billing.DepositKindCheckout,
		Quote:                      quote,
		ReviewedQuoteID:            req.ReviewedQuoteID,
		Livemode:                   provider.Livemode(),
		CreditExpiresAt:            s.creditExpiry(now),
		CreditRefundableUntil:      ptrTime(now.Add(s.cfg.RefundWindow)),
		CallbackTokenHash:          tokenHash,
		CallbackTokenExpires:       &tokenExpires,
		Now:                        now,
	}
	claimed, err := s.store.CreatePurchase(ctx, claim)
	if err != nil {
		return CreateResponse{}, err
	}

	if claimed.Replayed {
		// A replay answers from the STORED response, never from a fresh provider
		// call. Two live sessions for one deposit is two chances to pay, and the
		// second one would carry an amount_total the settlement check has no
		// reason to trust more than the first.
		return s.replayResponse(ctx, claimed)
	}

	hosted, err := s.startCheckout(ctx, claimed)
	if err != nil {
		// The deposit stays CREATED and durable. The sweep will re-drive it, and
		// a client retry with the same key re-drives it immediately — both
		// against the same provider idempotency key AND the same persisted
		// request body, so neither can produce a second session.
		return CreateResponse{}, err
	}

	out := hostedCreateResponse(claimed.Deposit, hosted, quoteToDTO(quote, schedule.MinorUnitScale))
	out.CallbackToken = token

	// The stored response deliberately OMITS the callback token: only its hash
	// was ever persisted, so a replay cannot hand it out again. That is the
	// donor's "plaintext returned exactly once" property, and it is what makes a
	// database dump not a bag of live capabilities.
	stored := out
	stored.CallbackToken = ""
	body, merr := json.Marshal(stored) //nolint:gosec // G117: the callback token is blanked above; only the single-intent client_secret needed for replay is stored
	if merr != nil {
		return CreateResponse{}, billing.ErrInternal("encode purchase response", merr)
	}
	if serr := s.store.StampPurchaseResponse(ctx, claimed.Operation.ID, body); serr != nil {
		// Non-fatal: the session exists and the customer can pay. A missing
		// stored response only degrades the REPLAY path, which falls back to
		// re-reading the deposit.
		log.Warn().Err(serr).Str("deposit_id", depositID).
			Msg("could not store the purchase response; a replay will be answered from the deposit row")
	}
	return out, nil
}

// hostedCreateResponse renders the answer for a hosted-page deposit. A
// server-minted URL travels as `checkout_url`; a browser-launched page travels
// as `hosted_launch` (MP-11).
func hostedCreateResponse(dep billing.Deposit, hosted billing.HostedPayment, quote quoteDTO) CreateResponse {
	out := CreateResponse{
		DepositID:       dep.DepositID,
		Status:          string(billing.PaymentCheckoutCreated),
		Provider:        string(dep.Provider),
		CheckoutURL:     hosted.Launch.URL,
		SessionID:       hosted.SessionID,
		PaymentIntentID: hosted.PaymentIntentID,
		Quote:           quote,
		DepositKind:     string(billing.DepositKindCheckout),
	}
	if hosted.Launch.BrowserLaunched() {
		launch := hosted.Launch
		out.HostedLaunch = &launch
		// The client secret is a capability to PAY this one deposit and nothing
		// else, so it travels in the response exactly as the Elements client
		// secret does.
		out.ClientSecret = launch.ClientSecret
	}
	if !hosted.ExpiresAt.IsZero() {
		e := hosted.ExpiresAt
		out.ExpiresAt = &e
	}
	return out
}

// checkoutDescription is the line item the customer sees. It is a constant
// because it is part of the request BODY: a configurable one would change under
// a running deployment and break the idempotency of every in-flight re-drive.
const checkoutDescription = "Tokamak API credit"

// startCheckout binds the customer and creates the session from the PERSISTED
// request.
//
// Nothing about the body is recomputed here, and that is the fix rather than a
// style choice: a Stripe idempotency key is bound to the body, so the previous
// version — which recomputed `expires_at` from the current clock — sent a
// different body on every retry and was rejected with `idempotency_key_in_use`.
// The rejection landed exactly in the ambiguous-success case (the first create
// worked and its response was lost), which is the one case a retry cannot
// resolve on its own. Persisting the body also makes a re-drive independent of
// configuration and of secrets: changing the return base URL or rotating the
// binding secret cannot strand a deposit that is already in flight.
//
// The CUSTOMER ID is the one field resolved at call time, because it cannot be
// persisted before the first call — it is created by the closure below, under
// its own deterministic key, inside this same call. It is safe, and the argument
// is exhaustive rather than hopeful: the customer create precedes the session
// create, so either (a) the first attempt bound a customer, and every re-drive
// reads that same bound id, or (b) it did not, in which case the session create
// never ran and the idempotency key is unused, so whatever id this attempt binds
// is a first use. There is no third case where a session exists under the key
// with a different customer.
func (s *Service) startCheckout(ctx context.Context, claimed billing.PurchaseResult) (billing.HostedPayment, error) {
	dep := claimed.Deposit
	provider, err := s.providerFor(dep)
	if err != nil {
		return billing.HostedPayment{}, err
	}
	in, ierr := persistedCheckoutInput(claimed.Operation)
	if ierr != nil {
		return billing.HostedPayment{}, ierr
	}
	// Step 3. Serialized per wallet, deterministic key, bind-once.
	customerID, err := s.bindCustomer(ctx, provider, dep.SubjectID, dep.WalletID, in.CustomerEmail)
	if err != nil {
		return billing.HostedPayment{}, err
	}

	in.CustomerID = customerID
	hosted, err := provider.CreateHostedPayment(ctx, in)
	if err != nil {
		return billing.HostedPayment{}, err
	}

	// The provider's own view of the payment is checked against the quote before
	// it is recorded. One whose amount or livemode disagrees with what we asked
	// for is one we must not hand to a customer — and the check is cheap here,
	// where the alternative is discovering it at settlement, after the money
	// moved.
	if hosted.AmountTotal != dep.Quote.GrossMinor ||
		!strings.EqualFold(hosted.Currency, dep.Quote.Currency) ||
		hosted.Livemode != dep.Livemode ||
		(hosted.Provider != "" && hosted.Provider != dep.Provider) {
		return billing.HostedPayment{}, billing.ErrInternal(
			"the provider created a hosted payment that disagrees with the quote for deposit "+
				dep.DepositID, nil)
	}
	if hosted.SessionID == "" && hosted.PaymentIntentID == "" {
		return billing.HostedPayment{}, billing.ErrInternal(
			"the provider created a hosted payment with no session and no intent id for deposit "+
				dep.DepositID, nil)
	}
	// THE LAUNCH IS CHECKED AGAINST THE ANCHOR before either is recorded or handed
	// to a browser (plan §5.2). A hosted-session provider mints a URL for the
	// session the deposit binds; a browser-launched provider hands back the intent
	// id and client secret for the intent the deposit binds. A launch that names
	// another object — or names none — would send the customer to pay for
	// something this deposit cannot be credited from.
	if lerr := hostedLaunchAgrees(provider.Capabilities(), hosted); lerr != nil {
		return billing.HostedPayment{}, billing.ErrInternal(
			"the provider created a hosted payment whose browser launch disagrees with its anchor for deposit "+
				dep.DepositID+": "+lerr.Error(), nil)
	}

	if _, err := s.store.AdvanceDeposit(ctx, billing.AdvanceDepositCommand{
		DepositID:          dep.DepositID,
		To:                 billing.PaymentCheckoutCreated,
		ProviderCustomerID: customerID,
		ProviderSessionID:  hosted.SessionID,
		ProviderPaymentID:  hosted.PaymentIntentID,
		Now:                s.now(),
	}); err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeDepositTerminal {
			// The webhook beat us: the customer paid before this call finished
			// recording the session. The transition is refused because it would
			// regress a higher status, and that refusal is the CORRECT outcome —
			// nothing is lost, since the session id is stamped by the settlement
			// path too. Logged rather than returned.
			log.Info().Str("deposit_id", dep.DepositID).
				Msg("checkout session recorded after the payment already advanced the deposit")
			return hosted, nil
		}
		return billing.HostedPayment{}, err
	}
	return hosted, nil
}

// hostedLaunchAgrees is the launch-shape rule: exactly the shape the provider's
// capabilities promise, naming the object the deposit anchors on.
func hostedLaunchAgrees(caps billing.ProviderCapabilities, hosted billing.HostedPayment) error {
	l := hosted.Launch
	if caps.ServerMintedCheckoutURL {
		if strings.TrimSpace(l.URL) == "" {
			return errors.New("no checkout URL")
		}
		if l.IntentID != "" || l.ClientSecret != "" {
			return errors.New("a server-minted checkout also carries a browser launch")
		}
		if hosted.SessionID == "" {
			return errors.New("a server-minted checkout with no session id")
		}
		// The URL is accepted only with the adapter's word on WHICH session it
		// was read off, and that must be the session the deposit binds.
		if l.ForSessionID != hosted.SessionID {
			return errors.New("the checkout URL was minted for session " + l.ForSessionID + " but the payment is session " + hosted.SessionID)
		}
		return nil
	}
	if strings.TrimSpace(l.URL) != "" {
		return errors.New("a browser-launched provider returned a URL")
	}
	if l.IntentID == "" || l.ClientSecret == "" {
		return errors.New("a browser launch needs the intent id and its client secret")
	}
	if l.IntentID != hosted.PaymentIntentID {
		return errors.New("the launch names intent " + l.IntentID + " but the payment is " + hosted.PaymentIntentID)
	}
	return nil
}

// providerFor resolves the adapter a deposit's provider objects live at (MP-4).
// A row whose provider is not configured is a recorded refusal, never a
// fallback.
func (s *Service) providerFor(dep billing.Deposit) (billing.PaymentProvider, error) {
	return s.providers.Get(dep.Provider)
}

// providerNamed resolves an adapter by name, for rows that carry the name
// directly (a card, a dispute, an inbox event).
func (s *Service) providerNamed(name billing.ProviderName) (billing.PaymentProvider, error) {
	return s.providers.Get(name)
}

// defaultProvider is where a purchase that names no saved card goes (MP-5).
func (s *Service) defaultProvider() (billing.PaymentProvider, error) {
	return s.providers.Default()
}

// Providers exposes the registry, for the HTTP layer's config route and the
// webhook mounting.
func (s *Service) Providers() *billing.ProviderRegistry { return s.providers }

// bindCustomer binds the wallet's Stripe customer, creating it once under the
// deterministic key.
//
// The provider call happens INSIDE the store's advisory lock, which is why the
// store takes a closure rather than returning a "you should create one now"
// boolean — that shape would put the check and the create in different critical
// sections and reintroduce the donor's race.
//
// `email` is the one the deposit PERSISTED, not the one the current request
// carries: the customer body is bound to its idempotency key, so a re-drive after
// a crash between the provider's create and our bind has to present the same
// body the first attempt did.
func (s *Service) bindCustomer(ctx context.Context, provider billing.PaymentProvider, subjectID, walletID, email string) (string, error) {
	in := billing.CreateCustomerInput{
		WalletID:       walletID,
		SubjectID:      subjectID,
		Email:          email,
		IdempotencyKey: billing.CustomerIdempotencyKey(walletID),
	}
	// The request material is persisted with the binding BEFORE the call (MP-10,
	// plan §5.5), so an ambiguous result has something to recover from.
	body, merr := json.Marshal(in)
	if merr != nil {
		return "", billing.ErrInternal("encode the customer request", merr)
	}
	bind := billing.CustomerBinding{
		Create: func(ctx context.Context, persisted []byte) (string, error) {
			// The store hands back the bytes the FIRST attempt persisted; a retry
			// presents exactly those under the same key, never a rebuilt body (an
			// email that changed in between would otherwise turn a replay into a
			// key-reuse refusal, or a second customer).
			request, err := replayCustomerRequest(in, persisted)
			if err != nil {
				return "", err
			}
			return provider.CreateCustomer(ctx, request)
		},
		Request:            body,
		IdempotencyKey:     in.IdempotencyKey,
		IdempotencyKeySent: sentKeyFor(provider, in.IdempotencyKey),
		Policy:             provider.IdempotencyPolicy(),
	}
	if lookup, ok := provider.(customerLookup); ok {
		bind.Lookup = func(ctx context.Context) (string, bool, error) {
			return lookup.LookupCustomer(ctx, walletID)
		}
	}
	customerID, created, err := s.store.EnsureProviderCustomer(ctx, subjectID, provider.Name(), bind)
	if err != nil {
		return "", err
	}
	if created {
		log.Info().Str("wallet_id", walletID).Str("provider", string(provider.Name())).
			Str("provider_customer_id", customerID).
			Bool("with_email", email != "").
			Msg("bound wallet to a new provider customer")
	}
	return customerID, nil
}

// replayCustomerRequest is the request a retry presents: the persisted body,
// WHOLE, when there is one. It is decoded into a zero value rather than over the
// current request, so a field the first body omitted (an empty `Email`) does not
// keep the value the retrying request now carries — that would present a
// different body under the original key. The key itself is not body; when the
// persisted row predates its storage the current (deterministic) key stands in.
func replayCustomerRequest(in billing.CreateCustomerInput, persisted []byte) (billing.CreateCustomerInput, error) {
	if len(persisted) == 0 {
		return in, nil
	}
	var request billing.CreateCustomerInput
	if err := json.Unmarshal(persisted, &request); err != nil {
		return billing.CreateCustomerInput{}, billing.ErrInternal("decode the persisted customer request", err)
	}
	if request.IdempotencyKey == "" {
		request.IdempotencyKey = in.IdempotencyKey
	}
	return request, nil
}

// customerLookup is the optional adapter surface for a provider that can list
// customers by our merchant customer id (plan §5.5): a retry after an ambiguous
// create asks it before presenting anything. A provider without it re-presents
// the persisted body under the same key.
type customerLookup interface {
	LookupCustomer(ctx context.Context, walletID string) (customerID string, found bool, err error)
}

// quoteFor prices a purchase against the schedule that applies to the SUBJECT.
//
// The tier (P2) is decided here and nowhere else: a personal account is priced
// against the `personal` schedule when finance has inserted one, and against the
// launch `any` schedule otherwise. The credits surface asks the same question
// through the same reader, so what it publishes is what this prices against.
func (s *Service) quoteFor(
	ctx context.Context, subjectID, currency, rawAmount string, now time.Time,
) (billing.FeeSchedule, int64, billing.FeeQuote, error) {
	schedule, err := s.store.ActiveFeeSchedule(ctx, currency, now, s.subjectIsPersonal(ctx, subjectID))
	if err != nil {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, err
	}
	amount, err := money.Parse(strings.TrimSpace(rawAmount))
	if err != nil {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, billing.ErrInvalidRequest("amount: " + err.Error())
	}
	if !amount.IsPositive() {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, billing.ErrInvalidRequest("amount must be positive")
	}
	// Cent alignment is checked HERE, at the boundary, so the refusal names the
	// rule. Deferring it to the minor-unit bridge would produce the same refusal
	// from three stack frames deeper with no reference to D4.
	if !money.IsMinorAligned(amount, schedule.MinorUnitScale) {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, &billing.ProtocolError{
			Code: billing.CodeAmountNotCentAligned, Status: http.StatusUnprocessableEntity,
			Message: "amount must be aligned to " + currency + "'s minor unit (whole cents for USD)",
			Rule:    "D4", Alert: billingcontract.AlertNone, NoStore: true,
		}
	}
	principalMinor, err := money.ToMinorExact(amount, schedule.MinorUnitScale)
	if err != nil {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, billing.ErrInvalidRequest("amount: " + err.Error())
	}
	quote, err := schedule.Quote(principalMinor, now)
	if err != nil {
		return billing.FeeSchedule{}, 0, billing.FeeQuote{}, err
	}
	return schedule, principalMinor, quote, nil
}

// subjectIsPersonal answers the fee tier's question. A store that cannot answer,
// or a read that fails, prices against `any` — the pre-P2 behaviour — and says
// so in the log rather than refusing a purchase over a pricing preference.
func (s *Service) subjectIsPersonal(ctx context.Context, subjectID string) bool {
	if s.subjectKind == nil {
		return false
	}
	personal, err := s.subjectKind.SubjectIsPersonal(ctx, subjectID)
	if err != nil {
		log.Warn().Err(err).Str("billing_subject_id", subjectID).
			Msg("could not read the subject's kind; pricing against the 'any' fee schedule")
		return false
	}
	return personal
}

// replayResponse answers a retried request.
func (s *Service) replayResponse(ctx context.Context, claimed billing.PurchaseResult) (CreateResponse, error) {
	if len(claimed.Operation.Response) > 0 {
		var out CreateResponse
		if err := json.Unmarshal(claimed.Operation.Response, &out); err == nil {
			out.Replayed = true
			// Stored responses predate the field; the row is the authority (plan §7).
			out.Provider = string(claimed.Deposit.Provider)
			return out, nil
		}
		// A stored response we cannot decode is a bug in a past version of this
		// code, not a reason to fail the customer's retry. Fall through to the
		// row-derived answer.
		log.Warn().Str("deposit_id", claimed.Deposit.DepositID).
			Msg("stored purchase response could not be decoded; answering from the deposit row")
	}
	// No stored response: the first attempt crashed between the claim and the
	// provider call, or the stamp failed. Re-drive the checkout under the SAME
	// Stripe idempotency key, which is why the key was persisted before the
	// provider was ever contacted.
	dep := claimed.Deposit
	if !dep.HasProviderObject() && dep.PaymentStatus == billing.PaymentCreated {
		// Same gate as the sweep's re-drive: past the provider's idempotency
		// retention the persisted key no longer replays, so a "retry" would be an
		// unconditional create and could produce a second payable session for one
		// deposit. A client retrying a day-old key gets the refusal rather than a
		// second checkout URL.
		if err := s.redriveAllowed(ctx, dep); err != nil {
			return CreateResponse{}, err
		}
		if dep.Kind.AnchoredOnPaymentIntent() {
			pi, updated, err := s.startPaymentIntent(ctx, claimed)
			if err != nil {
				return CreateResponse{}, err
			}
			out := intentCreateResponse(updated, pi, minorScaleOf(dep.Quote))
			out.Replayed = true
			return out, nil
		}
		hosted, err := s.startCheckout(ctx, claimed)
		if err != nil {
			return CreateResponse{}, err
		}
		out := hostedCreateResponse(dep, hosted, quoteToDTO(dep.Quote, minorScaleOf(dep.Quote)))
		out.Replayed = true
		return out, nil
	}
	return CreateResponse{
		DepositID:       dep.DepositID,
		Status:          string(dep.PaymentStatus),
		Provider:        string(dep.Provider),
		SessionID:       dep.ProviderSessionID,
		PaymentIntentID: dep.ProviderPaymentID,
		Quote:           quoteToDTO(dep.Quote, minorScaleOf(dep.Quote)),
		Replayed:        true,
		DepositKind:     string(dep.Kind),
		FailureCode:     dep.FailureCode,
		FailureMessage:  dep.FailureMessage,
	}, nil
}

// successURL is where Stripe sends a customer who completed the checkout.
//
// It carries `{CHECKOUT_SESSION_ID}`, which Stripe substitutes, and it
// deliberately does NOT carry the capability token. The reason is a hard
// constraint rather than a preference: a Stripe idempotency key is bound to the
// request BODY, so a retried session create whose `success_url` differs by even
// one character is rejected outright. A freshly minted random token in the URL
// would make every re-drive of a crashed create fail with an idempotency error
// — the exact recovery path the persisted key exists to enable.
//
// So the redirect leg has TWO accepted credentials, and the callback verifies
// whichever arrives (see the handler):
//
//   - the PROVIDER-issued one: `session_id`, which Stripe substitutes here. It
//     is ~60 characters of provider entropy, bound to this deposit through the
//     UNIQUE `stripe_checkout_session_id` column, and known only to Stripe and
//     the customer who paid.
//   - the SERVICE-issued one: the capability token, returned exactly once from
//     the create call for a client that would rather run its own redirect flow.
//
// Both are time-bounded by the same `callback_token_expires_at`, and neither is
// enumerable. Accepting two is not a weakening: each alone is sufficient
// evidence of "you were sent here by the checkout we created", and requiring
// both would break whichever flow the client did not choose.
func (s *Service) successURL(depositID string) string {
	return s.successURLFor(billing.ProviderCapabilities{HostedSessions: true}, depositID)
}

// successURLFor is the provider-aware form: the `{CHECKOUT_SESSION_ID}` query is
// Stripe's substitution syntax and travels only to a provider with hosted
// sessions. A provider without them (Airwallex) receives the bare, tokenless
// callback as its intent `return_url` (plan §5.2). The callback then has no
// credential it can verify for that provider — Airwallex appends the intent id
// on return under a parameter name that is plan §10 Q3, still open — so it
// REFUSES such a return (invalid capability), never accepts it; the customer
// app's own hosted launch uses its own return URL and never reaches this route.
func (s *Service) successURLFor(caps billing.ProviderCapabilities, depositID string) string {
	base := s.cfg.ReturnBaseURL + "/v1/billing/checkout/success/" + depositID
	if caps.HostedSessions {
		return base + "?session_id={CHECKOUT_SESSION_ID}"
	}
	return base
}

// cancelURL is where Stripe sends a customer who backed out.
//
// It carries no credential and the handler reads no deposit state, because the
// cancel leg has genuinely nothing to do. A customer who clicks "back" has NOT
// cancelled the payment: the session is still open and still payable until it
// expires, so recording CANCELLED here would be a status the provider disagrees
// with — and one that the monotone rule would then have to be argued out of
// when the customer returns and pays.
//
// The authoritative cancellation is `checkout.session.expired`, confirmed by the
// sweep. This URL exists only so Stripe has somewhere to send the browser.
func (s *Service) cancelURL(depositID string) string {
	return s.cfg.ReturnBaseURL + "/v1/billing/checkout/cancel/" + depositID
}

// CallbackURLWithToken builds the service-issued-credential form of the success
// leg, for a client that holds the plaintext token from its create call.
func (s *Service) CallbackURLWithToken(depositID, token string) string {
	return s.cfg.ReturnBaseURL + "/v1/billing/checkout/success/" + depositID +
		"?token=" + token
}

// AppReturnURL exposes the configured post-callback destination.
func (s *Service) AppReturnURL() string { return s.cfg.AppReturnURL }

// Now is the service's clock, for the transport layer's envelopes.
func (s *Service) Now() time.Time { return s.now() }

// NeedsReconcile reports whether asking the provider about this deposit could
// still change anything: it is nonterminal, or it is negative-terminal and
// inside the late-settlement grace window.
//
// It exists so the redirect callback and the sweep share ONE predicate. The
// callback used to test `Nonterminal()` directly, which meant a customer who
// paid after an out-of-order failure — and then followed Stripe's redirect back
// — was shown a failed purchase by the one code path that had both the deposit
// and a live provider connection in hand.
func (s *Service) NeedsReconcile(dep billing.Deposit) bool {
	return dep.NeedsReconcile(s.now(), s.cfg.TerminalGrace)
}

// TerminalGrace exposes the configured window, for the handlers and the worker.
func (s *Service) TerminalGrace() time.Duration { return s.cfg.TerminalGrace }

func (s *Service) creditExpiry(now time.Time) *time.Time {
	if s.cfg.CreditLifetime <= 0 {
		return nil
	}
	t := now.Add(s.cfg.CreditLifetime)
	return &t
}

func ptrTime(t time.Time) *time.Time { return &t }

// persistedCheckoutInput decodes the request body material the purchase claim
// stored before the first provider call.
//
// A missing or unparseable one is a REFUSAL, not a reason to rebuild it. The
// whole point is that the bytes are the ones the first attempt used; rebuilding
// them is what produced the rejected retry this column exists to prevent, so a
// caller that cannot have them has to be parked for an operator instead of
// guessing. (No row written by this binary can hit it: the store refuses a claim
// whose provider request is absent.)
func persistedCheckoutInput(op billing.PurchaseOperation) (billing.CreateCheckoutInput, error) {
	if len(op.ProviderRequest) == 0 {
		return billing.CreateCheckoutInput{}, &billing.ProtocolError{
			Code: billing.CodeOperatorReview, Status: http.StatusConflict,
			Message: "deposit " + op.DepositID + " has no persisted provider request, so a re-drive " +
				"could not present the provider a byte-identical body under the same idempotency key",
			Rule: "B3-redrive-body", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	var in billing.CreateCheckoutInput
	if err := json.Unmarshal(op.ProviderRequest, &in); err != nil {
		return billing.CreateCheckoutInput{}, billing.ErrInternal(
			"decode the persisted provider request for deposit "+op.DepositID, err)
	}
	return in, nil
}

// minorScaleOf reads the minor-unit scale off a quote.
//
// The store derives it from the quote's own fee schedule (a property of the
// CURRENCY, never a per-deposit copy that could claim USD with three decimal
// places), so a stored quote always carries it. The fallback exists only for a
// quote built in memory and never persisted, and it is the ISO-4217 default
// rather than a guess about this deployment.
func minorScaleOf(q billing.FeeQuote) int {
	if q.MinorUnitScale > 0 {
		return q.MinorUnitScale
	}
	return 2
}

func quoteToDTO(q billing.FeeQuote, scale int) quoteDTO {
	render := func(minor int64) string {
		a, err := money.FromMinor(minor, scale)
		if err != nil {
			// Unreachable for any amount inside D4's $25k cap; rendering "0"
			// would be a lie, so the error is surfaced as an obviously wrong
			// marker rather than a plausible number.
			return "invalid"
		}
		return a.String()
	}
	return quoteDTO{
		FeeScheduleID:  q.ScheduleID,
		Currency:       q.Currency,
		Principal:      render(q.PrincipalMinor),
		Fee:            render(q.FeeMinor),
		Tax:            render(q.TaxMinor),
		Gross:          render(q.GrossMinor),
		PrincipalMinor: q.PrincipalMinor,
		FeeMinor:       q.FeeMinor,
		TaxMinor:       q.TaxMinor,
		GrossMinor:     q.GrossMinor,
	}
}

// BindParkedCustomer is the operator's answer to a PARKED customer binding (plan
// §5.5): a wallet whose provider customer create ended ambiguously past the
// retry budget answers 503 on that provider until a human supplies the id.
//
// The id is not trusted. It is VERIFIED through the adapter's own lookup — the
// customer the provider holds under this wallet's merchant reference must be the
// one offered — before the store binds it. An adapter with no lookup cannot
// verify, and an unverifiable id is refused rather than bound: binding a foreign
// customer would attach another buyer's cards to this wallet.
func (s *Service) BindParkedCustomer(ctx context.Context, cmd billing.BindProviderCustomerCommand) error {
	binder, ok := s.store.(billing.ProviderCustomerBinder)
	if !ok {
		return &billing.ProtocolError{
			Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
			Message: "this store cannot bind a provider customer by hand", Rule: "MP-10", Retryable: true,
		}
	}
	provider, err := s.providerNamed(cmd.Provider)
	if err != nil {
		return err
	}
	lookup, ok := provider.(customerLookup)
	if !ok {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "payment provider " + string(cmd.Provider) + " cannot look a customer up by wallet, so an " +
				"operator-supplied customer id cannot be verified and is refused",
			Rule: "MP-10", Alert: billingcontract.AlertNone, Terminal: true,
		}
	}
	wallets, ok := s.store.(interface {
		ReadWallet(ctx context.Context, subjectID string) (billing.Wallet, error)
	})
	if !ok {
		return &billing.ProtocolError{
			Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
			Message: "this store cannot read a wallet by subject", Rule: "MP-10", Retryable: true,
		}
	}
	wallet, err := wallets.ReadWallet(ctx, cmd.SubjectID)
	if err != nil {
		return err
	}
	found, ok, err := lookup.LookupCustomer(ctx, wallet.WalletID)
	if err != nil {
		return err
	}
	offered := strings.TrimSpace(cmd.CustomerID)
	if offered == "" {
		return billing.ErrInvalidRequest("provider_customer_id is required")
	}
	cmd.CustomerID = offered
	if !ok || found != offered {
		log.Error().Str("billing_subject_id", cmd.SubjectID).Str("provider", string(cmd.Provider)).
			Str("offered_customer_id", offered).Str("provider_customer_id", found).
			Msg("refusing an operator-supplied provider customer: the provider does not hold it under this wallet")
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "customer " + offered + " is not the " + string(cmd.Provider) + " customer held under wallet " +
				wallet.WalletID + "'s merchant reference; refusing to bind it",
			Rule: "MP-10", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if err := binder.BindParkedProviderCustomer(ctx, cmd); err != nil {
		return err
	}
	log.Warn().Str("billing_subject_id", cmd.SubjectID).Str("provider", string(cmd.Provider)).
		Str("provider_customer_id", offered).Str("actor", cmd.Actor).
		Msg("an operator bound a verified provider customer to a parked wallet binding")
	return nil
}

// providerIdentity refuses an adapter's answer that claims another provider
// (MP-4). Raw object ids are unique only per provider (MP-2), so an answer that
// names the wrong one could resolve — and move money against — another
// provider's row with the same raw id. An empty name is the adapter's, then
// checked like any other.
func providerIdentity(selected billing.PaymentProvider, got *billing.ProviderName, what string) error {
	if *got == "" {
		*got = selected.Name()
	}
	if *got != selected.Name() {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the " + string(selected.Name()) + " adapter answered " + what + " belonging to provider " + string(*got),
			Rule:    "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	return nil
}
