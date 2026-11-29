package billing

import (
	"context"
	"net/http"
	"strings"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Self-serve card entry (plan P2): the deposit KIND, the card-entry mode a
// deployment offers, the saved-card projection, the auto top-up policy and the
// activation ops verb.
//
// Everything here is a domain type or a port. The money rules are unchanged —
// an Elements deposit and an auto top-up deposit credit through the same
// settlement command as a Checkout one, keyed on the same `(effect_type,
// source_id)` — and what this file adds is the vocabulary the new paths need to
// say WHICH provider object a deposit owns and WHICH card a job may charge.

// DepositKind says how a deposit was created, and therefore which provider
// object anchors it and which idempotency namespace a re-drive presents.
//
// It is written once at CREATED and is immutable (the schema's guard): a
// deposit whose kind changed is a deposit whose persisted provider request no
// longer describes its provider object.
type DepositKind string

const (
	// DepositKindCheckout is the hosted-page flow (B3). Anchored on the hosted
	// session where the provider has one (Stripe Checkout) and on the payment
	// intent where it does not (Airwallex) — see [Deposit.Anchor].
	DepositKindCheckout DepositKind = "checkout"
	// DepositKindElements is the in-page card form: a PaymentIntent this service
	// creates directly and the customer's browser confirms with the provider's
	// browser SDK. Anchored on the intent — there is no session.
	DepositKindElements DepositKind = "elements"
	// DepositKindAutoTopup is the background job's PaymentIntent, confirmed
	// off-session against the wallet's default saved card. Anchored on the
	// intent, like Elements.
	DepositKindAutoTopup DepositKind = "auto_topup"
)

// Valid reports whether the kind is one this binary knows.
func (k DepositKind) Valid() bool {
	switch k {
	case DepositKindCheckout, DepositKindElements, DepositKindAutoTopup:
		return true
	}
	return false
}

// AnchoredOnPaymentIntent reports whether this KIND of deposit is created as a
// payment intent rather than a hosted page. It decides the request shape and
// the re-drive decoder; the READ side asks the row instead
// ([Deposit.Anchor]), because a hosted-page deposit on a provider with no
// session object is anchored on an intent too.
func (k DepositKind) AnchoredOnPaymentIntent() bool {
	return k == DepositKindElements || k == DepositKindAutoTopup
}

// CardEntryMode is the deployment's default card-entry surface, and the two
// values a purchase request may name in its `mode` field.
type CardEntryMode string

const (
	CardEntryElements CardEntryMode = "elements"
	CardEntryCheckout CardEntryMode = "checkout"
)

// ParseCardEntryMode accepts the two spellings and nothing else. Empty is the
// caller's "use the deployment default", reported as such.
func ParseCardEntryMode(s string) (CardEntryMode, bool) {
	switch CardEntryMode(strings.ToLower(strings.TrimSpace(s))) {
	case CardEntryElements:
		return CardEntryElements, true
	case CardEntryCheckout:
		return CardEntryCheckout, true
	}
	return "", false
}

// ReceiptMode says which receipt a deposit DTO PREFERS to publish. It is a
// preference, not a guarantee: a SUCCEEDED deposit always has a receipt
// (MP-14), and when its provider has no receipt URL the Tokamak receipt is
// published regardless of mode.
type ReceiptMode string

const (
	ReceiptModeBoth ReceiptMode = "both"
	// ReceiptModeProvider publishes the provider's receipt link. Spelled
	// `provider` in configuration; `stripe` is accepted as an alias for one
	// release, and the config route keeps ANSWERING `stripe` until the contract
	// release so an old web build's parser keeps passing (plan §7).
	ReceiptModeProvider ReceiptMode = "provider"
	ReceiptModeTokamak  ReceiptMode = "tokamak"
)

// receiptModeStripeAlias is the pre-multi-provider spelling of
// [ReceiptModeProvider], accepted on input and still emitted on the wire.
const receiptModeStripeAlias = "stripe"

// ParseReceiptMode accepts the three spellings plus the `stripe` alias; empty
// means `both`.
func ParseReceiptMode(s string) (ReceiptMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(ReceiptModeBoth), "":
		return ReceiptModeBoth, true
	case string(ReceiptModeProvider), receiptModeStripeAlias:
		return ReceiptModeProvider, true
	case string(ReceiptModeTokamak):
		return ReceiptModeTokamak, true
	}
	return "", false
}

// WireValue is what GET /v1/billing/config answers for the mode. `provider` is
// still spelled `stripe` there, because the deployed web client refuses any
// other word (plan §7: the vocabulary changes in the contract release, after
// the new web build is out).
func (m ReceiptMode) WireValue() string {
	if m == ReceiptModeProvider {
		return receiptModeStripeAlias
	}
	return string(m)
}

// PublishesProviderReceipt / PublishesTokamakReceipt are the two halves of the
// mode, named so the DTO reads as a statement rather than a comparison.
func (m ReceiptMode) PublishesProviderReceipt() bool {
	return m == ReceiptModeBoth || m == ReceiptModeProvider
}
func (m ReceiptMode) PublishesTokamakReceipt() bool {
	return m == ReceiptModeBoth || m == ReceiptModeTokamak
}

// PublishesTokamakReceiptFor applies MP-14: the Tokamak receipt is published
// when the mode asks for it OR when the deposit's provider has no receipt of
// its own, so a SUCCEEDED deposit never goes without one.
func (m ReceiptMode) PublishesTokamakReceiptFor(providerHasReceipt bool) bool {
	return m.PublishesTokamakReceipt() || !providerHasReceipt
}

// Self-serve protocol codes.
const (
	// CodePaymentDeclined is a card the provider refused. It travels on a
	// deposit's `failure_code` rather than as an HTTP refusal — the deposit row is
	// the record of the attempt — and here as the code a saved-card verb answers
	// when the provider refuses the card outright.
	CodePaymentDeclined = "payment_declined"
	// CodeConflict is the generic 409 for a self-serve state refusal: detaching
	// the only card while auto top-up is on, reading a receipt for an unsettled
	// deposit.
	CodeConflict = "conflict"
	// CodePaymentMethodNotFound is the 404 for an unknown or foreign saved card.
	CodePaymentMethodNotFound = "payment_method_not_found"
	// CodeCardEntryUnavailable is the 503 an Elements purchase gets on a
	// deployment with no publishable key: the surface exists, the credential the
	// browser needs does not.
	CodeCardEntryUnavailable = "card_entry_unavailable"
	// CodeActivationRefused is the ops verb's refusal of a transition the runbook
	// forbids — ENFORCED before the ENFORCING cutover has passed.
	CodeActivationRefused = "activation_transition_refused"
	// CodeCardUnusable is the 409 for a saved card the provider still holds but
	// will not charge right now (a paused or unverified consent, plan §5.8). The
	// card stays attached; the purchase or top-up naming it is refused.
	CodeCardUnusable = "card_unusable"
)

// ErrCardUnusable refuses a charge against a card the provider reports present
// but not chargeable.
func ErrCardUnusable(id string) *ProtocolError {
	return &ProtocolError{
		Code: CodeCardUnusable, Status: http.StatusConflict,
		Message: "payment method " + id + " is saved but the provider reports it as not " +
			"chargeable right now; choose another card or re-verify this one",
		Rule: "MP-13", Alert: billingcontract.AlertNone,
	}
}

// ErrPaymentMethodNotFound is the 404 for a saved card the caller does not own.
// The SAME answer for "no such row" and "somebody else's row", deliberately.
func ErrPaymentMethodNotFound(id string) *ProtocolError {
	return &ProtocolError{
		Code: CodePaymentMethodNotFound, Status: http.StatusNotFound,
		Message: "no payment method " + id + " exists",
		Alert:   billingcontract.AlertNone, NoStore: true,
	}
}

// ErrSelfServeConflict is a 409 with the generic code and a specific message.
func ErrSelfServeConflict(msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeConflict, Status: http.StatusConflict,
		Message: msg, Alert: billingcontract.AlertNone,
	}
}

// ErrCardEntryUnavailable is the 503 for an Elements purchase with no
// publishable key configured.
func ErrCardEntryUnavailable() *ProtocolError {
	return &ProtocolError{
		Code: CodeCardEntryUnavailable, Status: http.StatusServiceUnavailable,
		Message: "in-page card entry is not configured on this deployment " +
			"(the default provider has no browser credential configured); use checkout mode",
		Rule: "P2-card-entry", Alert: billingcontract.AlertWarn, Retryable: true,
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Saved cards
// ─────────────────────────────────────────────────────────────────────────────

// PaymentMethod is one saved card, as this service projects it.
//
// Stripe is the authority for whether the card exists; this row adds the two
// facts the provider does not hold for us — the wallet it belongs to and whether
// the auto top-up job may charge it.
type PaymentMethod struct {
	PaymentMethodID string
	WalletID        string
	SubjectID       string
	// Provider is the adapter the card lives at; a purchase naming this card is
	// created on it (MP-5). ProviderPaymentMethodID is the chargeable handle at
	// that provider.
	Provider                ProviderName
	ProviderPaymentMethodID string
	Brand                   string
	Last4                   string
	ExpMonth                int
	ExpYear                 int
	IsDefault               bool
	AttachedAt              time.Time
	DetachedAt              *time.Time
}

// Attached reports whether the local card has been detached. A provider can
// temporarily make an attached card unusable; purchases re-read that state.
func (p PaymentMethod) Attached() bool { return p.DetachedAt == nil }

// UpsertPaymentMethodCommand records a card the provider reports.
type UpsertPaymentMethodCommand struct {
	SubjectID string
	Card      ProviderPaymentMethod
	// MakeDefaultIfFirst promotes the card when the wallet has no default. It is
	// the "first card becomes default" rule, and it is a flag rather than
	// unconditional because a list reconciliation must not promote a card the
	// customer never chose.
	MakeDefaultIfFirst bool
	Now                time.Time
}

// SetupIntentClaim is the (subject, client key) idempotency record for a
// SetupIntent create.
type SetupIntentClaim struct {
	SubjectID              string
	WalletID               string
	ClientOpKey            string
	Provider               ProviderName
	ProviderIdempotencyKey string
	// ProviderRequest is the request body material, persisted before the first
	// provider call and replayed VERBATIM by every retry (MP-10, plan §5.5).
	// ProviderIdempotencyKeySent is the key as the adapter presented it.
	ProviderRequest            []byte
	ProviderIdempotencyKeySent string
	// Attempts counts provider creates presented for this claim. After
	// [SetupClaimAttempts] outside the provider's documented idempotency window
	// the claim is CLOSED (409 setup_closed): a setup is a browser interaction
	// with a fresh client key each time, so there is nothing to recover.
	Attempts int
	// SetupIntentID is empty until the provider's answer was stamped.
	SetupIntentID string
	CreatedAt     time.Time
}

// SetupClaimAttempts is the bound on ambiguous setup creates before the claim is
// closed (plan §5.5).
const SetupClaimAttempts = 3

// Closed reports whether the claim spent its attempts without recording a setup
// and the provider's window no longer makes a re-present a replay.
func (c SetupIntentClaim) Closed(policy IdempotencyPolicy, now time.Time) bool {
	if c.SetupIntentID != "" || c.Attempts == 0 {
		// Bound, or never presented: nothing to re-drive.
		return false
	}
	// At least one create was presented and its outcome is unknown. Inside a
	// DOCUMENTED window a re-present is a replay, bounded by the attempt count;
	// outside one — or with an unknown window (MP-10) — the very first ambiguous
	// attempt closes the claim, because a second present could mint a second
	// setup.
	if !policy.ReDriveAllowed(now.Sub(c.CreatedAt)) {
		return true
	}
	return c.Attempts >= SetupClaimAttempts
}

// CodeSetupClosed is the 409 a closed setup claim answers: start a new one.
const CodeSetupClosed = "setup_closed"

// ErrSetupClosed tells the client to start a new setup with a fresh key.
func ErrSetupClosed(clientOpKey string) *ProtocolError {
	return &ProtocolError{
		Code: CodeSetupClosed, Status: http.StatusConflict,
		Message: "setup " + clientOpKey + " could not be created at the provider after " +
			itoa64(SetupClaimAttempts) + " attempts and is closed; start a new setup with a new client_operation_key",
		Rule: "MP-10", Alert: billingcontract.AlertWarn,
	}
}

// PaymentMethodStore is the saved-card port. Discovered on the concrete store
// rather than required on DepositStore, so the B3 fakes keep compiling.
type PaymentMethodStore interface {
	// ReadSubjectByProviderCustomer resolves a (provider, customer id) pair to
	// OUR subject through the customer binding we wrote — never through metadata
	// (MP-2).
	ReadSubjectByProviderCustomer(ctx context.Context, provider ProviderName, customerID string) (string, error)
	UpsertPaymentMethod(ctx context.Context, cmd UpsertPaymentMethodCommand) (PaymentMethod, bool, error)
	ListPaymentMethods(ctx context.Context, subjectID string) ([]PaymentMethod, error)
	ReadPaymentMethod(ctx context.Context, subjectID, paymentMethodID string) (PaymentMethod, error)
	SetDefaultPaymentMethod(ctx context.Context, subjectID, paymentMethodID string, now time.Time) (PaymentMethod, error)
	// DetachPaymentMethod marks the card detached and, when it was the default,
	// promotes the oldest remaining attached card. It REFUSES (CodeConflict) when
	// auto top-up is enabled and this is the only attached card.
	//
	// `detach` is the PROVIDER's detach. The store calls it after the last-card
	// rule has passed and before anything is written, holding a per-subject
	// card-configuration lock that serializes detaches (and auto top-up
	// enables) — but NOT the wallet row lock, which every money operation
	// takes and which must never be held across a provider call. The
	// provider's detach is irreversible and the projection's detached_at is
	// write-once, so the order is "decide under the card lock, ask the
	// provider, then record under the wallet lock": a provider failure writes
	// nothing, and a second concurrent detach of a two-card wallet waits for
	// the card lock and is then refused BEFORE it reaches the provider.
	DetachPaymentMethod(ctx context.Context, subjectID, paymentMethodID string, now time.Time,
		detach func(ctx context.Context, stripePaymentMethodID string) error) (DetachResult, error)
	// MarkPaymentMethodDetached is the webhook's write: by (provider, id),
	// idempotent.
	MarkPaymentMethodDetached(ctx context.Context, provider ProviderName, providerPaymentMethodID string, now time.Time) (PaymentMethod, bool, error)
	// ReconcilePaymentMethods makes the table agree with ONE provider's list:
	// cards that provider holds are upserted, cards it no longer holds are marked
	// detached. Only rows of that provider are touched (plan §5.8: per
	// (provider, customer) reconciliation). Returns every attached card of the
	// subject afterwards, all providers.
	//
	// `knownBefore` is the projection's attached provider ids as read BEFORE the
	// provider was asked, and only THOSE rows may be detached by this call. The
	// provider's list is necessarily read outside the wallet lock, so a card the
	// webhook attached while the list was in flight is absent from the list
	// through no fault of its own; detaching it would be final (detached_at is
	// write-once) and would silently stop auto top-up charging a card the
	// provider still holds. A row not in the snapshot is newer than the list
	// and is left for the next read to judge.
	ReconcilePaymentMethods(ctx context.Context, subjectID string, provider ProviderName,
		cards []ProviderPaymentMethod, knownBefore []string, now time.Time) ([]PaymentMethod, error)
	ClaimSetupIntent(ctx context.Context, subjectID, clientOpKey string, provider ProviderName,
		providerIdempotencyKey string, now time.Time) (SetupIntentClaim, bool, error)
	// PersistSetupRequest records the request body and the key as sent, once,
	// BEFORE the provider is called (MP-10).
	PersistSetupRequest(ctx context.Context, subjectID, clientOpKey string, request []byte, keySent string) error
	// RecordSetupAttempt counts one provider create presented for the claim and
	// returns the new count.
	RecordSetupAttempt(ctx context.Context, subjectID, clientOpKey string) (int, error)
	StampSetupIntent(ctx context.Context, subjectID, clientOpKey, setupIntentID string) error
}

// DetachResult reports a detachment.
type DetachResult struct {
	Detached PaymentMethod
	// PromotedDefault is the card that became the default because the detached
	// one was, or nil.
	PromotedDefault *PaymentMethod
}

// SetupIntentIdempotencyKey derives the setup key from the wallet and the
// client's key. The client key is hashed: it may be 255 characters and a
// provider idempotency key may not exceed that. An adapter whose limit is
// shorter than this string derives a fixed-length key FROM it (MP-10).
func SetupIntentIdempotencyKey(walletID, clientOpKey string) string {
	return "setup-intent:" + walletID + ":" + hashString(clientOpKey)[:32]
}

// ─────────────────────────────────────────────────────────────────────────────
// Auto top-up
// ─────────────────────────────────────────────────────────────────────────────

// AutoTopupPolicy is the wallet's policy as a customer reads it.
type AutoTopupPolicy struct {
	Enabled        bool
	Threshold      money.Amount
	Amount         money.Amount
	Failures       int
	DisabledReason string
	LastAttemptAt  *time.Time
	LastDepositID  string
	// DefaultCard is the card the job would charge, or nil.
	DefaultCard *PaymentMethod
}

// CodeAutoTopupNotEligible is the claim's refusal of an unattended charge whose
// wallet stopped qualifying between the job's scan and the charge: the feature
// was switched off, the wallet was frozen, debt is outstanding, or the available
// balance climbed back above the threshold (the customer topped up by hand while
// the job was working through the rest of its batch). Re-checked under the
// wallet lock at the purchase claim (ledger.CreatePurchase), because the
// candidate query reads none of those with a lock.
const CodeAutoTopupNotEligible = "auto_topup_not_eligible"

// AutoTopupDisabledAmountNotPurchasable is the disabled_reason the JOB writes
// when the stored amount is one the purchase path refuses before any provider
// is asked — the fee schedule tightened after the policy was set, so the amount
// that validated at set-time is now below the minimum, above the maximum or
// misaligned. Unlike a decline code it is not the provider's word; it is ours,
// and the customer's remedy is a new amount, not a new card.
const AutoTopupDisabledAmountNotPurchasable = "amount_not_purchasable"

// SetAutoTopupCommand is the PUT.
type SetAutoTopupCommand struct {
	SubjectID string
	Enabled   bool
	Threshold money.Amount
	Amount    money.Amount
	Now       time.Time
}

// AutoTopupCandidate is one wallet the job should top up now.
type AutoTopupCandidate struct {
	SubjectID   string
	WalletID    string
	Amount      money.Amount
	DefaultCard PaymentMethod
}

// AutoTopupOutcomeCommand records what one attempt did.
type AutoTopupOutcomeCommand struct {
	SubjectID string
	DepositID string
	// Failed is a provider DECLINE, not a transport failure: only a decline counts
	// towards MaxFailures, because a 503 from the provider says nothing about the
	// card.
	Failed bool
	Reason string
	// MaxFailures is the threshold at which the policy is switched off.
	MaxFailures int
	// Permanent switches the policy off on THIS failure regardless of the count.
	// It is for a refusal that is deterministic — the purchase path rejected the
	// stored amount before any provider call — where "try again next pass" can
	// only produce the same refusal forever, and counting towards MaxFailures
	// would be counting something that is not a card verdict. Meaningful only
	// with Failed.
	Permanent bool
	Now       time.Time
}

// AutoTopupStore is the auto top-up port.
type AutoTopupStore interface {
	ReadAutoTopup(ctx context.Context, subjectID string) (AutoTopupPolicy, error)
	SetAutoTopup(ctx context.Context, cmd SetAutoTopupCommand) (AutoTopupPolicy, error)
	// ListAutoTopupCandidates selects wallets with the policy enabled, available
	// below the threshold, not frozen, no outstanding debt, no nonterminal auto
	// deposit and a default card.
	ListAutoTopupCandidates(ctx context.Context, now time.Time, limit int) ([]AutoTopupCandidate, error)
	RecordAutoTopupOutcome(ctx context.Context, cmd AutoTopupOutcomeCommand) (AutoTopupPolicy, error)
	CountAutoTopupDisabled(ctx context.Context) (int, error)
}

// AutoTopupClientKey is the deposit's client_operation_key, and it is what makes
// a crash — or two replicas — unable to double-charge: every attempt inside one
// interval bucket presents the same key and is a replay of the same purchase.
func AutoTopupClientKey(walletID string, bucket int64) string {
	return "autotopup:" + walletID + ":" + itoa64(bucket)
}

// ─────────────────────────────────────────────────────────────────────────────
// Activation (the ops verb)
// ─────────────────────────────────────────────────────────────────────────────

// SetActivationCommand is POST /internal/v1/ops/wallets/{subject}/activation.
type SetActivationCommand struct {
	SubjectID   string
	State       ActivationState
	EffectiveAt *time.Time
	Reason      string
	// Actor comes from the ops PRINCIPAL, never from the body.
	Actor string
	Force bool
	Now   time.Time
}

// Validate rejects a malformed command.
func (c SetActivationCommand) Validate() error {
	if err := ValidateSubjectID(c.SubjectID); err != nil {
		return err
	}
	valid := false
	for _, s := range AllActivationStates() {
		if s == c.State {
			valid = true
		}
	}
	if !valid {
		return ErrInvalidRequest("unknown activation state " + string(c.State))
	}
	if strings.TrimSpace(c.Reason) == "" {
		return ErrInvalidRequest("an activation change requires a reason: it is audited")
	}
	if strings.TrimSpace(c.Actor) == "" {
		return ErrInvalidRequest("an activation change requires an actor")
	}
	return nil
}

// ActivationTransitionAllowed is the runbook's two-phase rule: ENFORCED is
// reachable only from ENFORCING whose effective_at has PASSED, unless the
// operator forces it. Every other transition is an operator's call.
//
// The rule exists because ENFORCING is the announcement and ENFORCED is the
// switch: a wallet moved straight to ENFORCED was never told, and the first thing
// its owner learns is a 402.
func ActivationTransitionAllowed(current Wallet, to ActivationState, now time.Time, force bool) error {
	if to != ActivationEnforced || force {
		return nil
	}
	if current.ActivationState == ActivationEnforced {
		return nil
	}
	if current.ActivationState == ActivationEnforcing && current.ActivationEffectiveAt != nil &&
		!current.ActivationEffectiveAt.After(now) {
		return nil
	}
	return &ProtocolError{
		Code: CodeActivationRefused, Status: http.StatusConflict,
		Message: "wallet is " + string(current.ActivationState) + "; ENFORCED is reachable only from " +
			"ENFORCING with a past effective_at (the two-phase rule), or with force=true",
		Rule: "P2-activation", Alert: billingcontract.AlertNone,
	}
}

// ActivationStore is the ops verb's port.
type ActivationStore interface {
	SetActivation(ctx context.Context, cmd SetActivationCommand) (Wallet, error)
}

// SubjectKindReader answers whether a subject is a personal account, for the fee
// tier. Discovered on the store; a store that cannot answer prices every subject
// against the `any` schedule.
type SubjectKindReader interface {
	SubjectIsPersonal(ctx context.Context, subjectID string) (bool, error)
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
