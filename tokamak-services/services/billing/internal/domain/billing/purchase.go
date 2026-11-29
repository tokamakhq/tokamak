package billing

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tokamak/contract/billingcontract"
)

// PurchaseOperation is the client-idempotency record for one deposit request
// (plan §4.5, §5 row B3).
//
// Its job is to make a retry a REPLAY. The client supplies a key, `(org, key)`
// is UNIQUE, and the row is written — with the Stripe idempotency key and the
// deposit id — BEFORE Stripe is contacted. That ordering is the whole design:
// it is what makes a crash between "we decided to charge" and "we charged"
// recoverable, because the retry presents Stripe the same key and Stripe replays
// its own answer instead of creating a second session.
type PurchaseOperation struct {
	ID          string
	SubjectID   string
	WalletID    string
	ClientOpKey string
	// RequestHash is what distinguishes a retry from a collision. Same key and
	// same hash is a replay; same key and a DIFFERENT hash is two intents
	// sharing a name, and it gets a 409 rather than either answer.
	RequestHash string
	DepositID   string
	// Provider is the adapter the operation was claimed on (MP-5).
	Provider ProviderName
	// ProviderIdempotencyKey is DERIVED from the operation, never random. The
	// donor's `idempotencyKeyFor(orderID)` is the pattern, including its
	// namespacing: a provider replays by key ALONE, so one string reused across
	// two operations returns a checkout session where a refund was requested.
	ProviderIdempotencyKey string
	// ProviderIdempotencyKeySent is the key as the ADAPTER presented it when its
	// limit is shorter than ours (MP-10) — derived from ProviderIdempotencyKey,
	// never from the body, and persisted so an operator can search the provider
	// by it. Empty when the adapter sent the key unchanged.
	ProviderIdempotencyKeySent string
	// ProviderConfirmRequest and ProviderConfirmIdempotencyKeySent are MP-15's
	// second step, persisted BEFORE the confirm call for a provider that confirms
	// a saved-card charge in a second call. A deposit found bound to an intent
	// with a persisted confirm and no recorded outcome is a confirm of unknown
	// outcome, and it is PARKED rather than re-confirmed (plan §5.8, §10 Q1).
	ProviderConfirmRequest            []byte
	ProviderConfirmIdempotencyKeySent string
	// ProviderRequest is the request body material the first provider call used,
	// persisted before that call and replayed VERBATIM on every re-drive.
	//
	// Its existence is what makes the persisted idempotency key worth anything: a
	// Stripe idempotency key is bound to the body, so re-presenting the key with
	// a recomputed body is rejected — and the body used to carry an `expires_at`
	// derived from the retrying process's clock, so it always differed. The
	// rejection landed exactly in the ambiguous-success case (the first create
	// worked, its response was lost), which is the one case that cannot be
	// resolved by trying again.
	//
	// It also decouples a re-drive from CONFIGURATION and from SECRETS: the
	// return URLs and the HMAC product-binding tag are inside it, so changing the
	// base URL or rotating the binding secret cannot strand a deposit that is
	// already in flight.
	ProviderRequest []byte
	// Response is the answer the first caller got. Stored so a replay returns
	// the IDENTICAL checkout URL rather than a freshly minted one — two live
	// sessions for one deposit is two chances to pay.
	Response  []byte
	CreatedAt time.Time
	UpdatedAt time.Time
	// UpdatedAge is how long ago UpdatedAt was, measured by the DATABASE clock
	// at read time: the one clock every replica shares, so a grace measured
	// against it (parkAmbiguousConfirm) does not shrink or stretch with skew
	// between the replica that stamped the row and the one reading it.
	UpdatedAge time.Duration
}

// CheckoutIdempotencyKey derives the Checkout key for a deposit.
//
// Namespaced per OPERATION (`deposit-checkout:`), following the donor's
// `store-checkout:` / `store-refund:` split for the reason its comment gives:
// Stripe replays by key alone, so a single namespace shared between two
// different calls returns one call's result for the other.
//
// Keyed on the DEPOSIT rather than on the client's key, because the deposit id
// is ours and the client's key is not: a client that reuses a key across two
// orgs, or picks one that collides with an internal namespace, must not be able
// to reach into another deposit's Stripe idempotency space. `(org, client_key)`
// already guarantees one deposit per key, so nothing is lost.
func CheckoutIdempotencyKey(depositID string) string {
	return "deposit-checkout:" + depositID
}

// CustomerIdempotencyKey is the DETERMINISTIC customer-creation key of
// plan §5 B3: `wallet:<id>:customer:v1`.
//
// This is the replacement for the donor's metadata-search identity
// (stripe.go:136-182), and it kills the race rather than narrowing it. The donor
// searched Stripe for a customer carrying the profile id, and Stripe Search is
// eventually consistent — its own comment (stripe.go:162-166) records that two
// concurrent first-time charges both miss and create two Customers.
//
// A deterministic key inverts the guarantee: two concurrent creates present the
// SAME key, and Stripe's idempotency layer returns the SAME customer to both.
// Combined with `wallets.stripe_customer_id UNIQUE` and the conditional
// bind-once UPDATE, the local mapping and the provider's mapping agree by
// construction instead of by timing.
//
// The `:v1` suffix is not decoration. A Stripe idempotency key is bound to the
// request BODY as well as the key, so changing the customer parameters under an
// unchanged key makes Stripe reject the call outright. The suffix is how a
// future parameter change gets a fresh key deliberately, rather than discovering
// it as a production error.
func CustomerIdempotencyKey(walletID string) string {
	return "wallet:" + walletID + ":customer:v1"
}

// HashPurchaseRequest is the canonical request hash.
//
// It covers exactly the fields that change what the customer is charged. The
// currency and the principal are in; nothing else is, because a retry that
// differs only in a field with no monetary meaning is still a retry, and
// hashing it would turn a harmless client difference into a 409.
//
// The encoding is length-prefixed rather than delimiter-joined. A bare
// `currency + ":" + amount` would let two different field splits produce one
// string; that is a theoretical concern for two fields and a real one the moment
// a third is added, and the fix costs one `strconv.Itoa` per field.
func HashPurchaseRequest(currency string, principalMinor int64) string {
	var b strings.Builder
	write := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	write("v1")
	write(strings.ToUpper(currency))
	write(strconv.FormatInt(principalMinor, 10))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// PurchaseRequestTerms are the fields of an INTENT-ANCHORED purchase (Elements,
// saved card, auto top-up) that change what happens to the customer's money —
// not only how much, but from which card, whether that card is kept, and
// whether the customer is present to authenticate.
//
// A Checkout purchase has none of these: the customer chooses the card on the
// provider's page, so [HashPurchaseRequest] over currency and principal is the
// whole of its terms, and that hash is left as it was so claims already in the
// table keep replaying.
type PurchaseRequestTerms struct {
	Currency       string
	PrincipalMinor int64
	Kind           DepositKind
	// PaymentMethodID is the PROVIDER's id of the card to charge, empty for an
	// in-page Elements purchase where the browser collects one.
	PaymentMethodID   string
	SavePaymentMethod bool
	OffSession        bool
}

// HashPurchaseRequestTerms is the request hash for an intent-anchored purchase.
//
// Before it existed the Elements path hashed only currency and principal, so a
// retry under the same client_operation_key naming a DIFFERENT saved card was
// indistinguishable from a replay at the store, which handed back the first
// claim; the app layer then found the card it had resolved did not match and
// answered a baffling 404 for a card that plainly existed. With the card in the
// hash the store sees the field that changed and answers the 409 the contract
// promises for a key reused with different terms.
//
// Same length-prefixed encoding as v1, for the same reason; a distinct version
// tag so the two can never collide on the same bytes.
func HashPurchaseRequestTerms(t PurchaseRequestTerms) string {
	var b strings.Builder
	write := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	write("v2")
	write(strings.ToUpper(t.Currency))
	write(strconv.FormatInt(t.PrincipalMinor, 10))
	write(string(t.Kind))
	write(strings.TrimSpace(t.PaymentMethodID))
	write(strconv.FormatBool(t.SavePaymentMethod))
	write(strconv.FormatBool(t.OffSession))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// ErrPurchaseKeyConflict is the 409 of plan §5 B3's "same key + different amount
// → 409".
//
// It is a conflict rather than a fresh purchase because both readings are
// wrong: honouring the new amount charges something the first request never
// asked for, and replaying the old one returns a session for an amount the
// caller no longer wants. The only honest answer is that the key is already
// spent.
func ErrPurchaseKeyConflict(key string) *ProtocolError {
	return &ProtocolError{
		Code: CodePurchaseKeyConflict, Status: http.StatusConflict,
		Message: "client operation key " + key +
			" was already used for a purchase with different terms; use a new key",
		Rule: "B3-purchase-idempotency", Alert: billingcontract.AlertWarn, NoStore: true,
	}
}
