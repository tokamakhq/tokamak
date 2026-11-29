package billing

import (
	"context"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Store is the port the infrastructure layer implements. Per AGENTS.md R1 the
// domain declares it and owns none of its SQL.
//
// It is deliberately COARSE — one method per typed operation of LG-20, taking a
// command and returning a result — rather than fine-grained CRUD. The reason is
// LG-20 itself: "all mutations go through a closed set of typed operations over
// ONE wallet-lock + idempotency primitive. There is no ad-hoc SQL path into a
// financial table." A port exposing `UpdateGrant` or `InsertEffect` would be
// exactly that ad-hoc path, one caller away from a wallet whose aggregates no
// longer match its lots.
//
// Every effect-applying method has the same internal shape (plan §4.2):
// lock the wallet → conditionally insert the effect → mutate lots and debt →
// update the materialized balances → assert LG-1..LG-4 before commit.
type Store interface {
	// ── Provisioning and reads ───────────────────────────────────────────────

	// ProvisionWallet is get-or-create under the org_public_id UNIQUE
	// constraint, and MUST be safe under concurrency: two racing callers
	// converge on ONE wallet (PP-4's spirit applied to the wallet row).
	ProvisionWallet(ctx context.Context, subjectID string) (Wallet, bool, error)
	// ReadWallet returns the wallet without creating one. A missing wallet is a
	// ProtocolError with CodeWalletNotFound, never a zero-valued wallet: a
	// zero-valued wallet reads as "funded with nothing", which is a different
	// and answerable fact.
	ReadWallet(ctx context.Context, subjectID string) (Wallet, error)
	// ReadAuthorization returns nil, nil when no row exists — the RowAbsent case
	// the guards need to distinguish from an error.
	ReadAuthorization(ctx context.Context, chargeEventID string) (*Authorization, error)
	// ReadSubjectStatus returns the wallet and its lifecycle state in ONE
	// statement, for the core-facing status route.
	//
	// It is its own method rather than two calls to ReadWallet and a subject read
	// for two reasons, and both are about the answer being ONE fact. Plan §4.3
	// budgets core's pre-flight at exactly one billing RTT, so the route must not
	// pay two database round trips either; and the freeze epoch and the freeze
	// STATE have to come from the same row version, because a freeze landing
	// between two reads produces a lease that says OK and carries the epoch that
	// was supposed to invalidate it (AZ-34 defeated by a race).
	//
	// A missing wallet is CodeWalletNotFound, exactly as ReadWallet answers it: a
	// status read must not provision, because provisioning on read would turn a
	// misrouted request into a wallet.
	ReadSubjectStatus(ctx context.Context, subjectID string) (SubjectStatusSnapshot, error)

	// ── Grants ───────────────────────────────────────────────────────────────

	// CreateGrant is idempotent on SourceKey. A duplicate with an equal
	// specification returns the stored lot; a duplicate with a different one is
	// a conflict.
	CreateGrant(ctx context.Context, cmd CreateGrantCommand) (Grant, error)
	// ExpireGrant is LG-20 op 10. It writes one expiry_debit and MUST NOT
	// reduce outstanding_debt (LG-15): expiring credit does not forgive debt,
	// and a later deposit still repays the debt first.
	ExpireGrant(ctx context.Context, cmd ExpireGrantCommand) (EffectResult, error)
	// ListGrants returns the wallet's lots in LG-10 order. Read-only, for the
	// credits surface and for tests.
	ListGrants(ctx context.Context, subjectID string) ([]Grant, error)

	// ── The authorization protocol (ADR-0001) ────────────────────────────────

	Authorize(ctx context.Context, cmd AuthorizeCommand) (OperationResult, error)
	Resolve(ctx context.Context, cmd ResolveCommand) (OperationResult, error)
	Cancel(ctx context.Context, cmd CancelCommand) (OperationResult, error)
	Strand(ctx context.Context, cmd StrandCommand) (OperationResult, error)

	// ── Reversals and corrections (ADR-0003 §4/§5, ADR-0002 §8) ──────────────

	// ApplyReversal is LG-20 op 5: revoke the reversed deposit's own lots
	// (LG-12), turn the residue into per-source debt (LG-5), freeze the wallet.
	ApplyReversal(ctx context.Context, cmd ReversalCommand) (ReversalResult, error)
	// ApplyLateEvidence is ADR-0002 §8's Option B: the CAS-guarded correction
	// keyed on (charge_event_id, evidence_id), discharging IssueCustomerCredit
	// as an LG-18 downward correction in the same transaction.
	ApplyLateEvidence(ctx context.Context, cmd LateEvidenceCommand) (LateEvidenceCommandResult, error)

	// ── Lifecycle (A0 §1.3/§1.5) ─────────────────────────────────────────────

	// ApplyLifecycleEvent consumes one BS-16 fact idempotently and records the
	// decision — including a REFUSAL, because a silently-dropped lifecycle
	// event is indistinguishable from one that never arrived.
	ApplyLifecycleEvent(ctx context.Context, ev LifecycleEvent) (LifecycleDecision, error)
	// SetFreeze is LG-20 op 12. It writes no effect and bumps freeze_epoch
	// (AZ-34), which invalidates every outstanding status lease with a lower
	// epoch without having to reach its holders.
	SetFreeze(ctx context.Context, cmd FreezeCommand) (Wallet, error)
	// ResolveAlias implements BS-12c's three-valued resolver. The three answers
	// are not interchangeable: GONE must not fall through to UNKNOWN, because
	// UNKNOWN is what triggers a provisioning or new-subject path.
	ResolveAlias(ctx context.Context, kind AliasKind, value string) (string, AliasResolution, error)
	// RecordAlias inserts a new alias version, superseding the previous one in
	// the SAME transaction and re-asserting exactly-one-active before commit
	// (BS-12b).
	RecordAlias(ctx context.Context, cmd RecordAliasCommand) error

	// ── Reconciliation ───────────────────────────────────────────────────────

	// CheckWalletInvariants re-derives every LG invariant from the underlying
	// rows rather than from the materialized columns, so it can detect the one
	// class of bug the in-transaction assertion cannot: a materialized column
	// that is self-consistent but no longer matches its own history.
	CheckWalletInvariants(ctx context.Context, subjectID string) ([]InvariantFailure, error)
}

// CreateGrantCommand creates one lot. It is a full specification, never a bare
// amount (LG-14b): a lot missing its kind, its lifetime or its refundability is
// one no reconciliation can trace and no expiry job can process correctly.
type CreateGrantCommand struct {
	SubjectID string
	SourceKey string
	Kind      GrantKind
	Amount    money.Amount
	// SpendPriority is snapshotted onto the lot so a later policy change never
	// re-orders money that is already banked. Zero means "use the default for
	// this kind".
	SpendPriority   *int
	ExpiresAt       *time.Time
	RefundableUntil *time.Time
	Provenance      map[string]any
	// OriginalLotID links a replacement lot to the lot it stands in for
	// (LG-14b), which is what keeps LG-I9's per-lot exactness checkable across
	// the redirect.
	OriginalLotID  string
	ExpiryExtended bool
	// CountsAsPurchasedPrincipal marks the lot as customer cash, for the
	// `purchased_principal` figure the credits surface exposes.
	CountsAsPurchasedPrincipal bool
}

// ExpireGrantCommand is idempotent on GrantID: the effect key is
// ('expiry_debit', grant_id).
type ExpireGrantCommand struct {
	SubjectID string
	GrantID   string
	Now       time.Time
}

// AuthorizeCommand is ADR-0001's Authorize. Billing never mints
// ChargeEventID (AZ-6).
type AuthorizeCommand struct {
	ChargeEventID  string
	SubjectID      string
	MaxAmount      money.Amount
	Currency       string
	PricingVersion string
	OperationEpoch time.Time
	OpID           string
	// DeadlineAt is informational only (AZ-23): billing has no timer that
	// releases a hold, so its expiry emits metrics and pages and nothing else.
	DeadlineAt *time.Time
	Now        time.Time
}

// ResolveCommand is Capture or Release. The two share one command because they
// share one envelope (AT-19c) — two structs that must be kept in sync would
// drift, and the resolution KIND is itself part of the compared semantic core
// (AZ-20g).
type ResolveCommand struct {
	ChargeEventID  string
	Resolution     Resolution
	OperationEpoch time.Time
	OpID           string
	Now            time.Time
}

// CancelCommand is ADR-0001's Cancel. It creates a TOMBSTONE when no row exists
// (AZ-7), which is what makes cancel a complete compensation for "I sent an
// Authorize and never learned its outcome".
type CancelCommand struct {
	ChargeEventID string
	CancelReason  string
	// NonContactProof is core's assertion that the provider was never contacted
	// (AZ-10). Billing records it verbatim for audit; billing does not and
	// cannot verify it.
	NonContactProof string
	OperationEpoch  time.Time
	OpID            string
	Now             time.Time
}

// StrandCommand marks an ACTIVE hold as STRANDED. STRANDED is NOT terminal
// (AZ-1) — it is ACTIVE with an alarm attached — and the hold deliberately
// stays.
type StrandCommand struct {
	ChargeEventID  string
	StrandReason   string
	OperationEpoch time.Time
	OpID           string
	Now            time.Time
}

// OperationResult is the truthful state after one authorization operation
// (ADR-0001 §2a's response column), plus what the caller owes.
type OperationResult struct {
	ChargeEventID string
	// State is the ACTUAL stored state, which is not always the state the
	// operation asked for: AZ-14 requires a money-equivalent terminal mismatch
	// to answer 200 with the real state so the sender stops retrying.
	State billingcontract.AuthorizationState
	// Code is the protocol code from the transition table.
	Code       string
	HTTPStatus int
	Alert      billingcontract.AlertLevel
	// DecidedBy names the precedence step that produced the outcome, so an
	// operator can see WHICH guard answered.
	DecidedBy string
	// StoredResult is true when the answer came from an already-terminal row
	// rather than from a fresh transition.
	StoredResult bool
	NoStore      bool

	Reserved    money.Amount
	Allocations []Allocation
	// Obligations the caller MUST discharge (AZ-29a). Returned as data, never
	// as a queryable predicate: a boolean nobody calls is a breaker that never
	// trips, and the thing being forgotten is what stops a mispriced route
	// bleeding indefinitely.
	Obligations Obligations
	// CustomerCharge is the amount actually captured, zero otherwise.
	CustomerCharge money.Amount
	// Currency denominates Reserved and CustomerCharge.
	//
	// It is on the result — and therefore on the wire — because an amount without
	// its currency is not a money value. Core validates the grant against the
	// currency it asked for and FAILS CLOSED without one: a hold denominated in
	// something other than the attempt's currency does not bound the request at
	// all, and every later comparison against it (the AT-20 settlement validation,
	// the AT-28d cap) would be arithmetic between two different units.
	//
	// It is the STORED currency, not the requested one, and the distinction is the
	// point: on a replay the answer describes the authorization that exists, so a
	// caller retrying with a different currency learns that from the field rather
	// than from having its own value echoed back at it.
	Currency string
	// Wallet is the post-operation snapshot, so a caller does not need a second
	// round trip to learn what it now holds.
	Wallet Wallet
	// Problem carries the projection's diagnostic text. It is LOGGED with the
	// scale label of the money package, never returned on the wire verbatim.
	Problem string
}

// EffectResult is the outcome of a non-authorization effect operation.
type EffectResult struct {
	EffectID string
	// Duplicate is true when (effect_type, source_id) already existed with an
	// equal payload, so the stored effect was returned and nothing was written
	// (LG-7).
	Duplicate bool
	Amount    money.Amount
	Wallet    Wallet
}

// ReversalCommand applies a chargeback or dispute. DepositID scopes the
// revocation: LG-12 forbids a reversal from reaching another deposit's lots.
type ReversalCommand struct {
	SubjectID string
	// DisputeID is the reversal's own key: ADR-0003's `dispute_id /
	// provider_reversal_id` for the `reversal` effect, and the `debt_source_id` of
	// any obligation the residue creates. For a dashboard refund it is the refund
	// object's key (billing.ExternalRefundSource).
	DisputeID  string
	DepositID  string
	Amount     money.Amount
	IncurredAt time.Time
	// Origin decides whether the wallet is FROZEN by this reversal.
	Origin ReversalOrigin
	Now    time.Time
}

// ReversalOrigin says why money is being taken back, which is what decides
// whether the wallet is frozen (plan §4.7: a dispute freezes; §5 B4a).
//
// A chargeback freezes because money is actively in dispute and we do not yet
// know who keeps it. A refund WE caused — an operator in the provider dashboard,
// or a refund the provider issued to prevent a dispute — is a decision, not a
// dispute: there is nothing to adjudicate, and freezing the customer for a refund
// they asked for would be a support incident. Any debt it creates is still
// enforced by the debt gate (402 for paid AND free), so the reversal is not
// consequence-free.
type ReversalOrigin string

const (
	// ReversalOriginDispute is the ZERO VALUE deliberately. A reversal whose
	// origin nobody stated is treated as a chargeback and freezes the wallet,
	// because the opposite default would make a forgotten field into a wallet that
	// was charged back and kept trading.
	ReversalOriginDispute ReversalOrigin = ""
	// ReversalOriginExternalRefund is a refund issued outside our refund flow. It
	// takes credit back and does not freeze.
	ReversalOriginExternalRefund ReversalOrigin = "external_refund"
)

// Valid reports whether the origin is one this binary knows.
//
// It is checked rather than assumed because the freezing branch is the DEFAULT:
// an unknown or misspelled origin would otherwise be silently treated as a
// chargeback, and a refund applied that way would take a dispute hold that no
// dispute transition will ever release — a wallet frozen forever by a typo.
func (o ReversalOrigin) Valid() bool {
	switch o {
	case ReversalOriginDispute, ReversalOriginExternalRefund:
		return true
	}
	return false
}

// ReversalResult reports the split between revoked lot value and new debt.
type ReversalResult struct {
	EffectID    string
	Duplicate   bool
	Revoked     money.Amount
	DebtCreated money.Amount
	Wallet      Wallet
}

// LateEvidenceCommand submits one correction assertion.
type LateEvidenceCommand struct {
	Evidence LateEvidence
	Now      time.Time
}

// LateEvidenceCommandResult is the stored result plus the protocol answer and
// the ledger effect the customer credit was discharged as (if any).
type LateEvidenceCommandResult struct {
	Result  CorrectionResult
	Outcome CorrectionOutcome
	// CreditEffectID is the charge_correction_credit effect that discharged
	// IssueCustomerCredit, empty when the correction owed no credit.
	CreditEffectID string
	Wallet         Wallet
}

// FreezeCommand freezes or unfreezes a wallet through the MANUAL hold. Both bump
// freeze_epoch (AZ-34).
//
// `Freeze: false` releases the operator's own hold only. A wallet a dispute is
// still holding stays frozen, and clearing that requires `Force` — see
// [Store.SetFreeze] and [FreezeHoldKind].
type FreezeCommand struct {
	SubjectID string
	Freeze    bool
	Reason    string
	Actor     string
	// Force releases every active hold, not just the manual one. It requires an
	// actor: it clears holds this process did not place.
	Force bool
	Now   time.Time
}

// LifecycleEvent is one BS-16 fact.
type LifecycleEvent struct {
	Kind      LifecycleEventKind
	SubjectID string
	// EventID is the third component of BS-16's idempotency key
	// (kind, billing_subject_id, event_id).
	EventID string
	// SubjectVersion is BS-11a's monotone per-subject version. Billing MUST
	// ignore any event whose version does not exceed the recorded one.
	SubjectVersion int64
	// IntoSubjectID is set on org.merged only.
	IntoSubjectID string
	IsPersonal    bool
	DisplayName   string
	DisplaySlug   string
	Actor         string
	Payload       map[string]any
	OccurredAt    time.Time
	Now           time.Time
}

// RecordAliasCommand inserts a new alias version. Retargeting and retirement
// share this shape because BS-12c makes retirement an ordinary superseding
// version rather than an in-place flag write.
type RecordAliasCommand struct {
	Kind      AliasKind
	Value     string
	SubjectID string
	Retired   bool
	Actor     string
	Reason    string
}
