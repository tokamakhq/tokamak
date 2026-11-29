package billing

import (
	"context"
	"net/http"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Disputes and dashboard refunds (plan §4.5, §5 row B4a).
//
// # Why a dispute has its own state machine
//
// A dispute is a child of a deposit, like a refund order, and it is the one
// child whose lifecycle is driven ENTIRELY by the provider: we never open one,
// we cannot close one, and the only thing we control is what our ledger does
// about it. So the state here is a PROJECTION of Stripe's dispute status —
// mapped in the provider bridge, exactly as a session's status is — and the
// projection is deliberately coarser than Stripe's vocabulary in one place and
// exactly as fine in another:
//
//   - the two inquiry statuses collapse into WARNING, because the difference
//     between "an inquiry needs a response" and "an inquiry is being reviewed"
//     has no monetary consequence: no funds are withdrawn for either.
//   - the three terminal verdicts stay apart (WON, LOST, PREVENTED), because
//     each one implies a different ledger action.
//
// # Why the state machine is monotone
//
// Provider events arrive out of order and are redelivered for days, so "the
// sender knows best" is not a transition rule. It is the same argument
// [CanTransition] makes for a deposit's payment status, and the consequence that
// matters most is the same: a redelivered `charge.dispute.created` arriving after
// the dispute was WON must not reopen it, because reopening is what would let a
// second debit land against a dispute whose funds were already reinstated.
type DisputeState string

const (
	// DisputeWarning is an INQUIRY — Stripe's `warning_needs_response` /
	// `warning_under_review`. The cardholder's bank is asking questions and no
	// money has moved. It is not a chargeback and it must not produce a debit.
	DisputeWarning DisputeState = "WARNING"
	// DisputeWarningClosed is an inquiry that closed without escalating.
	//
	// It is deliberately NOT terminal. An inquiry can close and the same dispute
	// id can later escalate to a real chargeback, so ranking this as an end state
	// would refuse the transition that actually takes the money.
	DisputeWarningClosed DisputeState = "WARNING_CLOSED"
	// DisputeNeedsResponse is a live chargeback awaiting our evidence. For card
	// disputes the funds are withdrawn when the dispute is created, so this state
	// implies money has already left.
	DisputeNeedsResponse DisputeState = "NEEDS_RESPONSE"
	// DisputeUnderReview is a live chargeback whose evidence is with the network.
	DisputeUnderReview DisputeState = "UNDER_REVIEW"
	// DisputeWon is terminal: the funds are reinstated, so the reversal is
	// compensated (LG-13).
	DisputeWon DisputeState = "WON"
	// DisputeLost is terminal: the funds are gone for good. The reversal stands,
	// and whatever of it could not be revoked from the deposit's own lots remains
	// as explicit per-source debt (LG-5).
	DisputeLost DisputeState = "LOST"
	// DisputePrevented is terminal: Stripe prevented the chargeback, typically
	// because the charge was refunded first (Visa RDR and friends).
	//
	// Economically it is a WON dispute — no chargeback loss — and it is treated as
	// one: any debit we applied is compensated. The refund that prevented it
	// arrives on its own path (`charge.refunded`) with its own reversal, and the
	// two compose correctly: debit −A, compensation +A, refund reversal −A.
	DisputePrevented DisputeState = "PREVENTED"
)

// disputeStateRank mirrors the SQL function of the schema exactly.
//
// Two implementations of one ordering, kept in step by a property test — the
// same bet [paymentStatusRank] makes: the Go copy names the rule when it
// refuses, the SQL copy is the one no code path can bypass.
func disputeStateRank(s DisputeState) (int, bool) {
	switch s {
	case DisputeWarning:
		return 0, true
	case DisputeWarningClosed:
		return 1, true
	// One rank, two members: Stripe moves a live dispute between "we need your
	// evidence" and "the network is reviewing it" in BOTH directions as evidence
	// is submitted and re-requested, so ranking them against each other would
	// refuse a legitimate transition about half the time.
	case DisputeNeedsResponse, DisputeUnderReview:
		return 2, true
	// The three terminal verdicts share a rank, so a transition BETWEEN them is
	// refused rather than applied. WON -> LOST would mean money leaving again
	// under an id that already reported it reinstated; that is a page.
	case DisputeWon, DisputeLost, DisputePrevented:
		return 3, true
	}
	return 0, false
}

// DisputeStateRank exposes the rank for the SQL/Go conformance test.
func DisputeStateRank(s DisputeState) (int, bool) { return disputeStateRank(s) }

// AllDisputeStates is the closed set, for exhaustive tests.
func AllDisputeStates() []DisputeState {
	return []DisputeState{
		DisputeWarning, DisputeWarningClosed, DisputeNeedsResponse,
		DisputeUnderReview, DisputeWon, DisputeLost, DisputePrevented,
	}
}

// Valid reports whether the state is one this binary knows. A row carrying an
// unknown state is a schema newer than the code, and there is no safe reading of
// it: treating it as open holds a freeze forever, treating it as closed releases
// one that should hold.
func (s DisputeState) Valid() bool {
	_, ok := disputeStateRank(s)
	return ok
}

// Open reports whether the dispute still holds the wallet's freeze.
//
// WARNING_CLOSED is open=false and terminal=false at the same time, which is not
// a contradiction: the inquiry is over, so the freeze must not persist, and the
// dispute may still escalate, so the row is not final. Holding a wallet frozen
// on a closed inquiry would freeze customers for questions that were answered.
func (s DisputeState) Open() bool {
	switch s {
	case DisputeWarning, DisputeNeedsResponse, DisputeUnderReview:
		return true
	case DisputeWarningClosed, DisputeWon, DisputeLost, DisputePrevented:
		return false
	}
	return false
}

// Terminal reports whether the provider has issued a final verdict.
func (s DisputeState) Terminal() bool {
	switch s {
	case DisputeWon, DisputeLost, DisputePrevented:
		return true
	case DisputeWarning, DisputeWarningClosed, DisputeNeedsResponse, DisputeUnderReview:
		return false
	}
	return false
}

// FundsWithdrawn reports whether this state implies the provider has taken the
// money.
//
// It is the gate on the debit: an inquiry withdraws nothing, so debiting one
// would take credit from a customer whose money is still ours. The reversal is
// applied on the first state that implies a withdrawal and is never applied
// twice, because the ledger effect is keyed on the dispute id (LG-12).
//
// PREVENTED is false: a prevented dispute never withdrew. WON is true because a
// won dispute withdrew first and was reinstated afterwards — the withdrawal
// happened, and the compensation is what accounts for the reinstatement.
func (s DisputeState) FundsWithdrawn() bool {
	switch s {
	case DisputeNeedsResponse, DisputeUnderReview, DisputeWon, DisputeLost:
		return true
	case DisputeWarning, DisputeWarningClosed, DisputePrevented:
		return false
	}
	return false
}

// CompensationDue reports whether a terminal state means the provider gave the
// money back, so an applied reversal must be compensated (LG-13).
func (s DisputeState) CompensationDue() bool {
	switch s {
	case DisputeWon, DisputePrevented:
		return true
	case DisputeWarning, DisputeWarningClosed, DisputeNeedsResponse, DisputeUnderReview, DisputeLost:
		return false
	}
	return false
}

// CanTransitionDispute reports whether `from -> to` is monotone.
//
// Three legal shapes and nothing else: a no-op (which every redelivery takes and
// which must be legal rather than an error), a strict rank increase, or a swap
// inside the NEEDS_RESPONSE / UNDER_REVIEW pair.
func CanTransitionDispute(from, to DisputeState) bool {
	fr, okF := disputeStateRank(from)
	tr, okT := disputeStateRank(to)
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

// Dispute is the child aggregate of plan §4.2.
//
// The provider's facts and our money stamps are separate field groups on purpose:
// they arrive at different times and either can be present without the other. A
// dispute that Stripe has already closed but whose debit we have not applied is
// a real state (a lost webhook plus a late reconcile), and so is a debited
// dispute whose verdict has not arrived.
type Dispute struct {
	// DisputeID is the row's primary key: the QUALIFIED provider key (MP-3) —
	// the bare id for Stripe, `<provider>:<id>` otherwise. ProviderDisputeID is
	// the bare id the adapter is asked about.
	DisputeID         string
	Provider          ProviderName
	ProviderDisputeID string
	DepositID         string
	WalletID          string
	SubjectID         string
	ChargeID          string
	IntentID          string
	Livemode          bool
	State             DisputeState
	StateAt           time.Time
	ClosedAt          *time.Time
	OpenedAt          time.Time
	EvidenceDue       *time.Time

	// ProviderStatus is Stripe's own word, verbatim, kept beside our projection
	// so an operator can compare the row against the Stripe dashboard.
	ProviderStatus string
	Reason         string
	// AmountMinor / Amount is what the provider took: the GROSS charge, principal
	// plus our fee. It is not the same figure as DebitedAmount — see
	// [PlanDisputeReversal].
	AmountMinor int64
	Currency    string
	Amount      money.Amount

	// DebitSettledAt records that the debit DECISION was applied, which is not
	// the same as a positive reversal: a dispute against a deposit whose exposure
	// was already taken back debits nothing, and that is a decision rather than a
	// state to revisit.
	DebitSettledAt *time.Time
	// DebitWalletVersion is the wallet `version` this debit was decided at, read
	// under the wallet lock. It is the causal token an audited freeze override is
	// compared against — see AcquireFreezeHoldCommand.OverrideFloorVersion.
	DebitWalletVersion int64
	DebitedAmount      money.Amount
	PlatformLossAmount money.Amount
	CompensatedAt      *time.Time
	CompensatedAmount  money.Amount

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Age is how long the dispute has been open. The ops listing and the age alert
// both read it.
func (d Dispute) Age(now time.Time) time.Duration { return now.Sub(d.OpenedAt) }

// HoldsWallet reports whether this dispute must hold the wallet's freeze.
//
// Two conditions, and the second is the one a convergence hole taught us. An OPEN
// dispute holds because money is actively in question. But a dispute whose
// WITHDRAWAL HAS NOT BEEN ACCOUNTED FOR holds too, even after the provider closed
// it — because that is exactly the state a deferred debit leaves behind, and the
// freeze is the only thing stopping a customer from spending credit a chargeback
// has already taken.
//
// The sequence: dispute B's debit is deferred while dispute A holds the exposure;
// B then closes LOST before A does. On state alone B releases its hold, A's closure
// releases the last one, and there is a window — until the sweep revisits B — where
// the wallet is unfrozen and B's withdrawal is still unrevoked. Holding until the
// DEBIT is decided closes it: the wallet thaws only when nothing is outstanding.
//
// A dispute whose state never withdrew anything (an inquiry, a PREVENTED verdict)
// has nothing to account for and so holds nothing extra.
func (d Dispute) HoldsWallet() bool {
	return d.State.Open() || (d.State.FundsWithdrawn() && !d.DebitApplied())
}

// DebitApplied reports whether a reversal decision has been recorded.
func (d Dispute) DebitApplied() bool { return d.DebitSettledAt != nil }

// Compensated reports whether the reversal has been compensated (LG-13).
func (d Dispute) Compensated() bool { return d.CompensatedAt != nil }

// DisputeReversalPlan is the split between what the customer's wallet can be
// charged for and what the platform absorbs.
type DisputeReversalPlan struct {
	// Reversal is what is taken back from the wallet: revoked from the reversed
	// deposit's own lots first (LG-12), with the residue becoming per-source debt
	// (LG-5).
	Reversal money.Amount
	// PlatformLoss is money the provider took that no customer account can be
	// charged for. It is REALIZED (the withdrawal happened) and it is a platform
	// loss, never a debit.
	PlatformLoss money.Amount
}

// PlanDisputeReversal splits a provider withdrawal into a customer reversal and
// a platform loss.
//
// Two entirely separate reasons the withdrawal can exceed what the wallet owes,
// and conflating either with customer debt is a real money bug:
//
//   - THE FEE. A chargeback takes back the GROSS charge — principal plus the
//     platform fee the customer paid on top (plan D4). The ledger only ever
//     credited the principal, so the fee portion is revenue we lose, not credit
//     the customer holds. Turning it into debt would bill the customer for a fee
//     they already paid us and that we have now returned to them.
//   - AN EARLIER REVERSAL. A dashboard refund, or a previous dispute on the same
//     charge, has already taken the exposure back. `reversible_exposure` is what
//     is left, and debiting past it charges the customer twice for one
//     withdrawal — which is exactly the "no double-count with a later dispute on
//     the same charge" property.
//
// `exposure` is the deposit's CURRENT `reversible_exposure`, read under the
// wallet lock. It is an input rather than something computed here because it is
// a fact about live wallet state, the same argument LG-14a makes for the
// compensation planner's availability input.
func PlanDisputeReversal(withdrawn, exposure money.Amount) (DisputeReversalPlan, error) {
	if withdrawn.IsNegative() || exposure.IsNegative() {
		return DisputeReversalPlan{}, ErrInvalidRequest(
			"a reversal plan needs a non-negative withdrawal and a non-negative exposure")
	}
	reversal := money.Min(withdrawn, exposure)
	loss, err := money.Sub(withdrawn, reversal)
	if err != nil {
		return DisputeReversalPlan{}, ErrInternal("dispute reversal split overflowed", err)
	}
	return DisputeReversalPlan{Reversal: reversal, PlatformLoss: loss}, nil
}

// ── Settlement command keys (plan §5 B3: one command per provider ECONOMIC
// EFFECT) ────────────────────────────────────────────────────────────────────
//
// A dispute produces TWO economic effects over its life and they are keyed
// separately, because they are separately idempotent and can be days apart: the
// DEBIT when the provider withdraws, and the REVERSAL OF THAT DEBIT when the
// provider gives it back. `charge.dispute.created`, `.updated`, `.closed`,
// `.funds_withdrawn` and `.funds_reinstated` are five notifications that all
// converge on one or the other of them, decided by the dispute's CURRENT status
// as re-read from the provider — never by which event type happened to arrive.

// DisputeDebitCommand is the settlement-command key for a dispute's withdrawal.
func DisputeDebitCommand(disputeID string) string { return "dispute:" + disputeID + ":debit" }

// DisputeReversalCommand is the settlement-command key for the REVERSAL OF THE
// DEBIT — a won or prevented dispute's compensation (LG-13).
func DisputeReversalCommand(disputeID string) string { return "dispute:" + disputeID + ":reversal" }

// ExternalRefundCommand is the settlement-command key for a refund we did not
// issue: an operator refunding in the Stripe dashboard, or a refund Stripe
// issued itself to prevent a dispute.
//
// Keyed on the CHARGE, because "this charge was refunded outside our refund
// flow" is the economic fact the inbox is recording. The LEDGER effect is keyed
// one level finer — see [ExternalRefundSource] — because several partial refunds
// against one charge are several movements of money and the ledger has to be
// able to say so.
func ExternalRefundCommand(chargeID string) string { return "refund:" + chargeID + ":external" }

// ExternalRefundSource is the LEDGER source key for one external refund object:
// ADR-0003's `provider_reversal_id` for the `reversal` effect, and the
// `debt_source_id` of any obligation the refund creates.
//
// Per PROVIDER REFUND OBJECT rather than per charge, and the difference is not
// cosmetic. Stripe permits several partial refunds on one charge; keyed on the
// charge, the second one would present the same (effect_type, source_id) with a
// different amount, and LG-7 would — correctly — refuse it as a divergent
// financial statement and page. The refund id makes each movement its own
// effect, which is what it is.
func ExternalRefundSource(refundID string) string { return ExternalRefundSourcePrefix + refundID }

// ExternalRefundSourcePrefix is what distinguishes a refund reversal's source key
// from a dispute id, so a compensation can refuse one (a refund is never
// compensated by a won verdict — the customer has the money on their card, and
// restoring the credit would pay for one purchase twice).
const ExternalRefundSourcePrefix = "refund:"

// ── The persistence port ────────────────────────────────────────────────────

// DisputeStore is the persistence port for B4a's tables.
//
// A THIRD interface beside [Store] and [DepositStore], on the same reasoning
// [DepositStore]'s doc gives: [Store] is the closed set of LG-20 typed money
// operations, and a dispute settlement is a money operation AND a provider
// bookkeeping operation in one transaction. The same concrete type implements all
// three.
type DisputeStore interface {
	// SettleDispute is THE dispute settlement command.
	//
	// One call, one transaction, and every step inside it individually
	// idempotent: record the state, apply the debit if the provider has withdrawn
	// and we have not accounted for it, compensate if the provider has given it
	// back, and hold or release the wallet's freeze according to the state. It is
	// shaped this way because the alternative — a verb per step — would let a
	// crash between two of them leave a debit with no freeze, or a freeze with no
	// debit, and a retry has no way to know which half landed.
	SettleDispute(ctx context.Context, cmd SettleDisputeCommand) (SettleDisputeResult, error)
	// ApplyExternalRefund reverses a refund we did not issue.
	ApplyExternalRefund(ctx context.Context, cmd ExternalRefundApplyCommand) (ExternalRefundResult, error)
	// ReadDispute returns one dispute row, or CodeDisputeNotFound.
	ReadDispute(ctx context.Context, disputeID string) (Dispute, error)
	// ListDisputes backs the ops surface.
	ListDisputes(ctx context.Context, q DisputeQuery) ([]DisputeListing, error)
	// ListDisputesForReread returns the sweep's candidates: disputes the PROVIDER
	// could still move, oldest ATTEMPT first, stamped as attempted by the sweep.
	//
	// Two things separate it from ListDisputes, and both were review findings.
	//
	// It includes states that are closed LOCALLY but reopenable at the provider —
	// `WARNING_CLOSED`, the inquiry that ended and can escalate months later. A
	// candidate set of "locally open" disputes cannot see the case where the
	// ESCALATION webhook is the one that went missing, which is the expensive
	// direction: money left and nothing here knows.
	//
	// And it orders by last ATTEMPT rather than by age, because oldest-first over a
	// capped batch starves everything past the cap forever: the same 25 oldest
	// disputes are re-read on every sweep and the 26th is never visited, not even
	// after it closes.
	ListDisputesForReread(ctx context.Context, q DisputeRereadQuery) ([]DisputeListing, error)
	// StampDisputeReread records that the sweep has just attempted this dispute,
	// which is what makes the ordering above rotate.
	StampDisputeReread(ctx context.Context, disputeID string, now time.Time) error
	// DisputeGauges answers the alert signals with AGGREGATES rather than with a
	// page of rows: a count taken from a capped listing silently stops growing at
	// the cap, and counting frozen wallets row-by-row counts a wallet twice when two
	// chargebacks hold it.
	DisputeGauges(ctx context.Context) (DisputeGaugeSnapshot, error)
	// ReadDepositByCharge resolves a deposit through our OWN unique charge
	// column, which is what makes a dispute's attribution unforgeable.
	ReadDepositByCharge(ctx context.Context, provider ProviderName, chargeID string) (Deposit, error)
	// InternalRefundExists reports whether one of OUR OWN refund orders already
	// accounts for a provider refund object.
	//
	// B4a has no refund flow, so today it can only answer from the ledger: a
	// `refund_debit` effect whose payload names this provider refund id. B4b's
	// refund saga MUST write that payload field, or its own refunds will be
	// reversed a second time by this path as though a human had issued them in
	// the provider dashboard.
	InternalRefundExists(ctx context.Context, providerRefundID string) (bool, error)
	// AcquireFreezeHold / ReleaseFreezeHold / ListFreezeHolds are the freeze
	// operations (LG-20 op 12, B4a's hold shape).
	AcquireFreezeHold(ctx context.Context, cmd AcquireFreezeHoldCommand) (FreezeResult, error)
	ReleaseFreezeHold(ctx context.Context, cmd ReleaseFreezeHoldCommand) (FreezeResult, error)
	ListFreezeHolds(ctx context.Context, subjectID string, activeOnly bool) ([]FreezeHold, error)
	// RecordDisputeOpsAction audits an operator verb on a dispute.
	RecordDisputeOpsAction(ctx context.Context, cmd DisputeOpsAuditCommand) error
}

// SettleDisputeCommand carries the AUTHORITATIVE provider facts and the deposit
// the caller resolved.
//
// It carries no amount of its own: the figure comes from `Facts.AmountMinor`,
// bridged into ledger units inside the transaction using the DEPOSIT's own quote
// scale. A caller that could supply the amount could supply a different one, and
// the whole point of re-reading the provider is defeated by then debiting the
// caller's number (the same argument [SettleDepositCommand] makes).
type SettleDisputeCommand struct {
	Facts ProviderDisputeFacts
	// DepositID is the deposit the caller resolved through one of our own unique
	// provider columns (or, under the B3 metadata gate, proved otherwise).
	DepositID string
	// Audit, when set, is written INSIDE the settlement transaction — and only if
	// the settlement actually changed something.
	//
	// It exists because the alternative is lossy in a way a review caught: the sweep
	// used to settle, commit, and then write its audit row on a second connection,
	// so a crash in between left a machine-initiated money movement with no durable
	// record of what caused it. The next sweep sees a no-op and writes nothing, so
	// the gap never heals. Writing it in the same transaction removes the choice
	// between correct money and a durable audit trail — there was never a real
	// tradeoff, only two writes that should have been one.
	//
	// The webhook path leaves it nil: an inbox row already records the event, the
	// claim and the outcome, which is the same evidence for a notification-driven
	// settlement.
	Audit *DisputeOpsAuditCommand
	Now   time.Time
}

// SettleDisputeResult reports what the settlement did, step by step, because each
// step is separately idempotent and a caller needs to know which of them was this
// call's work — an inbox row records the economic effect that actually happened.
type SettleDisputeResult struct {
	Dispute Dispute
	Wallet  Wallet
	// Created is true when this call inserted the dispute row.
	Created bool
	// StateChanged is true when this call advanced the state machine.
	StateChanged bool
	// Debited is true when this call applied the debit DECISION, which includes
	// the zero-amount decision for a deposit whose exposure was already gone.
	Debited bool
	// DebitDeferred is true when the withdrawal could not be CLASSIFIED yet: it
	// exceeds the deposit's remaining exposure and another open dispute is holding
	// the difference, so whether that difference is revoked credit or platform loss
	// depends on a verdict nobody has reached.
	//
	// The dispute row and its FREEZE are still written — that is what makes waiting
	// safe, because a frozen wallet cannot spend the credit the debit has not yet
	// revoked — and `debit_settled_at` stays NULL, which is what brings the next
	// pass back to it. DebitDeferredBy is how much the other dispute holds, for the
	// log line an operator reads.
	DebitDeferred   bool
	DebitDeferredBy money.Amount
	// DebitDeferredOnRefundOrder names the B4b refund order that caused the
	// deferral, when that is what caused it rather than another dispute.
	//
	// The two causes are worth telling apart in a log line: another dispute means
	// "wait for a verdict nobody controls", while a refund order means "wait for a
	// provider call of ours to finish" — which is minutes, not weeks, and points an
	// operator at a completely different queue.
	DebitDeferredOnRefundOrder string
	Plan                       DisputeReversalPlan
	// Reversal is the LG-12 split of the debit, when one was applied.
	Reversal ReversalResult
	// Compensated is true when this call compensated the reversal (LG-13).
	Compensated  bool
	Compensation CompensationSummary
	FrozeWallet  bool
	ThawedWallet bool
	// FreezeSuppressed is true when an operator's audited override kept this
	// settlement from re-freezing the wallet for a dispute that is still open. It is
	// carried out of the transaction so the caller can LOG it: a customer trading
	// against a live chargeback is a deliberate exception and has to read like one.
	FreezeSuppressed  bool
	RemainingFreezes  int
	TransitionRefused bool
}

// CompensationSummary is the domain-visible part of LG-13's outcome.
type CompensationSummary struct {
	RestoredInPlace         money.Amount
	RedirectedToReplacement money.Amount
	DebtReduced             money.Amount
	Restitutions            []string
}

// ExternalRefundApplyCommand reverses ONE provider refund object.
//
// Per refund object rather than per charge, because that is the granularity at
// which money actually moved — see [ExternalRefundSource].
type ExternalRefundApplyCommand struct {
	DepositID string
	// Charge is the charge the refund is against, compared against the deposit's
	// bound charge before anything is written.
	Charge ProviderChargeFacts
	Refund ProviderRefund
	Now    time.Time
}

// ExternalRefundResult reports the reversal an external refund caused.
type ExternalRefundResult struct {
	Deposit Deposit
	Wallet  Wallet
	Applied bool
	// Settled reports that THIS call wrote the refund's settlement anchor — that
	// is, the call decided the refund rather than recognising a decision already
	// made. It is true exactly once per provider refund object, including for a
	// refund that reversed nothing and so has no ledger effect of its own, which
	// is what lets a caller account for platform loss without double-counting a
	// redelivery.
	Settled  bool
	Plan     DisputeReversalPlan
	Reversal ReversalResult
}

// DisputeQuery selects disputes for the ops surface.
type DisputeQuery struct {
	// OpenOnly restricts to disputes that still hold a freeze, which is the
	// question an operator actually asks.
	OpenOnly bool
	// MinAge filters by how long the dispute has been open. It is applied in SQL,
	// not after the LIMIT: filtering in Go would filter rows the limit had already
	// discarded, so an age filter over a backlog of young disputes would answer
	// with an empty list — indistinguishable from "nothing is open".
	MinAge    time.Duration
	SubjectID string
	Now       time.Time
	Limit     int
}

// DisputeRereadQuery selects the sweep's candidates.
type DisputeRereadQuery struct {
	// Now and MinAge bound how young a dispute may be. A dispute that has just
	// opened does not need re-reading: its webhook arrived seconds ago.
	Now    time.Time
	MinAge time.Duration
	// RetryAfter is how long an attempt suppresses the next one for the SAME
	// dispute. It is what turns the ordering into a rotation rather than a
	// re-scan — without it, a batch smaller than the candidate set keeps returning
	// its own first page.
	RetryAfter time.Duration
	Limit      int
}

// DisputeGaugeSnapshot is the alert signal, taken as an aggregate.
type DisputeGaugeSnapshot struct {
	// OpenDisputes counts every dispute that still holds a freeze, with no LIMIT
	// applied — a gauge computed from a page of rows stops growing at the page size
	// and reports a healthy number for an unhealthy backlog.
	OpenDisputes int
	// FrozenWallets counts DISTINCT wallets held by a dispute hold. Two chargebacks
	// against one customer are two disputes and one frozen wallet, and the number an
	// operator is asked about is the second one.
	FrozenWallets int
	// OldestOpenedAt is the open dispute that has been open longest, or zero when
	// none is.
	OldestOpenedAt time.Time
}

// DisputeListing is a dispute plus the wallet state an operator needs beside it.
//
// The freeze state travels with the row because the two questions are always
// asked together — "what is disputed" and "who is frozen" — and a listing that
// answered only the first would send the operator to a second endpoint per row.
type DisputeListing struct {
	Dispute Dispute
	// WalletFrozen and FrozenReason are the wallet's CURRENT freeze state.
	WalletFrozen bool
	FrozenReason string
	// ActiveFreezeHolds is how many holds the wallet has. It is the number that
	// answers "will closing this dispute thaw the wallet?" — and the answer is no
	// whenever it is greater than one.
	ActiveFreezeHolds int
	OutstandingDebt   money.Amount
}

// DisputeOpsAuditCommand records an operator verb against a dispute.
type DisputeOpsAuditCommand struct {
	Action    string
	DisputeID string
	Actor     string
	// OnBehalfOf is the human the operator acts for — descriptive, recorded in
	// its own audit column, never the actor. Empty when none was named.
	OnBehalfOf string
	Reason     string
	Detail     map[string]any
	Now        time.Time
}

// ── Refusals ────────────────────────────────────────────────────────────────

// Dispute-side protocol codes.
const (
	CodeDisputeNotFound = "dispute_not_found"
	// CodeDisputeUnattributable is a dispute — or a dashboard refund — that
	// resolves to no deposit of ours.
	//
	// It is its own code rather than a reuse of `deposit_not_found` because the
	// operational response is different: an unattributable PAYMENT event is
	// ordinary (one Stripe account can serve more than this service), while an
	// unattributable WITHDRAWAL is money leaving the account with no customer
	// behind it. The first is filed; the second is filed AND surfaced.
	CodeDisputeUnattributable = "dispute_unattributable"
	CodeDisputeNotTerminal    = "dispute_not_terminal"
	// CodeDisputeTransition is a dispute state change the monotone machine
	// refuses.
	//
	// Its own code rather than a reuse of `dispute_not_found`, which is what it
	// used to carry. The two say opposite things about the row: "not found" means
	// there is nothing here, while this refusal means the row exists, is known,
	// and declined to move backwards. A caller branching on the code — and a
	// dashboard grouping by it — would read a redelivered `charge.dispute.created`
	// as a MISSING dispute, which is the one reading that would send an operator
	// looking for a chargeback that is sitting right there. It is the same
	// distinction [CodeDisputeUnattributable] was split out of `deposit_not_found`
	// to make.
	CodeDisputeTransition = "dispute_transition_refused"
	CodeFreezeHoldHeld    = "wallet_freeze_still_held"
	// CodeRefundAwaitsDispute is a refund whose ledger effect cannot be decided
	// yet: an open dispute holds exposure the refund needs, and whether that
	// exposure comes back depends on a verdict nobody has reached.
	//
	// It is a WAIT rather than a failure, and it is deliberately not an alert: the
	// inbox retries a failed event on a capped backoff indefinitely, so the refund
	// settles by itself when the dispute closes. The signal that something is truly
	// stuck is the inbox's own age gauge, which is age-based and therefore says
	// something this code cannot.
	CodeRefundAwaitsDispute = "refund_awaits_dispute"
)

// ErrDisputeTransition is the refusal a non-monotone dispute transition
// produces. Warn rather than page: a redelivery re-asserting an earlier state is
// the ordinary case this refusal exists to absorb.
func ErrDisputeTransition(disputeID string, from, to DisputeState) *ProtocolError {
	return &ProtocolError{
		Code: CodeDisputeTransition, Status: http.StatusConflict,
		Message: "dispute " + disputeID + " cannot move from " + string(from) + " to " + string(to) +
			": the dispute state machine is monotone",
		Rule: "B4a-monotone", Alert: billingcontract.AlertWarn,
	}
}

// ErrDisputeNotFound is the 404 for an unknown dispute id.
func ErrDisputeNotFound(disputeID string) *ProtocolError {
	return &ProtocolError{
		Code: CodeDisputeNotFound, Status: http.StatusNotFound,
		Message: "no dispute " + disputeID + " is recorded",
		Alert:   billingcontract.AlertNone, NoStore: true,
	}
}

// ErrDisputeUnattributable is the refusal for a provider withdrawal that names
// no deposit of ours.
//
// TERMINAL and PAGING, and both are deliberate departures from how B3 treats an
// unattributable payment event. A payment event that resolves to nothing is
// ordinary — another product on the same Stripe account — and B3 records it and
// moves on. A DISPUTE or a REFUND that resolves to nothing is money leaving the
// account we are accountable for: either it belongs to a product we do not know
// about, or it belongs to a deposit whose provider ids we failed to bind. The
// second case is a hole in our own provenance and it will not fix itself, so the
// event is recorded with its outcome and a human is told.
func ErrDisputeUnattributable(kind, providerID, detail string) *ProtocolError {
	return &ProtocolError{
		Code: CodeDisputeUnattributable, Status: http.StatusConflict,
		Message: "provider " + kind + " " + providerID + " does not resolve to any deposit: " + detail +
			"; it is recorded and refused, never applied",
		Rule: "B4a-attribution", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// ErrDisputeNotTerminal is the refusal the manual close verb gives when the
// provider still reports the dispute as open.
//
// A manual close is a way to record a verdict the WEBHOOK missed, not a way to
// reach a verdict on the provider's behalf. Closing an open dispute locally
// would release the wallet's freeze and, on a "won" verdict, compensate a
// reversal whose money is still with the cardholder's bank.
func ErrDisputeNotTerminal(disputeID, providerStatus string) *ProtocolError {
	return &ProtocolError{
		Code: CodeDisputeNotTerminal, Status: http.StatusConflict,
		Message: "the provider reports dispute " + disputeID + " as " + providerStatus +
			", which is not a terminal verdict; a manual close records a verdict the webhook " +
			"missed, it does not reach one on the provider's behalf",
		Rule: "B4a-manual-close", Alert: billingcontract.AlertNone,
	}
}
