package billing

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// The P2 half of the provider port: PaymentIntents, SetupIntents and saved
// cards. The narrowness argument in providerport.go changes shape here — there
// IS now a "charge this saved card" verb (CreatePaymentIntent with a payment
// method, off-session, confirmed) — so the discipline that replaces the
// narrowness is the one B3's checkout create already has: a deterministic
// idempotency key derived from the deposit, a request body persisted BEFORE the
// call and replayed verbatim, and a client_operation_key on the auto top-up
// deposit that makes a crash or a second replica a replay rather than a second
// charge.

// CreatePaymentIntentInput is a fully-specified PaymentIntent request.
//
// It is JSON-marshalled into `purchase_operations.provider_request` at claim
// time and unmarshalled on every re-drive, so every field has to be fixed by the
// quote or by the request that created the deposit. Nothing here comes from a
// clock or from configuration.
type CreatePaymentIntentInput struct {
	DepositID  string
	SubjectID  string
	CustomerID string
	// GrossMinor is what the customer is charged: principal + fee + tax (D4).
	GrossMinor     int64
	Currency       string
	PrincipalMinor int64
	FeeMinor       int64
	Description    string
	IdempotencyKey string
	// Binding is the HMAC product binding, exactly as the checkout body carries it.
	Binding string
	// PaymentMethodID is a saved card's provider id, when the caller chose one.
	// With it the intent is CONFIRMED in the create call; without it the browser
	// confirms it with the client secret.
	PaymentMethodID string
	// SaveForFutureUse sets `setup_future_usage=off_session` so the card the
	// customer enters is attached to the customer for the auto top-up job.
	SaveForFutureUse bool
	// OffSession marks the auto top-up job's charge: no customer is present, so
	// an authentication challenge is a decline (`authentication_required`).
	OffSession bool
	// CustomerEmail is NOT sent on the intent. It travels with the persisted body
	// so a customer create re-driven after a crash presents the same customer
	// body under the same deterministic key (see CreateCustomerInput.Email).
	CustomerEmail string `json:",omitempty"`
}

// PaymentIntent is what the provider returned from a create, a confirm or a
// re-read.
type PaymentIntent struct {
	Provider     ProviderName
	ID           string
	ClientSecret string
	// Status is the provider's own vocabulary, verbatim, for operators. Never
	// compared: the adapter maps it into State (MP-7).
	Status string
	// State is the mapped intent state every predicate reads.
	State           PaymentIntentState
	Livemode        bool
	AmountMinor     int64
	Currency        string
	CustomerID      string
	PaymentMethodID string
	LatestChargeID  string
	// Declined is true when the create CONFIRMED the intent and the card was
	// refused. The intent still exists (its id is above) and is recorded on the
	// deposit as its anchor; the deposit goes FAILED with the codes below.
	Declined       bool
	FailureCode    string
	FailureMessage string
}

// RequiresAction reports whether the customer has to complete a challenge (3DS)
// before the payment can settle.
func (p PaymentIntent) RequiresAction() bool { return p.State == PaymentIntentRequiresAction }

// Succeeded reports whether the intent settled in the create call itself, which
// a confirmed saved-card charge normally does.
func (p PaymentIntent) Succeeded() bool { return p.State == PaymentIntentSucceeded }

// PaymentStatus is the deposit status this intent implies, through the mapped
// state (MP-7).
func (p PaymentIntent) PaymentStatus() PaymentStatus { return p.State.PaymentStatus() }

// PaymentIntentIdempotencyKey derives the PaymentIntent key for a deposit. Its
// OWN namespace: a provider replays by key alone, and `deposit-checkout:<id>`
// is a hosted payment's key.
func PaymentIntentIdempotencyKey(depositID string) string {
	return "deposit-payment-intent:" + depositID
}

// CreateSetupIntentInput is a SetupIntent request.
type CreateSetupIntentInput struct {
	WalletID       string
	SubjectID      string
	CustomerID     string
	IdempotencyKey string
}

// SetupIntent is what the provider returned: a Stripe SetupIntent or an
// Airwallex PaymentConsent.
type SetupIntent struct {
	Provider     ProviderName
	ID           string
	ClientSecret string
	// Status is the provider's word, verbatim; State is the mapped one every
	// predicate reads (MP-7).
	Status          string
	State           SetupState
	CustomerID      string
	PaymentMethodID string
	Livemode        bool
}

// Succeeded reports whether the setup verified a chargeable card.
func (s SetupIntent) Succeeded() bool { return s.State == SetupSucceeded }

// ProviderPaymentMethod is one card as the provider reports it.
type ProviderPaymentMethod struct {
	Provider ProviderName
	// ID is the CHARGEABLE handle: a `pm_` id for Stripe, a consent id for
	// Airwallex.
	ID         string
	CustomerID string
	// Usable says the provider will accept a charge against this card now. A
	// card that is present but paused or unverified stays attached locally and
	// is refused with `card_unusable` when named; Stripe reports every card
	// usable.
	Usable   bool
	Brand    string
	Last4    string
	ExpMonth int
	ExpYear  int
	Livemode bool
	Created  time.Time
}

// hashString is a hex SHA-256, for deriving bounded idempotency keys from
// caller-supplied strings.
func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
