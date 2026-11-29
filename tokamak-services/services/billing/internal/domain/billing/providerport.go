package billing

import (
	"context"
	"sort"
	"time"
)

// PaymentProvider is the port every payment adapter implements (R1: the domain
// declares it, infrastructure owns the SDK or HTTP client).
//
// ONE port, N adapters, one registry (plan multi-provider-billing.md MP-1). The
// first version of this comment recorded a decision NOT to port the donor's
// provider registry "for a deployment that has exactly one provider"; a second
// provider revisited that decision, and what was kept is the property that made
// the decision cheap to revisit — the boundary is provider-neutral in its
// types. Amounts are `int64` minor units in every direction (MP-9), ids cross
// as the provider's BARE ids and become keys only in the domain (MP-3), and the
// domain never sees an SDK type.
//
// A note on narrowness: the P2 half below does have a "charge this saved card"
// verb. What replaces the old narrowness argument is the discipline the checkout
// create already has — a deposit-derived idempotency key, a body persisted
// before the call and replayed verbatim, and a client_operation_key per interval
// bucket so a crash is a replay.
type PaymentProvider interface {
	// Name is the registry key and the value written into every row's
	// `provider` column. Nothing in the service branches on it (MP-13); it is
	// routing and persistence only.
	Name() ProviderName
	// Capabilities declares what this provider can do, so the service can offer
	// a surface or fall back rather than discover a 501 at runtime (MP-13).
	Capabilities() ProviderCapabilities
	// IdempotencyPolicy declares the key-length limit and the DOCUMENTED
	// retention window; zero retention means unknown and therefore no automatic
	// re-drive of a money-moving create (MP-10).
	IdempotencyPolicy() IdempotencyPolicy

	// Livemode is the band the configured credential operates in. Compared
	// against the declared deployment band at BOOT (plan §5 B3), and against
	// every inbound webhook event's own livemode (MP-8).
	Livemode() bool

	// VerifyWebhook authenticates an inbound envelope — signature FIRST, then
	// the payload — and returns the parsed event with its band asserted. An
	// adapter whose provider carries no livemode on events fills Livemode from
	// its configured environment (MP-8). Nothing before the signature check may
	// branch on the body.
	VerifyWebhook(env WebhookEnvelope) (ProviderEvent, error)
	// Classify decides what one verified event means, in the domain's own
	// vocabulary. Classification is provider work; what the drain does with the
	// classification is domain work, and the drain imports no adapter (MP-6).
	Classify(ev ProviderEvent) (EventClassification, error)

	// CreateCustomer creates the provider-side customer for a wallet under the
	// DETERMINISTIC idempotency key `wallet:<id>:customer:v1`.
	//
	// Called only from inside [DepositStore.EnsureProviderCustomer]'s wallet lock,
	// and only when no customer is bound yet.
	CreateCustomer(ctx context.Context, in CreateCustomerInput) (string, error)

	// CreateHostedPayment creates the hosted-page payment for a deposit, under
	// an idempotency key derived from the deposit ([CheckoutIdempotencyKey]).
	// The answer carries whichever ids the provider minted and how the browser
	// reaches the page ([HostedLaunch]); the deposit anchors on the ids.
	CreateHostedPayment(ctx context.Context, in CreateCheckoutInput) (HostedPayment, error)

	// ReadPayment fetches the AUTHORITATIVE current state of a deposit's
	// payment, by checkout session id. It is the reconcile sweep's evidence
	// source, and it exists so the sweep never has to infer a payment's state
	// from the absence of a webhook.
	ReadPayment(ctx context.Context, checkoutSessionID string) (ProviderPaymentFacts, error)

	// ReadDispute is the AUTHORITATIVE read of one dispute, and it is what every
	// dispute money effect rests on (B4a).
	//
	// The discipline is B3's, unchanged: a stored webhook payload says what was
	// true when the provider sent it, and a dispute's status is exactly the field
	// that moves afterwards — an event asserting `needs_response` can arrive after
	// the dispute was already won. So the payload attributes and the RE-READ
	// decides.
	ReadDispute(ctx context.Context, disputeID string) (ProviderDisputeFacts, error)

	// ReadCharge is the authoritative read of a charge's CURRENT money state:
	// what has been refunded, whether it is disputed, and the individual refund
	// objects behind the total.
	//
	// It is the evidence source for a dashboard refund. `charge.refunded` carries
	// a charge whose refund list is a snapshot, and a refund can be followed by
	// another; the total we act on is the one the provider reports now.
	ReadCharge(ctx context.Context, chargeID string) (ProviderChargeFacts, error)

	// ListChargeDisputes returns every dispute the provider holds against a
	// charge, and says whether it saw all of them.
	//
	// It exists for the one path that knows a charge is disputed without knowing
	// which dispute did it: a re-read of a deposit's payment reports
	// `charge.disputed = true` and carries no dispute id (Stripe puts no dispute
	// list on a charge). That is the B3 refund/dispute gate's input, and turning
	// it into an idempotent settlement rather than a page is what makes the gate
	// relaxation possible at all. An INCOMPLETE listing is an error to act on,
	// never a short list: the caller refuses rather than guesses.
	ListChargeDisputes(ctx context.Context, chargeID string) (ProviderDisputeListing, error)

	// ReadRefund is the authoritative read of ONE refund object, and it exists for
	// the notification that names nothing else.
	//
	// A refund's `charge` is nullable in the provider's schema, and
	// `charge.refund.updated` is the only event that announces an asynchronous
	// refund settling. Refusing such an event because the payload was thin makes a
	// WITHDRAWAL depend on how the provider chose to serialize it — while the
	// provider will answer the question directly if asked. So: the refund id is
	// always present (it is what the event is about), and this read turns it into
	// the charge and payment intent the settlement needs.
	//
	// Its answers are checked like every other authoritative read: the id it
	// returned must be the id we asked for, and its band must be ours.
	ReadRefund(ctx context.Context, refundID string) (ProviderRefundFacts, error)

	// RefundPayment issues OUR OWN refund of a deposit's principal (B4b).
	//
	// It is the SECOND money-moving provider call this service makes, and it is the
	// only one that moves money OUT — so it carries the same three disciplines the
	// checkout create does, for the same reasons:
	//
	//   - an IDEMPOTENCY KEY derived from the refund order, persisted before the
	//     call, so a crashed or lost response is recoverable by re-presenting it;
	//   - a request body fixed at reservation time and replayed VERBATIM, because a
	//     Stripe idempotency key is bound to the body and a recomputed one is
	//     rejected in exactly the ambiguous case the key exists for;
	//   - `amount` explicitly, because a refund with no amount is a refund of the
	//     GROSS charge, and the platform fee is not refunded at launch (plan D4).
	//
	// "Already refunded" is NOT an error. Two ordinary paths reach it — an operator
	// refunded in the provider dashboard first, and a re-drive after the idempotency
	// key aged out — and reporting either as an outage would make the saga retry a
	// refund that has already happened, forever. It is reported as a RESULT
	// (`AlreadyRefunded`) so the caller, which is the side that knows which refund
	// objects its own orders already own, can converge on the existing one.
	RefundPayment(ctx context.Context, in RefundPaymentInput) (ProviderRefundResult, error)

	// ── P2: PaymentIntents, SetupIntents and saved cards ─────────────────────
	//
	// The "charge this saved card" verb the B3 comment above said did not exist
	// now does (CreatePaymentIntent with a payment method, off-session,
	// confirmed). What replaces the narrowness is the discipline the checkout
	// create already has: a deposit-derived idempotency key, a body persisted
	// before the call and replayed verbatim, and — for the job — a
	// client_operation_key per interval bucket so a crash is a replay.

	// CreatePaymentIntent creates the intent an Elements or auto top-up deposit
	// is anchored on, under [PaymentIntentIdempotencyKey]. A card DECLINE on a
	// confirmed create is a RESULT (PaymentIntent.Declined), not an error: the
	// intent exists and the deposit records it as FAILED.
	//
	// For a provider with `Capabilities().SeparateConfirm` the create is CREATE
	// ONLY (MP-15): the intent comes back unconfirmed, the service stamps its id
	// on the deposit and persists the confirm request, and only then calls
	// ConfirmPaymentIntent.
	CreatePaymentIntent(ctx context.Context, in CreatePaymentIntentInput) (PaymentIntent, error)
	// ConfirmPaymentIntent is the second verb of a two-step saved-card charge
	// (MP-15). A provider that confirms in the create call implements it as a
	// re-read of the intent (Stripe). A declined confirm is a RESULT, never an
	// error.
	ConfirmPaymentIntent(ctx context.Context, in ConfirmPaymentIntentInput) (PaymentIntent, error)
	// ReadPaymentIntent is the authoritative read of an intent-anchored deposit's
	// payment, expanding the latest charge for the receipt and card facts.
	ReadPaymentIntent(ctx context.Context, intentID string) (ProviderPaymentFacts, error)
	// CancelPaymentIntent abandons an intent the customer never confirmed, so an
	// Elements deposit reaches a terminal status the way an expired session does.
	CancelPaymentIntent(ctx context.Context, intentID string) (ProviderPaymentFacts, error)
	CreateSetupIntent(ctx context.Context, in CreateSetupIntentInput) (SetupIntent, error)
	ReadSetupIntent(ctx context.Context, setupIntentID string) (SetupIntent, error)
	// ListPaymentMethods is the authority on which cards a customer holds. Every
	// card the provider still holds is returned, usable or not
	// ([ProviderPaymentMethod.Usable]); a card the provider no longer holds is
	// absent, which is what reconciliation reads as detached.
	ListPaymentMethods(ctx context.Context, customerID string) ([]ProviderPaymentMethod, error)
	ReadPaymentMethod(ctx context.Context, paymentMethodID string) (ProviderPaymentMethod, error)
	DetachPaymentMethod(ctx context.Context, paymentMethodID string) error
	SetCustomerDefaultPaymentMethod(ctx context.Context, customerID, paymentMethodID string) error
}

// RefundPaymentInput is a fully-specified refund request.
//
// It is the struct that gets JSON-marshalled into `refund_orders.provider_request`
// at reservation time and unmarshalled back on every attempt, so EVERY field has
// to be derivable from state that is already immutable by then. Nothing here comes
// from a clock or from configuration — that is what makes the body byte-stable
// across a re-drive, a return-URL change and a secret rotation.
type RefundPaymentInput struct {
	// RefundOrderID is the order this refund belongs to. It rides in the provider's
	// metadata under [RefundOrderMetadataKey], for a human in the Stripe dashboard
	// joining a refund back to our order — and, since the recovery path was
	// hardened, as EVIDENCE that a refund object on our charge is the one this
	// order created. It is still not identity: the authority is our own write-once
	// `provider_refund_id` column, and the tag is only ever allowed to decide in
	// the conservative direction. See that constant.
	RefundOrderID string
	DepositID     string
	// ChargeID is preferred over PaymentIntentID, which INVERTS the donor's
	// preference, and the reason is that our provenance is the other way round: a
	// refundable deposit is by definition a credited one, and the settlement bound
	// `deposits.stripe_charge_id` from verified facts in the same transaction as the
	// credit. The charge is therefore the id we are most sure of, and it is also the
	// object the refund has to be reconciled against afterwards. The intent is the
	// fallback for a deposit whose charge was never recorded.
	ChargeID        string
	PaymentIntentID string
	// AmountMinor is the PRINCIPAL in the provider's minor units. Explicit, because
	// omitting it refunds the gross.
	AmountMinor int64
	Currency    string
	// Reason is the provider's own enum (`requested_by_customer`, `duplicate`,
	// `fraudulent`) or empty. `fraudulent` has a side effect — it adds the card to
	// the provider's block lists — so it is never sent implicitly.
	Reason         string
	IdempotencyKey string
}

// ProviderRefundResult is what the refund call answered.
// It deliberately carries NO "did this call create it" flag. There was one, it
// was set unconditionally on every 2xx from the create endpoint, and it could not
// have been honest: a provider replaying its own stored answer under our
// idempotency key returns the same 200 with the same body as the call that
// created the refund. Nothing read the field, and a field that cannot be computed
// and is not read is a claim waiting to be believed.
type ProviderRefundResult struct {
	Refund   ProviderRefund
	ChargeID string
	IntentID string
	// Livemode is the band of the refund's charge when the response expanded it,
	// and the band of the CONFIGURED CREDENTIAL otherwise. It is never the zero
	// value, because the verifier compares it unconditionally and a default-false
	// would read as "test mode" on a live refund.
	Livemode bool
	// AlreadyRefunded is the provider saying the money has already gone back and it
	// will not do it again. It is a SUCCESS PATH: the caller re-reads the charge and
	// converges on the existing refund object, because the alternative — treating it
	// as a failure — makes the saga retry a completed refund forever.
	AlreadyRefunded bool
	// Source names the call this came from, for the audit trail.
	Source string
}

// ProviderRefundFacts is one refund object read on its own.
//
// It carries the refund PLUS the two identities that make it attributable, which
// is the whole reason to read it: a refund reached through the charge already has
// them, and a refund that named no charge is exactly the case where they have to
// come from somewhere.
type ProviderRefundFacts struct {
	Provider ProviderName
	Refund   ProviderRefund
	ChargeID string
	IntentID string
	Livemode bool
	// Source names the read this came from, for the audit trail.
	Source string
}

// ProviderDisputeFacts is one dispute as the provider currently reports it.
//
// Every identity field is here so attribution can prefer OUR OWN unique columns
// (the charge, then the payment intent) and fall back to metadata only under the
// same gate B3 applies — which is why `Binding` travels: a dispute carries the
// CHARGE's metadata, inherited from `payment_intent_data.metadata` at session
// creation, and the binding tag is the one value in it a foreign caller cannot
// produce.
type ProviderDisputeFacts struct {
	Provider ProviderName
	// DisputeID is the provider's BARE id. [ProviderDisputeFacts.Key] is the
	// dispute row's primary key, the ledger source id and the freeze hold key
	// (MP-3).
	DisputeID string
	ChargeID  string
	IntentID  string
	// Status is the provider's own vocabulary, verbatim, kept beside the mapped
	// state so an operator can compare a row against the provider's dashboard.
	Status string
	// State is the provider status mapped into our own state machine by the
	// bridge — the domain never parses provider vocabulary (R1).
	State  DisputeState
	Reason string
	// AmountMinor is what the provider withdrew, in its own minor units: the
	// GROSS charge, principal plus our fee.
	AmountMinor int64
	Currency    string
	Livemode    bool
	OpenedAt    time.Time
	EvidenceDue *time.Time
	// DepositID, SubjectID and Binding come from the CHARGE's metadata, not the
	// dispute's: we never create a dispute, so a dispute object of ours carries no
	// metadata of ours.
	DepositID string
	SubjectID string
	Binding   string
	// Source names the read this came from, for the audit trail.
	Source string
}

// Key is the qualified dispute key (MP-3).
func (f ProviderDisputeFacts) Key() string { return ProviderKey(f.Provider, f.DisputeID) }

// ProviderRefund is one refund object on a charge.
type ProviderRefund struct {
	Provider ProviderName
	// RefundID is the provider's BARE id. [ProviderRefund.Key] is what the
	// ledger, the settlement registry and the refund-order row key on (MP-3).
	RefundID    string
	AmountMinor int64
	Currency    string
	// Status is the provider's own word, verbatim, for operators. It is never
	// compared: the adapter maps it into State and every predicate reads that
	// (MP-7).
	Status string
	// State is the mapped refund state. Only a SUCCEEDED refund has actually
	// moved money, and acting on a pending or failed one would take credit back
	// for a refund that never landed. Empty means the adapter did not recognise
	// the provider's word — which counts as still in flight.
	State   RefundState
	Reason  string
	Created time.Time
	// Metadata is the refund object's metadata, verbatim. It travels because OUR
	// OWN creates tag themselves with [RefundOrderMetadataKey], and crash recovery
	// needs that tag to tell "the refund I created and lost the response to" from
	// "a refund somebody else issued for the same amount". See that constant for
	// what the tag is and is not allowed to decide.
	Metadata map[string]string
}

// Key is the qualified refund key (MP-3): the ledger source id of the refund's
// reversal, the external-refund settlement key and `refund_orders.provider_refund_id`.
func (r ProviderRefund) Key() string { return ProviderKey(r.Provider, r.RefundID) }

// SucceededStatus reports whether this refund has actually MOVED money.
//
// It reads the MAPPED state (MP-7), so the same answer holds in the three places
// that have to agree — this predicate, the settlement's state switch and the
// `refund_state` CHECK of the schema — whatever word the provider used.
func (r ProviderRefund) SucceededStatus() bool { return r.State == RefundSucceeded }

// TerminalStatus reports whether the provider will not move this refund again.
//
// Exactly three mapped states are terminal — succeeded, failed, canceled — and
// EVERYTHING ELSE, an unmapped status included, is treated as still in flight.
// That default is the safe one for the decision it feeds: whether creating a
// second refund could duplicate this one. "I do not recognise this status" must
// never license a create.
func (r ProviderRefund) TerminalStatus() bool { return r.State.Terminal() }

// NamesRefundOrder reports whether this refund object carries OUR tag for the
// given order.
//
// See [RefundOrderMetadataKey] for why this is evidence rather than identity, and
// for the one direction it is allowed to decide.
func (r ProviderRefund) NamesRefundOrder(refundOrderID string) bool {
	if refundOrderID == "" || len(r.Metadata) == 0 {
		return false
	}
	return r.Metadata[RefundOrderMetadataKey] == refundOrderID
}

// ProviderChargeFacts is a charge's current money state.
type ProviderChargeFacts struct {
	Provider             ProviderName
	ChargeID             string
	IntentID             string
	CustomerID           string
	BalanceTransactionID string
	AmountMinor          int64
	AmountRefundedMinor  int64
	Refunded             bool
	Disputed             bool
	Currency             string
	Livemode             bool
	DepositID            string
	SubjectID            string
	Binding              string
	// Refunds is the individual refund objects. The LEDGER keys one reversal per
	// refund object (LG-12's `provider_reversal_id`), because several partial
	// refunds on one charge are several movements of money.
	//
	// It may be TRUNCATED by the provider: Stripe returns the ten most recent
	// refunds on a charge unless the list is paged. `RefundsComplete` says whether
	// what is here is all of them, and a truncated list must never be summed into
	// a total — see [ProviderChargeFacts.SucceededRefunds].
	Refunds         []ProviderRefund
	RefundsComplete bool
	Source          string
}

// SucceededRefunds returns the refunds that actually moved money, in a TOTAL
// order of our own rather than in the order the provider happened to page them.
//
// The order is load-bearing, which is why it is not the provider's. Each refund's
// reversal is capped by the deposit's exposure at the moment it is applied, so on
// a charge whose refunds together exceed that exposure, whichever refund is
// processed last is the one that books platform loss. Leaving that to Stripe's
// paging means the same charge, re-read after a retry, can attribute the loss to a
// different refund object — and each refund gets exactly ONE ledger effect keyed on
// its own id (LG-7), so the two passes would present divergent financial
// statements for the same money.
//
// `(created ASC, refund_id ASC)` is the same shape LG-11a uses to order debt
// obligations and for the same two reasons: oldest first is the provider's own
// timeline, and the id makes the order total so a tie cannot leave it undefined.
// LG-I13 requires exactly this — an allocation plan is a function of wallet state
// and the amounts, never of the caller's iteration order.
//
// It is also deliberately NOT the whole answer to "did our refund happen": a refund
// created `pending` has moved nothing yet and is absent from this list, while
// still being a refund that exists at the provider and must not be created twice.
// The recovery path therefore reads `Refunds` in full; this projection is for the
// callers that are asking about MONEY (the external-refund reversal, the
// snapshot's consistency sum).
func (f ProviderChargeFacts) SucceededRefunds() []ProviderRefund {
	out := make([]ProviderRefund, 0, len(f.Refunds))
	for _, r := range f.Refunds {
		if r.SucceededStatus() {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].RefundID < out[j].RefundID
	})
	return out
}

// CreateCustomerInput is what the provider needs to create a customer.
//
// It carries the wallet id and the billing subject, and NOTHING derived from the
// request. The donor keyed customer identity on a searchable metadata field and
// then had to defend that search against query-language injection
// (stripe.go:117-132) and case-insensitive metadata matching (stripe.go:155).
// Here the metadata is written for HUMANS reading the Stripe dashboard and is
// never read back as an index, so neither hazard exists.
type CreateCustomerInput struct {
	WalletID  string
	SubjectID string
	// Email and Name are the principal's, from the delegation claims, so the
	// Stripe customer receives Stripe's own receipts. Part of the request BODY
	// under a body-bound idempotency key, which is why the deposit persists the
	// email it was created with (CreateCheckoutInput.CustomerEmail) and a
	// re-drive presents that one rather than whatever the retrying request
	// carries.
	Email string
	Name  string
	// IdempotencyKey is supplied by the caller rather than derived here, so the
	// determinism is visible at the call site and testable without a provider.
	IdempotencyKey string
}

// CreateCheckoutInput is a fully-specified hosted-Checkout request.
type CreateCheckoutInput struct {
	DepositID  string
	SubjectID  string
	CustomerID string
	// GrossMinor is what the customer is charged: principal + fee + tax (D4).
	// Provider minor units, from the deposit's immutable quote.
	GrossMinor int64
	Currency   string
	// PrincipalMinor and FeeMinor travel as metadata only, so a human
	// reconciling in the Stripe dashboard can see the split without joining
	// against our database.
	PrincipalMinor int64
	FeeMinor       int64
	Description    string
	SuccessURL     string
	CancelURL      string
	IdempotencyKey string
	// Binding is the HMAC product binding ([DepositBinder.Sign]) the provider
	// stores in its metadata, so a later metadata-only recovery can prove the
	// object was created by us for this deposit. Empty when binding is not
	// configured, in which case the key is omitted rather than written blank.
	//
	// It MUST be deterministic for a given deposit: this struct is the Stripe
	// request body, and a Stripe idempotency key is bound to the body, so a
	// re-drive that produced a different tag would be rejected outright.
	Binding string
	// ExpiresAt bounds the session. A session that never expires is a payment
	// link that outlives the quote it was priced from.
	ExpiresAt time.Time
	// CustomerEmail is NOT part of the session body. It rides in the persisted
	// request so the customer create a re-drive may have to perform presents the
	// same body the first attempt did. Omitted from older rows, which decode as
	// empty and behave exactly as before.
	CustomerEmail string `json:",omitempty"`
}
