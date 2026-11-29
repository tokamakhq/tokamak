package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Our own refunds (plan §4.2's `refund_orders`, §4.5, §5 row B4b).
//
// # Why a refund is a saga and not a method call
//
// A refund crosses a process boundary in the middle of itself. The reservation is
// ours, the money movement is Stripe's, and the ledger effect is ours again — and
// between the second and the third there is a window in which the customer's money
// has left our Stripe balance and nothing in our database says so. Every state
// below exists because that window has to be survivable:
//
//	PENDING            the lot is reserved, the provider has NOT been contacted.
//	                   A crash here is free: cancel the reservation and nothing
//	                   happened.
//	PROVIDER_REQUESTED we have asked. A crash here is the dangerous one — the
//	                   refund may or may not exist — so the ONLY safe recovery is
//	                   to re-present the persisted request under the persisted
//	                   idempotency key and let the provider answer. It must never
//	                   be resolved by creating.
//	SUCCEEDED          the `refund_debit` effect exists, the lot is consumed.
//	FAILED             the provider refused terminally; the reservation is
//	                   released and the credit is the customer's again.
//
// The distinction between PENDING and PROVIDER_REQUESTED is the whole reason there
// are four states rather than three: "we are about to ask" may be retried by
// creating, "we have asked" may not.
//
// # Why FAILED is not a way back to SUCCEEDED
//
// A FAILED order released its reservation, so the credit is spendable again. A
// `refund_debit` written afterwards would have no reservation to balance and could
// drive the lot negative. So a refund that lands at the provider AFTER we gave up
// is not this order's business: it is money leaving, and it is accounted for by
// B4a's external-refund reversal — which revokes the credit again and books any
// residue the customer has already spent as debt. That path is exact rather than
// truncated (a spend reduces the LOT, not the deposit's `reversible_exposure`), so
// nothing is lost by refusing to rewrite this row's history.
type RefundOrderState string

const (
	// RefundOrderPending is the reserved-but-not-yet-requested state. LG-25: the
	// grant is REFUND_PENDING under the wallet lock BEFORE Stripe is called.
	RefundOrderPending RefundOrderState = "PENDING"
	// RefundOrderProviderRequested means the provider has been asked. Recovery is
	// by re-presenting the persisted request, never by creating.
	RefundOrderProviderRequested RefundOrderState = "PROVIDER_REQUESTED"
	// RefundOrderSucceeded is terminal: the `refund_debit` effect exists.
	RefundOrderSucceeded RefundOrderState = "SUCCEEDED"
	// RefundOrderFailed is terminal: the reservation was released and the credit
	// stayed with the customer.
	RefundOrderFailed RefundOrderState = "FAILED"
)

// AllRefundOrderStates is the closed set, for exhaustive tests.
func AllRefundOrderStates() []RefundOrderState {
	return []RefundOrderState{
		RefundOrderPending, RefundOrderProviderRequested,
		RefundOrderSucceeded, RefundOrderFailed,
	}
}

// Valid reports whether the state is one this binary knows. A row carrying an
// unknown state is a schema newer than the code, and there is no safe reading of
// it: treating it as in-flight holds a reservation forever, treating it as
// terminal releases one whose refund may still land.
func (s RefundOrderState) Valid() bool {
	switch s {
	case RefundOrderPending, RefundOrderProviderRequested,
		RefundOrderSucceeded, RefundOrderFailed:
		return true
	}
	return false
}

// Terminal reports whether the order will move no further.
func (s RefundOrderState) Terminal() bool {
	switch s {
	case RefundOrderSucceeded, RefundOrderFailed:
		return true
	case RefundOrderPending, RefundOrderProviderRequested:
		return false
	}
	return false
}

// HoldsReservation reports whether the lot is still out of circulation for this
// order.
//
// It is the predicate B4a's external-refund path consults before reversing
// anything: a provider refund arriving while ANY order on the deposit still holds
// a reservation cannot yet be classified as ours or external, and reversing it as
// external would revoke a lot whose remaining value is already reserved — which
// breaks LG-I3 rather than merely being wrong.
func (s RefundOrderState) HoldsReservation() bool {
	switch s {
	case RefundOrderPending, RefundOrderProviderRequested:
		return true
	case RefundOrderSucceeded, RefundOrderFailed:
		return false
	}
	return false
}

// CanTransitionRefundOrder reports whether `from -> to` is a legal edge of the
// saga, mirroring the schema's
// `billing_refund_order_transition_legal` exactly.
//
// ENUMERATED, not ranked, and that is the whole point of the function. The earlier trigger
// compared an integer rank and called any increase legal, which gets the
// terminals right (they shared a rank, so neither could become the other) and
// gets one edge wrong in the expensive direction: PENDING → SUCCEEDED is a rank
// increase and a claim that a refund the provider was never asked for has
// settled. There are four edges, they are written out, and there is nothing left
// to infer:
//
//	PENDING            → PROVIDER_REQUESTED   we are about to ask
//	PENDING            → FAILED               cancelled before asking
//	PROVIDER_REQUESTED → SUCCEEDED            the refund settled
//	PROVIDER_REQUESTED → FAILED               the refund did not
//
// A no-op is legal because every idempotent replay takes it. Neither terminal
// leads anywhere: a FAILED order released its reservation, so a `refund_debit`
// written afterwards would have nothing to balance it (see the type doc), and a
// SUCCEEDED order's effect is not revisable.
//
// Two implementations of one state machine, kept in step by a conformance test
// over all sixteen pairs — the same bet the deposit and dispute guards make. The
// agreement is with the TRIGGER's effective behaviour rather than with the SQL
// function literally: the trigger consults
// `billing_refund_order_transition_legal` only when the state actually changes, so
// the SQL half answers false for `from = to` while this one answers true. The
// conformance test asserts `(from == to) || sqlLegal(from, to)`, which is the
// predicate the database actually enforces.
//
// Nothing in production Go calls this. PostgreSQL is the enforcement point — that
// is the whole argument for putting the rule in the guard — and this exists as the
// oracle the conformance test compares against, which is what makes a future edit
// to one copy fail rather than drift.
func CanTransitionRefundOrder(from, to RefundOrderState) bool {
	if !from.Valid() || !to.Valid() {
		return false
	}
	if from == to {
		return true
	}
	switch from {
	case RefundOrderPending:
		return to == RefundOrderProviderRequested || to == RefundOrderFailed
	case RefundOrderProviderRequested:
		return to == RefundOrderSucceeded || to == RefundOrderFailed
	case RefundOrderSucceeded, RefundOrderFailed:
		return false
	}
	return false
}

// RefundOrder is the child aggregate of plan §4.2.
//
// The provider's facts and our own stamps are separate field groups for the same
// reason a [Dispute]'s are: they arrive at different times, and either can be
// present without the other. An order that has bound a provider refund id whose
// status is still `pending` is a real and ordinary state — an ACH refund takes
// days — and so is an order that asked and never learned the answer.
type RefundOrder struct {
	RefundOrderID string
	DepositID     string
	WalletID      string
	SubjectID     string
	// Provider is the adapter the deposit's charge lives at (MP-4); the order
	// asks it and no other. Rows written before the column existed read as
	// Stripe.
	Provider ProviderName
	// GrantID is the ONE lot this refund consumes. LG-22 R5 makes a refund the
	// whole of a lot's remaining principal, so an order never names a set.
	GrantID string

	State   RefundOrderState
	StateAt time.Time

	// Amount and AmountMinor are the PRINCIPAL. The platform fee and any tax are
	// not refunded at launch (plan D4 / LG-27), which is why this is never the
	// deposit's gross.
	Amount      money.Amount
	AmountMinor int64
	Currency    string

	// ProviderIdempotencyKey and ProviderRequest are fixed at reservation time and
	// replayed VERBATIM by every re-drive. A Stripe idempotency key is bound to
	// the request body, so a recomputed body is rejected in exactly the ambiguous
	// case the key exists for.
	ProviderIdempotencyKey string
	// ProviderIdempotencyKeySent is the key as the adapter presented it (MP-10),
	// empty when unchanged.
	ProviderIdempotencyKeySent string
	ProviderRequest            json.RawMessage
	// ProviderRefundID is write-once. It is the registry entry B4a's
	// `InternalRefundExists` was written against: a refund of ours this column
	// cannot name is one B4a reverses a second time.
	// ProviderRefundID holds the QUALIFIED key (MP-3): the bare id for Stripe,
	// `<provider>:<id>` otherwise. ProviderRefundStatus is the provider's raw
	// word, for operators; ProviderRefundState is the mapped one every
	// comparison reads (MP-7).
	ProviderRefundID     string
	ProviderRefundStatus string
	ProviderRefundState  RefundState
	RequestedAt          *time.Time
	// LastAttemptAt and Attempts drive the resume pass's rotation. Stamped on
	// every attempt, successful or not, so an order the provider cannot answer for
	// leaves the head of the queue instead of starving everything behind it.
	LastAttemptAt *time.Time
	Attempts      int

	SettledAt *time.Time
	// EffectID is the `refund_debit` this order produced, so an auditor can walk
	// from the order to the money without having to know the source key.
	EffectID      string
	FailedAt      *time.Time
	FailureReason string

	// Actor and Reason are mandatory. A refund is a discretionary movement of a
	// customer's money initiated by a human; an order with neither is
	// indistinguishable from a bug.
	Actor  string
	Reason string
	// OnBehalfOf is the human the operator acted for, as the request named them.
	// Descriptive only — `Actor` is the audited principal.
	OnBehalfOf string

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Age is how long the order has existed. The ops listing and the age gauge both
// read it.
func (o RefundOrder) Age(now time.Time) time.Duration { return now.Sub(o.CreatedAt) }

// InFlight reports whether the saga still owes an outcome.
func (o RefundOrder) InFlight() bool { return !o.State.Terminal() }

// ClaimsProviderRefund reports whether this order already accounts for a provider
// refund object.
//
// It is the definitive form of the question B4a asks with `InternalRefundExists`,
// and it is available EARLIER: the id is bound as soon as the provider answers,
// while the ledger effect appears only once the refund has settled. Between those
// two the order is still in flight, so the deferral rule covers the gap.
func (o RefundOrder) ClaimsProviderRefund(refundID string) bool {
	return refundID != "" && o.ProviderRefundID == refundID
}

// RefundIdempotencyKey is the order-keyed provider idempotency key.
//
// Keyed on the ORDER rather than on the deposit, and the difference matters
// exactly once: a FAILED order may be followed by a second attempt, and that
// attempt is a genuinely new request that must not be answered from the provider's
// memory of the first. A deposit-keyed key would replay the refusal forever.
//
// The `:v1` suffix is the same escape hatch B3's keys carry: if the request body
// ever has to change shape for reasons unrelated to a particular refund, the
// version is how a new generation of keys is minted without colliding with the
// provider's memory of the old ones.
func RefundIdempotencyKey(refundOrderID string) string {
	return "refund:" + refundOrderID + ":v1"
}

// RefundDebitSource is the LEDGER source key for a refund order's effect
// (ADR-0003's `refund_order_id` for `refund_debit`).
//
// It is the ORDER id verbatim rather than a decorated string, because LG-20 op 8
// names the order as the idempotency key and the ledger's own uniqueness on
// `(effect_type, source_id)` is what makes the refund exactly-once. Nothing else
// in the schema mints a uuid that could collide with it.
func RefundDebitSource(refundOrderID string) string { return refundOrderID }

// ── The persistence port ────────────────────────────────────────────────────

// RefundStore is the persistence port for B4b's table and its three LG-20
// operations (7 `ReserveRefund`, 8 `SettleRefund`, 9 `CancelRefundReservation`).
//
// A FOURTH interface beside [Store], [DepositStore] and [DisputeStore], on the
// same reasoning their docs give: a refund settlement is a money operation AND a
// provider-bookkeeping operation in one transaction, and [Store] is the closed set
// of typed money operations. The same concrete type implements all four.
type RefundStore interface {
	// ReserveRefund is LG-20 op 7 and LG-22's eligibility test, in ONE
	// wallet-locked transaction: evaluate every condition against rows read under
	// the lock, mark the lot REFUND_PENDING, and create the order PENDING.
	//
	// It writes no ledger effect — a reservation is not a debit (LG-3) — and it
	// moves `reserved_refunds` by the lot's whole remaining value, which is what
	// takes the money out of `available` without taking it out of the lot.
	//
	// An order that already exists and is still in flight is RETURNED rather than
	// refused, with `Created` false. That is what makes the operator verb safe to
	// press twice: the UNIQUE index is the structural guarantee, and this is the
	// friendly path to the same answer.
	ReserveRefund(ctx context.Context, cmd ReserveRefundCommand) (RefundOrderResult, error)
	// MarkRefundRequested moves PENDING → PROVIDER_REQUESTED, and it is called
	// BEFORE the provider. The row has to say "we have asked" before we ask, or a
	// crash in the provider call leaves a PENDING order that a resume would answer
	// by creating a second refund.
	MarkRefundRequested(ctx context.Context, cmd RefundOrderStepCommand) (RefundOrder, error)
	// BindProviderRefund records the provider's answer: the refund object's id
	// (write-once) and its current status. Idempotent — re-binding the same id is a
	// no-op, and a DIFFERENT id is a conflict, because two refund objects under one
	// order is two movements of money under one key.
	BindProviderRefund(ctx context.Context, cmd BindProviderRefundCommand) (RefundOrder, error)
	// SettleRefund is LG-20 op 8: the `refund_debit` effect (whose payload carries
	// `provider_refund_id` — B4a reads it), the lot consumed, the reservation
	// released, the deposit's `refunded_total` moved and the order SUCCEEDED, all
	// in one transaction.
	//
	// It RE-EVALUATES eligibility (LG-26) against the rows under the lock and
	// refuses rather than writing a truncated effect.
	SettleRefund(ctx context.Context, cmd SettleRefundCommand) (RefundOrderResult, error)
	// CancelRefundReservation is LG-20 op 9: the order FAILED with its reason, the
	// lot back to NONE and `reserved_refunds` released. No ledger effect, because
	// nothing moved.
	CancelRefundReservation(ctx context.Context, cmd CancelRefundCommand) (RefundOrderResult, error)

	// ReadRefundOrder returns one order, or CodeRefundOrderNotFound.
	ReadRefundOrder(ctx context.Context, refundOrderID string) (RefundOrder, error)
	// RefundOrdersForDeposit returns every order against a deposit, newest first.
	// It is what the claim/defer decision and the deposit DTO both read.
	RefundOrdersForDeposit(ctx context.Context, depositID string) ([]RefundOrder, error)
	// LatestRefundOrders is the ops listing's bulk lookup: the newest order per
	// deposit, for a page of deposits. One query rather than one per row, because
	// the listing is capped at a few hundred and N+1 against a money table under an
	// operator's page load is a self-inflicted incident.
	LatestRefundOrders(ctx context.Context, depositIDs []string) (map[string]RefundOrder, error)
	// ListRefundOrders backs the ops surface.
	ListRefundOrders(ctx context.Context, q RefundOrderQuery) ([]RefundOrder, error)
	// ListRefundOrdersForResume returns the sweep's candidates: orders still in
	// flight, least recently attempted first.
	ListRefundOrdersForResume(ctx context.Context, q RefundOrderResumeQuery) ([]RefundOrder, error)
	// StampRefundOrderAttempt records that a resume was attempted, which is what
	// makes the ordering above a rotation rather than a re-scan.
	StampRefundOrderAttempt(ctx context.Context, refundOrderID string, now time.Time) error
	// RefundGauges answers the alert signals as AGGREGATES, for the reason
	// DisputeGauges does: a count taken from a capped listing stops growing at the
	// cap and reports a healthy number for an unhealthy backlog.
	RefundGauges(ctx context.Context) (RefundGaugeSnapshot, error)
	// RecordRefundOpsAction audits an operator verb against a deposit's refund.
	RecordRefundOpsAction(ctx context.Context, cmd RefundOpsAuditCommand) error
}

// ReserveRefundCommand is the one wallet-locked eligibility-and-reservation
// operation.
//
// Note what the caller supplies and what it does not. The REQUEST is the caller's
// (the amount asked for, the actor, the reason, the byte-stable provider body);
// every FACT the decision rests on is read under the lock. LG-24a is the rule: a
// caller that could supply the lot's settled spend could supply zero, and the
// strongest refund condition would become a request parameter.
type ReserveRefundCommand struct {
	// RefundOrderID is minted by the caller so the provider idempotency key can be
	// derived before the row exists — the same reason B3 mints its deposit id
	// early. It is a uuid, so a caller cannot collide with an existing order.
	RefundOrderID string
	DepositID     string
	Actor         string
	// OnBehalfOf is the human the operator acts for — descriptive, stored on the
	// order beside the actor and never as it. Empty when none was named.
	OnBehalfOf string
	Reason     string
	// RequestedAmount is what the caller asked to refund. It is compared against
	// the lot's own remaining principal (LG-22 R5, full-only) and against the
	// deposit's quoted principal; it is never used as the amount.
	RequestedAmount money.Amount
	// RequestedAmountMinor is the same figure in the provider's minor units — the
	// number the persisted request body carries. It is validated against the
	// deposit's own immutable quote so the body and the ledger cannot disagree.
	RequestedAmountMinor int64
	Currency             string
	ProviderRequest      []byte
	// ProviderIdempotencyKeySent is the key as the adapter presents it (MP-10),
	// empty when unchanged.
	ProviderIdempotencyKeySent string
	Now                        time.Time
}

// RefundOrderStepCommand is a state step that carries no new facts.
type RefundOrderStepCommand struct {
	RefundOrderID string
	Now           time.Time
}

// BindProviderRefundCommand records the provider's answer.
type BindProviderRefundCommand struct {
	RefundOrderID string
	// ProviderRefundID is write-once. Empty is refused: a bind with no id records
	// nothing and would let the status move while the object stayed unnamed.
	ProviderRefundID string
	// Status is the provider's own word, verbatim, for operators. State is the
	// MAPPED one (MP-7) the row's `refund_state` column and every comparison
	// read; only a succeeded state has moved money.
	Status string
	State  RefundState
	Now    time.Time
}

// SettleRefundCommand writes the `refund_debit`.
//
// It carries NO amount. The figure comes from the order row, read inside the
// transaction and re-checked against the lot — the same argument
// [SettleDepositCommand] makes about a deposit: a caller that can supply the
// amount can supply a different one, and re-reading the provider is pointless if
// the caller's number is then what moves.
type SettleRefundCommand struct {
	RefundOrderID string
	// ProviderRefundID is the object the provider says settled, compared against
	// the bound one. A settlement for a refund object this order does not own is
	// refused rather than absorbed.
	ProviderRefundID string
	// ProviderStatus is recorded on the row, so the order keeps the provider's own
	// word for why it was settled; ProviderState is the mapped one the schema's
	// CHECK reads (MP-7).
	ProviderStatus string
	ProviderState  RefundState
	// Audit, when set, is written INSIDE the settlement's transaction and only if
	// something moved — the sweep passes one, because nothing else would record
	// that a machine decided to move money. The operator path leaves it nil: its
	// request was already audited before the provider was contacted.
	Audit *RefundOpsAuditCommand
	Now   time.Time
}

// CancelRefundCommand releases a reservation.
type CancelRefundCommand struct {
	RefundOrderID string
	// Reason is mandatory: a failed order with no reason is one an operator can
	// only guess about, and it is also the customer-facing explanation for why the
	// credit is still there.
	Reason string
	Audit  *RefundOpsAuditCommand
	Now    time.Time
}

// RefundOrderResult is what one refund operation did.
type RefundOrderResult struct {
	Order  RefundOrder
	Wallet Wallet
	// Created is true when this call inserted the order.
	Created bool
	// Applied is true when this call was the one that wrote the effect (settle) or
	// released the reservation (cancel). A replay reports false and the STORED
	// figures, which is the exactly-once guarantee surfacing.
	Applied bool
	// Reserved is the amount taken out of `available` by the reservation, or
	// released by a cancel.
	Reserved money.Amount
	// Effect is the `refund_debit` a settlement wrote, zero-valued otherwise.
	Effect EffectResult
}

// RefundOrderQuery selects orders for the ops surface.
type RefundOrderQuery struct {
	// InFlightOnly restricts to orders that still owe an outcome, which is the
	// question an operator actually asks.
	InFlightOnly bool
	SubjectID    string
	DepositID    string
	// MinAge is applied in SQL, not after the LIMIT: filtering in Go would filter
	// rows the limit had already discarded, so an age filter over a backlog of
	// young orders answers with an empty list — indistinguishable from "nothing is
	// stuck".
	MinAge time.Duration
	Now    time.Time
	Limit  int
}

// RefundOrderResumeQuery selects the resume pass's candidates.
type RefundOrderResumeQuery struct {
	Now time.Time
	// MinAge keeps the sweep off an order the operator verb is still working on.
	// A refund created two seconds ago does not need resuming; its own HTTP
	// request is still in flight, and resuming it would double the provider calls
	// for no repair.
	MinAge time.Duration
	// RetryAfter is how long an attempt suppresses the next one for the SAME
	// order. It is what turns the ordering into a rotation rather than a re-scan.
	RetryAfter time.Duration
	Limit      int
}

// RefundGaugeSnapshot is the alert signal, taken as an aggregate.
type RefundGaugeSnapshot struct {
	// InFlight counts orders that still owe an outcome, with no LIMIT applied.
	InFlight int
	// Reserved is the total value those orders hold out of `available`. It is the
	// figure that says how much customer credit is currently unspendable because a
	// refund is mid-flight — the number a support question is actually about.
	Reserved money.Amount
	// OldestCreatedAt is the in-flight order that has existed longest, or zero when
	// none is.
	OldestCreatedAt time.Time
}

// RefundOpsAuditCommand records an operator or machine verb against a refund.
type RefundOpsAuditCommand struct {
	Action string
	// TargetID is the DEPOSIT for the operator verb (that is the object an admin
	// names) and the ORDER for the sweep's repair (by then the order exists and is
	// the finer handle). It is one column in `billing_ops_audit`, so the choice is
	// recorded here rather than implied.
	TargetID string
	Actor    string
	// OnBehalfOf is the human the operator acts for — descriptive, recorded in
	// its own audit column, never the actor. Empty when none was named.
	OnBehalfOf string
	Reason     string
	Detail     map[string]any
	Now        time.Time
}

// ── Refusals ────────────────────────────────────────────────────────────────

// Refund-side protocol codes.
const (
	// CodeRefundNotEligible is LG-22 refusing. Its message names EVERY failed
	// condition rather than the first, because a support answer that names one
	// reason invites the customer to fix it and ask again.
	CodeRefundNotEligible = "refund_not_eligible"
	// CodeRefundOrderNotFound is the 404 for an unknown order id.
	CodeRefundOrderNotFound = "refund_order_not_found"
	// CodeRefundPartialUnsupported is the 422 for an amount that is not the lot's
	// entire remaining principal. Partial refunds are phase 2 (plan D6), and this
	// code says so rather than hiding the request inside the eligibility list.
	CodeRefundPartialUnsupported = "refund_partial_unsupported"
	// CodeRefundAwaitsOrder is B4a's deferral, applied to a refund order.
	//
	// A provider refund arriving while an order on the same deposit still holds a
	// reservation cannot yet be classified: it may be the object OUR order is about
	// to bind, in which case reversing it as external double-counts it, or it may be
	// a dashboard refund, in which case reversing it would revoke a lot whose
	// remaining value is reserved and break LG-I3. Both answers are still possible,
	// so nothing is decided — the event is refused RETRYABLY and the order's own
	// resolution wakes it.
	CodeRefundAwaitsOrder = "refund_awaits_refund_order"
	// CodeRefundOrderConflict is a divergent assertion about an existing order: a
	// second provider refund object, or a settlement naming a refund the order does
	// not own.
	CodeRefundOrderConflict = "refund_order_conflict"
	// CodeRefundOrderNeedsOperator is an order whose provider outcome cannot be
	// established safely any more: it asked, it never learned the answer, and the
	// provider's idempotency retention has lapsed — so re-presenting the key is an
	// unconditional CREATE that could refund the customer twice.
	CodeRefundOrderNeedsOperator = "refund_order_requires_operator_review"
	// CodeRefundOrderAwaitsProviderRefund is an order held still because a refund on
	// its charge, for its exact amount, is still in flight at the provider.
	//
	// It is the inverse of CodeRefundAwaitsOrder: there the EVENT waits for our
	// order, here our ORDER waits for a provider refund object. Both exist because
	// two readings are still possible and neither may be acted on — this one because
	// the in-flight refund may be this order's own create with a lost response
	// (creating another would refund the customer twice) or a refund somebody else
	// issued a moment ago (binding it would claim money we did not move).
	//
	// RETRYABLE, and it resolves without a human: what unblocks it is the provider
	// settling or failing that refund, which does not depend on us.
	CodeRefundOrderAwaitsProviderRefund = "refund_order_awaits_provider_refund"
)

// B4b's deposit-level conditions, beyond ADR-0003 LG-22's R1–R8.
//
// R1–R8 are all about the LOT and the wallet. These are about the DEPOSIT, and
// they exist because a full-only refund of a lot is only a refund of a PURCHASE
// when the purchase's money is otherwise untouched:
//
//   - a deposit that was never credited has no principal to give back;
//   - a deposit whose money has already partly gone back — a dashboard refund, a
//     partial chargeback — has no launch rule for its remainder. LG-27 leaves the
//     fee and tax treatment to finance, and "refund whatever is left of the lot"
//     is a partial refund of a purchase wearing a full refund's clothes;
//   - the amount we send the provider is the deposit's OWN quoted principal,
//     so a lot whose remaining value has drifted from it is a state no single
//     figure describes;
//   - and a deposit with no CHARGE bound cannot be refunded at all, because the
//     charge is the object crash recovery re-reads to decide whether the refund
//     happened. An order that could name none would have no safe action available.
//
// The first three are launch narrowings, not protocol: partial refunds are phase 2
// (plan D6), and relaxing any of them is a finance decision plus a partial-refund
// implementation, in that order. The fourth is structural and does not relax.
//
// `RefundB4bGrantBelongsDeposit` is the fifth condition and the only one about the
// LOT's provenance rather than the deposit's state, which is why
// [CheckRefundDepositConditions] evaluates the first four and [CheckRefundAdmission]
// adds it.
const (
	RefundB4bDepositCredited     = "B4b_deposit_credited" //nolint:gosec // G101: a rule identifier, not a credential
	RefundB4bDepositNotReversed  = "B4b_deposit_not_partly_reversed"
	RefundB4bAmountEqualsQuote   = "B4b_amount_equals_quoted_principal"
	RefundB4bGrantBelongsDeposit = "B4b_grant_belongs_to_deposit"
	RefundB4bDepositHasCharge    = "B4b_deposit_has_charge"
)

// refundConditionText explains each condition in one sentence.
//
// It exists because the codes are the machine's vocabulary and a support engineer
// reading a 409 is not the machine. The map is exhaustive over both sets — the
// projection's R0–R8 and B4b's four — and a code missing from it renders as itself
// rather than as nothing, so an added condition degrades to terse instead of
// silent.
var refundConditionText = map[string]string{
	billingcontract.RefundArithmetic:        "the credit lot's own totals do not reduce to a remaining figure",
	billingcontract.RefundR1WithinWindow:    "the 24-hour unused-refund window has closed (or this lot never had one)",
	billingcontract.RefundR2NoSettledSpend:  "credit from this purchase has already been spent",
	billingcontract.RefundR3NoActiveHolds:   "an in-flight request is holding credit from this purchase",
	billingcontract.RefundR4NoRefundReserve: "another refund is already reserved against this purchase",
	billingcontract.RefundR5FullOnly:        "refunds are full-only: the amount must be the lot's entire remaining principal",
	billingcontract.RefundR6NotFrozen:       "the wallet is frozen while money is in dispute",
	billingcontract.RefundR7NoDebt:          "the wallet has outstanding debt",
	billingcontract.RefundR8NoDebtRepayment: "this deposit repaid debt when it landed, so part of it was consumed on arrival",
	RefundB4bDepositCredited:                "the deposit was never credited, so there is no principal to give back",
	RefundB4bDepositNotReversed:             "part of this payment has already been refunded or charged back",
	RefundB4bAmountEqualsQuote:              "the lot's remaining principal is not the deposit's quoted principal",
	RefundB4bGrantBelongsDeposit:            "the credit lot named is not the one this deposit created",
	RefundB4bDepositHasCharge: "the deposit has no charge bound, so crash recovery could never " +
		"answer whether a refund happened — reconcile the deposit first",
}

// ExplainRefundConditions renders the failed conditions as a sentence per code.
func ExplainRefundConditions(codes []string) string {
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		if text, ok := refundConditionText[c]; ok {
			parts = append(parts, c+" ("+text+")")
			continue
		}
		parts = append(parts, c)
	}
	return strings.Join(parts, "; ")
}

// ErrRefundNotEligible is LG-22's refusal, naming every condition that failed.
//
// 409 rather than 422: the request is well-formed and the refusal is about the
// STATE of the money, which is exactly the distinction AZ-30 draws between "we
// cannot interpret this" and "we understood you and the answer is no". Not
// retryable and not an alert — a refused refund is a business outcome, and paging
// on it would page on every customer who spent their credit.
func ErrRefundNotEligible(depositID string, conditions []string) *ProtocolError {
	return &ProtocolError{
		Code: CodeRefundNotEligible, Status: http.StatusConflict,
		Message: "deposit " + depositID + " is not refundable: " +
			ExplainRefundConditions(conditions),
		Rule: "LG-22", Alert: billingcontract.AlertNone, NoStore: true,
		Conditions: conditions,
	}
}

// ErrRefundOrderNotFound is the 404 for an unknown order id.
func ErrRefundOrderNotFound(refundOrderID string) *ProtocolError {
	return &ProtocolError{
		Code: CodeRefundOrderNotFound, Status: http.StatusNotFound,
		Message: "no refund order " + refundOrderID + " is recorded",
		Alert:   billingcontract.AlertNone, NoStore: true,
	}
}

// ErrRefundPartialUnsupported refuses an amount that is not the whole lot.
//
// It is its own code rather than an R5 entry in the eligibility list because the
// caller can act on it: "ask for exactly this figure" is a different instruction
// from "this purchase is not refundable".
func ErrRefundPartialUnsupported(requested, full money.Amount) *ProtocolError {
	return &ProtocolError{
		Code: CodeRefundPartialUnsupported, Status: http.StatusUnprocessableEntity,
		Message: "refunds are full-only at launch: asked for " + requested.String() +
			" but this purchase's entire refundable principal is " + full.String() +
			"; partial refunds are phase 2",
		Rule: "LG-22", Alert: billingcontract.AlertNone, NoStore: true,
		Conditions: []string{billingcontract.RefundR5FullOnly},
	}
}

// ErrRefundAwaitsOrder is the deferral B4a's `refund_awaits_dispute` is the
// sibling of. See CodeRefundAwaitsOrder for the two answers it refuses to choose
// between.
//
// RETRYABLE and NOT an alert. The inbox retries a failed event on a capped backoff
// indefinitely, and the order's own settlement or cancellation wakes the blocked
// rows for this deposit immediately — so nothing here needs a timer and nothing
// here needs a human.
func ErrRefundAwaitsOrder(depositID string, order RefundOrder) *ProtocolError {
	return &ProtocolError{
		Code: CodeRefundAwaitsOrder, Status: http.StatusConflict,
		BlockedOnDepositID: depositID,
		Message: "refund order " + order.RefundOrderID + " on deposit " + depositID +
			" is " + string(order.State) + " and still holds a reservation: whether a provider " +
			"refund on this charge is ours or external cannot be decided until it resolves",
		Rule: "B4b-claim", Alert: billingcontract.AlertNone, Retryable: true,
	}
}

// ErrRefundOrderNeedsOperator is the refusal for an order whose provider outcome
// can no longer be established safely.
//
// TERMINAL and PAGING, and the reason is the one B3 gives for parking a crashed
// checkout create: past the provider's idempotency retention, re-presenting the
// key is an unconditional create, and for a refund that means giving the customer
// their money back twice. Waiting does not help and guessing is worse, so a human
// reconciles it against the Stripe dashboard.
func ErrRefundOrderNeedsOperator(refundOrderID, detail string) *ProtocolError {
	return &ProtocolError{
		Code: CodeRefundOrderNeedsOperator, Status: http.StatusConflict,
		Message: "refund order " + refundOrderID + " needs an operator: " + detail,
		Rule:    "B4b-redrive", Alert: billingcontract.AlertPage, Terminal: true,
	}
}
