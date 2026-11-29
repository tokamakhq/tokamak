package billingattempt

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

// TransitionOutcome is what a conditional transition did. It is three-valued on
// purpose: "applied" and "already there" are both success, and collapsing them
// would hide the difference between doing the work and discovering someone else
// already did.
type TransitionOutcome string

const (
	// OutcomeApplied means this call moved the row.
	OutcomeApplied TransitionOutcome = "applied"

	// OutcomeAlreadyAtTarget means the row was already in the target state, so
	// the call was a no-op. This is what makes every step of the saga safely
	// retryable: a coordinator that crashed after committing tx3 and restarted
	// finds DISPATCHING already set and continues rather than failing.
	OutcomeAlreadyAtTarget TransitionOutcome = "already_at_target"
)

// Transition is one conditional, idempotent state move.
//
// It is expressed as data rather than as a method per edge because the
// preconditions are the interesting part: every write in this machine is
// `UPDATE ... WHERE state IN (:from) [AND settlement_fence_token = :held]`, and
// the row count is the answer. A method per edge would hide the predicate, and
// the predicate is what makes the machine crash-safe.
type Transition struct {
	ExecutionID uuid.UUID

	// From is the set of states from which this move is legal for the caller.
	// More than one entry is normal: the pre-admission states CREATED and
	// LIMIT_RESERVED compensate identically (AT-6), so a compensation names both.
	From []billingcontract.AttemptState

	To billingcontract.AttemptState

	// HeldFenceToken, when non-nil, adds `AND settlement_fence_token = :held` to
	// the predicate (AT-24). A finalizer whose lease was stolen then matches zero
	// rows and MUST abort rather than retry under its old token.
	HeldFenceToken *int64

	// SetFenceToken raises the settlement fence in the SAME statement as the
	// transition, making the claim and the commit one compare-and-set.
	//
	// It exists because AT-19 requires a POSITIVE fence token on every
	// CAPTURE/RELEASE envelope, and the live handler settles at whatever token the
	// attempt carries — which is 0 for an attempt no finalizer has ever claimed.
	// The obvious alternative is for the handler to call ClaimFence first, but that
	// is two statements with a window between them, and it needs a lease the
	// handler discards microseconds later. Raising it here means the predicate
	// `settlement_fence_token = :held` and the new value commit together: a
	// finalizer that claimed a higher token first matches zero rows, and one that
	// claims afterwards finds a terminal state it may not claim (AT-23b).
	//
	// Only on the edge into SETTLED, and only strictly upwards. The schema's
	// trigger enforces monotonicity in the database; Validate refuses a non-increase
	// here so a caller gets a readable error rather than a constraint violation
	// three layers down.
	SetFenceToken *int64

	// AuthorizedAmount is written on the transition into ADMITTED and never
	// again (AT-12: frozen at admission). Passing it on any other edge is a
	// caller error the repository refuses.
	AuthorizedAmount *decimal.Decimal

	// StaleAfter and EvidenceWindowUntil are set on the transition into
	// DISPATCHING: the moment the outbound call becomes possible is the moment
	// both clocks start (AT-9, AT-34).
	StaleAfter          *time.Time
	EvidenceWindowUntil *time.Time

	// ProviderFirstContactAt is stamped with PROVIDER_ACCEPTED.
	ProviderFirstContactAt *time.Time

	// LastError records why a compensation is being retried. It is on the row
	// rather than in a worker's memory so a restart cannot forget it.
	LastError string

	// RequireNoCompensationClaim adds `AND compensation_claimed_at IS NULL` to the
	// predicate. It is what makes the compensation claim mean something: a reaper
	// that has claimed the attempt may already have released its hold, so a
	// transition that would lead to a provider call MUST NOT win against it.
	RequireNoCompensationClaim bool

	// SetStrandPending records that billing has not acknowledged the Strand, so
	// the reaper must keep retrying it. Only meaningful on the edge into UNCERTAIN.
	SetStrandPending bool

	// CompensationNextAt schedules the next retry. Set alongside SetStrandPending
	// so the obligation and its schedule commit together — a pending obligation
	// with no due time would either never be picked up or be retried in a tight
	// loop, depending on how the query reads NULL.
	CompensationNextAt *time.Time

	// ClearCompensation resets the reaper's backoff bookkeeping. Set when the
	// attempt has moved on and is no longer the reaper's business.
	ClearCompensation bool
}

// Validate rejects a transition the contract does not allow, before it reaches
// the database.
//
// The database has the same guard as a trigger, and both are
// wanted: the trigger is what a repair command or a second writer cannot route
// around, and this is what turns a bug into a readable Go error at the call
// site instead of a constraint violation three layers down.
func (t Transition) Validate() error {
	if t.ExecutionID == uuid.Nil {
		return fmt.Errorf("%w: execution_id is required", ErrIllegalTransition)
	}
	if len(t.From) == 0 {
		return fmt.Errorf("%w: a transition must name the states it is legal from — an "+
			"unconditional UPDATE is how a terminal attempt gets reopened", ErrIllegalTransition)
	}
	for _, from := range t.From {
		if _, ok := billingcontract.AllowAttemptTransition(from, t.To); !ok {
			return fmt.Errorf("%w: %s -> %s is not in billingcontract.AttemptTransitions()",
				ErrIllegalTransition, from, t.To)
		}
	}
	if t.AuthorizedAmount != nil && t.To != billingcontract.AttemptAdmitted {
		return fmt.Errorf("%w: authorized_amount is frozen at admission, so it may only be "+
			"written on the edge into ADMITTED (AT-12)", ErrIllegalTransition)
	}
	if t.ProviderFirstContactAt != nil && t.To != billingcontract.AttemptProviderAccepted {
		return fmt.Errorf("%w: provider_first_contact_at belongs to the PROVIDER_ACCEPTED edge",
			ErrIllegalTransition)
	}
	if t.SetStrandPending && t.To != billingcontract.AttemptUncertain {
		return fmt.Errorf("%w: a strand obligation is only owed on the edge into UNCERTAIN",
			ErrIllegalTransition)
	}
	if t.SetFenceToken != nil {
		if t.To != billingcontract.AttemptSettled {
			return fmt.Errorf("%w: the settlement fence is raised as part of committing a "+
				"resolution, so it may only move on the edge into SETTLED (AT-19a)",
				ErrIllegalTransition)
		}
		if t.HeldFenceToken == nil {
			return fmt.Errorf("%w: raising the fence without holding one is not a "+
				"compare-and-set; a writer that cannot name the token it holds cannot carry it "+
				"in the resolution envelope either (AT-25)", ErrIllegalTransition)
		}
		if *t.SetFenceToken <= *t.HeldFenceToken {
			return fmt.Errorf("%w: the settlement fence must strictly increase (%d -> %d) (AT-23)",
				ErrIllegalTransition, *t.HeldFenceToken, *t.SetFenceToken)
		}
	}
	return nil
}

// CompensationClaim is the reaper's durable claim on one attempt.
//
// It is taken BEFORE any external cancel, which is the whole point: the cancels
// are irreversible, so the claim has to be the thing that excludes a concurrent
// dispatcher rather than the CANCELLED write that follows them.
type CompensationClaim struct {
	// OwnerID names the worker, so a stuck claim can be traced to one.
	OwnerID string

	// Now is the claim instant.
	Now time.Time

	// Lease is how long the claim is exclusive. When it expires another reaper may
	// take over and re-run the idempotent cancels — that is what makes a crashed
	// compensator recoverable instead of terminal.
	Lease time.Duration

	// MinAge is how long an attempt must have existed before it may be claimed.
	//
	// It is the most important field here. A freshly-admitted attempt sits at
	// ADMITTED for the microseconds between two writes, and its
	// compensation_next_at is NULL — so without a minimum age the reaper would
	// treat every live, in-flight admission as abandoned and race the handler that
	// is about to dispatch it. A crash is only detectable by elapsed time, so
	// elapsed time is what the reaper must key on.
	MinAge time.Duration

	// Limit bounds one batch.
	Limit int
}

// Validate rejects a claim that could not be safe.
func (c CompensationClaim) Validate() error {
	if c.OwnerID == "" {
		return fmt.Errorf("a compensation claim must name its owner, or a stuck claim cannot be traced")
	}
	if c.Lease <= 0 {
		return fmt.Errorf("a compensation claim needs a positive lease, or it is not exclusive at all")
	}
	if c.MinAge <= 0 {
		return fmt.Errorf("a compensation claim needs a positive minimum age: with none, the reaper " +
			"treats every live in-flight admission as abandoned and races the dispatcher")
	}
	return nil
}

// AttemptClaim is a compensation claim on ONE named attempt.
//
// It is a different shape from CompensationClaim on purpose, and the two fields
// it LACKS are the interesting part.
//
// No MinAge. The batch claim needs an age floor because it is speculatively
// picking rows that MIGHT be abandoned, and a freshly-admitted attempt is
// indistinguishable from one by anything except elapsed time. A single-attempt
// claim is taken by the worker that already owns the attempt — the handler that
// just admitted it and has decided not to dispatch, or a reaper that claimed it
// in this pass — so there is no live third party to race.
//
// No Limit, and no lease-free predicate. The claim is WRITE-ONCE, so a second
// claimer cannot un-claim it; it only refreshes the lease. Two compensators
// running the same idempotent cancels is harmless, and what must never happen —
// a dispatch winning after a hold was released — is excluded by the state
// predicate plus Transition.RequireNoCompensationClaim, not by claim exclusivity.
type AttemptClaim struct {
	// OwnerID names this process. It is recorded only when no owner exists yet, so
	// re-claiming does not erase the identity of a worker that may be stuck
	// mid-compensation.
	OwnerID string

	// Now is the claim instant.
	Now time.Time

	// Lease is how long the claim holds off the reaper's next attempt.
	Lease time.Duration
}

// Validate rejects a claim that could not be safe.
func (c AttemptClaim) Validate() error {
	if c.OwnerID == "" {
		return fmt.Errorf("a compensation claim must name its owner, or a stuck claim cannot be traced")
	}
	if c.Lease <= 0 {
		return fmt.Errorf("a compensation claim needs a positive lease, or the next reaper pass " +
			"would pick up an attempt this one is still compensating")
	}
	return nil
}

// FenceClaim is the AT-23 takeover: a single conditional update that raises the
// token, records the owner, and extends the lease.
type FenceClaim struct {
	ExecutionID uuid.UUID
	// NewToken MUST strictly exceed the stored token. The repository does not
	// compute it: a worker that cannot name the token it is claiming cannot
	// carry it in the resolution envelope either (AT-25).
	NewToken   int64
	OwnerID    string
	LeaseUntil time.Time
	Now        time.Time
}

// Validate checks what the claim can be checked for without reading the row.
func (c FenceClaim) Validate() error {
	if c.ExecutionID == uuid.Nil {
		return fmt.Errorf("fence claim needs an execution_id")
	}
	if c.NewToken <= 0 {
		return fmt.Errorf("fence token must be positive: zero is the never-claimed value and " +
			"a resolution carrying it would fail AT-19's fence requirement")
	}
	if c.OwnerID == "" {
		return fmt.Errorf("a fence claim must name its owner, or a stuck lease cannot be traced " +
			"to a worker")
	}
	if !c.LeaseUntil.After(c.Now) {
		return fmt.Errorf("a lease that has already expired claims nothing")
	}
	return nil
}

// Repository is the persistence port. Domain defines it; infra implements it
// (R1). Every method's contract is stated in terms of what is DURABLE after it
// returns, because that is the only thing recovery can read.
type Repository interface {
	// Insert commits the attempt row. It MUST run inside the caller's ambient
	// transaction when there is one, so the row and the usage-limit reservation
	// commit together (AT-6).
	//
	// The state must be a born state (AT-6); the repository rejects anything else
	// rather than letting an attempt appear already-dispatched, which would have
	// no provable pre-contact history for the reaper to reason about.
	Insert(ctx context.Context, a *Attempt) error

	// Get returns the attempt, or ErrNotFound. ErrNotFound is a legitimate
	// answer — it is crash point K0 — so callers distinguish it rather than
	// treating it as a failure.
	Get(ctx context.Context, executionID uuid.UUID) (*Attempt, error)

	// Apply performs one conditional transition and reports what happened.
	//
	// Zero rows matched is NOT automatically an error: the repository re-reads
	// the row to tell the three cases apart, because they need different
	// responses. Already at the target is idempotent success; a different state
	// is ErrStateConflict; a fence mismatch is ErrFenceLost, which the holder
	// must not retry (AT-24).
	Apply(ctx context.Context, t Transition) (TransitionOutcome, error)

	// ClaimFence takes ownership per AT-23. The claimable set is exactly
	// {DISPATCHING, PROVIDER_ACCEPTED, SETTLING, UNCERTAIN} — SETTLING included,
	// because it is the state a worker occupies while doing out-of-process
	// provider work and therefore the one most likely to be interrupted
	// (AT-23a). Returns false when the lease is still held by someone else.
	ClaimFence(ctx context.Context, c FenceClaim) (bool, error)

	// ClaimForCompensation atomically claims up to Limit pre-dispatch attempts and
	// returns them.
	//
	// It is a CLAIM, not a query, and that is the fix for the dispatcher race: the
	// claim commits before the caller issues any external cancel, and
	// MarkDispatching refuses a claimed attempt, so the two workers can no longer
	// both believe they own it.
	//
	// Only CREATED, LIMIT_RESERVED and ADMITTED are eligible — the states where
	// non-contact is STRUCTURAL and the only ones from which CANCELLED is
	// reachable (AT-8) — and only once they are older than MinAge, because a
	// younger one is a live request rather than an abandoned one.
	ClaimForCompensation(ctx context.Context, c CompensationClaim) ([]Attempt, error)

	// ClaimOneForCompensation atomically claims ONE named attempt and returns the
	// row as it stands after the claim.
	//
	// It exists because the claim has to precede EVERY external cancellation, not
	// just the reaper's. The synchronous compensation paths — a refused Authorize,
	// a failed admitted-state write, a handler that decides after admission not to
	// dispatch — read the state and then called billing, so a dispatcher could win
	// ADMITTED -> DISPATCHING in between and issue a provider call whose hold had
	// already been released.
	//
	// The claim and the read are ONE statement, because a claim-then-read (or a
	// read-then-claim) reopens exactly the window it exists to close.
	//
	// `claimed` is false when the row exists but is no longer claimable — it has
	// reached or passed DISPATCHING, or it is terminal. The row is STILL returned,
	// because the caller's next decision (AT-8 strand, or nothing owed) is made
	// from that durable state. ErrNotFound means no row at all: crash point K0,
	// nothing was ever committed, nothing is owed.
	ClaimOneForCompensation(ctx context.Context, executionID uuid.UUID, c AttemptClaim) (*Attempt, bool, error)

	// ClaimStrandRetries returns UNCERTAIN attempts whose Strand billing has not
	// acknowledged, claimed the same way.
	ClaimStrandRetries(ctx context.Context, c CompensationClaim) ([]Attempt, error)

	// DischargeStrandObligation clears strand_pending once billing acknowledges.
	//
	// It is its own method rather than a Transition, because clearing a flag is not
	// a state change: an UNCERTAIN attempt stays UNCERTAIN, and UNCERTAIN ->
	// UNCERTAIN is deliberately absent from the contract's edge set. Expressing it
	// as a transition would mean either faking a self-edge the ADR does not have,
	// or loosening Validate to permit self-edges everywhere — and a machine that
	// permits self-edges cannot tell "no change" from "change refused".
	DischargeStrandObligation(ctx context.Context, executionID uuid.UUID) error

	// ListStale returns post-dispatch attempts past their stale_after. They
	// become UNCERTAIN, never CANCELLED (AT-8, AT-10).
	ListStale(ctx context.Context, now time.Time, limit int) ([]Attempt, error)

	// ListFinalizable returns attempts a fenced finalizer may resolve: the
	// post-dispatch states with provider work outstanding, oldest first.
	//
	// The set is exactly {PROVIDER_ACCEPTED, SETTLING, UNCERTAIN} — the AT-23b
	// claimable set MINUS DISPATCHING. The exclusion is deliberate rather than an
	// oversight: ADR-0002 §2 gives DISPATCHING no SETTLED edge at all, because a
	// failure there cannot distinguish "no byte left" from "served then reset"
	// (AT-8). Its recovery is the reaper's strand, which moves it to UNCERTAIN, and
	// only then is it this worker's business — a finalizer that claimed a
	// DISPATCHING row would hold a fence it could not use.
	//
	// A row whose settlement lease is still LIVE is excluded, because another
	// finalizer owns it. That is not a correctness requirement — ClaimFence would
	// refuse it anyway — but returning rows the claim is going to reject makes
	// every pass look like a batch of failures.
	//
	// AND A ROW WHOSE REQUEST MAY STILL BE RUNNING IS EXCLUDED, which is the
	// predicate that makes this a finalizer rather than a race. A PROVIDER_ACCEPTED
	// attempt is the NORMAL state of a live streaming request between the provider's
	// first byte and the settlement at the end of the response — it holds no lease,
	// so without a staleness bound this query returned every in-flight request in the
	// fleet. The finalizer would then claim their fences on a 30-second timer, and the
	// handler that actually watched the generation would be fenced out and its
	// evidence discarded on essentially every long request: the settlement would be
	// made from the child record's partial figures, or released as EXPOSURE_ONLY
	// platform loss when there was none.
	//
	// So the bound is the SAME one the reaper uses (ListStale): `stale_after`, which
	// MarkDispatching writes as `now + max_request_duration + clock_skew`. Past it, a
	// request cannot legitimately still be running. UNCERTAIN is exempt because
	// nothing is coming back for it — it was stranded — and it is the state AT-11
	// makes an open alert.
	ListFinalizable(ctx context.Context, now time.Time, limit int) ([]Attempt, error)

	// CountUncertain reports how many attempts are sitting in UNCERTAIN.
	//
	// AT-11 makes this an obligation rather than a nicety: UNCERTAIN is NOT
	// terminal and "MUST carry an open alert until resolved". Each one is a
	// customer's credit held on the billing side, and nothing in this PR resolves
	// them — the fenced finalizer is C2. So the only thing C0 can honestly do is
	// make the backlog impossible to miss, which is why this is a port method the
	// reaper reads every pass rather than a metric registered somewhere quiet.
	CountUncertain(ctx context.Context) (int64, error)

	// CountUnfinished reports how many attempts have not reached a terminal
	// state (SETTLED or CANCELLED); UNCERTAIN counts as unfinished, because it
	// still owes a final resolution and its hold stays stranded until then.
	//
	// Asked by a disabled loop to decide whether it must run after all. Recovery
	// cannot be switched off just because new production is: an unreaped
	// CREDIT_AUTHORIZED attempt is a hold nothing will release, and the customer's
	// symptom is being unable to spend credit they never used.
	//
	// It counts ALL non-terminal attempts, not only the CREDIT_AUTHORIZED ones.
	// That is deliberately conservative rather than precise: SHADOW and
	// FREE_STATUS_APPROVED attempts hold no credit, but they still owe a terminal
	// state and an observation, and a probe that had to reason about admission kind
	// would be one more thing to get wrong for no benefit — the answer only gates
	// whether a loop runs.
	CountUnfinished(ctx context.Context) (int64, error)

	// RecordCompensationFailure advances the backoff and stores the reason,
	// leaving the state untouched. It is separate from Apply because a failed
	// compensation must NOT move the attempt: the row is the reaper's only input
	// (AT-33), and a state change on failure would lose the fact that the
	// compensation is still owed.
	RecordCompensationFailure(ctx context.Context, executionID uuid.UUID, reason string, nextAttemptAt time.Time) error
}

// UnitOfWork is the transaction port. Domain declares it so the coordinator can
// require atomicity without importing a database package (R1, depguard's
// domain-purity fence).
//
// AT-31: no unit of work may be held open across the HTTP call to billing. A
// transaction whose commit depends on a peer's latency turns a billing slowdown
// into core connection-pool exhaustion.
type UnitOfWork interface {
	Within(ctx context.Context, fn func(ctx context.Context) error) error

	// InTransaction reports whether ctx already carries an open transaction.
	//
	// It exists so AT-31 can be ENFORCED rather than documented, and the failure
	// it prevents is the worst one in the saga. The implementation reuses an
	// ambient transaction FLATLY — no savepoint — so a coordinator running inside
	// somebody else's transaction would:
	//
	//   1. not actually commit the attempt row when its opening unit of work
	//      returns, since the commit belongs to the outer owner; and then
	//   2. issue the Authorize anyway.
	//
	// If the outer transaction later rolls back, billing holds an ACTIVE
	// authorization for an attempt row that never existed — so core has no durable
	// charge_event_id, the reaper has no row to find, and the customer's credit is
	// orphaned with nothing on either side able to release it. That is strictly
	// worse than every crash point the lattice covers, all of which leave either a
	// row or no hold.
	//
	// A savepoint would not fix it: releasing a savepoint still does not commit,
	// so the Authorize would still race an outer rollback.
	InTransaction(ctx context.Context) bool
}
