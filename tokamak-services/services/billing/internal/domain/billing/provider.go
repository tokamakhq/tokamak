package billing

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"tokamak/contract/billingcontract"
)

// Provider identity, keys, capabilities and the inbound-event vocabulary
// (docs/plans/multi-provider-billing.md §3.1, rules MP-1..MP-16).
//
// Everything in this file is provider-NEUTRAL by construction: the domain names
// the providers it knows, says how their ids become keys, and declares the shape
// an adapter has to fill in — and it imports no SDK and no HTTP package (R1,
// MP-6). The adapters live in their own infrastructure packages and are the
// only importers of their SDK or HTTP client (MP-1).

// ProviderName identifies a payment provider adapter in the registry and on
// every row that carries a provider object.
type ProviderName string

const (
	// ProviderStripe is the original provider. Its keys are UNQUALIFIED (see
	// [ProviderKey]) so every row, ledger source, hold key and audit line written
	// before a second provider existed stays byte-identical.
	ProviderStripe ProviderName = "stripe"
	// ProviderAirwallex is the second acquirer (plan §4, §5).
	ProviderAirwallex ProviderName = "airwallex"
)

// KnownProviders is the closed set this binary can route to. A row whose
// provider is outside it is a schema newer than the code and is refused, never
// defaulted (MP-4).
func KnownProviders() []ProviderName {
	return []ProviderName{ProviderStripe, ProviderAirwallex}
}

// Valid reports whether the name is one this binary knows.
func (p ProviderName) Valid() bool {
	for _, k := range KnownProviders() {
		if p == k {
			return true
		}
	}
	return false
}

// ParseProviderName accepts the known spellings, case-insensitively, and
// nothing else. Empty is reported as invalid: the caller decides whether an
// absent provider means "the default" (a purchase request) or "refuse" (a row).
func ParseProviderName(s string) (ProviderName, bool) {
	p := ProviderName(strings.ToLower(strings.TrimSpace(s)))
	if p.Valid() {
		return p, true
	}
	return "", false
}

// providerKeySeparator joins a provider name and a bare id into a qualified key.
const providerKeySeparator = ":"

// ProviderKey turns a provider's own id into the string this service KEYS on
// (MP-3): the inbox primary key, the dispute primary key, the ledger source id
// of a reversal and its allocations, the freeze hold key, the external-refund
// settlement key, `refund_orders.provider_refund_id` and the refund-debit
// payload's `provider_refund_id`.
//
// It is `id` for Stripe and `<provider>:<id>` for every other provider. The
// asymmetry is the point rather than a compromise: Stripe's history is written
// with bare ids, and a qualified key for Stripe would re-key every existing row,
// ledger effect and hold — while a bare key for a second provider would let two
// providers collide on one namespace. Adapters receive and return the BARE id;
// the qualification happens here, once, at the boundary where an id becomes a
// key.
//
// An empty id stays empty, so a caller's "nothing to key on" check keeps working.
func ProviderKey(provider ProviderName, id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if provider == "" || provider == ProviderStripe {
		return id
	}
	return string(provider) + providerKeySeparator + id
}

// SplitProviderKey is the inverse of [ProviderKey], for the ops surface: a key
// with a known provider prefix splits into (provider, bare id); anything else is
// Stripe's bare id. A Stripe id never contains a colon, so the two cannot be
// confused.
func SplitProviderKey(key string) (ProviderName, string) {
	if i := strings.IndexByte(key, ':'); i > 0 {
		if p, ok := ParseProviderName(key[:i]); ok && p != ProviderStripe {
			return p, key[i+1:]
		}
	}
	return ProviderStripe, key
}

// ProviderCapabilities is what an adapter declares about its provider (MP-13).
// The service consults these before offering a surface, so a missing capability
// is an absent field or a fallback rather than a runtime 501. Nothing in the
// service branches on [PaymentProvider.Name]; it branches on these.
type ProviderCapabilities struct {
	// HostedSessions: the provider has a server-side hosted-payment object (a
	// Stripe Checkout Session) that can be read on its own by id. Without it the
	// payment intent is the authoritative read for every deposit.
	HostedSessions bool
	// ServerMintedCheckoutURL: the hosted page is a URL the server receives on
	// create. Without it the browser launches the hosted page itself from the
	// intent id and client secret ([HostedLaunch]).
	ServerMintedCheckoutURL bool
	// ProviderReceiptURL: a settled charge carries a receipt URL. Without it the
	// Tokamak receipt is published regardless of receipt mode (MP-14).
	ProviderReceiptURL bool
	// ProviderDefaultCard: the customer object has a default payment method the
	// service mirrors its own default onto. Without it the mirror is a no-op.
	ProviderDefaultCard bool
	// LivemodeOnEvents: every object and event carries its own livemode flag.
	// Without it the adapter derives livemode from its configured environment and
	// asserts it on every fact it returns (MP-8).
	LivemodeOnEvents bool
	// FundsWithdrawnEvents: the provider announces the moment a dispute takes the
	// money. Without it the dispute state mapping decides (plan §5.7).
	FundsWithdrawnEvents bool
	// SettlementID: a settled charge carries a settlement / balance-transaction
	// handle finance reconciles against.
	SettlementID bool
	// SeparateConfirm: charging a saved card is a create followed by a confirm,
	// and the intent id has to be stamped between the two (MP-15).
	SeparateConfirm bool
	// DisputeListingByTime: disputes can be listed by update time, so the
	// discovery pass of plan §5.7 can run for this provider.
	DisputeListingByTime bool
	// SaveCardDuringPayment: a card can be saved as part of a payment
	// (`setup_future_usage`). Without it SaveForFutureUse is refused for this
	// provider and cards are saved through the setup path only.
	SaveCardDuringPayment bool
	// PausableCards: a saved card the provider still holds can be temporarily
	// unchargeable (an Airwallex PAUSED or unverified consent, plan §5.8). With
	// it the service re-reads the card before a saved-card charge and refuses
	// `card_unusable`; without it an attached card is chargeable by definition
	// and no provider read is spent before the charge.
	PausableCards bool
}

// IdempotencyPolicy is what an adapter declares about its provider's
// idempotency keys (MP-10).
type IdempotencyPolicy struct {
	// MaxKeyLen is the longest key the provider accepts. Where it is shorter than
	// our persisted key the adapter derives a fixed-length key FROM the persisted
	// key (never from the body) and the derived value is persisted too.
	MaxKeyLen int
	// RetentionWindow is how long the provider honours a key. ZERO means UNKNOWN,
	// and unknown means no automatic re-drive of a money-moving create: the
	// deposit parks on the first ambiguous failure instead.
	RetentionWindow time.Duration
}

// ReDriveAllowed reports whether re-presenting a persisted key is documented to
// be safe: the window is KNOWN and the operation is younger than it.
func (p IdempotencyPolicy) ReDriveAllowed(age time.Duration) bool {
	// A NEGATIVE age (a future CreatedAt, a clock that went backwards) is not
	// "young", it is unknown — and unknown parks.
	return p.RetentionWindow > 0 && age >= 0 && age < p.RetentionWindow
}

// WebhookEnvelope is the transport-neutral inbound webhook: the headers, the
// raw body and when it arrived. The HTTP layer builds it; the adapter verifies
// it. It is a domain struct so the port needs no net/http import (MP-6, R1).
type WebhookEnvelope struct {
	Headers    map[string][]string
	Body       []byte
	ReceivedAt time.Time
}

// Header returns the first value of a header, matched case-insensitively, or
// "" — the same contract as net/http's Header.Get without importing it.
func (e WebhookEnvelope) Header(name string) string {
	for k, vs := range e.Headers {
		if strings.EqualFold(k, name) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

// ProviderEvent is a VERIFIED inbound event, provider-neutral. It is what the
// inbox stores and what [PaymentProvider.Classify] reads.
//
// `Payload` is the RAW verified body, kept whole so a decision can always be
// re-derived from what the provider actually said. `Livemode` is the event's
// own band where the provider carries one and the adapter's configured band
// where it does not (MP-8) — never the zero value.
type ProviderEvent struct {
	Provider   ProviderName
	ID         string
	Type       string
	Livemode   bool
	APIVersion string
	Payload    json.RawMessage
	// ReceivedAt is when the envelope arrived; zero for a stored event
	// re-parsed by the drain.
	ReceivedAt time.Time
}

// Key is the inbox primary key for this event (MP-3).
func (e ProviderEvent) Key() string { return ProviderKey(e.Provider, e.ID) }

// EventKind is which of the four provider flows an event belongs to. The drain
// routes on it rather than on the event type, so a new member of a provider's
// event set needs no change at the routing site (MP-6).
type EventKind string

const (
	// EventKindPayment is B3's flow: a deposit being paid for.
	EventKindPayment EventKind = "payment"
	// EventKindDispute is a chargeback or an inquiry.
	EventKindDispute EventKind = "dispute"
	// EventKindRefund is money going back to the customer through a path that is
	// not ours — a dashboard refund, or one the provider issued.
	EventKindRefund EventKind = "refund"
	// EventKindPaymentMethod is a saved card attaching or detaching (P2).
	EventKindPaymentMethod EventKind = "payment_method"
)

// PaymentMethodAction is what a payment-method event asks for. It is an explicit
// action rather than the provider's event name, so the drain never has to know
// which provider spells "detached" which way (MP-6).
type PaymentMethodAction string

const (
	PaymentMethodAttach PaymentMethodAction = "attach"
	PaymentMethodDetach PaymentMethodAction = "detach"
)

// EventClassification is what the inbox drain needs to know about one verified
// event. Every field is provider-neutral; the adapter fills it from the
// provider's own payload shape.
type EventClassification struct {
	// Kind is which provider flow this event belongs to. Empty for an
	// unactionable event.
	Kind EventKind
	// PaymentMethodAction is `attach` or `detach` for Kind == payment_method.
	PaymentMethodAction PaymentMethodAction
	// ReReadRequested (MP-16) says: do not write StatusHint; run the ordinary
	// reconcile of the deposit's own provider object and let the authoritative
	// read decide. It is how a provider whose payment object outlives a failed
	// attempt announces a failure without terminalising the deposit.
	ReReadRequested bool
	// SettlementCommand is empty for an event with no economic effect.
	SettlementCommand string
	// DisputeID is the provider's dispute id (BARE), for a dispute event. It is
	// the object the drain RE-READS; nothing else about a dispute payload is
	// trusted.
	DisputeID string
	// DisputeStatusHint is the status the payload claimed, carried for the log
	// only.
	DisputeStatusHint string
	// SetupIntentID, PaymentMethodID and CustomerID are the P2 identifiers: the
	// setup the drain RE-READS, the card a detach names, and the customer through
	// which OUR wallet is resolved.
	SetupIntentID   string
	PaymentMethodID string
	CustomerID      string
	// RefundID is the provider refund (BARE) a refund event names. Carried for
	// the log and the refusal message; the money decision comes from the
	// authoritative enumeration of the charge's refunds.
	RefundID string
	// DepositID, SubjectID and Binding are OUR metadata, read off the object. A
	// CROSS-CHECK, never the authority — see the drain.
	DepositID string
	SubjectID string
	Binding   string
	// SessionID / PaymentIntentID / ChargeID are the object handles the payload
	// carries, compared against the deposit's bound ones and never USED for
	// money.
	SessionID       string
	PaymentIntentID string
	ChargeID        string
	// StatusHint is the payment status this event implies, for AdvanceDeposit. A
	// HINT: the credit path re-reads.
	StatusHint PaymentStatus
	// PaidClaim is true when the event ITSELF asserts the payment settled. A
	// claim and nothing more; every paid claim is confirmed by a re-read.
	PaidClaim   bool
	FailureCode string
	FailureMsg  string
	// Actionable is false for an event we store and do nothing with.
	Actionable bool
}

// HostedPayment is what [PaymentProvider.CreateHostedPayment] returned. It
// replaces the Stripe-shaped CheckoutSession because a provider need not have a
// session object at all: the deposit anchors on whichever id came back
// ([Deposit.Anchor]), and the browser launches the page from [HostedLaunch].
type HostedPayment struct {
	Provider ProviderName
	// SessionID is the hosted session's id, when the provider has one.
	SessionID string
	// PaymentIntentID is the payment intent's id, when the create returned one.
	PaymentIntentID string
	Launch          HostedLaunch
	// Status and PaymentStatus are the provider's own vocabulary, verbatim, for
	// the log; the mapped [PaymentStatus] travels beside them.
	Status        string
	PaymentStatus string
	State         PaymentStatus
	Livemode      bool
	AmountTotal   int64
	Currency      string
	ExpiresAt     time.Time
}

// HostedLaunch is how the browser reaches the hosted page: a URL the server
// minted (Stripe), or an intent id plus client secret the browser's provider
// SDK launches from (Airwallex). Exactly one shape is populated — ENFORCED by
// the deposit service's launch-shape rule (hostedLaunchAgrees), which refuses a
// launch carrying both shapes, neither, or the wrong one for the provider's
// capabilities before it is stored or published; BrowserLaunched is only read
// after that rule has passed.
type HostedLaunch struct {
	URL          string `json:"url,omitempty"`
	IntentID     string `json:"intent_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	// ForSessionID is the hosted session the adapter read URL off, so the
	// service can prove the URL belongs to the session the deposit binds
	// (plan §5.2) before either is stored or handed to a browser. Adapter-to-
	// service only: never serialized.
	ForSessionID string `json:"-"`
}

// BrowserLaunched reports whether the browser has to launch the page itself.
func (l HostedLaunch) BrowserLaunched() bool { return l.URL == "" && l.IntentID != "" }

// ConfirmPaymentIntentInput is the second half of a two-step saved-card charge
// (MP-15). It is JSON-marshalled into `purchase_operations.provider_confirm_request`
// BEFORE the call and replayed verbatim, so every field is fixed by the
// deposit and the persisted create request.
type ConfirmPaymentIntentInput struct {
	DepositID       string
	PaymentIntentID string
	// PaymentMethodID is the saved card's provider handle (a consent id for
	// Airwallex).
	PaymentMethodID string
	// OffSession marks the job's charge: no customer present, so a challenge is a
	// decline.
	OffSession     bool
	IdempotencyKey string
}

// ConfirmIdempotencyKey derives the confirm's key from the deposit, in its own
// namespace so a create and its confirm can never replay each other's answer.
func ConfirmIdempotencyKey(depositID string) string {
	return PaymentIntentIdempotencyKey(depositID) + ":confirm"
}

// ProviderDisputeListing is [PaymentProvider.ListChargeDisputes]'s answer.
// `Complete` is true only when the provider's paging finished; an incomplete
// listing is never summed or acted on as if it were whole. (The ops listing row
// is the unrelated [DisputeListing].)
type ProviderDisputeListing struct {
	Disputes []ProviderDisputeFacts
	Complete bool
}

// ── Mapped enums (MP-7) ─────────────────────────────────────────────────────
//
// Three enums for three different questions. Every domain predicate reads the
// mapped field; the raw provider word stays beside it for operators and is
// never compared.

// PaymentIntentState is a payment intent's mapped state.
type PaymentIntentState string

const (
	PaymentIntentRequiresPaymentMethod PaymentIntentState = "requires_payment_method"
	PaymentIntentRequiresAction        PaymentIntentState = "requires_action"
	PaymentIntentProcessing            PaymentIntentState = "processing"
	PaymentIntentSucceeded             PaymentIntentState = "succeeded"
	PaymentIntentCanceled              PaymentIntentState = "canceled"
	PaymentIntentFailed                PaymentIntentState = "failed"
)

// Valid reports whether the state is one this binary knows.
func (s PaymentIntentState) Valid() bool {
	switch s {
	case PaymentIntentRequiresPaymentMethod, PaymentIntentRequiresAction, PaymentIntentProcessing,
		PaymentIntentSucceeded, PaymentIntentCanceled, PaymentIntentFailed:
		return true
	}
	return false
}

// PaymentStatus maps the intent state onto the deposit's payment-status
// aggregate. `requires_payment_method` is "waiting for the customer to present a
// card" — the intent analogue of an open session — and maps to
// CHECKOUT_CREATED. An unrecognised state maps to PROCESSING, nonterminal: an
// unknown provider state is one the sweep should keep asking about, and a
// terminal guess would abandon a payment that may have settled.
func (s PaymentIntentState) PaymentStatus() PaymentStatus {
	switch s {
	case PaymentIntentSucceeded:
		return PaymentSucceeded
	case PaymentIntentCanceled:
		return PaymentCancelled
	case PaymentIntentFailed:
		return PaymentFailed
	case PaymentIntentRequiresAction:
		return PaymentRequiresAction
	case PaymentIntentRequiresPaymentMethod:
		return PaymentCheckoutCreated
	case PaymentIntentProcessing:
		return PaymentProcessing
	}
	return PaymentProcessing
}

// SetupState is a setup / consent's mapped state.
type SetupState string

const (
	SetupRequiresAction SetupState = "requires_action"
	SetupProcessing     SetupState = "processing"
	SetupSucceeded      SetupState = "succeeded"
	SetupCanceled       SetupState = "canceled"
	SetupFailed         SetupState = "failed"
)

// RefundState is a provider refund object's mapped state.
type RefundState string

const (
	RefundPending   RefundState = "pending"
	RefundSucceeded RefundState = "succeeded"
	RefundFailed    RefundState = "failed"
	RefundCanceled  RefundState = "canceled"
)

// Valid reports whether the state is one of the four the schema admits.
func (s RefundState) Valid() bool {
	switch s {
	case RefundPending, RefundSucceeded, RefundFailed, RefundCanceled:
		return true
	}
	return false
}

// Terminal reports whether the provider will not move this refund again. An
// EMPTY or unknown state is NOT terminal: "I do not recognise this status" must
// never license a second create.
func (s RefundState) Terminal() bool {
	switch s {
	case RefundSucceeded, RefundFailed, RefundCanceled:
		return true
	case RefundPending:
		return false
	}
	return false
}

// ── The registry (MP-1, MP-4, MP-5) ──────────────────────────────────────────

// ProviderAvailability is the optional availability report of an adapter whose
// provider was unreachable at boot (MP-12). An adapter that does not implement
// it is always available.
type ProviderAvailability interface {
	Available() bool
}

// ProviderRegistry maps a provider name to a built adapter and names the one
// new purchases go to. The deposit service holds the registry, not one
// provider; every code path that once called `s.provider.X(dep…)` resolves the
// adapter from the ROW's provider.
type ProviderRegistry struct {
	byName       map[ProviderName]PaymentProvider
	defaultName  ProviderName
	ordered      []ProviderName
	defaultKnown bool
}

// NewProviderRegistry builds a registry. `defaultProvider` MUST name one of the
// registered adapters (MP-5); an empty registry with an empty default is legal
// and is what a deployment with no payment credential gets.
func NewProviderRegistry(defaultProvider ProviderName, providers ...PaymentProvider) (*ProviderRegistry, error) {
	r := &ProviderRegistry{byName: map[ProviderName]PaymentProvider{}}
	for _, p := range providers {
		if p == nil {
			continue
		}
		name := p.Name()
		if !name.Valid() {
			return nil, ErrInternal("provider registry: adapter reports unknown provider name "+string(name), nil)
		}
		if _, dup := r.byName[name]; dup {
			return nil, ErrInternal("provider registry: provider "+string(name)+" registered twice", nil)
		}
		if p.Capabilities().DisputeListingByTime {
			// The capability is a PROMISE the discovery pass relies on (plan §5.7); an
			// adapter that declares it without the method would silently leave lost
			// dispute webhooks undiscovered. Refused at boot, where it is a wiring
			// error, rather than logged on every sweep.
			if _, ok := p.(DisputeDiscoverer); !ok {
				return nil, ErrInternal("provider registry: adapter "+string(name)+
					" declares DisputeListingByTime but implements no DiscoverDisputes", nil)
			}
		}
		r.byName[name] = p
		r.ordered = append(r.ordered, name)
	}
	sort.Slice(r.ordered, func(i, j int) bool { return r.ordered[i] < r.ordered[j] })
	if len(r.byName) == 0 {
		if defaultProvider != "" {
			return nil, ErrInternal("provider registry: TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER names "+
				string(defaultProvider)+" but no provider is configured", nil)
		}
		return r, nil
	}
	if defaultProvider == "" {
		return nil, ErrInternal("provider registry: TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER is required "+
			"whenever a payment provider is configured, and it has no default (MP-5)", nil)
	}
	if _, ok := r.byName[defaultProvider]; !ok {
		return nil, ErrInternal("provider registry: TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER="+
			string(defaultProvider)+" is not a configured provider (configured: "+r.namesText()+")", nil)
	}
	r.defaultName, r.defaultKnown = defaultProvider, true
	return r, nil
}

func (r *ProviderRegistry) namesText() string {
	out := make([]string, 0, len(r.ordered))
	for _, n := range r.ordered {
		out = append(out, string(n))
	}
	return strings.Join(out, ", ")
}

// Names lists the configured providers, sorted.
func (r *ProviderRegistry) Names() []ProviderName {
	out := make([]ProviderName, len(r.ordered))
	copy(out, r.ordered)
	return out
}

// Len is how many providers are configured.
func (r *ProviderRegistry) Len() int { return len(r.byName) }

// DefaultName is the provider new purchases go to (MP-5).
func (r *ProviderRegistry) DefaultName() ProviderName { return r.defaultName }

// Default returns the default adapter, refusing when none is configured.
func (r *ProviderRegistry) Default() (PaymentProvider, error) {
	if !r.defaultKnown {
		return nil, ErrProviderNotConfigured("")
	}
	return r.Get(r.defaultName)
}

// Get resolves the adapter for a row's provider. A provider not in the
// registry is a RECORDED REFUSAL with its own code, never a fallback to the
// default (MP-4); an adapter that reports itself unavailable answers a
// retryable 503 (MP-12).
func (r *ProviderRegistry) Get(name ProviderName) (PaymentProvider, error) {
	if name == "" {
		// Rows written before the provider column existed read as Stripe; the
		// store fills the column, so an empty name here is a programming error on
		// a path that built facts by hand. Refused rather than defaulted.
		return nil, ErrProviderNotConfigured(name)
	}
	p, ok := r.byName[name]
	if !ok {
		return nil, ErrProviderNotConfigured(name)
	}
	if a, ok := p.(ProviderAvailability); ok && !a.Available() {
		return nil, ErrProviderUnavailable(name)
	}
	return p, nil
}

// Has reports whether a provider is configured, without the availability check.
func (r *ProviderRegistry) Has(name ProviderName) bool {
	_, ok := r.byName[name]
	return ok
}

// Each calls fn for every configured adapter, in name order.
func (r *ProviderRegistry) Each(fn func(PaymentProvider)) {
	for _, n := range r.ordered {
		fn(r.byName[n])
	}
}

// CodeProviderNotConfigured is the refusal for a row whose provider this
// deployment has no adapter for (MP-4).
const CodeProviderNotConfigured = "provider_not_configured"

// ErrProviderNotConfigured is MP-4's recorded refusal: the row names a provider
// this process cannot talk to, and asking a different provider about it would
// be asking the wrong company about somebody else's object.
//
// Terminal (the configuration will not change under a retry loop) and paging:
// a deposit, dispute or refund that cannot be routed is money nobody is
// watching.
func ErrProviderNotConfigured(name ProviderName) *ProtocolError {
	msg := "no payment provider is configured"
	if name != "" {
		msg = "payment provider " + string(name) + " is not configured on this deployment; " +
			"the row is left as it is rather than routed to another provider"
	}
	return &ProtocolError{
		Code: CodeProviderNotConfigured, Status: http.StatusConflict,
		Message: msg, Rule: "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// ErrProviderUnavailable is MP-12's degraded answer: the adapter is registered
// and its credential was never rejected, but the provider could not be reached
// at boot and the background retry has not succeeded yet. Retryable, 503.
func ErrProviderUnavailable(name ProviderName) *ProtocolError {
	return &ProtocolError{
		Code: CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "payment provider " + string(name) + " is unavailable: it could not be reached " +
			"at boot and is being retried in the background",
		Rule: "MP-12", Alert: billingcontract.AlertWarn, Retryable: true,
	}
}
