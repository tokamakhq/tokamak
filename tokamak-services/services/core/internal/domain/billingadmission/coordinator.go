package billingadmission

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingroute"
)

// Config holds the coordinator's timing and versioning knobs.
type Config struct {
	// Currency of every amount on the wire. One currency in v1; the field exists
	// so the value is stated on the attempt rather than assumed by two sides.
	Currency string

	// SettlementPolicyVersion is frozen on the attempt at admission (AT-40).
	// Changing the billability matrix MUST NOT retroactively re-rate an attempt
	// admitted under an earlier version, which is only possible if the version
	// travels with the attempt.
	SettlementPolicyVersion string

	// MaxRequestDuration is the ENFORCED maximum a generation may take.
	// stale_after is derived from it plus ClockSkewAllowance and MUST NOT be
	// shorter (AT-9): a short sweep timer turns slow generations into UNCERTAIN
	// rows and floods the operator queue with work that was never wrong.
	MaxRequestDuration time.Duration
	ClockSkewAllowance time.Duration

	// EvidenceWindow bounds the single-resolution window of AT-34, measured from
	// the transition into DISPATCHING. At its expiry with no evidence, the
	// platform deliberately eats an unknown (audited RELEASE, EXPOSURE_ONLY)
	// rather than hold a customer's credit indefinitely (AT-36).
	EvidenceWindow time.Duration

	// CompensationBackoffBase and CompensationBackoffMax govern the reaper's
	// retry schedule. The backoff is stored on the row, not held in a worker, so
	// a restart cannot forget it.
	CompensationBackoffBase time.Duration
	CompensationBackoffMax  time.Duration

	// ProviderCallResumeAfter is how long a caller OWNS an unresolved provider call
	// before another retrier may take it over. It is written onto the child as a
	// lease, and a takeover is a conditional update on that lease — a reader that
	// compares the child's age and then acts leaves the window where two retriers
	// both call the provider.
	//
	// It exists because "a retry of a dead caller's call" and "a duplicate of a
	// live caller's call" are indistinguishable from the row, and they need
	// opposite answers: the retry MUST present the committed request key (or the
	// provider bills the generation twice), while the duplicate must not be issued
	// at all (two concurrent calls are two real generations at any provider that
	// does not honour request idempotency, and the customer is charged for one).
	//
	// Elapsed time is the only discriminator, exactly as it is for the reaper's
	// compensation claim, so the default is the same AT-9 bound: no caller can
	// legitimately still be waiting on a call older than the enforced maximum
	// request duration plus the clock-skew allowance.
	ProviderCallResumeAfter time.Duration

	// CompensationOwnerID names this process in every claim it takes — the
	// compensation claim on an attempt and the lease on an unresolved provider call
	// — so a stuck one can be traced to a process rather than merely observed. One
	// field because it is one process identity; a second knob naming the same
	// process would only allow them to disagree.
	CompensationOwnerID string

	// CompensationClaimLease is how long a claim taken by the synchronous
	// compensation path is exclusive.
	CompensationClaimLease time.Duration

	// ── C1 ──────────────────────────────────────────────────────────────────

	// StatusLeaseMaxLifetime is the AZ-35 bound a status lease is checked
	// against: a lease may not outlive the activation cache's own entry, or it
	// would reintroduce the stale-SHADOW hazard two-phase activation closes.
	//
	// It is checked rather than assumed because the lease is issued by the peer:
	// billing could hand out a 24-hour lease and core would have no other reason
	// to notice.
	StatusLeaseMaxLifetime time.Duration

	// MaxInFlightPerSubject caps how many CREDIT_AUTHORIZED attempts one subject
	// may hold un-settled at once (plan §4.3, "aggregate loss capped per route
	// and per org").
	//
	// It is a bound on CONCURRENT EXPOSURE, not a rate limit: a subject with a
	// thousand simultaneous holds has a thousand ceilings' worth of the platform's
	// risk outstanding, and if any of them settle over their ceiling the loss is
	// multiplied by that number. Zero disables the cap.
	MaxInFlightPerSubject int

	// MaxExposurePerSubject caps the SUM of authorized_amount over one subject's
	// un-settled attempts. Zero disables the cap.
	//
	// Both caps exist because they bound different shapes of the same risk: many
	// cheap requests and one enormous one are both ways to hold more of the
	// platform's exposure than an operator intended.
	MaxExposurePerSubject decimal.Decimal
}

func (c Config) withDefaults() Config {
	if c.Currency == "" {
		c.Currency = "USD"
	}
	if c.SettlementPolicyVersion == "" {
		c.SettlementPolicyVersion = DefaultSettlementPolicyVersion
	}
	if c.MaxRequestDuration <= 0 {
		c.MaxRequestDuration = time.Hour
	}
	if c.ClockSkewAllowance <= 0 {
		c.ClockSkewAllowance = time.Minute
	}
	if c.EvidenceWindow <= 0 {
		c.EvidenceWindow = 24 * time.Hour
	}
	if c.CompensationBackoffBase <= 0 {
		c.CompensationBackoffBase = 5 * time.Second
	}
	if c.CompensationBackoffMax <= 0 {
		c.CompensationBackoffMax = 5 * time.Minute
	}
	if c.ProviderCallResumeAfter <= 0 {
		// The AT-9 bound: past it, no caller can still be waiting on the call.
		c.ProviderCallResumeAfter = c.MaxRequestDuration + c.ClockSkewAllowance
	}
	if c.CompensationOwnerID == "" {
		c.CompensationOwnerID = "core-admission"
	}
	if c.CompensationClaimLease <= 0 {
		c.CompensationClaimLease = 2 * time.Minute
	}
	if c.StatusLeaseMaxLifetime <= 0 {
		// The same order of magnitude as the activation cache's default lease, per
		// AZ-35: a status lease that outlived the activation entry would be the
		// longer-lived of the two facts, which is the wrong way round.
		c.StatusLeaseMaxLifetime = 60 * time.Second
	}
	return c
}

// DefaultSettlementPolicyVersion is the initial billability-matrix version. It
// is a constant rather than a computed value because AT-40 requires an attempt
// to keep the version it was admitted under forever, and a version derived from
// the code's own state would change under a deploy.
const DefaultSettlementPolicyVersion = "bm-v1"

// ErrAmbientTransaction means an entry point that performs an IRREVERSIBLE
// EXTERNAL ACTION was called inside somebody else's transaction.
//
// It is a sentinel rather than a formatted error because it is the one refusal a
// caller must be able to recognise mechanically. AT-31 forbids holding a unit of
// work across the billing call, and the reason is not connection-pool hygiene:
// the unit of work reuses an ambient transaction FLATLY — no savepoint — so
// nothing the coordinator "commits" inside one is actually durable when it
// returns. The commit belongs to the outer owner, and every guarantee in this
// package is stated in terms of what is durable BEFORE an external call:
//
//   - Admit: the attempt row must be committed before the Authorize, or an outer
//     rollback leaves billing holding an ACTIVE hold for a row that never
//     existed — no durable charge_event_id, no row for the reaper to find, and a
//     customer's credit orphaned with nothing on either side able to release it.
//   - Dispatch / OpenProviderCall: DISPATCHING and the provider child must be
//     committed before the outbound call (AT-7). Inside an ambient transaction
//     they are not, so an outer rollback restores durable ADMITTED — after the
//     provider was served — and the reaper is then entitled to cancel the hold,
//     because from the row alone non-contact looks structural.
//   - the compensation paths: the claim must be committed before any external
//     Cancel, which is the whole point of the claim (see compensateErr).
//
// A savepoint would not fix any of it. Releasing a savepoint still does not
// commit, so the external call would still race an outer rollback.
var ErrAmbientTransaction = errors.New(
	"billingadmission: this operation performs an irreversible external action and MUST NOT run " +
		"inside a caller's transaction (AT-31): nothing it writes is durable until the outer " +
		"owner commits, so an outer rollback would leave the external effect with no record of it")

// refuseAmbientTransaction is the AT-31 gate, ENFORCED rather than documented.
//
// `consequence` names what the specific caller would leave behind, because the
// generic sentinel cannot: the error a developer reads has to say which durable
// write would have gone missing.
func (c *Coordinator) refuseAmbientTransaction(ctx context.Context, op, consequence string) error {
	if !c.uow.InTransaction(ctx) {
		return nil
	}
	return fmt.Errorf("%w: %s: %s", ErrAmbientTransaction, op, consequence)
}

// Coordinator runs the ADR-0002 §7 saga.
type Coordinator struct {
	attempts   billingattempt.Repository
	providers  billingattempt.ProviderRepository
	uow        billingattempt.UnitOfWork
	limits     LimitReserver
	billing    AuthorizationClient
	activation ActivationSource
	status     SubjectStatusSource
	breaker    BreakerGate
	exposure   ExposureReader
	clock      Clock
	ids        IDSource
	cfg        Config
	log        zerolog.Logger

	freezeEpochs *FreezeEpochWatermark
	lastGood     *LastGoodStatusLog
}

// Deps is the coordinator's dependency set.
//
// It is a struct rather than thirteen positional parameters because the
// positional form had already reached ten in C0 and every C1 addition made a
// silent mis-ordering more likely — two `interface` parameters of different types
// are caught by the compiler, but Clock and IDSource were the only distinct pair
// left and the next same-shaped addition would not be.
//
// The optional members are optional for a stated reason, not for convenience:
//
//   - Status nil means FREE_STATUS_APPROVED cannot be justified, and every free
//     admission in an enforcing mode is refused 503 (AT-5). That is the honest
//     behaviour for a peer with no status surface, and it is what C0 shipped.
//   - Breaker nil means the AZ-29 admission check is skipped. See
//     billingbreaker.Breaker.Tripped for why the absence of a breaker must not
//     refuse everything.
//   - Exposure nil means the per-subject caps are not evaluated. The caps bound
//     platform risk; a missing reader is an availability problem, not a licence
//     to refuse traffic.
type Deps struct {
	Attempts   billingattempt.Repository
	Providers  billingattempt.ProviderRepository
	UOW        billingattempt.UnitOfWork
	Limits     LimitReserver
	Billing    AuthorizationClient
	Activation ActivationSource
	Clock      Clock
	IDs        IDSource

	// Status is the ADR-0001 §10 status-lease source. Optional.
	Status SubjectStatusSource

	// Breaker is the AZ-29 overage circuit breaker. Optional.
	Breaker BreakerGate

	// Exposure reads a subject's outstanding authorized exposure. Optional.
	Exposure ExposureReader
}

// NewCoordinator wires the saga. Every dependency is an interface so the
// crash-and-reorder matrix can drive it without a database, a provider or a
// billing service.
func NewCoordinator(d Deps, cfg Config, log zerolog.Logger) *Coordinator {
	return &Coordinator{
		attempts:     d.Attempts,
		providers:    d.Providers,
		uow:          d.UOW,
		limits:       d.Limits,
		billing:      d.Billing,
		activation:   d.Activation,
		status:       d.Status,
		breaker:      d.Breaker,
		exposure:     d.Exposure,
		clock:        d.Clock,
		ids:          d.IDs,
		cfg:          cfg.withDefaults(),
		log:          log.With().Str("component", "billing-admission-coordinator").Logger(),
		freezeEpochs: NewFreezeEpochWatermark(),
		lastGood:     NewLastGoodStatusLog(),
	}
}

// MintExecutionID mints the A0 EX-1 canonical generation id.
//
// IT IS THE ONLY MINTER, and that is the point of exposing it. Before C1 the
// four inference handlers each minted their own `arc_…` request id for the usage
// row while the coordinator minted execution_id for the attempt — two server-side
// identities for one generation, with the money half keyed on one and the metering
// half on the other. EX-3 makes execution_id the join between them, which is only
// true if there is one value; so the handlers now take theirs from here, including
// when billing is DISABLED and no attempt row exists.
//
// The DISABLED case is the reason this is exported rather than internal. Migration
// the schema kept a uniqueness guard on the proxy request_id namespace precisely
// because execution_id was not yet populated; C1 drops that guard, and it is only
// safe to drop if EVERY inference row carries an execution_id — including the rows
// of a deployment that has never enabled billing.
func (c *Coordinator) MintExecutionID() uuid.UUID {
	if c == nil || c.ids == nil {
		return uuid.New()
	}
	return c.ids.NewUUID()
}

// AdmitRequest is what a handler knows at admission time.
type AdmitRequest struct {
	// BillingSubjectID is the A0 BS-1 subject, already translated from the
	// numeric org id. The translation happens exactly once, here at the boundary
	// (BS-3), and the result is immutable on the attempt.
	BillingSubjectID string

	// CredentialID is the inference-capable principal (A0 PB-7).
	CredentialID string

	// ClientRequestID is optional, non-unique correlation (A0 EX-5).
	ClientRequestID *string

	// Classification is the CI-enforced route classification. It is passed in
	// rather than looked up here so a handler cannot accidentally admit under a
	// producer that is not its own.
	Classification billingroute.Classification

	// MaxAmount is the bounded ceiling for this request (AZ-27). It is a RISK
	// BOUND, not an estimate of the price and not a default invoice.
	MaxAmount decimal.Decimal

	// CostIsBoundable is false when the request shape cannot be bounded and
	// cannot be clamped by injecting max_tokens or unit caps. It is refused 422
	// before any hold and before any provider contact (AZ-27).
	CostIsBoundable bool

	// UnboundableIsTransient says the cost could not be bounded because something
	// was UNREADABLE rather than because the request cannot be priced.
	//
	// The two need different codes and the difference is not cosmetic: an unpriced
	// model is AZ-27's 422 and no retry will change it, while a price catalog that
	// could not be read is a retryable 503 — and telling a caller their request
	// shape is invalid because a database was briefly unavailable sends them to fix
	// a body that was never wrong.
	UnboundableIsTransient bool

	// UnboundableReason is what to tell the caller when CostIsBoundable is false.
	//
	// It travels with the flag because the 422 detail IS returned to the client for
	// this code — it is a statement about the caller's request shape (an unpriced
	// model, an unbounded output length, a price unit the request cannot bound), and
	// an unactionable 422 is a support ticket. The coordinator cannot compute it: the
	// reason lives in whatever priced the request.
	UnboundableReason string

	// PricingVersion is the catalog version the ceiling was computed at. It is
	// part of the Authorize semantic core (AZ-6 table) and it is frozen on the
	// attempt, because a settlement rated at a different version is a different
	// financial statement.
	PricingVersion string

	// Limit carries through what the existing usage-limit reservation needs.
	Limit LimitReserveRequest

	// FreeModel marks a request eligible for FREE_STATUS_APPROVED admission. It
	// is only honoured when a status lease can be validated (AT-5): an unknown or
	// expired status is 503, never an optimistic free admission.
	FreeModel bool

	// ProviderKey names the provider the route plan will contact FIRST. It is the
	// second component of the AZ-29 breaker triple, so admission can refuse a
	// pricing version that has already been invalidated on this provider.
	//
	// It is required for a CREDIT_AUTHORIZED admission and the reason is the
	// breaker rather than bookkeeping: a key missing its provider is not a
	// wildcard, and admitting without one means the breaker check silently passes
	// for every request (see billingbreaker.ErrIncompleteKey). A fallback to a
	// second provider is checked again at OpenProviderCall, because that is the
	// first moment its identity is known.
	ProviderKey string
}

// Decision is the coordinator's answer.
type Decision struct {
	// Proceed says the caller may contact the provider — through Dispatch, or
	// after OpenProviderCall has returned. Neither is optional (AT-7): the
	// provider may only be called once DISPATCHING and the provider child are
	// durable.
	Proceed bool

	// Bypassed is true only when the org's activation mode is DISABLED. No
	// attempt row was written, no peer was contacted, and the caller must behave
	// exactly as it did before billing existed. It is a separate field from
	// Proceed so a handler cannot confuse "billing said yes" with "billing is
	// not switched on".
	Bypassed bool

	// Attempt is the durable attempt row. Nil when Bypassed.
	Attempt *billingattempt.Attempt

	// Refusal is set when Proceed is false and the refusal is a billing decision.
	Refusal *Refusal

	// Limit is the usage-limit outcome, passed back so the handler keeps
	// rendering the existing 429 envelope from the existing typed error rather
	// than a second one.
	Limit LimitReservation

	// ExecutionID is the A0 EX-1 canonical generation id, populated on EVERY
	// decision that lets the caller proceed — including the Bypassed one, where no
	// attempt row exists.
	//
	// It is on the decision rather than only on the attempt because it is the
	// USAGE key (EX-3), and usage is recorded in both modes. A field that were only
	// populated when billing is on would leave the DISABLED deployment's rows with
	// no uniqueness guard at all, which is exactly the double-count migration
	// the schema documents.
	ExecutionID uuid.UUID
}

// UsageExecutionID hands the execution id to a usage row, or nil when the
// decision never granted one (a refusal).
//
// It returns *uuid.UUID rather than *string because the column is `uuid` and
// usagetracking.UsageEvent is typed to match: rendering it to text here only to
// have the driver parse it back was a conversion that could fail in the middle
// of recording a charge, on a value this process minted itself.
func (d Decision) UsageExecutionID() *uuid.UUID {
	if d.ExecutionID == uuid.Nil {
		return nil
	}
	id := d.ExecutionID
	return &id
}

// LimitExceeded reports whether the refusal came from usage limits rather than
// from billing. The two produce different HTTP shapes (429 with rate-limit
// headers versus the billing envelope), so the caller must be able to tell them
// apart without inspecting an error string.
func (d Decision) LimitExceeded() bool {
	return !d.Proceed && d.Refusal == nil && d.Limit.Err != nil
}

// Admit runs saga steps S1 through S4: resolve activation, classify, open the
// attempt with its usage-limit reservation in one transaction, obtain the
// credit authorization outside that transaction, and freeze the ceiling.
//
// On any failure after the attempt row exists, Admit compensates before
// returning: it cancels the authorization (idempotently, tombstoning if none
// was ever created) and the reservation, then marks the attempt CANCELLED. If a
// compensation step fails, the attempt is deliberately LEFT non-terminal for
// the reaper — CANCELLED asserts "compensated", so writing it while a hold may
// still be live would be a false statement that stops anyone looking again.
func (c *Coordinator) Admit(ctx context.Context, req AdmitRequest) (Decision, error) {
	if err := req.validate(); err != nil {
		return Decision{}, err
	}

	// AT-31, ENFORCED rather than documented, and the consequence here is the worst
	// outcome in the whole saga — worse than every crash point the lattice covers,
	// each of which leaves either a row or no hold.
	if err := c.refuseAmbientTransaction(ctx, "Admit",
		"the attempt row would not be committed before the Authorize, so an outer rollback "+
			"would orphan a live credit hold with no attempt row to compensate it from"); err != nil {
		return Decision{}, err
	}

	act, err := c.activation.Resolve(ctx, req.BillingSubjectID)
	if err != nil {
		// AZ-31: activation state unknown is 503, never 402. It is not a
		// statement about the customer's balance.
		//
		// A §9 code the source preserved is honoured here as well as on the status
		// path, and it matters MORE here: in the standard wiring the activation and
		// status reads are the same endpoint, so a `principal_provisioning` answer
		// fails activation resolution first and never reaches freeAdmission's
		// extraction. Without this the code was flattened for every request.
		if coded := codedRefusal(err); coded != nil {
			return Decision{Refusal: coded}, nil
		}
		return Decision{Refusal: refusalFor(CodeBillingUnavailable,
			fmt.Sprintf("activation state unresolved: %v", err))}, nil
	}
	now := c.clock.Now()
	if act.Expired(now) {
		// Plan r4-1: past valid_until a replica MUST verify synchronously or fail
		// closed. Serving on an expired cache entry is exactly how a partitioned
		// replica keeps treating stale SHADOW as authoritative after a cutover.
		return Decision{Refusal: refusalFor(CodeBillingUnavailable,
			"cached activation state is past its authority-issued valid_until")}, nil
	}

	if act.Mode == billingattempt.ModeDisabled {
		// Nothing is written and nothing is contacted. This is the branch that
		// makes the whole of C0 inert until an operator enrols an org.
		//
		// The execution id is still minted, for the reason MintExecutionID states:
		// it is the usage key in both modes, and a value that only existed when
		// billing was on would leave every unbilled deployment's usage rows with no
		// uniqueness guard.
		return Decision{Proceed: true, Bypassed: true, ExecutionID: c.ids.NewUUID()}, nil
	}

	kind, refusal := c.admissionKind(ctx, act, req)
	if refusal != nil {
		return Decision{Refusal: refusal}, nil
	}

	// AZ-27, and it happens HERE: before the row, before the reservation, before
	// any hold. An unboundable request that got as far as a hold would have
	// reserved an amount nobody could justify.
	if kind == billingcontract.AdmissionCreditAuthorized {
		if !req.CostIsBoundable {
			reason := req.UnboundableReason
			if reason == "" {
				reason = "request cost cannot be bounded and cannot be clamped"
			}
			if req.UnboundableIsTransient {
				// Not 422: the caller's request shape is fine and no change to it would
				// help. This is a server-side read failure, so it is retryable.
				return Decision{Refusal: refusalFor(CodeBillingUnavailable, reason)}, nil
			}
			return Decision{Refusal: refusalFor(CodeNotSafelyBillable, reason)}, nil
		}
		// A ceiling that is not a usable bound is refused HERE, with the reason,
		// rather than sent and then rejected on the way back.
		//
		// A zero ceiling passes AZ-27's "bounded" test on a technicality and bounds
		// nothing: the attempt could never lawfully capture anything, so whatever the
		// provider costs would become platform loss — and since the grant must EQUAL
		// the request, sending it would produce a 503 whose reason named the grant
		// rather than the request that was wrong. AT-28h states the same rule from the
		// other end of the lifecycle.
		//
		// A ceiling carrying more precision than the canonical scale would be rounded
		// on the wire, so the figure core froze and the figure billing reserved would
		// differ in the last digits of a value every settlement is validated against.
		if !req.MaxAmount.IsPositive() {
			return Decision{Refusal: refusalFor(CodeNotSafelyBillable, fmt.Sprintf(
				"a credit-authorized admission needs a positive ceiling; %s bounds nothing and "+
					"could never lawfully capture (AZ-27, AT-28h)", req.MaxAmount))}, nil
		}
		if req.MaxAmount.Exponent() < -CanonicalMoneyScale {
			return Decision{Refusal: refusalFor(CodeNotSafelyBillable, fmt.Sprintf(
				"ceiling %s carries more precision than the %d-digit canonical scale, so the "+
					"amount core freezes and the amount billing reserves would differ",
				req.MaxAmount, CanonicalMoneyScale))}, nil
		}
		if refusal := c.refuseTrippedBreaker(ctx, req); refusal != nil {
			return Decision{Refusal: refusal}, nil
		}
		if refusal := c.refuseOverExposure(ctx, req); refusal != nil {
			return Decision{Refusal: refusal}, nil
		}
	}

	attempt, limit, err := c.open(ctx, req, act, kind, now)
	if err != nil {
		return Decision{}, err
	}
	if !limit.Allowed {
		// The reservation was refused, so the transaction rolled back and no
		// attempt exists. Nothing to compensate.
		return Decision{Limit: limit}, nil
	}

	if kind != billingcontract.AdmissionCreditAuthorized {
		// SHADOW and FREE_STATUS_APPROVED need no hold, so admission is complete
		// once the row is durable. They will settle as observations and are never
		// debited, not even later (AT-4).
		if err := c.admitWithoutHold(ctx, attempt); err != nil {
			c.compensate(ctx, attempt, limit, "admitted-state write failed")
			return Decision{Refusal: refusalFor(CodeBillingUnavailable,
				fmt.Sprintf("could not record admission: %v", err))}, nil
		}
		return Decision{
			Proceed:     true,
			Attempt:     attempt,
			Limit:       limit,
			ExecutionID: attempt.ExecutionID,
		}, nil
	}

	// ── S3. No transaction is held across this call (AT-31). ────────────────
	res, err := c.billing.Authorize(ctx, AuthorizeRequest{
		ChargeEventID:    *attempt.ChargeEventID,
		BillingSubjectID: attempt.BillingSubjectID,
		MaxAmount:        req.MaxAmount,
		Currency:         c.cfg.Currency,
		PricingVersion:   attempt.PricingVersion,
		OperationEpoch:   attempt.CreatedAt,
		OpID:             c.ids.NewUUID(),
	})
	if err != nil {
		// Crash point K2: the Authorize was sent and the outcome is unknown. The
		// hold MAY exist, so the compensation is an unconditional Cancel — which
		// tombstones when no row was ever created (AZ-7) and releases when one
		// was. That totality is why one call covers both possibilities.
		c.compensate(ctx, attempt, limit, fmt.Sprintf("authorize failed: %v", err))
		if errors.Is(err, ErrBillingUnavailable) {
			return Decision{Refusal: refusalFor(CodeBillingUnavailable, err.Error())}, nil
		}
		return Decision{Refusal: refusalFor(CodeBillingUnavailable,
			fmt.Sprintf("authorize error: %v", err))}, nil
	}
	if !res.Granted {
		// Crash point K12/K13: a refusal is a decision, not a failure. Compensate
		// and pass the differentiated code through unchanged.
		c.compensate(ctx, attempt, limit, "authorization refused")
		if res.Refusal != nil {
			return Decision{Refusal: res.Refusal, Limit: limit}, nil
		}
		return Decision{Refusal: refusalFor(CodeBillingUnavailable,
			"authorization refused without a reason code"), Limit: limit}, nil
	}

	// ── S4. Freeze the ceiling that every settlement is validated against. ──
	granted := res.AuthorizedAmount
	if problem, ok := c.validateGrantedCeiling(res, req); !ok {
		c.compensate(ctx, attempt, limit, "unusable authorization: "+problem)
		return Decision{Refusal: refusalFor(CodeBillingUnavailable, fmt.Sprintf(
			"billing's authorization cannot be relied on: %s", problem))}, nil
	}
	if _, err := c.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID: attempt.ExecutionID,
		From: []billingcontract.AttemptState{
			billingcontract.AttemptCreated, billingcontract.AttemptLimitReserved,
		},
		To:               billingcontract.AttemptAdmitted,
		AuthorizedAmount: &granted,
	}); err != nil {
		// The hold exists but the row does not know it. Compensate: the Cancel is
		// what stops an orphaned hold, and it is safe because we have not reached
		// DISPATCHING (non-contact is structurally proven — crash point K3).
		c.compensate(ctx, attempt, limit, fmt.Sprintf("admitted-state write failed: %v", err))
		return Decision{Refusal: refusalFor(CodeBillingUnavailable,
			fmt.Sprintf("could not record admission: %v", err))}, nil
	}
	attempt.State = billingcontract.AttemptAdmitted
	attempt.AuthorizedAmount = &granted

	return Decision{
		Proceed:     true,
		Attempt:     attempt,
		Limit:       limit,
		ExecutionID: attempt.ExecutionID,
	}, nil
}

// validateGrantedCeiling checks everything that has to be true of a hold before
// the attempt freezes it, and returns a problem a refusal detail can carry.
//
// EVERY CHECK HERE IS ONE THAT COSTS MONEY IF IT IS SKIPPED, and the review that
// found this had only the numeric-equality one:
//
//   - CURRENCY. An amount without its currency is not a money value. A hold
//     denominated in something other than the attempt's currency does not bound
//     this request at all, and every later comparison against it — AT-20's
//     settlement validation, AT-28d's cap — becomes arithmetic between two
//     different units. An ABSENT currency is the same failure: it cannot be
//     checked, so it cannot be relied on.
//
//   - SIGN. The ceiling is the exposure bound, so a zero or negative one bounds
//     nothing. AT-28h makes the point at the other end of the lifecycle: an
//     EXPOSURE_ONLY release requires authorized_amount to be positive, because a
//     zero ceiling cannot bound a loss. An attempt frozen at zero can never
//     lawfully capture anything, so proceeding would guarantee that whatever the
//     provider costs becomes platform loss.
//
//   - CANONICAL SCALE. ADR-0001 §6 compares a retry against the stored operation
//     field by field as STRINGS, so a ceiling carrying more precision than the
//     numeric(24,12) both sides store is a value that will not survive the round
//     trip: it is silently rounded somewhere, and the two sides then disagree
//     about a figure every settlement is validated against.
//
//   - EXACT REQUESTED AMOUNT. ADR-0001 defines no partial authorization, and both
//     directions cost money. granted < requested leaves a ceiling that no longer
//     covers the route plan, so AT-28d caps the charge and books the excess as
//     platform loss on every such request. granted > requested reserves more of
//     the customer's credit than the request could ever consume and inflates the
//     AT-36 exposure bound. Either way the safe answer is to compensate and 503,
//     never to dispatch against a ceiling nobody agreed on.
func (c *Coordinator) validateGrantedCeiling(res AuthorizeResult, req AdmitRequest) (problem string, ok bool) {
	granted := res.AuthorizedAmount
	switch {
	case res.Currency == "":
		return "the grant states no currency, so the ceiling cannot be checked against the " +
			"attempt's " + c.cfg.Currency, false
	case res.Currency != c.cfg.Currency:
		return fmt.Sprintf("the grant is in %s and the attempt is in %s; a ceiling in another "+
			"currency does not bound this request", res.Currency, c.cfg.Currency), false
	case !granted.IsPositive():
		return fmt.Sprintf("the granted ceiling is %s; a non-positive ceiling bounds nothing and "+
			"can never lawfully capture (AZ-27, AT-28h)", granted), false
	case granted.Exponent() < -CanonicalMoneyScale:
		return fmt.Sprintf("the granted ceiling %s carries more precision than the %d-digit "+
			"canonical scale both sides store, so the two sides cannot agree on the figure every "+
			"settlement is validated against", granted, CanonicalMoneyScale), false
	case !granted.Equal(req.MaxAmount):
		return fmt.Sprintf("billing granted %s for a requested ceiling of %s, and ADR-0001 "+
			"defines no partial authorization", granted, req.MaxAmount), false
	}
	return "", true
}

func (req AdmitRequest) validate() error {
	if req.BillingSubjectID == "" {
		return fmt.Errorf("billingadmission: billing_subject_id is required (A0 BS-1)")
	}
	if req.CredentialID == "" {
		return fmt.Errorf("billingadmission: credential_id is required (A0 PB-7)")
	}
	if req.Classification.Producer == "" {
		return fmt.Errorf("billingadmission: an admission needs a route classification; an " +
			"attempt with no producer is unmetered spend (AT-41)")
	}
	if req.PricingVersion == "" {
		return fmt.Errorf("billingadmission: pricing_version is required — it is part of the " +
			"Authorize semantic core and a settlement rated at a different version is a " +
			"different financial statement")
	}
	if req.MaxAmount.IsNegative() {
		return fmt.Errorf("billingadmission: max_amount must be non-negative")
	}
	return nil
}

// admissionKind maps activation state and request shape onto the orthogonal
// admission kind (AT-1), or refuses. It is the plan §4.7 truth table, read
// row by row.
func (c *Coordinator) admissionKind(ctx context.Context, act Activation, req AdmitRequest) (billingcontract.AdmissionKind, *Refusal) {
	switch act.Mode {
	case billingattempt.ModeShadow:
		// Plan §4.7 row 1: allowed, not charged, for paid and free models alike.
		// SHADOW writes observation attempts and is never debited, not even later
		// (AT-4).
		//
		// The free column is NOT routed through the status lease here, and that is
		// the row read literally: an unenrolled org's free traffic was never
		// conditional on a balance, so making it conditional on a lease would refuse
		// requests that the pre-billing system served — and refuse them for a
		// wallet that may not exist.
		return billingcontract.AdmissionShadow, nil

	case billingattempt.ModePausedClosed:
		// Plan §4.7: the rollback state grants no NEW paid admission and lets
		// already-authorized attempts drain. It answers 503 rather than 402
		// because the customer's balance is not the reason.
		if !req.FreeModel {
			return "", refusalFor(CodeBillingUnavailable,
				"activation is PAUSED_CLOSED: no new paid admission while draining")
		}
		return c.pausedClosedFreeAdmission(ctx, req.BillingSubjectID, act)

	case billingattempt.ModeEnforcing, billingattempt.ModeEnforced:
		if req.FreeModel {
			return c.freeAdmission(ctx, req.BillingSubjectID)
		}
		return billingcontract.AdmissionCreditAuthorized, nil

	default:
		// A mode this build does not know is fail-closed. Guessing would mean
		// choosing between un-billing an enforced org and 503-ing an unenrolled
		// one, and neither is a choice a default is entitled to make.
		return "", refusalFor(CodeBillingUnavailable,
			fmt.Sprintf("unknown activation mode %q", act.Mode))
	}
}

// refuseTrippedBreaker is the admission half of AZ-29.
//
// It runs BEFORE the attempt row and before any hold, and that ordering is the
// whole value: refusing after the row exists would mean opening and compensating
// an attempt on every request through a tripped route, which turns a pricing
// defect into a write-amplified one.
//
// The refusal code is `billing_unavailable` (503 + Retry-After) rather than 422 or
// 402, and each of the alternatives is wrong for a stated reason. It is not 402:
// the customer's balance has nothing to do with it, and AZ-31 forbids conflating
// the two. It is not 422 either, even though the request cannot currently be
// priced safely — 422 in AZ-27 describes a request SHAPE the client could fix, and
// a client cannot fix a mispriced catalog; answering "your request is invalid"
// would send them to change a body that was never the problem. 503 with
// Retry-After says what is true: this is a server-side condition, it is being
// worked on, and the request is worth retrying later.
func (c *Coordinator) refuseTrippedBreaker(ctx context.Context, req AdmitRequest) *Refusal {
	if c.breaker == nil {
		return nil
	}
	if req.ProviderKey == "" {
		// A breaker key with no provider is not a wildcard. Admitting here would
		// make the check silently pass forever, which is the failure mode AZ-29
		// exists to prevent — so the honest answer is to refuse the admission that
		// cannot be checked.
		return refusalFor(CodeBillingUnavailable,
			"a credit-authorized admission must name the provider it plans to contact, or the "+
				"AZ-29 overage breaker cannot be evaluated for this route")
	}
	tripped, err := c.breaker.Tripped(ctx, BreakerKey{
		Producer:       string(req.Classification.Producer),
		Provider:       req.ProviderKey,
		PricingVersion: req.PricingVersion,
	})
	if err != nil {
		// UNKNOWN state fails closed, like every other unknown here. Admitting on an
		// unread breaker is admitting against a pricing version that may already be
		// invalidated, which is the bleed AZ-29 exists to stop.
		c.log.Error().Err(err).
			Str("producer", string(req.Classification.Producer)).
			Str("provider", req.ProviderKey).
			Str("pricing_version", req.PricingVersion).
			Msg("could not evaluate the overage breaker; refusing the admission")
		return refusalFor(CodeBillingUnavailable,
			"the overage circuit breaker's state could not be established for this "+
				"(route, provider, pricing_version) triple")
	}
	if !tripped {
		return nil
	}
	c.log.Warn().
		Str("event", "billing_overage_breaker_refused_admission").
		Str("producer", string(req.Classification.Producer)).
		Str("provider", req.ProviderKey).
		Str("pricing_version", req.PricingVersion).
		Str("billing_subject_id", req.BillingSubjectID).
		Msg("refusing admission: the overage circuit breaker is tripped for this " +
			"(route, provider, pricing_version) triple (AZ-29)")
	return refusalFor(CodeBillingUnavailable, fmt.Sprintf(
		"the overage circuit breaker is tripped for %s on %s at pricing version %s; a settlement "+
			"exceeded its authorized ceiling, so this pricing version is invalidated until "+
			"reviewed (AZ-29)",
		req.Classification.Producer, req.ProviderKey, req.PricingVersion))
}

// refuseOverExposure enforces the per-subject caps of plan §4.3.
//
// Both caps answer 503 + Retry-After for the same reason the breaker does: the
// condition is the platform's, not the customer's, and it clears by itself as the
// subject's in-flight attempts settle. A 402 here would tell a fully funded
// customer to buy credits because they were sending requests quickly, and a 429
// would be indistinguishable in every client from the usage-limit envelope, which
// carries rate-limit headers this condition has no values for.
func (c *Coordinator) refuseOverExposure(ctx context.Context, req AdmitRequest) *Refusal {
	if c.exposure == nil {
		return nil
	}
	maxCount := c.cfg.MaxInFlightPerSubject
	maxAmount := c.cfg.MaxExposurePerSubject
	if maxCount <= 0 && !maxAmount.IsPositive() {
		return nil
	}
	snap, err := c.exposure.Outstanding(ctx, req.BillingSubjectID)
	if err != nil {
		// A CONFIGURED cap that cannot be evaluated fails closed.
		//
		// An earlier version admitted here, reasoning that the caps bound platform
		// risk rather than protecting a customer so a read failure should not become
		// an outage. That is the wrong trade for a cap an operator explicitly set: the
		// whole value of a bound is that it holds, and a bound that silently lifts
		// itself whenever the query is slow is not a bound. It also disagreed with
		// every other unknown in this file, all of which refuse.
		//
		// The cap being UNSET is a different thing entirely and is handled above: no
		// cap means nothing to evaluate, and this branch is unreachable.
		c.log.Error().Err(err).
			Str("billing_subject_id", req.BillingSubjectID).
			Msg("could not read the subject's outstanding exposure while a per-subject cap is " +
				"configured; refusing the admission rather than lifting the cap")
		return refusalFor(CodeBillingUnavailable,
			"this billing subject's outstanding exposure could not be established, and a "+
				"per-subject cap is in force")
	}
	// THE READ IS NOT ATOMIC WITH THE ADMISSION, and the overshoot that permits is
	// bounded and documented rather than hidden.
	//
	// Two requests for one subject can both read a below-cap value and both be
	// admitted, so the true bound is cap + (concurrent admissions in flight for that
	// subject at that instant). Making it exact would need the count reserved inside
	// the opening transaction under a per-subject lock — and the AMOUNT could not be
	// made exact at all, because the authorized figure is not known until the
	// Authorize returns, which AT-31 forbids holding a transaction across.
	//
	// That is an acceptable trade for what these caps ARE: a bound on how much of
	// the platform's exposure one subject can hold at once, not a correctness
	// invariant like the ledger equations. A brief overshoot proportional to one
	// subject's concurrency is a different order of risk from an unbounded one, which
	// is what no cap at all gives. Stated here so nobody later reads the check as
	// exact and builds on it.
	if maxCount > 0 && snap.Count >= int64(maxCount) {
		return refusalFor(CodeBillingUnavailable, fmt.Sprintf(
			"this billing subject already holds %d un-settled credit authorizations and the "+
				"configured in-flight cap is %d; retry once some settle",
			snap.Count, maxCount))
	}
	if maxAmount.IsPositive() {
		projected := snap.Authorized.Add(req.MaxAmount)
		if projected.GreaterThan(maxAmount) {
			return refusalFor(CodeBillingUnavailable, fmt.Sprintf(
				"this billing subject's outstanding authorized exposure is %s and admitting this "+
					"request would take it to %s, past the configured cap of %s; retry once some "+
					"settle", snap.Authorized, projected, maxAmount))
		}
	}
	return nil
}

// open is saga step S1: the usage-limit reservation and the attempt row, in ONE
// transaction (AT-6). Both are pre-admission resting states and both compensate
// identically, so the only thing that matters is that they are durable together.
func (c *Coordinator) open(
	ctx context.Context,
	req AdmitRequest,
	act Activation,
	kind billingcontract.AdmissionKind,
	now time.Time,
) (*billingattempt.Attempt, LimitReservation, error) {
	// THERE ARE NOW TWO MINTERS, AND C1 MUST COLLAPSE THEM TO ONE.
	//
	// This is the attempt's execution id. The usage funnel mints its own for the
	// token_usage row (usagetracking.NewExecutionID, called from the four
	// inference handlers), because until the coordinator is on the request path
	// that row would otherwise have no uniqueness key at all and a retried insert
	// would double-count its cost.
	//
	// Nothing conflicts today: the coordinator is not yet wired into the handlers,
	// so exactly one id exists per request. The moment C1 wires it in, the handler
	// must stop minting and stamp the UsageEvent with the id from THIS line
	// instead. If both mints survive, EX-3's join between billing_attempts and
	// token_usage silently matches zero rows — every settlement would look
	// unattributable, and nothing would fail to say so.
	executionID := c.ids.NewUUID()
	var chargeEventID *uuid.UUID
	if kind.RequiresChargeEventID() {
		// Minted HERE, in the opening transaction, and never by billing (AZ-6): a
		// lost Authorize response has to leave core holding the key it needs to
		// compensate with.
		id := c.ids.NewUUID()
		chargeEventID = &id
	}

	var (
		limit   LimitReservation
		attempt *billingattempt.Attempt
	)

	err := c.uow.Within(ctx, func(txCtx context.Context) error {
		var err error
		limit, err = c.limits.Reserve(txCtx, req.Limit)
		if err != nil {
			return fmt.Errorf("reserve usage limits: %w", err)
		}
		if !limit.Allowed {
			// Roll the transaction back so no attempt row survives a refused
			// reservation. An attempt with no reservation and no admission is a row
			// the reaper would have to compensate for a request that never ran.
			return errLimitRefused
		}

		attempt = &billingattempt.Attempt{
			ExecutionID:                  executionID,
			ChargeEventID:                chargeEventID,
			BillingSubjectID:             req.BillingSubjectID,
			CredentialID:                 req.CredentialID,
			ClientRequestID:              req.ClientRequestID,
			AdmissionKind:                kind,
			BillingMode:                  act.Mode,
			ActivationEpoch:              act.Epoch,
			Currency:                     c.cfg.Currency,
			RouteProducer:                req.Classification.Producer,
			PricingVersion:               req.PricingVersion,
			SettlementPolicyVersion:      c.cfg.SettlementPolicyVersion,
			UsageLimitReservationGroupID: limit.GroupID,
			// The analytics attribution, from the reservation request this admission was
			// already given. It is stamped HERE rather than being asked of the producers
			// because the settle transaction's usage row has to be writable from the
			// attempt alone — the finalizer settles requests whose handler is gone.
			UsageUserID:         req.Limit.UserID,
			UsageOrganizationID: req.Limit.OrganizationID,
			UsageModel:          req.Limit.Model,
			UsageProvider:       req.Limit.Provider,
			State:               billingattempt.BornState(limit.Reserved()),
			StateChangedAt:      now,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if err := attempt.Validate(); err != nil {
			return fmt.Errorf("attempt is not well formed: %w", err)
		}
		return c.attempts.Insert(txCtx, attempt)
	})

	if errors.Is(err, errLimitRefused) {
		return nil, limit, nil
	}
	if err != nil {
		// Crash point K0: the opening transaction never committed, so there is no
		// row and no hold. Nothing to compensate.
		return nil, limit, fmt.Errorf("billingadmission: open attempt: %w", err)
	}
	return attempt, limit, nil
}

// errLimitRefused rolls the opening transaction back without being reported as
// a failure. It never escapes this package.
var errLimitRefused = errors.New("billingadmission: usage limit refused the reservation")

// admitWithoutHold moves a SHADOW or FREE attempt to ADMITTED. There is no
// ceiling to freeze: authorized_amount stays NULL, which is what the AT-3 table
// CHECK requires and what makes a shadow observation's authorized_amount zero
// at settlement (AT-28d).
func (c *Coordinator) admitWithoutHold(ctx context.Context, a *billingattempt.Attempt) error {
	if _, err := c.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From: []billingcontract.AttemptState{
			billingcontract.AttemptCreated, billingcontract.AttemptLimitReserved,
		},
		To: billingcontract.AttemptAdmitted,
	}); err != nil {
		return err
	}
	a.State = billingcontract.AttemptAdmitted
	return nil
}

// MarkDispatching is the STATE MOVE of saga step S5 on its own, and it MUST be
// called, and MUST return, before the outbound provider call is issued (AT-7).
//
// This transaction buys nothing except the ability to distinguish NEVER
// CONTACTED from UNKNOWN, and that is precisely why it is non-negotiable.
// Issuing the call first and recording afterwards makes every crash in that
// window indistinguishable from a pre-contact crash, and therefore releasable —
// which is the money leak this state exists to prevent.
//
// PREFER OpenProviderCall, which commits this move AND the provider child in one
// transaction. This method moves the attempt without recording which provider is
// about to be contacted, so a crash after it leaves the finalizer an attempt it
// must resolve and no handle to query with (AT-26). A caller that uses it must
// open its own provider call afterwards, and no other caller may: an attempt at
// DISPATCHING with no child belongs to whoever applied the move, and
// OpenProviderCall tells everyone else so.
// ErrAlreadyDispatching means another caller already committed the DISPATCHING
// transition for this attempt.
//
// It is an ERROR rather than a success, and that is the whole point. Everywhere
// else in the saga an already-at-target transition is idempotent success — a
// crashed step re-running finds its work done and continues. DISPATCHING is the
// one exception, because the action it authorises is not idempotent: it is the
// outbound provider call. Two callers both told "already dispatching, carry on"
// both issue that call, and one authorization then covers two provider
// interactions the customer is charged for once.
var ErrAlreadyDispatching = errors.New(
	"billingadmission: another caller already committed DISPATCHING; only the caller that " +
		"applied the transition may issue the provider call")

func (c *Coordinator) MarkDispatching(ctx context.Context, a *billingattempt.Attempt) error {
	if a == nil {
		return fmt.Errorf("billingadmission: MarkDispatching needs an attempt")
	}
	now := c.clock.Now()
	// AT-9: derived from the enforced maximum request duration plus a clock-skew
	// allowance, never shorter.
	staleAfter := now.Add(c.cfg.MaxRequestDuration + c.cfg.ClockSkewAllowance)
	// AT-34: the evidence window is measured from the transition INTO
	// DISPATCHING, which is this moment.
	evidenceUntil := now.Add(c.cfg.EvidenceWindow)

	outcome, err := c.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From:        []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:          billingcontract.AttemptDispatching,
		StaleAfter:  &staleAfter,
		// RequireNoCompensationClaim: a reaper that has claimed this attempt may
		// already have cancelled its authorization, so dispatching now would send a
		// request to the provider with no hold behind it.
		RequireNoCompensationClaim: true,
		EvidenceWindowUntil:        &evidenceUntil,
	})
	if err != nil {
		return err
	}
	// The winner is the caller that APPLIED the transition. Anyone else — a
	// retry, a concurrent handler, a duplicated Dispatch — must not proceed to
	// the provider.
	if outcome != billingattempt.OutcomeApplied {
		return ErrAlreadyDispatching
	}
	a.State = billingcontract.AttemptDispatching
	a.StaleAfter = &staleAfter
	a.EvidenceWindowUntil = &evidenceUntil
	return nil
}

// ProviderContact is what the provider told us when it accepted the request.
type ProviderContact struct {
	ProviderKey   string
	ProviderModel *string

	// RequestID is the provider's own identifier for the interaction. It may be
	// empty when a provider does not issue one, in which case first-byte receipt
	// is the evidence and the finalizer has only local inference to work from.
	RequestID *string

	// PricingVersion is the child's own (AT-13). A fallback child priced at the
	// parent's version would be rated against a catalog that never applied to it.
	PricingVersion  string
	PricingSnapshot []byte
}

// Provider-call refusals. Each one is a sentinel because the caller's response
// differs, and because NONE of them may be answered by compensating: every one
// of them means an interaction is in flight or has already happened, so
// releasing the hold would be the revenue loss they exist to prevent.
var (
	// ErrProviderCallInFlight means this attempt already has an UNRESOLVED provider
	// interaction, so a second one may not be opened alongside it.
	ErrProviderCallInFlight = errors.New(
		"billingadmission: this attempt has an unresolved provider interaction; a second " +
			"concurrent one would put two provider calls under one authorization (AT-13)")

	// ErrProviderCallResolved means every interaction this attempt made has
	// resolved, so a further call is a FALLBACK (AT-13) and must declare itself one.
	ErrProviderCallResolved = errors.New(
		"billingadmission: this attempt's provider interaction has already resolved; a further " +
			"call is a fallback and must say so, because it needs a NEW request key rather than " +
			"the resolved one")

	// ErrProviderCallNotOpenable means the attempt's durable state admits no
	// provider call at all.
	ErrProviderCallNotOpenable = errors.New(
		"billingadmission: the attempt's durable state admits no provider call")

	// ErrBreakerRefusedProvider means the AZ-29 overage breaker refused THIS
	// provider — either it is tripped for the triple, or its state could not be
	// established.
	//
	// It is its own sentinel because it is the one pre-contact refusal in
	// OpenProviderCall that IS compensable. Every other refusal there means an
	// interaction is in flight or has already happened, so releasing the hold would
	// pay for work that was done; this one means nothing was contacted and nothing
	// will be, so the customer's hold is for a request that will never run and
	// should be released now rather than at the reaper's next sweep.
	ErrBreakerRefusedProvider = errors.New(
		"billingadmission: the overage circuit breaker refused this provider, and no provider " +
			"call was issued")
)

// OpenProviderCall is saga step S5 done properly: it commits DISPATCHING AND the
// provider child record, in one transaction, BEFORE the outbound call.
//
// Committing the child first is AT-7's own argument applied one level down. The
// child used to be written after the provider replied, which meant a crash in the
// window left core knowing the attempt was dispatched and holding no record of
// which provider was contacted or under what request identity — so the finalizer
// had something it must resolve and nothing to query with (AT-26).
//
// A RETRY RESUMES THE EXISTING CHILD AND ITS KEY. This is the reason the method reads the durable state rather than the
// caller's copy.
//
// The earlier version decided "is this the first call?" from the in-memory
// a.State, and minted a new child and a new key whenever that was not ADMITTED.
// Every retry therefore duplicated the interaction: a crash-retry from durable
// DISPATCHING, and a second Dispatch holding the attempt the first one already
// mutated, both called the provider with a NEW request key. The key exists so a
// provider that honours request idempotency cannot bill the generation twice
// (the AZ-6 argument applied to the provider), and minting a fresh one on retry
// throws away exactly that protection — while also recording two children for
// one interaction, which a settlement summing them would double-count.
//
// So: an unresolved child IS the in-flight call, and a non-fallback caller
// resumes it. Appending a second child is a FALLBACK, which the plan must declare
// (ProviderPlan.Fallback) and which is refused while anything is unresolved. The
// database carries the same rule where no writer can route around it: a partial
// unique index permits at most one DISPATCHING child per attempt (migration
// the schema), so duplication is structurally impossible rather than merely unlikely.
//
// THE DURABLE PARENT STATE IS CHECKED, not the caller's copy. Without it the
// method served UNCERTAIN, SETTLING and terminal attempts: AppendProvider locked
// the parent but never looked at it, so a handler holding a stale ADMITTED copy
// of a stranded attempt could open a fresh provider call against a hold the
// finalizer was resolving.
func (c *Coordinator) OpenProviderCall(ctx context.Context, a *billingattempt.Attempt, plan ProviderPlan) (ProviderRequestKey, error) {
	if a == nil {
		return ProviderRequestKey{}, fmt.Errorf("billingadmission: OpenProviderCall needs an attempt")
	}
	if plan.ProviderKey == "" {
		return ProviderRequestKey{}, fmt.Errorf(
			"billingadmission: a provider plan must name its provider, or the child record cannot " +
				"say who was contacted")
	}
	// AT-7 again, and this is the layer that actually owns the promise: the whole
	// value of this method is that its two writes are DURABLE when it returns.
	// Inside an ambient transaction they are not, and the caller — which issues the
	// provider call the moment this returns — has no way to tell.
	if err := c.refuseAmbientTransaction(ctx, "OpenProviderCall",
		"the DISPATCHING transition and the provider child would not be durable when this "+
			"returns, so the outbound call would be issued against writes an outer rollback "+
			"can still take away (AT-7)"); err != nil {
		return ProviderRequestKey{}, err
	}
	pricingVersion := plan.PricingVersion
	if pricingVersion == "" {
		pricingVersion = a.PricingVersion
	}

	// The AZ-29 breaker, checked again HERE and not only at admission.
	//
	// Admission checks the provider the route plan meant to contact first. A
	// FALLBACK is a different provider, and its identity is not knowable until this
	// call — so a route whose primary is fine and whose fallback is mispriced would
	// pass admission and then bleed through the fallback, which is precisely the
	// case the triple's provider component exists to distinguish.
	//
	// IT CARRIES ITS OWN SENTINEL rather than reusing ErrProviderCallNotOpenable,
	// and that is a money fix rather than tidiness. Dispatch treats every refusal in
	// that list as NON-compensable, correctly — each of them means a provider
	// interaction is in flight or has already happened, so releasing the hold would
	// pay for work that was done. This refusal is the opposite: NOTHING has been
	// contacted, so the customer's hold is for a request that will never run, and
	// leaving it for the reaper means it sits reserved for a sweep interval. A
	// distinct sentinel lets Dispatch compensate exactly this one.
	if c.breaker != nil && a.AdmissionKind == billingcontract.AdmissionCreditAuthorized {
		tripped, err := c.breaker.Tripped(ctx, BreakerKey{
			Producer:       string(a.RouteProducer),
			Provider:       plan.ProviderKey,
			PricingVersion: pricingVersion,
		})
		if err != nil {
			return ProviderRequestKey{}, fmt.Errorf("%w: the overage breaker's state could not "+
				"be established for %s on %s at pricing version %s: %v",
				ErrBreakerRefusedProvider, a.RouteProducer, plan.ProviderKey, pricingVersion, err)
		}
		if tripped {
			return ProviderRequestKey{}, fmt.Errorf(
				"%w: the overage circuit breaker is tripped for %s on %s at pricing version %s "+
					"(AZ-29)", ErrBreakerRefusedProvider, a.RouteProducer, plan.ProviderKey,
				pricingVersion)
		}
	}

	var out ProviderRequestKey
	err := c.uow.Within(ctx, func(txCtx context.Context) error {
		durable, err := c.attempts.Get(txCtx, a.ExecutionID)
		if err != nil {
			// Including ErrNotFound: an attempt row that is not there cannot authorise
			// a provider call, and inventing a child for it would be a charge with no
			// admission behind it.
			return fmt.Errorf("open provider call %s: cannot read the durable state: %w",
				a.ExecutionID, err)
		}
		switch durable.State {
		case billingcontract.AttemptAdmitted,
			billingcontract.AttemptDispatching,
			billingcontract.AttemptProviderAccepted:
			// The only states from which a provider interaction may be opened or
			// resumed. UNCERTAIN and SETTLING are the finalizer's — it is resolving the
			// hold from evidence, and a new call would add evidence it has already
			// finished reading. The terminal states have a recorded outcome, and a
			// provider call after one is a charge nothing accounts for.
		default:
			return fmt.Errorf("%w: attempt %s is durably %s (the caller's copy said %s)",
				ErrProviderCallNotOpenable, a.ExecutionID, durable.State, a.State)
		}
		// The caller's copy is refreshed from the row it just read, so a resumed
		// retry annotates against the real state rather than its stale one.
		a.State = durable.State
		a.StaleAfter = durable.StaleAfter
		a.EvidenceWindowUntil = durable.EvidenceWindowUntil

		kids, err := c.providers.ListProviders(txCtx, a.ExecutionID)
		if err != nil {
			return fmt.Errorf("open provider call %s: cannot read the provider children: %w",
				a.ExecutionID, err)
		}
		if inFlight := unresolvedChild(kids); inFlight != nil {
			if plan.Fallback {
				return fmt.Errorf("%w: child %d (%s) has not resolved, so this fallback would be a "+
					"second simultaneous interaction rather than a successor to a finished one",
					ErrProviderCallInFlight, inFlight.ChildSeq, inFlight.ProviderKey)
			}
			// A LIVE CALLER MAY STILL OWN THIS CALL, and only elapsed time can say.
			//
			// Resuming is right for a RETRY — the process that opened the call is gone,
			// and the retry has to present the committed key or the provider bills the
			// generation twice. It is wrong for a DUPLICATE, because two callers issuing
			// the same request concurrently is two real generations at any provider that
			// does not honour request idempotency, and the customer is charged for one.
			// It is also what strands a healthy attempt: both callers then annotate the
			// same child, RecordProviderOutcome requires it to still be DISPATCHING, so
			// the loser's write matches zero rows and Dispatch strands an attempt whose
			// provider answered.
			//
			// The two are indistinguishable from here, exactly as a crashed compensator
			// is indistinguishable from a live admission, and the discriminator is the
			// same one: elapsed time.
			//
			// BUT ELAPSED TIME HAS TO BE CHECKED BY THE WRITE, not by a reader. Comparing
			// the child's age here and then returning its key is a read-then-act: two
			// retriers arriving after the bound both compute "stale" and both proceed,
			// and the schema's unique index cannot stop them because neither APPENDS
			// anything. So the takeover is a conditional update on the child's lease —
			// the same shape as the compensation claim — and the winner's refreshed lease
			// is what the loser's predicate fails against.
			claimed, won, err := c.providers.ClaimStaleProviderCall(txCtx,
				billingattempt.ProviderCallClaim{
					ExecutionID: a.ExecutionID,
					ProviderKey: plan.ProviderKey,
					OwnerID:     c.cfg.CompensationOwnerID,
					Now:         c.clock.Now(),
					// The same bound the first caller was given, so a takeover hands out
					// neither shorter nor longer ownership than the original.
					Lease: c.cfg.ProviderCallResumeAfter,
				})
			if err != nil {
				return fmt.Errorf("open provider call %s: cannot claim the unresolved provider "+
					"call: %w", a.ExecutionID, err)
			}
			if !won {
				// The claim carries every condition, so the reason is worked out from the
				// child already read rather than from a second query.
				switch {
				case inFlight.ProviderKey != plan.ProviderKey:
					return fmt.Errorf("%w: the unresolved interaction is with %q and this plan "+
						"names %q; resuming would call one provider under another's committed "+
						"identity", ErrProviderCallInFlight, inFlight.ProviderKey, plan.ProviderKey)
				case inFlight.RequestKey == nil:
					return fmt.Errorf("%w: child %d carries no request key, so a retry has no "+
						"identity to present and cannot be made safe against double billing",
						ErrProviderCallInFlight, inFlight.ChildSeq)
				default:
					return fmt.Errorf("%w: child %d (%s) is leased until %s and the caller holding "+
						"it may still be waiting on the response; only that caller may issue the "+
						"call", ErrProviderCallInFlight, inFlight.ChildSeq, inFlight.ProviderKey,
						leaseDescription(inFlight.CallLeaseUntil))
				}
			}
			if claimed == nil || claimed.RequestKey == nil {
				// The predicate requires a request key, so this cannot happen against a
				// correct repository — and a nil dereference here would be a panic on the
				// dispatch path rather than a refusal.
				return fmt.Errorf("%w: the claim reported a win but returned no resumable child",
					ErrProviderCallInFlight)
			}
			out = ProviderRequestKey{Key: *claimed.RequestKey, ChildSeq: claimed.ChildSeq}
			c.log.Warn().
				Str("execution_id", a.ExecutionID.String()).
				Int("child_seq", claimed.ChildSeq).
				Dur("child_age", c.clock.Now().Sub(claimed.StartedAt)).
				Msg("took over an abandoned provider call under its committed request key")
			return nil
		}

		// Nothing is in flight, so this call would APPEND. Whether it may depends on
		// whether the attempt has ever opened an interaction — which is a fact about
		// the CHILDREN, not about the state: MarkDispatching moves the attempt without
		// opening a call, so DISPATCHING alone does not mean one was ever issued.
		firstCall := durable.State == billingcontract.AttemptAdmitted
		switch {
		case plan.Fallback && len(kids) == 0:
			return fmt.Errorf("%w: attempt %s has no provider child, so there is no interaction to "+
				"fall back FROM", ErrProviderCallNotOpenable, a.ExecutionID)
		case plan.Fallback && firstCall:
			return fmt.Errorf("%w: attempt %s is still ADMITTED, so a fallback would skip the "+
				"DISPATCHING transition and issue the outbound call with no durable record that "+
				"it was issued (AT-7)", ErrProviderCallNotOpenable, a.ExecutionID)
		case !plan.Fallback && !firstCall && len(kids) == 0:
			// The attempt was moved to DISPATCHING by a caller that has not opened its
			// call yet. Appending here would let a SECOND caller issue the outbound
			// request the winner is entitled to issue — the whole point of making
			// DISPATCHING winner-only. There is no key to resume, so the honest answer
			// is the same one MarkDispatching gives its losers.
			return fmt.Errorf("%w: attempt %s is durably %s with no provider child; the caller "+
				"that applied the transition owns the call", ErrAlreadyDispatching,
				a.ExecutionID, durable.State)
		case !plan.Fallback && !firstCall:
			return fmt.Errorf("%w: attempt %s is durably %s with every child resolved",
				ErrProviderCallResolved, a.ExecutionID, durable.State)
		}

		if firstCall {
			// Only the FIRST call moves the attempt, and only the caller that applies
			// the move may proceed (see MarkDispatching).
			if err := c.markDispatchingTx(txCtx, a); err != nil {
				return err
			}
		}

		// Minted here rather than before the transaction, so a resumed retry mints
		// nothing at all: an id source that advanced on the resume path would leave
		// the impression that a second identity had been created.
		requestKey := c.ids.NewUUID()
		// The opening caller's lease, written WITH the child. A lease added by a
		// second statement would leave a window in which the call was takeable by
		// anyone, which is the window the lease exists to close.
		startedAt := c.clock.Now()
		leaseUntil := startedAt.Add(c.cfg.ProviderCallResumeAfter)
		owner := c.cfg.CompensationOwnerID
		child := &billingattempt.ProviderAttempt{
			ExecutionID:     a.ExecutionID,
			State:           billingattempt.ProviderDispatching,
			RequestKey:      &requestKey,
			ProviderKey:     plan.ProviderKey,
			ProviderModel:   plan.ProviderModel,
			PricingVersion:  pricingVersion,
			PricingSnapshot: plan.PricingSnapshot,
			CallLeaseUntil:  &leaseUntil,
			CallOwner:       &owner,
			// No evidence statement: nothing has been observed yet. Claiming an
			// evidence kind here would let a settlement rest on a figure nobody has
			// (AT-28l), and the DISPATCHING child CHECK refuses a billable one.
			EvidenceKind: billingcontract.EvidenceUnspecified,
			StartedAt:    startedAt,
		}
		if err := child.Validate(); err != nil {
			return fmt.Errorf("provider child record: %w", err)
		}
		seq, err := c.providers.AppendProvider(txCtx, child)
		if err != nil {
			return fmt.Errorf("append provider child: %w", err)
		}
		out = ProviderRequestKey{Key: requestKey, ChildSeq: seq}
		return nil
	})
	if err != nil {
		return ProviderRequestKey{}, err
	}
	return out, nil
}

// leaseDescription renders a call lease for a refusal message. A nil lease is
// reported as such rather than as a zero time: "no lease was ever declared" and
// "the lease expired at the epoch" are different facts, and the first is the one
// that says a writer skipped the field.
func leaseDescription(until *time.Time) string {
	if until == nil {
		return "(no lease recorded)"
	}
	return until.UTC().Format(time.RFC3339Nano)
}

// unresolvedChild returns the attempt's in-flight provider interaction, or nil.
//
// At most one can exist — the schema makes that a partial unique index —
// so the first match is the answer rather than an arbitrary one.
func unresolvedChild(kids []billingattempt.ProviderAttempt) *billingattempt.ProviderAttempt {
	for i := range kids {
		if kids[i].State == billingattempt.ProviderDispatching {
			return &kids[i]
		}
	}
	return nil
}

// markDispatchingTx is MarkDispatching's body, without its own transaction, so
// OpenProviderCall can commit it together with the child.
func (c *Coordinator) markDispatchingTx(ctx context.Context, a *billingattempt.Attempt) error {
	now := c.clock.Now()
	staleAfter := now.Add(c.cfg.MaxRequestDuration + c.cfg.ClockSkewAllowance)
	evidenceUntil := now.Add(c.cfg.EvidenceWindow)

	outcome, err := c.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID:                a.ExecutionID,
		From:                       []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:                         billingcontract.AttemptDispatching,
		StaleAfter:                 &staleAfter,
		EvidenceWindowUntil:        &evidenceUntil,
		RequireNoCompensationClaim: true,
	})
	if err != nil {
		return err
	}
	if outcome != billingattempt.OutcomeApplied {
		return ErrAlreadyDispatching
	}
	a.State = billingcontract.AttemptDispatching
	a.StaleAfter = &staleAfter
	a.EvidenceWindowUntil = &evidenceUntil
	return nil
}

// MarkProviderAccepted is saga step S7: the provider accepted, so its own request
// id (or first-byte evidence) is recorded on the child that was already
// committed, and the attempt advances.
//
// It ANNOTATES rather than appends. The child exists from OpenProviderCall, which
// is what makes a crash between the call and this write recoverable.
func (c *Coordinator) MarkProviderAccepted(
	ctx context.Context,
	a *billingattempt.Attempt,
	key ProviderRequestKey,
	contact ProviderContact,
) error {
	if a == nil {
		return fmt.Errorf("billingadmission: MarkProviderAccepted needs an attempt")
	}
	at := c.clock.Now()

	return c.uow.Within(ctx, func(txCtx context.Context) error {
		// Idempotent: a fallback's second acceptance finds the attempt already
		// PROVIDER_ACCEPTED, which is fine — the value here is the child annotation.
		if _, err := c.attempts.Apply(txCtx, billingattempt.Transition{
			ExecutionID:            a.ExecutionID,
			From:                   []billingcontract.AttemptState{billingcontract.AttemptDispatching},
			To:                     billingcontract.AttemptProviderAccepted,
			ProviderFirstContactAt: &at,
		}); err != nil {
			return err
		}
		if err := c.providers.RecordProviderOutcome(txCtx, billingattempt.ProviderOutcome{
			ExecutionID:       a.ExecutionID,
			ChildSeq:          key.ChildSeq,
			State:             billingattempt.ProviderAccepted,
			ProviderRequestID: contact.RequestID,
			At:                at,
		}); err != nil {
			return fmt.Errorf("record provider acceptance: %w", err)
		}
		if a.State != billingcontract.AttemptProviderAccepted {
			a.State = billingcontract.AttemptProviderAccepted
			a.ProviderFirstContactAt = &at
		}
		return nil
	})
}

// CloseProviderCallFailed marks a child FAILED after a call that never got an
// acceptance.
//
// The row is kept, not deleted: AT-14 makes a failed provider's cost platform
// loss rather than nothing, so the record is the evidence of what the platform
// absorbed. It also leaves the finalizer able to tell "this provider was tried
// and failed" from "this provider was never tried".
func (c *Coordinator) CloseProviderCallFailed(
	ctx context.Context,
	a *billingattempt.Attempt,
	key ProviderRequestKey,
	cause error,
) error {
	if a == nil {
		return nil
	}
	reason := ""
	if cause != nil {
		reason = cause.Error()
	}
	return c.providers.RecordProviderOutcome(ctx, billingattempt.ProviderOutcome{
		ExecutionID: a.ExecutionID,
		ChildSeq:    key.ChildSeq,
		State:       billingattempt.ProviderFailed,
		Outcome:     truncateOutcome(reason),
		At:          c.clock.Now(),
	})
}

// maxOutcomeBytes bounds what goes into the child's outcome column, which is
// varchar(32) in the schema.
const maxOutcomeBytes = 32

func truncateOutcome(s string) string {
	if len(s) <= maxOutcomeBytes {
		return s
	}
	return s[:maxOutcomeBytes]
}

// AbandonBeforeDispatch is the compensation a handler calls when it decides,
// AFTER admission, not to contact the provider — a local policy rejection, a
// model deny-list, a validation failure found late.
//
// It is only legal before DISPATCHING. Past that point AT-8 leaves no path to
// CANCELLED at all, and the caller must use StrandAfterDispatch instead.
func (c *Coordinator) AbandonBeforeDispatch(ctx context.Context, a *billingattempt.Attempt, limit LimitReservation, reason string) error {
	if a == nil {
		return nil
	}
	if a.State.IsTerminal() {
		// A terminal attempt has already been compensated or settled. Cancelling
		// again would, for a SETTLED one, try to release a hold whose resolution is
		// already recorded.
		return fmt.Errorf("billingadmission: attempt %s is %s (terminal) and needs no "+
			"compensation (AT-I1)", a.ExecutionID, a.State)
	}
	if a.ProviderContactPossible() {
		return fmt.Errorf("billingadmission: attempt %s is at %s, where non-contact is not "+
			"provable; AT-8 gives no path to CANCELLED and the hold must be stranded instead",
			a.ExecutionID, a.State)
	}
	return c.compensateErr(ctx, a, limit, reason)
}

// StrandAfterDispatch is the post-dispatch compensation (crash points K4, K5,
// K15): the hold is deliberately RETAINED and the attempt becomes UNCERTAIN for
// the finalizer to resolve against evidence.
//
// It never releases. A client-side connection error proves that THIS PROCESS saw
// no response; it does not prove that no byte reached the provider, and
// TLS-established-then-reset, balancer-accepted-then-dropped and
// read-timeout-after-write all look identical from here (AT-8).
func (c *Coordinator) StrandAfterDispatch(ctx context.Context, a *billingattempt.Attempt, reason string) error {
	if a == nil {
		return nil
	}
	// The Strand is an external call and the UNCERTAIN transition that carries its
	// obligation is a local write. Inside an ambient transaction the alarm would be
	// raised on the billing side and an outer rollback would then discard the local
	// record of it — leaving a STRANDED hold that core's own row says nothing about.
	if err := c.refuseAmbientTransaction(ctx, "StrandAfterDispatch",
		"billing would raise the alarm and an outer rollback would discard the UNCERTAIN "+
			"transition that records the obligation, leaving a stranded hold core cannot see"); err != nil {
		return err
	}
	// Terminal states are checked FIRST, and separately from the contact check.
	//
	// ProviderContactPossible() is true for SETTLED and CANCELLED — correctly, since
	// both are past the dispatch boundary — so a contact check alone would let a
	// settled attempt through. Stranding one would send a Strand for money that has
	// already been resolved: harmless on the billing side (the protocol answers with
	// the stored result) but it would raise an alarm on a closed record, and the
	// local transition would then fail against the terminal-state trigger, turning a
	// caller's real error into a confusing constraint violation.
	//
	// No caller can reach this today — Dispatch only strands a DISPATCHING attempt
	// and the reaper's query excludes terminal rows — which is exactly why the guard
	// belongs here rather than in each caller.
	if a.State.IsTerminal() {
		return fmt.Errorf("billingadmission: attempt %s is %s (terminal); its outcome is already "+
			"recorded and stranding it would alarm on a closed record (AT-I1)",
			a.ExecutionID, a.State)
	}
	if !a.ProviderContactPossible() {
		return fmt.Errorf("billingadmission: attempt %s is at %s, where non-contact IS provable; "+
			"stranding it would retain a hold that should be cancelled", a.ExecutionID, a.State)
	}
	// strandPending records whether billing acknowledged. It is committed WITH the
	// UNCERTAIN transition, because a failure that is only logged is a failure
	// that is forgotten: once the row is UNCERTAIN the reaper's recovery for it is
	// "finalize", never "strand again", so billing would keep an ACTIVE
	// authorization with none of the alarm AZ-1 requires and nothing would ever
	// tell it otherwise.
	strandPending := false
	if a.HoldsAuthorization() {
		if err := c.billing.Strand(ctx, StrandRequest{
			ChargeEventID:  *a.ChargeEventID,
			Reason:         reason,
			OperationEpoch: a.CreatedAt,
			OpID:           c.ids.NewUUID(),
		}); err != nil {
			// The attempt still becomes UNCERTAIN: the alarm on the billing side is
			// desirable but the local truth is what recovery reads, and leaving the
			// row at DISPATCHING would hide it from the operator queue. The
			// obligation travels with it so the reaper retries.
			strandPending = true
			c.log.Warn().Err(err).
				Str("execution_id", a.ExecutionID.String()).
				Msg("strand call failed; marking the attempt UNCERTAIN with the strand obligation " +
					"recorded for retry")
		}
	}
	from := []billingcontract.AttemptState{
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted,
		billingcontract.AttemptSettling,
	}
	next := c.clock.Now().Add(c.backoff(a.CompensationAttempts))
	transition := billingattempt.Transition{
		ExecutionID:      a.ExecutionID,
		From:             from,
		To:               billingcontract.AttemptUncertain,
		LastError:        reason,
		SetStrandPending: strandPending,
	}
	if strandPending {
		// Schedule the retry on the same backoff the compensation uses.
		transition.CompensationNextAt = &next
	}
	if _, err := c.attempts.Apply(ctx, transition); err != nil {
		return err
	}
	a.State = billingcontract.AttemptUncertain
	a.StrandPending = strandPending
	return nil
}

// RetryStrand re-sends a Strand that billing never acknowledged, and clears the
// obligation when it does.
//
// It exists because the local UNCERTAIN transition and the billing-side alarm are
// two different facts, and the first succeeding does not make the second true. An
// UNCERTAIN attempt whose Strand never landed is a hold billing still believes is
// ordinary ACTIVE — no alarm, no operator queue entry, nothing to distinguish it
// from a healthy reservation.
func (c *Coordinator) RetryStrand(ctx context.Context, a *billingattempt.Attempt) error {
	if a == nil || !a.StrandPending {
		return nil
	}
	if !a.HoldsAuthorization() {
		// Terminal, or never credit-authorized: there is nothing to alarm about, so
		// discharge the obligation rather than retry it forever.
		if err := c.attempts.DischargeStrandObligation(ctx, a.ExecutionID); err != nil {
			return err
		}
		a.StrandPending = false
		return nil
	}
	if err := c.billing.Strand(ctx, StrandRequest{
		ChargeEventID:  *a.ChargeEventID,
		Reason:         "retrying an unacknowledged strand",
		OperationEpoch: a.CreatedAt,
		OpID:           c.ids.NewUUID(),
	}); err != nil {
		next := c.clock.Now().Add(c.backoff(a.CompensationAttempts))
		if recErr := c.attempts.RecordCompensationFailure(
			ctx, a.ExecutionID, fmt.Sprintf("strand retry failed: %v", err), next); recErr != nil {
			return errors.Join(err, recErr)
		}
		return err
	}
	if err := c.attempts.DischargeStrandObligation(ctx, a.ExecutionID); err != nil {
		return err
	}
	a.StrandPending = false
	return nil
}

// compensate is the pre-dispatch compensation, logging rather than returning the
// error. Used on the Admit paths, where the caller's answer is already decided
// and a failed compensation must not replace the refusal the client needs.
func (c *Coordinator) compensate(ctx context.Context, a *billingattempt.Attempt, limit LimitReservation, reason string) {
	if err := c.compensateErr(ctx, a, limit, reason); err != nil {
		c.log.Error().Err(err).
			Str("execution_id", a.ExecutionID.String()).
			Str("reason", reason).
			Msg("compensation incomplete; the attempt is left non-terminal for the reaper")
	}
}

// compensateErr performs the compensation lattice for a pre-dispatch attempt.
//
// ORDER AND FAILURE HANDLING ARE THE POINT.
//
// The billing Cancel goes first because it is the one that releases customer
// money, and it is unconditional for a CREDIT_AUTHORIZED attempt regardless of
// whether the Authorize is known to have landed: over an absent row it
// tombstones (AZ-7), over ACTIVE it releases, over a terminal row it returns
// the stored result. That totality is what makes crash point K2 — "sent, outcome
// unknown" — compensable with a single call.
//
// CANCELLED is written ONLY if both compensations succeeded. CANCELLED asserts
// "compensated; no provider work is attributed" (AT-8), so writing it while a
// hold may still be live would be a false statement — and worse, a terminal one
// that stops the reaper looking again. On failure the row keeps its
// pre-admission state, records the reason, and gets a backoff.
//
// THE ATTEMPT IS CLAIMED BEFORE ANYTHING EXTERNAL HAPPENS, and that claim is the
// serialisation point, not a bookkeeping nicety. Earlier only the reaper claimed, and every synchronous compensation path — a
// refused Authorize, a failed admitted-state write, AbandonBeforeDispatch — read
// the state and then called billing. So:
//
//	compensator: reads ADMITTED
//	compensator: Cancel -> the customer's hold is RELEASED
//	dispatcher:  wins ADMITTED -> DISPATCHING
//	dispatcher:  calls the provider          <-- served with nothing reserved
//	compensator: CANCELLED matches zero rows and gives up
//
// No ordering of the compensator's OWN steps fixes it: releasing last would write
// CANCELLED while the hold was live, which AT-8 makes a false terminal statement.
// The claim is what the two workers were missing, and because it is a conditional
// UPDATE on the same row as the dispatch transition, Postgres serialises them and
// exactly one wins. Claim first and the dispatcher is refused; dispatch first and
// the claim finds the state moved and takes the AT-8 branch below.
//
// The claim also supplies the DURABLE STATE, which is load-bearing rather than
// defensive. The caller hands in an *Attempt whose in-memory State can be STALE:
// Dispatch holds one that says ADMITTED and compensates when the DISPATCHING
// write fails, but the reason it failed may be that the row has already moved on.
// Cancelling on the strength of the stale copy would release a hold for a request
// that may have reached the provider — the exact money leak AT-8 removes the
// DISPATCHING->CANCELLED edge to prevent.
//
// The concrete sequence that reaches it: a caller invokes Dispatch twice (a retry
// loop in a handler). The first call strands the attempt to UNCERTAIN; the second
// finds the transition refused, compensates against its stale ADMITTED copy, and
// releases a hold the finalizer is still supposed to resolve from evidence.
func (c *Coordinator) compensateErr(ctx context.Context, a *billingattempt.Attempt, limit LimitReservation, reason string) error {
	// The claim below MUST be committed before the Cancel goes out, so an ambient
	// transaction would defeat the one thing this function relies on. Checked here
	// as well as at the public entry points because this is where the ordering
	// promise actually lives.
	if err := c.refuseAmbientTransaction(ctx, "compensation",
		"the compensation claim would not be committed before the external Cancel, so a "+
			"dispatcher could still win ADMITTED -> DISPATCHING after the hold was released"); err != nil {
		return err
	}

	claimedFrom := a.State
	durable, claimed, err := c.attempts.ClaimOneForCompensation(ctx, a.ExecutionID,
		billingattempt.AttemptClaim{
			OwnerID: c.cfg.CompensationOwnerID,
			Now:     c.clock.Now(),
			Lease:   c.cfg.CompensationClaimLease,
		})
	switch {
	case errors.Is(err, billingattempt.ErrNotFound):
		// The opening transaction never committed (K0): no row, and therefore no
		// charge_event_id was ever durable to authorize against. Nothing to do.
		return nil
	case err != nil:
		// Without the durable state there is no safe action: cancelling might
		// release a served request's hold, and doing nothing might orphan one. The
		// reaper retries from the row, so deferring is the answer.
		return fmt.Errorf("compensate %s: cannot claim the attempt or read its durable state: %w",
			a.ExecutionID, err)
	}

	if durable == nil {
		// A repository that reports neither a claim, nor an error, nor a row has told
		// us nothing, and nothing is not a state to compensate from. DEFER: without the
		// durable state, cancelling might release a served request's hold and doing
		// nothing might orphan one, so the only honest answer is to leave it for the
		// reaper — the same answer an unreadable row gets.
		return fmt.Errorf("compensate %s: the repository returned neither a claim nor a "+
			"durable row, so there is no state to decide from", a.ExecutionID)
	}
	if !claimed {
		// The claim's predicate is exactly the pre-dispatch states, so a refusal means
		// the row is not one of them.
		a.State = durable.State
		switch {
		case durable.State.IsTerminal():
			// Already compensated or already settled. Either way there is nothing owed,
			// and a second Cancel over a settled attempt would be a release against a
			// recorded resolution.
			return nil
		case durable.State.ProviderContactPossible():
			// AT-8: past DISPATCHING there is no cancellation path at all. The hold must
			// be stranded and resolved from evidence, which is StrandAfterDispatch's
			// job, not this one's. Reaching here having LOST the race to a dispatcher is
			// the interleaving described above, answered correctly: nothing external was
			// done.
			return fmt.Errorf("billingadmission: attempt %s is durably at %s; AT-8 gives no "+
				"cancellation path past DISPATCHING, so the hold must be stranded rather than "+
				"released (the in-memory copy said %s)", a.ExecutionID, durable.State, claimedFrom)
		default:
			// Pre-dispatch and NOT claimed is not a state the predicate can produce, so
			// the repository and this function disagree about what is claimable. Refusing
			// is the only safe answer: proceeding would run the cancels without the claim
			// that makes them safe, which is the whole defect this path exists to fix.
			return fmt.Errorf("billingadmission: attempt %s is durably at %s, which the "+
				"compensation claim should have granted; refusing to cancel without a claim",
				a.ExecutionID, durable.State)
		}
	}

	// The claim is committed. From here on, decide from the DURABLE row — and no
	// dispatcher can win this attempt any more, whatever happens below.
	a.State = durable.State
	var problems []error

	if durable.HoldsAuthorization() {
		if err := c.billing.Cancel(ctx, CancelRequest{
			ChargeEventID: *durable.ChargeEventID,
			Reason:        reason,
			// The proof is STRUCTURAL, not evidential: this attempt never reached
			// DISPATCHING, so the outbound call was never issued (AT-8).
			NonContactProof: fmt.Sprintf("attempt never left %s; the provider call was never issued", a.State),
			OperationEpoch:  durable.CreatedAt,
			OpID:            c.ids.NewUUID(),
		}); err != nil {
			problems = append(problems, fmt.Errorf("cancel authorization: %w", err))
		}
	}

	groupID := limit.GroupID
	if groupID == nil {
		groupID = durable.UsageLimitReservationGroupID
	}
	if groupID != nil && *groupID != "" {
		if err := c.limits.Cancel(ctx, *groupID); err != nil {
			problems = append(problems, fmt.Errorf("cancel usage-limit reservation: %w", err))
		}
	}

	if len(problems) > 0 {
		err := errors.Join(problems...)
		next := c.clock.Now().Add(c.backoff(durable.CompensationAttempts))
		if recErr := c.attempts.RecordCompensationFailure(ctx, a.ExecutionID, err.Error(), next); recErr != nil {
			return errors.Join(err, recErr)
		}
		return err
	}

	if _, err := c.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From: []billingcontract.AttemptState{
			billingcontract.AttemptCreated,
			billingcontract.AttemptLimitReserved,
			billingcontract.AttemptAdmitted,
		},
		To:                billingcontract.AttemptCancelled,
		LastError:         reason,
		ClearCompensation: true,
	}); err != nil {
		return fmt.Errorf("mark cancelled: %w", err)
	}
	a.State = billingcontract.AttemptCancelled
	return nil
}

// backoff doubles from the base up to the cap. It is deterministic because the
// schedule is stored on the row: a worker computing a random delay would produce
// a next_attempt_at another worker cannot reason about.
func (c *Coordinator) backoff(attempts int) time.Duration {
	d := c.cfg.CompensationBackoffBase
	for i := 0; i < attempts && d < c.cfg.CompensationBackoffMax; i++ {
		d *= 2
	}
	if d > c.cfg.CompensationBackoffMax {
		d = c.cfg.CompensationBackoffMax
	}
	return d
}
