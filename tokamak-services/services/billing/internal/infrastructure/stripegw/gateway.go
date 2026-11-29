package stripegw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// Gateway implements billing.PaymentProvider over the pinned Stripe SDK.
type Gateway struct {
	client *stripe.Client
	band   Band
	// webhookSecret is the endpoint signing secret. Empty means the webhook route
	// is not mounted (presence gates mounting) and VerifyWebhook refuses.
	webhookSecret string
	// idempotencyWindow is Stripe's documented key retention (24h), overridable
	// only so a Stripe policy change does not need a release. Zero means "no
	// re-drive" to the service, so a negative configuration collapses to it.
	idempotencyWindow time.Duration
	// sessionTTL bounds a hosted Checkout session. A session with no expiry is a
	// payment link that outlives the fee quote it was priced from.
	sessionTTL time.Duration
	now        func() time.Time
}

// Config configures the bridge.
type Config struct {
	SecretKey string
	// WebhookSecret is the Stripe endpoint secret. Empty leaves the webhook
	// unmounted; see [Gateway.WebhookConfigured].
	WebhookSecret string
	// IdempotencyWindow is the provider's key retention as configured
	// (TOKAMAK_BILLING_PROVIDER_IDEMPOTENCY_WINDOW_HOURS). Zero takes Stripe's
	// documented 24h; a NEGATIVE value disables automatic re-drive by reporting
	// an unknown window (MP-10).
	IdempotencyWindow time.Duration
	// Band is the DECLARED deployment band. Required: [New] refuses to build a
	// gateway whose band it cannot verify against the key.
	Band       Band
	SessionTTL time.Duration
	// HTTPClient is injected by tests to point the SDK at an httptest server.
	// Nil uses the SDK's default.
	HTTPClient *http.Client
	// BaseURL overrides the Stripe API base. Empty uses the real API.
	//
	// FAIL-CLOSED AGAINST THE LIVE BAND: [New] refuses to build a gateway that
	// both declares `live` and redirects the API, because that combination has
	// exactly one meaning — real customer money being asked to move against
	// something that is not Stripe — and no legitimate use. A test-band key with
	// an override is the local-development case this exists for.
	BaseURL string
	Now     func() time.Time
}

// minSessionTTL is Stripe's own floor for `expires_at` (30 minutes from
// creation). Asserted here so a misconfiguration is a boot failure rather than a
// per-purchase 400 from the provider.
const minSessionTTL = 30 * time.Minute

// maxSessionTTL is Stripe's ceiling (24 hours).
const maxSessionTTL = 24 * time.Hour

// New builds the gateway, refusing every configuration that could charge the
// wrong band.
//
// The band verification happens HERE rather than in the caller so there is no
// way to construct a gateway that skipped it.
func New(cfg Config) (*Gateway, error) {
	key := strings.TrimSpace(cfg.SecretKey)
	if key == "" {
		return nil, errors.New("stripegw: a Stripe secret key is required")
	}
	if err := VerifyBandAgainstKey(cfg.Band, key); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.BaseURL) != "" && cfg.Band == BandLive {
		// Refused at CONSTRUCTION, not at call time: a gateway that exists is a
		// gateway something will eventually use, and the failure this prevents is
		// not recoverable by the caller.
		return nil, errors.New("stripegw: the API base URL may not be overridden on the live band; " +
			"a live credential must talk to Stripe")
	}
	ttl := cfg.SessionTTL
	if ttl == 0 {
		ttl = time.Hour
	}
	if ttl < minSessionTTL || ttl > maxSessionTTL {
		return nil, fmt.Errorf("stripegw: checkout session TTL %s is outside Stripe's [%s, %s] window",
			ttl, minSessionTTL, maxSessionTTL)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var opts []stripe.ClientOption
	if cfg.HTTPClient != nil || cfg.BaseURL != "" {
		backendCfg := &stripe.BackendConfig{HTTPClient: cfg.HTTPClient}
		if cfg.BaseURL != "" {
			backendCfg.URL = stripe.String(cfg.BaseURL)
		}
		// MaxNetworkRetries 0 in tests: the SDK's default retry would hide a
		// fake's deliberate 5xx behind a silent second attempt, and "does the
		// caller retry" is exactly what several of the B3 tests assert.
		if cfg.BaseURL != "" {
			backendCfg.MaxNetworkRetries = stripe.Int64(0)
		}
		api := stripe.GetBackendWithConfig(stripe.APIBackend, backendCfg)
		opts = append(opts, stripe.WithBackends(&stripe.Backends{
			API: api, Connect: api, Uploads: api, MeterEvents: api,
		}))
	}

	window := cfg.IdempotencyWindow
	switch {
	case window == 0:
		window = defaultIdempotencyWindow
	case window < 0:
		window = 0
	}
	return &Gateway{
		client:            stripe.NewClient(key, opts...),
		band:              cfg.Band,
		webhookSecret:     strings.TrimSpace(cfg.WebhookSecret),
		idempotencyWindow: window,
		sessionTTL:        ttl,
		now:               nowFn,
	}, nil
}

// defaultIdempotencyWindow is Stripe's documented idempotency-key retention.
const defaultIdempotencyWindow = 24 * time.Hour

// Name is the registry key (MP-1).
func (g *Gateway) Name() billing.ProviderName { return billing.ProviderStripe }

// Capabilities declares what Stripe can do (MP-13). Every flag here is the
// inverse of the Airwallex adapter's, which is the point of declaring them.
func (g *Gateway) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{
		HostedSessions:          true,
		ServerMintedCheckoutURL: true,
		ProviderReceiptURL:      true,
		ProviderDefaultCard:     true,
		LivemodeOnEvents:        true,
		FundsWithdrawnEvents:    true,
		SettlementID:            true,
		SeparateConfirm:         false,
		DisputeListingByTime:    false,
		SaveCardDuringPayment:   true,
	}
}

// IdempotencyPolicy is Stripe's documented contract: keys up to 255 characters,
// retained for 24 hours (MP-10), as configured.
func (g *Gateway) IdempotencyPolicy() billing.IdempotencyPolicy {
	return billing.IdempotencyPolicy{MaxKeyLen: 255, RetentionWindow: g.idempotencyWindow}
}

// WebhookConfigured reports whether a signing secret is present, i.e. whether
// the webhook route may be mounted.
func (g *Gateway) WebhookConfigured() bool { return g.webhookSecret != "" }

// Livemode reports the band of the configured credential.
//
// Derived from the DECLARED band, which [New] has already proved equal to the
// key's own prefix. Reading it back off the key here would be a second parse of
// the same string with a second chance to disagree.
func (g *Gateway) Livemode() bool { return g.band == BandLive }

// Band exposes the verified band, for the webhook guard.
func (g *Gateway) Band() Band { return g.band }

// CreateCustomer creates the wallet's Stripe customer under a deterministic
// idempotency key.
//
// There is NO search. The donor resolved customer identity by querying Stripe
// for a metadata field (stripe.go:136-182), which forced two defences — search
// query-language escaping and an exact case-sensitive re-check, because Stripe
// matches metadata case-INSENSITIVELY — and still left the race its own comment
// documents, since Stripe Search is eventually consistent.
//
// The metadata written below is therefore for HUMANS reading the Stripe
// dashboard, never an index. Nothing reads it back.
func (g *Gateway) CreateCustomer(ctx context.Context, in billing.CreateCustomerInput) (string, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// A customer create with no idempotency key is exactly the donor defect
		// being fixed, so its absence is refused rather than tolerated.
		return "", errors.New("stripegw: refusing to create a customer without an idempotency key")
	}
	params := &stripe.CustomerCreateParams{
		Metadata: map[string]string{
			"tokamak_wallet_id":          in.WalletID,
			"tokamak_billing_subject_id": in.SubjectID,
		},
	}
	// P2: the principal's email, so Stripe's own receipts reach the customer.
	// Part of the body under a body-bound key — see CreateCustomerInput.Email for
	// why the deposit persists the email it was created with.
	if email := strings.TrimSpace(in.Email); email != "" {
		params.Email = stripe.String(email)
	}
	if name := strings.TrimSpace(in.Name); name != "" {
		params.Name = stripe.String(name)
	}
	params.SetIdempotencyKey(in.IdempotencyKey)
	cust, err := g.client.V1Customers.Create(ctx, params)
	if err != nil {
		return "", providerError("create customer", err)
	}
	if cust == nil || cust.ID == "" {
		return "", errors.New("stripegw: customer create returned no id")
	}
	return cust.ID, nil
}

// CreateHostedPayment creates the hosted Checkout session. The answer is a
// server-minted URL ([billing.HostedLaunch.URL]) plus the session and intent
// ids; the deposit anchors on the session.
func (g *Gateway) CreateHostedPayment(ctx context.Context, in billing.CreateCheckoutInput) (billing.HostedPayment, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.HostedPayment{}, errors.New("stripegw: refusing to create a checkout session without an idempotency key")
	}
	if in.GrossMinor <= 0 {
		return billing.HostedPayment{}, errors.New("stripegw: checkout amount must be positive")
	}
	currency := strings.ToLower(strings.TrimSpace(in.Currency))
	if currency == "" {
		return billing.HostedPayment{}, errors.New("stripegw: checkout currency is required")
	}
	expires := in.ExpiresAt
	if expires.IsZero() {
		expires = g.now().Add(g.sessionTTL)
	}

	// Metadata is written in BOTH places, deliberately, and the donor's reason is
	// the one that matters: session metadata classifies SESSION events, while
	// `payment_intent_data.metadata` is inherited by the Charge — and a refund or
	// dispute event carries only a Charge, so without it a B4a event could not
	// name its deposit at all.
	//
	// It is a CROSS-CHECK, never the authority. The authority is
	// `deposits.stripe_checkout_session_id`, which is UNIQUE, so a settlement
	// resolves through our own row and uses the metadata only to refuse a
	// mismatch.
	meta := map[string]string{
		"tokamak_deposit_id":         in.DepositID,
		"tokamak_billing_subject_id": in.SubjectID,
		"tokamak_principal_minor":    itoa(in.PrincipalMinor),
		"tokamak_fee_minor":          itoa(in.FeeMinor),
	}
	// The product binding is the ONE metadata value that is evidence rather than
	// documentation. Everything else in this map is caller-writable at the
	// provider and is therefore a cross-check; the binding is an HMAC over
	// (deposit, subject, gross, quote version) keyed by a server secret, so a
	// settlement that has no provider id of ours to resolve through can still
	// prove the object was created by us for this deposit.
	//
	// Omitted rather than written blank when binding is not configured, so a
	// deployment that enables it later can distinguish "minted before binding
	// existed" from "minted with a tag".
	if in.Binding != "" {
		meta[billing.BindingMetadataKey] = in.Binding
	}

	params := &stripe.CheckoutSessionCreateParams{
		Mode:       stripe.String(string(stripe.CheckoutSessionModePayment)),
		SuccessURL: stripe.String(in.SuccessURL),
		CancelURL:  stripe.String(in.CancelURL),
		Customer:   stripe.String(in.CustomerID),
		// `card` only. The donor restricted to {card, link} and thereby made
		// `checkout.session.async_payment_*` unreachable; that was an accident
		// there and is a decision here — an async payment method settles days
		// later, which changes what a nonterminal deposit means and is out of
		// B3's scope. The inbox still HANDLES the async events (defensively:
		// a dashboard change can enable a method without a deploy), it just does
		// not expect them.
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		// The donor's `AdaptivePricing.Enabled = false`, and it is load-bearing
		// rather than tidy: adaptive pricing DEFAULTS TO ENABLED on new sessions
		// and charges in the buyer's local currency, which would make
		// `amount_total` a number in a currency we never quoted — and the
		// settlement command compares `amount_total` for exact equality.
		AdaptivePricing: &stripe.CheckoutSessionCreateAdaptivePricingParams{Enabled: stripe.Bool(false)},
		// Automatic tax is NOT enabled. Stripe computes tax from an address the
		// customer types AFTER the quote is written, so enabling it makes the
		// gross unknowable at quote time — and the exact-amount verification
		// rests on the gross being known. Plan D4's tax line items are modelled
		// (`deposits.tax_minor`, `fee_schedules.collects_tax`) and deliberately
		// unused at launch. The donor enabled automatic tax and then never
		// quoted the tax, which is the worst of both.
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{{
			Quantity: stripe.Int64(1),
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
				Currency:   stripe.String(currency),
				UnitAmount: stripe.Int64(in.GrossMinor),
				ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
					Name: stripe.String(in.Description),
				},
			},
		}},
		Metadata: meta,
		PaymentIntentData: &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			Metadata: meta,
		},
		// A unique reference so a human in the Stripe dashboard can find the
		// deposit without opening our database.
		ClientReferenceID: stripe.String(in.DepositID),
		ExpiresAt:         stripe.Int64(expires.Unix()),
	}
	params.SetIdempotencyKey(in.IdempotencyKey)

	sess, err := g.client.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return billing.HostedPayment{}, providerError("create checkout session", err)
	}
	return sessionToDomain(sess), nil
}

// ReadPayment is the reconcile sweep's authoritative read.
//
// It expands `payment_intent.latest_charge.balance_transaction` in one call
// rather than chasing three round trips: the balance-transaction id is what ties
// our figure to Stripe's payout ledger, and a sweep that needs three calls per
// deposit is a sweep that gets rate-limited under a backlog.
func (g *Gateway) ReadPayment(ctx context.Context, checkoutSessionID string) (billing.ProviderPaymentFacts, error) {
	if strings.TrimSpace(checkoutSessionID) == "" {
		return billing.ProviderPaymentFacts{}, errors.New("stripegw: a checkout session id is required")
	}
	sess, err := g.client.V1CheckoutSessions.Retrieve(ctx, checkoutSessionID,
		&stripe.CheckoutSessionRetrieveParams{
			Expand: []*string{
				stripe.String("payment_intent"),
				stripe.String("payment_intent.latest_charge"),
				stripe.String("payment_intent.latest_charge.balance_transaction"),
			},
		})
	if err != nil {
		return billing.ProviderPaymentFacts{}, providerError("retrieve checkout session", err)
	}
	facts := factsFromSession(sess)
	facts.Source = "reconcile:checkout.session.retrieve"
	return facts, nil
}

// SessionStatusToPayment maps a session's provider state onto a
// [billing.PaymentStatus].
//
// `payment_status` is consulted BEFORE `status`, which is the whole subtlety:
// a session can be `complete` with `payment_status = unpaid`, and plan §5 B3
// makes "unpaid session must not credit" a gate. Reading `status` first would
// map that to SUCCEEDED.
//
// Unrecognised combinations map to PROCESSING — nonterminal — rather than to a
// terminal guess. An unknown provider state is a state the sweep should keep
// asking about, and guessing FAILED would abandon a payment that may have
// settled.
func SessionStatusToPayment(status, paymentStatus string) billing.PaymentStatus {
	switch strings.ToLower(paymentStatus) {
	case "paid", "no_payment_required":
		return billing.PaymentSucceeded
	}
	switch strings.ToLower(status) {
	case "expired":
		// Expired-and-unpaid is the customer walking away. It is CANCELLED
		// rather than FAILED because nothing was declined — the donor keeps the
		// same distinction in its status map.
		return billing.PaymentCancelled
	case "open":
		return billing.PaymentCheckoutCreated
	}
	return billing.PaymentProcessing
}

func sessionToDomain(s *stripe.CheckoutSession) billing.HostedPayment {
	if s == nil {
		return billing.HostedPayment{}
	}
	out := billing.HostedPayment{
		Provider:      billing.ProviderStripe,
		SessionID:     s.ID,
		Launch:        billing.HostedLaunch{URL: s.URL, ForSessionID: s.ID},
		Status:        string(s.Status),
		PaymentStatus: string(s.PaymentStatus),
		State:         SessionStatusToPayment(string(s.Status), string(s.PaymentStatus)),
		Livemode:      s.Livemode,
		AmountTotal:   s.AmountTotal,
		Currency:      strings.ToUpper(string(s.Currency)),
	}
	// Every expandable field on a Stripe object is a POINTER that may hold only
	// an id or a whole object, so each dereference is guarded. This is not
	// defensive style: an unexpanded `payment_intent` is the normal shape of a
	// create response, and a bare `.ID` on it panics.
	if s.PaymentIntent != nil {
		out.PaymentIntentID = s.PaymentIntent.ID
	}
	if s.ExpiresAt != 0 {
		out.ExpiresAt = time.Unix(s.ExpiresAt, 0).UTC()
	}
	return out
}

// factsFromSession extracts the facts the settlement command compares.
//
// `Paid` comes from `payment_status`, not from `status`. That single line is
// what makes "`checkout.session.completed` with `payment_status=unpaid` must NOT
// credit" true.
func factsFromSession(s *stripe.CheckoutSession) billing.ProviderPaymentFacts {
	if s == nil {
		return billing.ProviderPaymentFacts{}
	}
	f := billing.ProviderPaymentFacts{
		Provider: billing.ProviderStripe,
		Paid: s.PaymentStatus == stripe.CheckoutSessionPaymentStatusPaid ||
			s.PaymentStatus == stripe.CheckoutSessionPaymentStatusNoPaymentRequired,
		// The provider's own verdict, mapped here rather than by the caller. This
		// is what lets the reconcile sweep TERMINATE an expired session on its
		// own, instead of only ever concluding "not paid yet" and sweeping every
		// abandoned checkout forever. SessionStatusToPayment reads
		// `payment_status` before `status`, so an expired-but-settled session
		// still maps to SUCCEEDED.
		Status:            SessionStatusToPayment(string(s.Status), string(s.PaymentStatus)),
		DepositID:         s.Metadata["tokamak_deposit_id"],
		SubjectID:         s.Metadata["tokamak_billing_subject_id"],
		Binding:           s.Metadata[billing.BindingMetadataKey],
		AmountTotalMinor:  s.AmountTotal,
		Currency:          strings.ToUpper(string(s.Currency)),
		Livemode:          s.Livemode,
		CheckoutSessionID: s.ID,
	}
	if s.Customer != nil {
		f.CustomerID = s.Customer.ID
	}
	if pi := s.PaymentIntent; pi != nil {
		f.PaymentIntentID = pi.ID
		if ch := pi.LatestCharge; ch != nil {
			f.ChargeID = ch.ID
			// The CURRENT state of the money, not just "it was paid once".
			//
			// A session's `payment_status` stays `paid` after a refund and after a
			// dispute, so an authoritative read that reported only `paid` would let
			// an operator replay credit a payment Stripe has already taken back.
			// This is the read that can see it — the charge is expanded here and
			// nowhere else — so this is where it is captured.
			f.AmountRefundedMinor = ch.AmountRefunded
			f.Disputed = ch.Disputed
			if bt := ch.BalanceTransaction; bt != nil {
				f.BalanceTransactionID = bt.ID
			}
			// P2: the receipt facts live on the charge too.
			applyChargeReceiptFacts(&f, ch)
		}
	}
	return f
}

// providerError wraps a Stripe failure as a retryable 503 or a terminal 4xx.
//
// The distinction is the donor's missing piece (its scanner marked any error —
// including a network timeout — permanently FAILED, `scanner.go:71-77`). A
// Stripe API error with a 4xx status is a request we will never succeed at; a
// 5xx, a rate limit or a transport error is one to retry. Conflating them either
// abandons recoverable payments or retries a malformed request forever.
func providerError(op string, err error) error {
	var serr *stripe.Error
	if errors.As(err, &serr) {
		// `api_error` is Stripe's own "something went wrong on our end" and is
		// retryable regardless of the status it arrived with. Everything else in
		// the 4xx range — an invalid request, a declined card, an idempotency
		// conflict — is a request that will fail identically forever.
		retryable := serr.HTTPStatusCode >= 500 ||
			serr.HTTPStatusCode == http.StatusTooManyRequests ||
			serr.Type == stripe.ErrorTypeAPI
		if !retryable {
			return &billing.ProtocolError{
				Code:   billing.CodeProviderUnavailable,
				Status: http.StatusBadGateway,
				Message: "the payment provider refused " + op + ": " + string(serr.Code) +
					" (" + serr.Msg + ")",
				Rule: "B3-provider", Terminal: true,
			}
		}
	}
	return &billing.ProtocolError{
		Code:      billing.CodeProviderUnavailable,
		Status:    http.StatusServiceUnavailable,
		Message:   "the payment provider is unavailable (" + op + "): " + err.Error(),
		Rule:      "B3-provider",
		Retryable: true,
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var buf [20]byte
	i := len(buf)
	u := uint64(v) //nolint:gosec // G115: wraps for negatives only to be overwritten by the neg branch below
	if neg {
		u = uint64(-v)
	}
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
