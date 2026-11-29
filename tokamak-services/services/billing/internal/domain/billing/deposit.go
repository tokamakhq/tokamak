package billing

import (
	"net/http"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// PaymentStatus is a deposit's provider-payment aggregate (plan §4.2).
//
// It is ONE of four orthogonal aggregates on a deposit — the other three being
// the credited principal, the refunded total and the reversible exposure — and
// keeping them apart is what makes an out-of-order provider world
// representable. A single collapsed "status" column cannot say "the provider
// told us the session expired AND the money later settled through an async
// method", and that is a state Stripe can genuinely produce.
type PaymentStatus string

const (
	// PaymentCreated is the row that exists before any provider call. Plan
	// §4.5's PENDING-before-provider: the deposit is durable before Stripe is
	// contacted, so a crash mid-call leaves something to reconcile rather than
	// a charge nobody recorded.
	PaymentCreated PaymentStatus = "CREATED"
	// PaymentCheckoutCreated means a hosted Checkout session exists.
	PaymentCheckoutCreated PaymentStatus = "CHECKOUT_CREATED"
	// PaymentProcessing means the provider has the money in flight.
	PaymentProcessing PaymentStatus = "PROCESSING"
	// PaymentRequiresAction means the provider is waiting on the customer.
	PaymentRequiresAction PaymentStatus = "REQUIRES_ACTION"
	// PaymentSucceeded is terminal and ABSORBING.
	PaymentSucceeded PaymentStatus = "SUCCEEDED"
	// PaymentFailed is terminal-negative.
	PaymentFailed PaymentStatus = "FAILED"
	// PaymentCancelled is terminal-negative and distinct from FAILED — the donor
	// kept them separate (registry.go's status map) and so do we: a customer who
	// abandoned a checkout and a card that was declined need different answers.
	PaymentCancelled PaymentStatus = "CANCELLED"
)

// paymentStatusRank mirrors the SQL function of the schema exactly.
//
// Two implementations of one ordering is deliberate, and it is the same bet
// ADR-0003 makes about the ledger identity: the Go copy names the rule when it
// refuses, the SQL copy is the one no code path can bypass, and a divergence
// between them is caught by a property test rather than by a customer.
func paymentStatusRank(s PaymentStatus) (int, bool) {
	switch s {
	case PaymentCreated:
		return 0, true
	case PaymentCheckoutCreated:
		return 1, true
	// One rank, two members: Stripe moves a payment between "waiting on the
	// customer" and "waiting on the bank" in BOTH directions, so ranking them
	// against each other would refuse a legitimate transition about half the
	// time.
	case PaymentProcessing, PaymentRequiresAction:
		return 2, true
	case PaymentFailed, PaymentCancelled:
		return 3, true
	case PaymentSucceeded:
		return 4, true
	}
	return 0, false
}

// IsTerminal reports whether the provider will send nothing further that could
// change this status. It is what stops the reconcile-until-terminal sweep.
func (s PaymentStatus) IsTerminal() bool {
	switch s {
	case PaymentSucceeded, PaymentFailed, PaymentCancelled:
		return true
	case PaymentCreated, PaymentCheckoutCreated, PaymentProcessing, PaymentRequiresAction:
		return false
	}
	return false
}

// Valid reports whether the status is one this binary knows. A row carrying an
// unknown status is a schema newer than the code, and it must not be treated as
// nonterminal (which would sweep it forever) or terminal (which would abandon
// it).
func (s PaymentStatus) Valid() bool {
	_, ok := paymentStatusRank(s)
	return ok
}

// CanTransition reports whether `from -> to` is monotone.
//
// Three shapes are legal and nothing else:
//
//   - a no-op. Every idempotent replay takes this branch, and it must be a
//     legal transition rather than an error: a redelivered webhook re-asserting
//     SUCCEEDED is the normal case, not a conflict.
//   - a strict rank increase.
//   - a swap inside the PROCESSING / REQUIRES_ACTION pair.
//
// The consequence that matters most: SUCCEEDED (rank 4) is above the negative
// terminals (rank 3), so a late `payment_intent.payment_failed` arriving after a
// settled payment CANNOT regress it — plan §5 B3's "no status regression" gate.
// The reverse direction is deliberately OPEN: a session Stripe reported as
// expired, which then settles through an async payment method, must be able to
// reach SUCCEEDED, because the money is real whatever the row said a minute ago.
func CanTransition(from, to PaymentStatus) bool {
	fr, okF := paymentStatusRank(from)
	tr, okT := paymentStatusRank(to)
	if !okF || !okT {
		return false
	}
	if from == to {
		return true
	}
	if tr > fr {
		return true
	}
	return tr == fr && tr == 2
}

// Deposit is the aggregate row. Field groups match the four orthogonal
// aggregates plus the immutable quote snapshot.
type Deposit struct {
	DepositID       string
	WalletID        string
	SubjectID       string
	PaymentStatus   PaymentStatus
	PaymentStatusAt time.Time
	FailureCode     string
	FailureMessage  string

	CreditedPrincipal money.Amount
	CreditedAt        *time.Time
	// DebtRepaidAmount is LG-23's authoritative snapshot. A deposit that repaid
	// any debt is permanently refund-ineligible, and this is the column B4b's
	// eligibility check reads.
	DebtRepaidAmount money.Amount
	GrantID          string
	RefundedTotal    money.Amount
	// ReversedTotal and ReversalCompensatedTotal are B4a's reversal aggregates:
	// what chargebacks took and what won disputes gave back.
	//
	// Two MONOTONE columns rather than one signed figure, for the reason LG-2 keeps
	// every allocation term additive — a compensation has to be visible as its own
	// quantity rather than as a subtraction that makes the reversal it reverses
	// unreadable.
	ReversedTotal            money.Amount
	ReversalCompensatedTotal money.Amount
	// ReversibleExposure is generated by the database
	// (credited − refunded − reversed + compensated): what a chargeback on this
	// deposit could STILL take back. Read-only here for the same reason `available`
	// has no column — two writers on one number is the drift bug this service is
	// built to avoid.
	//
	// It is the cap every reversal is planned against, and that is what makes "a
	// dispute after a refund on the same charge" a single debit rather than two.
	ReversibleExposure money.Amount

	Quote FeeQuote

	CreditExpiresAt       *time.Time
	CreditRefundableUntil *time.Time

	// Kind says how the deposit was created and which provider object anchors it
	// (P2). Immutable after CREATED.
	Kind DepositKind

	// Provider names the adapter every provider object below belongs to. Written
	// once at claim time (MP-5) and read by every later step — the sweep, the
	// callback, the replay, the browser's adapter choice (MP-4). Rows written
	// before the column existed read as Stripe.
	Provider ProviderName

	// The provider object handles, stored VERBATIM as the provider's own ids
	// beside `provider` and looked up as (provider, id), never by id alone
	// (MP-2). The physical columns keep their historical `stripe_*` names until
	// the contract release; these are the provider-neutral Go names.
	Livemode             bool
	ProviderCustomerID   string
	ProviderSessionID    string
	ProviderPaymentID    string
	ProviderChargeID     string
	ProviderSettlementID string
	// ProviderReceiptURL, CardBrand and CardLast4 are the settled charge's receipt
	// facts, stamped write-once by the settlement command from verified facts.
	ProviderReceiptURL string
	CardBrand          string
	CardLast4          string

	// CallbackTokenHash is the at-rest form of the redirect capability — the
	// plaintext was returned exactly once and is not recoverable from here. It
	// and its expiry are the only two fields a caller needs to VERIFY a
	// capability, which is why they travel on the aggregate rather than behind a
	// dedicated lookup: a verification that needs a second query is one a handler
	// is tempted to skip.
	CallbackTokenHash      string
	CallbackTokenExpiresAt *time.Time

	ReconcileAttempts int
	NextReconcileAt   time.Time
	LastReconciledAt  *time.Time
	LastError         string
	ManuallyClosedAt  *time.Time
	ManualCloseReason string
	ManualCloseActor  string

	// ParkedAt and ParkReason are the machine's admission that it has no safe
	// automatic action left — a crashed checkout create past the provider's
	// idempotency retention, where a re-drive could mint a second payable
	// session.
	//
	// It is NOT a payment status: the provider has said nothing, and what
	// happened is that we stopped asking. It is also not a manual close: a close
	// is an operator's verdict that a deposit is finished, a park is a request
	// for one.
	ParkedAt   *time.Time
	ParkReason string

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Nonterminal reports whether the reconcile-until-terminal sweep must keep
// visiting this deposit (plan §5 B3).
//
// A manual close ends the sweep WITHOUT pretending the provider resolved
// anything: `payment_status` still records the provider's last word, and the
// close records that a human stopped asking. Collapsing the two would erase one
// of them, and which one you lose depends on which you overwrite.
func (d Deposit) Nonterminal() bool {
	return !d.PaymentStatus.IsTerminal() && d.ManuallyClosedAt == nil
}

// DefaultTerminalGrace is how long a negative-terminal, uncredited deposit stays
// visitable by the full sweep.
//
// 72 hours, and the number comes from what it has to cover: an asynchronous
// payment method that settles after Stripe has already reported the session
// failed or expired. Stripe's own async methods settle in "up to a few business
// days"; three days covers a Friday failure whose Monday settlement notification
// is lost.
//
// It is a WINDOW rather than "forever" because the set has to be bounded to be
// operable. An unbounded revisit means every declined card ever is re-read from
// the provider until the end of time, which is a cost that grows without limit
// and a queue no operator can ever see the bottom of. Past the window the
// deposit is a data-retention question rather than a live payment, and the ops
// surface plus the audit trail are what answer it.
const DefaultTerminalGrace = 72 * time.Hour

// InTerminalGrace reports whether a deposit the provider has already refused is
// still worth asking about (plan §5 B3's reconcile-until-terminal, applied to
// the transition the monotone rank exists to PERMIT).
//
// # The hole this closes
//
// `CanTransition` allows FAILED/CANCELLED -> SUCCEEDED deliberately: a payment
// Stripe reported as declined can be retried and settle, and a session Stripe
// reported as expired can settle through an async method. But every reconcile
// query excluded the negative terminals outright, and the success callback
// reconciled only [Deposit.Nonterminal] deposits — so the ONLY thing that could
// ever act on that permission was a webhook. The sequence that loses money is
// then three ordinary events:
//
//  1. an out-of-order `payment_intent.payment_failed` arrives and the deposit
//     goes FAILED;
//  2. the payment actually settles at Stripe;
//  3. the success webhook is lost — a deploy, a 5xx past Stripe's retry budget,
//     an endpoint reconfigured in the dashboard.
//
// Stripe has the money, the row says FAILED, and nothing asks again. Every other
// failure mode in B3 self-heals through the sweep; this one was the sweep's own
// blind spot.
//
// Only UNCREDITED deposits qualify: a credited one is already resolved, and a
// refund or dispute on it is B4's aggregate, not a reconcile.
func (d Deposit) InTerminalGrace(now time.Time, grace time.Duration) bool {
	if grace <= 0 || d.ManuallyClosedAt != nil || !d.CreditedPrincipal.IsZero() {
		return false
	}
	switch d.PaymentStatus {
	case PaymentFailed, PaymentCancelled:
	default:
		// SUCCEEDED is absorbing and everything else is nonterminal, so neither
		// belongs to the grace set.
		return false
	}
	// Measured from `payment_status_at` — when the provider said no — rather than
	// from `created_at`. A deposit that failed on day six of a long checkout gets
	// the same window as one that failed immediately, because what the window
	// bounds is how long a LATE SETTLEMENT can arrive after the refusal.
	return now.Sub(d.PaymentStatusAt) < grace
}

// Parked reports whether the machine has handed this deposit to an operator.
func (d Deposit) Parked() bool { return d.ParkedAt != nil }

// HasProviderObject reports whether the deposit owns something the provider can
// be asked about: a hosted session or a payment intent. A deposit with neither
// is one whose create crashed before the provider answered, and it is the only
// state a re-drive is for.
func (d Deposit) HasProviderObject() bool {
	return d.ProviderSessionID != "" || d.ProviderPaymentID != ""
}

// AnchorKind says which provider object a deposit is READ through.
type AnchorKind string

const (
	// AnchorNone is a deposit with no provider object yet.
	AnchorNone AnchorKind = ""
	// AnchorSession is a hosted session, read through the provider's session
	// endpoint (Stripe Checkout).
	AnchorSession AnchorKind = "session"
	// AnchorPaymentIntent is a payment intent, read through the provider's
	// intent endpoint.
	AnchorPaymentIntent AnchorKind = "payment_intent"
)

// DepositAnchor is the (kind, id) the read-side helpers consult.
type DepositAnchor struct {
	Kind AnchorKind
	ID   string
}

// Anchor names the provider object this deposit is read through, from the ROW's
// bound ids rather than from its kind.
//
// `DepositKind` stays the immutable OPERATION type — it chooses the request
// shape before any provider object exists and the decoder on a re-drive. What
// changed is that the read side stops consulting the kind: a hosted-page
// deposit on a provider with no session object (Airwallex) is anchored on an
// intent and is read through the intent, exactly as an Elements deposit is. The
// session is preferred when both are bound because it is the object the deposit
// was created as, and a session read expands its intent anyway.
func (d Deposit) Anchor() DepositAnchor {
	switch {
	case d.ProviderSessionID != "":
		return DepositAnchor{Kind: AnchorSession, ID: d.ProviderSessionID}
	case d.ProviderPaymentID != "":
		return DepositAnchor{Kind: AnchorPaymentIntent, ID: d.ProviderPaymentID}
	}
	return DepositAnchor{}
}

// AnchoredOnPaymentIntent reports whether the deposit's provider object is an
// intent rather than a session — by the ROW, so a hosted-page deposit that has
// only an intent counts (see [Deposit.Anchor]).
func (d Deposit) AnchoredOnPaymentIntent() bool {
	return d.Anchor().Kind == AnchorPaymentIntent
}

// NeedsReconcile is the union the sweep and the redirect callback both ask
// about: still nonterminal, or terminal-negative and inside the grace window —
// and not parked.
//
// A parked deposit is excluded from every AUTOMATIC path on purpose. Leaving it
// in meant each sweep re-made the same unsafe decision, logged the same page and
// moved no closer to a resolution: an alert that fires every fifteen minutes for
// a state only a human can change is an alert that gets filtered. The operator
// re-read action ignores this predicate, which is what makes parking a queue
// rather than a grave.
func (d Deposit) NeedsReconcile(now time.Time, grace time.Duration) bool {
	if d.Parked() {
		return false
	}
	return d.Nonterminal() || d.InTerminalGrace(now, grace)
}

// DisplayStatus is the DERIVED status a UI or support tool shows. Plan §4.2
// requires it to be derived rather than stored, because a stored display status
// is a fifth aggregate that can disagree with the four real ones.
func (d Deposit) DisplayStatus() string {
	switch {
	case d.ManuallyClosedAt != nil && d.CreditedPrincipal.IsZero():
		return "closed"
	case d.CreditedPrincipal.IsPositive() && d.RefundedTotal == d.CreditedPrincipal:
		return "refunded"
	case d.CreditedPrincipal.IsPositive() && d.RefundedTotal.IsPositive():
		return "partially_refunded"
	// B4a: a chargeback is not a refund and must not read as one. The customer
	// did not ask for this money back, the wallet may be in debt because of it,
	// and support needs to see the difference at a glance.
	//
	// The comparison is on the NET reversal, so a won dispute — whose compensation
	// restored the lots — reads as `credited` again rather than leaving a
	// permanent mark on a deposit whose money is ours after all.
	case d.CreditedPrincipal.IsPositive() && d.ReversedTotal.IsPositive() &&
		d.ReversedTotal != d.ReversalCompensatedTotal:
		if d.ReversibleExposure.IsZero() {
			return "charged_back"
		}
		return "partially_charged_back"
	case d.CreditedPrincipal.IsPositive():
		return "credited"
	case d.PaymentStatus == PaymentSucceeded:
		// Paid but not yet credited: the settlement command has not run or is
		// mid-flight. It is a REAL state and it is visible on purpose — hiding it
		// behind "credited" is how a stuck settlement goes unnoticed.
		return "paid_pending_credit"
	case d.PaymentStatus == PaymentFailed:
		return "failed"
	case d.PaymentStatus == PaymentCancelled:
		return "cancelled"
	default:
		return "pending"
	}
}

// ErrDepositTransition is the refusal a non-monotone transition produces.
func ErrDepositTransition(depositID string, from, to PaymentStatus) *ProtocolError {
	return &ProtocolError{
		Code: CodeDepositTerminal, Status: http.StatusConflict,
		Message: "deposit " + depositID + " cannot move from " + string(from) + " to " + string(to) +
			": payment status is monotone",
		Rule: "B3-monotone", Alert: billingcontract.AlertWarn,
	}
}

// ProvenanceConflict returns the refusal when any PRESENT identifier in `facts`
// names a different provider object than the one this deposit is already bound
// to, or nil when they agree (or when either side is absent).
//
// It lives on the aggregate rather than in a caller because it has to be applied
// in two places that cannot see each other: the application layer, which refuses
// early and says so in a log, and the STORE, which re-applies it under the
// deposit's row lock. Two copies of a comparison this consequential would be two
// chances to compare a different set of fields.
//
// The provider row relies on `d.Provider` being populated, which the store
// guarantees (NOT NULL DEFAULT 'stripe' in the schema, and scanDeposit refuses an
// unknown name): a Deposit built by hand with an empty Provider — as a test
// fixture might — skips the cross-provider comparison, so fixtures that mean to
// exercise it must set Provider.
//
// Present-and-disagreeing only. An ABSENT id is "this payload did not carry that
// field", which is normal — a `payment_intent.*` event has no session, a session
// event has no charge — and an unbound column is the same case from the other
// side. Refusing on absence would refuse legitimate events and would also block
// the late-id fill a replay legitimately performs.
func (d Deposit) ProvenanceConflict(facts ProviderPaymentFacts) error {
	for _, c := range []struct {
		object, claimed, bound string
	}{
		// The PROVIDER first (MP-4): facts from one provider naming another
		// provider's deposit are somebody else's object however the ids look.
		{"payment provider", string(facts.Provider), string(d.Provider)},
		{"checkout session", facts.CheckoutSessionID, d.ProviderSessionID},
		{"payment intent", facts.PaymentIntentID, d.ProviderPaymentID},
		{"charge", facts.ChargeID, d.ProviderChargeID},
		{"balance transaction", facts.BalanceTransactionID, d.ProviderSettlementID},
		{"customer", facts.CustomerID, d.ProviderCustomerID},
	} {
		if c.claimed == "" || c.bound == "" || c.claimed == c.bound {
			continue
		}
		return ErrProviderProvenanceConflict(d.DepositID, c.object, c.claimed, c.bound)
	}
	return nil
}

// ErrProviderProvenanceConflict is the ONE refusal for "these facts describe a
// different provider object than this deposit is bound to".
//
// Terminal and paging. The same facts will say the same thing on every retry, so
// waiting is not a recovery path, and the two ways to reach it both need a human
// now: a foreign object claiming our deposit, or TWO REAL PAYMENTS for one
// purchase — of which we would be crediting one and silently ignoring the other.
// The second is the reason this cannot be a warning.
func ErrProviderProvenanceConflict(depositID, object, claimed, bound string) *ProtocolError {
	return &ProtocolError{
		Code: CodeVerificationFailed, Status: http.StatusConflict,
		Message: "the provider facts name " + object + " " + claimed + " but deposit " +
			depositID + " is bound to " + bound +
			"; two provider objects for one deposit is either two payments or a foreign event",
		Rule: "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// ErrUnconfirmablePayment is the refusal a settlement gets when it cannot check
// the provider's CURRENT state for itself.
//
// Every path that settles a stored paid claim re-reads the provider object the
// deposit already owns, because a stored payload says what was true once and a
// credit is write-once. When there is no such object — a deposit whose session
// was never recorded, or an attribution that only ever had caller-writable
// metadata to go on — there is nothing to re-read, and the honest answer is a
// refusal rather than a credit on the strength of bytes.
//
// Terminal and paging: the payload will not change, and the two ways to get here
// are a foreign object claiming our deposit and a deposit whose provider state we
// genuinely lost. Both need a human.
func ErrUnconfirmablePayment(depositID, detail string) *ProtocolError {
	return &ProtocolError{
		Code: CodeVerificationFailed, Status: http.StatusConflict,
		Message: "cannot confirm the provider payment for deposit " + depositID +
			" against the configured provider account: " + detail,
		Rule: "B3-confirm", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// ErrDepositNotFound is the 404 for an unknown deposit id.
func ErrDepositNotFound(depositID string) *ProtocolError {
	return &ProtocolError{
		Code: CodeDepositNotFound, Status: http.StatusNotFound,
		Message: "no deposit " + depositID + " exists",
		Alert:   billingcontract.AlertNone, NoStore: true,
	}
}
