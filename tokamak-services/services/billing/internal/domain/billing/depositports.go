package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// DepositStore is the persistence port for B3's tables.
//
// It is a SEPARATE interface from [Store] rather than more methods on it, for
// two reasons that both matter at review time: [Store] is the closed set of
// LG-20 typed money operations and adding provider bookkeeping to it would blur
// what "closed set" means, and the deposit flow's collaborator can then be
// faked in a test without standing up the whole authorization protocol. The
// same concrete type implements both.
//
// SettleDeposit is the one method that spans both: it is a money operation and
// a provider-bookkeeping operation in one transaction, and it lives here
// because its idempotency key is the deposit.
type DepositStore interface {
	// ── Fee schedules ────────────────────────────────────────────────────────

	// ActiveFeeSchedule returns the schedule effective at `at` for `currency`,
	// preferring the tier row for the subject's kind (`personal` or
	// `organization`, P2) over the `any` fallback. A currency with no covering
	// schedule is a REFUSAL, never a default: pricing a purchase against an
	// invented schedule is exactly the silent fallback plan §5 forbids.
	ActiveFeeSchedule(ctx context.Context, currency string, at time.Time, isPersonal bool) (FeeSchedule, error)

	// ── The purchase flow ────────────────────────────────────────────────────

	// EnsureProviderCustomer binds a provider customer id to a wallet, once PER
	// PROVIDER (MP-2: a wallet that bought through Stripe and later saves a card
	// with Airwallex has one customer per provider).
	//
	// The binding's create is invoked ONLY while this call holds the wallet's
	// customer lock and only when the wallet has no customer at that provider
	// yet, which is what "serialized per-wallet customer creation" (plan §5 B3)
	// means concretely. The request material is persisted BEFORE the call and
	// the recovery rule of plan §5.5 applies (see [CustomerBinding]). It returns
	// the bound id and whether this call was the one that created it.
	EnsureProviderCustomer(ctx context.Context, subjectID string, provider ProviderName,
		bind CustomerBinding) (string, bool, error)

	// CreatePurchase claims the client key and writes the deposit in ONE
	// transaction, before any provider call.
	//
	// `replayed` is true when the key was already used with an equal request
	// hash, in which case the returned rows are the stored ones. An unequal
	// hash is ErrPurchaseKeyConflict.
	CreatePurchase(ctx context.Context, cmd CreatePurchaseCommand) (PurchaseResult, error)

	// StampPurchaseResponse records the answer the first caller got, once.
	StampPurchaseResponse(ctx context.Context, purchaseOperationID string, response []byte) error

	// ── Deposits ─────────────────────────────────────────────────────────────

	ReadDeposit(ctx context.Context, depositID string) (Deposit, error)
	// AdvanceDeposit applies a monotone payment-status transition and stamps
	// provider ids. It is a CONDITIONAL update: a losing racer, or a transition
	// the monotone rule refuses, changes nothing and says so.
	AdvanceDeposit(ctx context.Context, cmd AdvanceDepositCommand) (Deposit, error)
	// SettleDeposit is the settlement command's effect. It credits the principal
	// through the SAME `deposit_credit` / `debt_repayment` path B2 owns (LG-9,
	// LG-11) and stamps the deposit row in the SAME transaction, so the ledger
	// and the row cannot disagree even across a crash.
	SettleDeposit(ctx context.Context, cmd SettleDepositCommand) (SettleDepositResult, error)
	// ListNonterminalDeposits is the reconcile sweep's and the ops surface's
	// query. `dueBefore` zero means "every nonterminal deposit regardless of
	// backoff" — the full sweep; a non-zero value is the responsive short scan.
	ListNonterminalDeposits(ctx context.Context, q DepositSweepQuery) ([]Deposit, error)
	// ListDepositsBySubject is the CALLER-facing purchase history: every deposit
	// belonging to one billing subject, newest first, keyset-paginated.
	//
	// It is a separate query from ListNonterminalDeposits rather than a widening
	// of it, deliberately. That one answers an operator's question — "what does
	// the sweep still have to ask the provider about" — and its predicate is the
	// sweep's eligibility rule, which excludes terminal deposits outside the
	// grace window. That is most of a real purchase history. Reusing it would
	// have made "your purchases" mean "your purchases the reconciler still cares
	// about": a list that is emptiest exactly when everything has worked.
	//
	// The subject is not one predicate among several. It is the query's own
	// required field, because PB-5 makes a caller-selectable payer a spoof and a
	// scoping rule that lives beside optional filters is one an future option can
	// be written past.
	ListDepositsBySubject(ctx context.Context, q DepositHistoryQuery) ([]Deposit, error)
	// CloseDepositManually is the audited operator verdict.
	CloseDepositManually(ctx context.Context, cmd CloseDepositCommand) (Deposit, error)
	// ParkDeposit hands a deposit to an operator: the machine has no safe
	// automatic action left. `parkedNow` is false when it was already parked,
	// which is what keeps the alert an EVENT rather than a per-pass repetition.
	ParkDeposit(ctx context.Context, cmd ParkDepositCommand) (dep Deposit, parkedNow bool, err error)
	// RecordOperatorReconcile audits an operator's "re-read the provider now"
	// action and un-parks the deposit, returning the row the caller should then
	// reconcile.
	//
	// It is the recovery path for the two states the machine deliberately will
	// not resolve on its own: a parked deposit, and a payment that settled after
	// its grace window closed. A manual close is NOT that path — closing records
	// that a human stopped asking, credits nothing, and turns a recoverable
	// payment into an abandoned one with paperwork.
	RecordOperatorReconcile(ctx context.Context, cmd OperatorReconcileCommand) (Deposit, error)
	// RecordReconcileOutcome advances the per-deposit backoff.
	RecordReconcileOutcome(ctx context.Context, depositID string, attempts int, nextAt time.Time, lastErr string) error

	// ── The inbox ────────────────────────────────────────────────────────────

	// InsertInboxEvent stores a verified event. `duplicate` is true when the
	// provider event id was already present — the normal redelivery case, and
	// not an error.
	InsertInboxEvent(ctx context.Context, ev PaymentEvent) (duplicate bool, err error)
	// ClaimInboxEvents takes a renewable lease on up to `limit` due events.
	ClaimInboxEvents(ctx context.Context, owner string, lease time.Duration, limit int, now time.Time) ([]PaymentEvent, error)
	// FinishInboxEvent marks a claimed event processed.
	//
	// It takes the CLAIM rather than the event id, and the claim is a fencing
	// token: a worker whose lease expired mid-flight must not clear the claim of
	// the worker (or the operator replay) that holds the event now. A fenced-out
	// caller gets ErrInboxClaimFenced and has changed nothing.
	//
	// The OUTCOME is mandatory, which is deliberate: there is no way to finish an
	// event without saying what was done with it, so an event that produced no
	// settlement command still leaves a record of why.
	FinishInboxEvent(ctx context.Context, claim InboxClaim, res InboxResult, now time.Time) error
	// FailInboxEvent records a retryable failure and schedules the next attempt.
	// Fenced on the same claim, for the same reason: a stale worker's failure must
	// not overwrite an operator's replay with a backoff.
	//
	// `blockedOnDepositID` names the deposit whose unresolved question this event is
	// waiting on, or is empty for an ordinary failure — in which case it CLEARS any
	// previous wait, so an event that was deferred and now fails for another reason
	// is no longer woken by a verdict.
	FailInboxEvent(ctx context.Context, claim InboxClaim, reason string, nextAt time.Time,
		blockedOnDepositID string) error
	// ListInboxEvents backs the ops surface.
	ListInboxEvents(ctx context.Context, q InboxQuery) ([]PaymentEvent, error)
	// ReplayInboxEvent re-opens a non-processed event for immediate reprocessing
	// and audits the action. Idempotent by construction: the command it
	// re-triggers is keyed on the deposit, so re-running it cannot double-credit.
	// ReplayInboxEvent re-opens a non-processed event. `onBehalfOf` is the human
	// the operator acts for (empty when none was named); it is recorded beside
	// the actor, never as it.
	ReplayInboxEvent(ctx context.Context, providerEventID, actor, onBehalfOf, reason string, now time.Time) (PaymentEvent, error)
}

// CustomerBinding is what a provider customer create needs persisted and how it
// is recovered (plan §5.5, MP-10).
//
// The bind writes a `creating` row with the request, the key and `attempts = 0`
// BEFORE the call, and `bound` with the id after it. An ambiguous result leaves
// `creating`; the next attempt first asks the provider (Lookup) and adopts a
// customer it finds, else re-presents the persisted body under the same key.
// Neither moves money — a duplicate customer is an orphan object at the
// provider, not a charge — which is why the recovery may retry where a deposit's
// may not. After [CustomerBindAttempts] attempts outside the provider's
// documented idempotency window the row is PARKED and the provider's purchase
// surface answers 503 until an operator supplies the id.
type CustomerBinding struct {
	// Create presents `request` — the PERSISTED body the store hands back, which
	// on a retry is the first attempt's bytes, never a rebuilt one — under the
	// persisted key and returns the provider's customer id.
	Create func(ctx context.Context, request []byte) (string, error)
	// Lookup asks the provider for a customer carrying our binding (by merchant
	// customer id), for a retry after an ambiguous result. Optional: nil when
	// the provider has no such query.
	Lookup func(ctx context.Context) (customerID string, found bool, err error)
	// Request is the request body material, persisted before the first call and
	// replayed VERBATIM by every retry.
	Request []byte
	// IdempotencyKey is the persisted key; IdempotencyKeySent is the key as the
	// adapter presents it when its limit is shorter than ours (empty when the
	// key is sent unchanged).
	IdempotencyKey     string
	IdempotencyKeySent string
	// Policy is the provider's idempotency contract. Inside a DOCUMENTED window a
	// retry is a replay and never parks (Stripe keeps behaving as it did);
	// outside one the attempt bound applies.
	Policy IdempotencyPolicy
}

// CustomerBindAttempts is the bound on ambiguous customer creates before the
// binding is parked (plan §5.5).
const CustomerBindAttempts = 3

// ErrProviderCustomerParked is the 503 a purchase gets while a wallet's customer
// binding at a provider is parked for an operator.
func ErrProviderCustomerParked(provider ProviderName, walletID string) *ProtocolError {
	return &ProtocolError{
		Code: CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "wallet " + walletID + " could not be bound to a " + string(provider) + " customer after " +
			itoa64(CustomerBindAttempts) + " ambiguous attempts and is parked for an operator; " +
			"supply the customer id through the ops surface",
		Rule: "MP-10", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// CreatePurchaseCommand is the one-transaction claim-and-create.
type CreatePurchaseCommand struct {
	SubjectID   string
	ClientOpKey string
	RequestHash string
	// DepositID is generated by the caller so the provider idempotency key can
	// be derived before the row exists. It is a UUID, so a caller cannot collide
	// with an existing deposit.
	DepositID string
	// Provider is the adapter this purchase is created on (MP-5), persisted at
	// claim time and read by every later step.
	Provider               ProviderName
	ProviderIdempotencyKey string
	// ProviderIdempotencyKeySent is the key as the adapter presents it (MP-10),
	// empty when unchanged.
	ProviderIdempotencyKeySent string
	// ProviderRequest is the EXACT provider request body material this deposit's
	// first provider call will use, written in this transaction — before that
	// call happens — and replayed verbatim by every re-drive.
	//
	// A provider idempotency key is bound to the request BODY, so a retry whose
	// body differs by one character is rejected outright. Recomputing the body on
	// retry guaranteed a difference (its `expires_at` came from the retrying
	// process's clock), and it failed in exactly the case the key exists for: the
	// first create succeeded and its response was lost.
	ProviderRequest []byte
	// Kind is the deposit's kind (P2). Empty means Checkout, the B3 default.
	Kind                  DepositKind
	Quote                 FeeQuote
	ReviewedQuoteID       string
	Livemode              bool
	CreditExpiresAt       *time.Time
	CreditRefundableUntil *time.Time
	CallbackTokenHash     string
	CallbackTokenExpires  *time.Time
	Now                   time.Time
}

// PurchaseResult reports the claim outcome.
type PurchaseResult struct {
	Operation PurchaseOperation
	Deposit   Deposit
	// Replayed is true when the client key was already used with an equal
	// request. The caller must then answer from Operation.Response rather than
	// contacting the provider again.
	Replayed bool
}

// AdvanceDepositCommand is a conditional, monotone status transition plus
// provider-id stamping. Every id field is optional; an empty string leaves the
// stored value alone (and the database refuses a rebind outright).
type AdvanceDepositCommand struct {
	DepositID string
	To        PaymentStatus
	// From, when set, makes the update a compare-and-set on the current status.
	// Used by the checkout leg, which must not overwrite a status a webhook has
	// already advanced past while the create call was in flight.
	From               PaymentStatus
	ProviderCustomerID string
	ProviderSessionID  string
	ProviderPaymentID  string
	// There is deliberately NO charge or balance-transaction id here.
	//
	// Those two are the settled payment's own provenance — the charge is the money
	// movement and the balance transaction is its line in Stripe's payout ledger —
	// so they are bound ONLY by the settlement command, from the facts it
	// verified. A status transition is by definition a path where no credit was
	// verified, and a field that let one stamp a charge id would let a failure
	// event, a processing notice or a cancellation write the provenance of a
	// payment nobody checked. The columns are write-once, so the first such write
	// would also be the last.
	FailureCode    string
	FailureMessage string
	// ClearPark lifts `parked_at` with the transition. Only two callers may set
	// it, and both act on EVIDENCE: the operator's reconcile binding a verified
	// candidate intent (plan §5.5 — binding is what lets the abandonment path
	// cancel it and a later payment be credited), and a re-read that found the
	// provider's own terminal verdict, after which there is nothing left for a
	// human to decide. A settlement clears the park on its own.
	ClearPark bool
	// PaymentIDMustAgree makes the write conditional on the row's payment intent
	// being unbound or equal to ProviderPaymentID, IN THE SAME STATEMENT as the
	// transition and ClearPark: a candidate intent that verified but loses to one
	// bound first must change NOTHING — not the status, not the park. Without it
	// the coalesce keeps the first id while the rest of the update lands, and a
	// refusal issued afterwards describes a change that already happened. Set by
	// the operator's candidate-intent bind (plan §5.5).
	PaymentIDMustAgree bool
	Now                time.Time
}

// SettleDepositCommand credits a verified payment.
//
// It carries NO amount. The principal comes from the deposit's own immutable
// quote snapshot, read inside the transaction — AT-37f's reasoning applied to a
// deposit: a caller that can supply the credited amount can supply a different
// one, and the whole point of verifying against the quote is defeated by then
// crediting the caller's number.
type SettleDepositCommand struct {
	DepositID string
	// Verified is the provider evidence, already checked against the deposit by
	// the settlement command. It is recorded, not trusted for arithmetic.
	//
	// There is deliberately NO clock on this command: the store stamps the
	// settlement from its own clock AFTER taking the wallet lock, so the caller
	// cannot back-date or forward-date a credit. A `Now` field was here and was
	// never read; it suggested the caller controlled settlement timing, which it
	// must not.
	Verified ProviderPaymentFacts
}

// SettleDepositResult reports the LG-11 split and whether this call was the one
// that applied it.
type SettleDepositResult struct {
	DebtRepaid money.Amount
	Spendable  money.Amount
	GrantID    string
	// Duplicate is true when the deposit was already credited, in which case the
	// figures above are the STORED ones. This is the exactly-once guarantee
	// surfacing: it comes from LG-7's effect uniqueness, not from the inbox.
	Duplicate bool
	Deposit   Deposit
	Wallet    Wallet
}

// ProviderPaymentFacts is what a verified provider payment asserts.
//
// Every field is compared for EXACT equality against the deposit before any
// credit (plan §5 B3: "verify authoritative paid status + exact
// amount/currency/livemode/deposit-id/org metadata"). It is a struct rather than
// loose arguments so a new field cannot be added to the extractor and silently
// left out of the comparison.
type ProviderPaymentFacts struct {
	// Provider is the adapter these facts came from. Compared against the
	// deposit's provider before anything else: facts from one provider about
	// another provider's deposit have no innocent reading.
	Provider ProviderName
	// Paid is the AUTHORITATIVE paid status, not the session's completion. A
	// `checkout.session.completed` with `payment_status = unpaid` sets this
	// false and must not credit.
	Paid                 bool
	DepositID            string
	SubjectID            string
	AmountTotalMinor     int64
	Currency             string
	Livemode             bool
	CheckoutSessionID    string
	PaymentIntentID      string
	ChargeID             string
	BalanceTransactionID string
	CustomerID           string
	// Binding is the HMAC product binding the object carries in its metadata
	// (see [DepositBinder]). It is the ONLY field in this struct a foreign caller
	// cannot choose, which is why the metadata-only recovery path requires it and
	// the provider-id paths do not need it.
	Binding string
	// AmountRefundedMinor and Disputed are the CURRENT state of the money, and
	// they exist because "was paid" and "is still paid" are different questions.
	//
	// A Checkout session's `payment_status` stays `paid` after a refund and after
	// a dispute, so a stored payload — or a session read — asserting `paid` says
	// nothing about whether the money is still ours. Any credit that rests on a
	// re-read (a metadata-only recovery, an operator replay) checks these, and a
	// non-zero refund or a live dispute refuses.
	//
	// They are populated only by a read that expands the charge. A webhook
	// payload leaves them zero, which is why they are checked on the paths that
	// re-read rather than treated as a blanket gate.
	AmountRefundedMinor int64
	Disputed            bool
	// ReceiptURL, CardBrand and CardLast4 are the charge's receipt facts (P2).
	// Populated only by a read that expands the charge, like the two above, and
	// RECORDED by the settlement rather than compared: they are display facts,
	// not identity.
	ReceiptURL string
	CardBrand  string
	CardLast4  string
	// Source names the event type or the reconcile read the facts came from, for
	// the audit trail.
	Source string

	// Status is the provider's own view of this payment, already mapped out of
	// the provider's vocabulary by the bridge.
	//
	// It carries the fact `Paid` cannot: an EXPIRED-and-unpaid session is a
	// terminal verdict, and without it the reconcile sweep can only ever conclude
	// "not paid yet". That would leave every abandoned checkout — the most common
	// non-success outcome there is — nonterminal forever, swept indefinitely and
	// resolvable only by an operator closing it by hand, unless a
	// `checkout.session.expired` webhook happened to arrive.
	//
	// It is a HINT for the status transition and is deliberately NOT consulted by
	// the credit verification: a provider that claimed SUCCEEDED here must still
	// satisfy every exact-equality check on the money before anything is
	// credited. Empty means the source carried no usable status.
	Status PaymentStatus
}

// ParkDepositCommand takes a deposit out of every automatic path.
type ParkDepositCommand struct {
	DepositID string
	// Reason is stored on the row and is what an operator reads first. It is
	// mandatory: a park with no reason is a deposit nobody can act on.
	Reason string
	Now    time.Time
}

// OperatorReconcileCommand is the audited "re-read the provider now" REQUEST.
//
// It records the attempt and nothing else. In particular it does NOT un-park:
// every automatic park happens to a deposit with no recorded session, so
// un-parking to attempt a read would refuse for the reason the deposit was
// parked and then hand the row back to a sweep that re-parks and re-pages it.
// The park is left until the evidence changes, and the only thing that changes
// it — a verified session — is bound, un-parked and credited in one transaction
// by the settlement.
type OperatorReconcileCommand struct {
	DepositID string
	Actor     string
	// OnBehalfOf is the human the operator acts for — descriptive, recorded in
	// its own audit column, never the actor. Empty when none was named.
	OnBehalfOf string
	Reason     string
	// CandidateSessionID is the provider session the operator found during
	// review, recorded in the audit detail so the attempt is reconstructable —
	// including a wrong one, which is the case worth being able to look up.
	CandidateSessionID string
	// CandidatePaymentIntentID is the same for a provider with no session object
	// (plan §5.5): the intent the operator found, recorded whether or not it
	// verified.
	CandidatePaymentIntentID string
	Now                      time.Time
}

// CloseDepositCommand is the operator's terminal verdict on a deposit the
// provider will never resolve.
//
// It is audited (`billing_ops_audit`) and it does NOT touch payment_status: the
// status keeps recording the provider's last word and the close records that a
// human stopped the sweep. It also refuses to close a deposit that has been
// credited — a credited deposit is already resolved, and "closing" it would put
// an operator's note on a settled payment.
type CloseDepositCommand struct {
	DepositID string
	Actor     string
	// OnBehalfOf is the human the operator acts for — descriptive, recorded in
	// its own audit column, never the actor. Empty when none was named.
	OnBehalfOf string
	Reason     string
	Now        time.Time
}

// DepositSweepQuery selects deposits for the reconcile sweep or the ops list.
//
// The two callers want DIFFERENT orderings and the difference is not cosmetic.
// The sweep asks "what is DUE?" and wants backoff order, because that is its work
// queue. An operator asks "what is STUCK?" and wants oldest-first, because age is
// the symptom. A per-deposit exponential backoff makes those orderings actively
// opposed: the oldest deposit has failed the most times, so it has the LARGEST
// `next_reconcile_at` and sorts LAST in sweep order. Taking a LIMIT in sweep
// order over a backlog of young deposits drops exactly the rows an operator is
// looking for.
type DepositSweepQuery struct {
	// DueBefore, when non-zero, restricts to deposits whose backoff has elapsed
	// (the responsive short scan). Zero means every nonterminal deposit (the
	// correctness sweep).
	DueBefore time.Time
	// NegativeTerminalSince, when non-zero, ALSO selects FAILED and CANCELLED
	// deposits that were never credited and whose provider refusal is more recent
	// than it — the late-settlement grace window (see [Deposit.InTerminalGrace]).
	//
	// It is a separate field rather than a flag because the caller supplies the
	// cutoff: the window is configuration, and a store that computed it would
	// need its own copy of the config and its own clock.
	NegativeTerminalSince time.Time
	// Now bounds the grace revisit's own backoff. Grace rows respect
	// `next_reconcile_at` EVEN IN A FULL SWEEP, which is the opposite of the rule
	// for nonterminal rows, and the asymmetry is deliberate: a full sweep that
	// ignored the backoff here would re-read every failed payment from the
	// provider on every pass, so the cost of the window would scale with the
	// number of declined cards rather than with the number of live payments.
	Now time.Time
	// CreatedAfter, when non-zero, restricts to recent deposits — the short
	// window's other half.
	CreatedAfter time.Time
	// CreatedBefore, when non-zero, is the AGE cutoff: only deposits created
	// before it. It exists so the ops surface's age filter runs in SQL rather
	// than in Go after the limit, which would silently return nothing.
	CreatedBefore time.Time
	// OldestFirst orders by creation time instead of by backoff deadline. The
	// operator's ordering.
	OldestFirst bool
	// IncludeParked keeps deposits the machine handed to an operator in the
	// result. The SWEEPS leave it false — that is what makes parking take a row
	// out of the automatic loop — and the ops listing sets it, because a parked
	// deposit an operator cannot see is a deposit nobody will ever resolve.
	IncludeParked bool
	Limit         int
}

// DepositHistoryQuery selects one subject's purchases for the caller-facing
// list.
//
// The cursor is a KEYSET rather than an offset. An offset over a table that
// gains rows while a customer pages through it silently repeats and skips
// purchases, and "my purchase is missing from page 2" is indistinguishable from
// a genuine failure to record it — which is the exact confusion this endpoint
// exists to remove.
type DepositHistoryQuery struct {
	// SubjectID is required and comes from the verified delegation identity.
	SubjectID string
	// Before, with BeforeID, is the exclusive keyset cursor: rows strictly older
	// than (Before, BeforeID) in the (created_at DESC, deposit_id DESC) order.
	// Zero means "from the newest".
	//
	// The id is part of the cursor because created_at is not unique: two
	// purchases in the same microsecond would otherwise either repeat forever or
	// skip one, depending on which side the comparison fell.
	Before   time.Time
	BeforeID string
	// Limit is clamped to [DefaultDepositHistoryPage, MaxDepositHistoryPage] by
	// the store. A caller-controlled page size with no ceiling is a way to ask
	// one org's history to scan the table.
	Limit int
}

// The caller-facing page bounds, in the domain rather than in the store, because
// the HTTP layer needs the resolved size for one decision — "was this page full,
// so is there a next cursor" — and a store-private default would make that
// decision from a number the handler had guessed.
const (
	DefaultDepositHistoryPage = 25
	MaxDepositHistoryPage     = 100
)

// PageSize resolves the limit the store will actually apply.
func (q DepositHistoryQuery) PageSize() int {
	if q.Limit <= 0 || q.Limit > MaxDepositHistoryPage {
		return DefaultDepositHistoryPage
	}
	return q.Limit
}

// InboxQuery selects inbox rows for the ops surface.
type InboxQuery struct {
	// States, empty, means "everything not processed" — the stuck set, which is
	// what an operator actually asks for.
	States []InboxState
	MinAge time.Duration
	Now    time.Time
	Limit  int
}

// MarshalInboxPayload is a small helper so the HTTP layer and the store agree on
// how a raw provider payload is stored. It exists to keep `json.RawMessage`
// handling in one place rather than at every call site.
func MarshalInboxPayload(raw []byte) (json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, ErrInvalidRequest("provider event payload is not valid JSON")
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out, nil
}
