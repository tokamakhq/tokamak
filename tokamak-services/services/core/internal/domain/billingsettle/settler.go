package billingsettle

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
)

// ── The settle transaction (ADR-0002 §4) ────────────────────────────────────
//
// AT-16 removes the fire-and-forget usage write from the billable path, and
// AT-17 makes what replaces it ONE core transaction that atomically writes:
//
//	state = SETTLED
//	the settlement resolution and its four money fields
//	the token_usage row keyed on execution_id
//	the usage-limit finalize
//	the outbox append
//
// "No partial settlement is observable" is the whole requirement, and every
// piece of it is a different failure if it lands alone: a SETTLED attempt with no
// resolution is a charge nobody can reconstruct; a resolution with no envelope is
// a hold that never resolves; an envelope with no usage row is a charge the
// customer cannot see; a usage row with no finalize leaves a quota reserved until
// the window rolls.
//
// # Why the fence predicate is on the FIRST write
//
// AT-19a requires the whole commit to be guarded by
// `AND settlement_fence_token = :held`. The transition is the first statement, so
// a worker whose lease was stolen matches zero rows there and the transaction
// aborts before it has written anything — which is what makes "a fenced-out
// worker produces NO envelope" structural rather than a property of what happens
// to be rolled back. That in turn is what makes ADR-0001 §11 row 32 (a
// lower-fenced capture arriving first and winning) unreachable rather than merely
// detected: there is nothing in flight for the loser to win with.
//
// The LIVE HANDLER holds the fence implicitly at whatever token the attempt
// carries — 0 when nothing has ever claimed it — so it passes that value, and the
// same predicate excludes it once a finalizer has claimed a higher one. One
// mechanism, one predicate, no special case for "the ordinary path". The token is
// RAISED in that same statement, because AT-19 requires a positive token on every
// envelope and the raise plus the predicate together are a compare-and-set with
// no window between them.

// ErrAlreadySettled means the attempt already carries a resolution.
//
// It is a sentinel because it is an ORDINARY outcome rather than a failure: the
// handler and the finalizer can both reach a settled attempt (the handler
// finished while the finalizer was mid-claim, or a retry re-entered), and AT-38
// makes the stored resolution the answer. The caller returns the stored result
// instead of settling twice.
var ErrAlreadySettled = errors.New(
	"billingsettle: the attempt already carries a settlement resolution; AT-18 permits exactly " +
		"one and AT-38 makes it immutable")

// ErrFencedOut means this worker no longer holds the settlement fence.
//
// The caller MUST abort without retrying under its old token (AT-24). Retrying
// would be a second writer racing the one that took the lease, which is the case
// the fence exists to make impossible rather than unlikely.
var ErrFencedOut = errors.New(
	"billingsettle: the settlement fence was taken by a higher token, so this worker writes " +
		"nothing and produces no envelope (AT-19a, AT-24)")

// SettleRequest is one settlement.
type SettleRequest struct {
	// Attempt is the row as the caller holds it. Its SettlementFenceToken is the
	// token the conditional write is guarded on.
	Attempt *billingattempt.Attempt

	// Outcome is the AT-39 row the caller observed. It is the caller's to decide
	// because only the caller watched the request happen — the attempt state says
	// how far the machine got, not what the provider did.
	Outcome Outcome

	// Observed is what the provider reported, rated at the attempt's OWN pricing
	// snapshot (AT-40: the version frozen at admission), never at the current
	// catalog.
	Observed Observed

	// ServingProvider is the provider whose evidence justifies the charge. It is
	// what the AZ-29 breaker is keyed on, so a mispriced FALLBACK trips the
	// fallback's triple rather than the primary's healthy one. The attempt itself
	// cannot supply it: AT-13 puts providers on CHILD records precisely because a
	// fallback means an attempt has more than one.
	ServingProvider string

	// ServingPricingVersion is the pricing version the RATING was computed at.
	// Empty means the attempt's own, which is the ordinary case.
	//
	// It exists for the same reason ServingProvider does, and it has to travel with
	// it. AT-13 gives a FALLBACK child its own pricing version precisely because a
	// fallback provider is priced differently, so a settlement that rated the
	// observed usage at the fallback's lines and then keyed the AZ-29 breaker on the
	// PARENT's version would trip a triple the mispricing has nothing to do with —
	// taking a healthy route offline while the dear one keeps serving. The two
	// fields are the serving interaction's identity, and splitting them would let a
	// caller supply half of it.
	ServingPricingVersion string

	// Usage is the analytics row to write. The settler OVERRIDES its cost with the
	// customer charge (AT-30: `usage.cost` exposes customer_charge and nothing
	// else) and its execution id with the attempt's, so a caller cannot attribute
	// a charge to another generation.
	Usage UsageRow

	// FailedInteractions are the provider calls that did NOT serve this request but
	// were evidenced to have cost something (AT-14).
	//
	// THEY DO NOT AFFECT THE CUSTOMER'S CHARGE, and they cannot: ADR-0001's
	// resolution carries ONE rated figure, and AT-28 ties every other money field to
	// it, so a second interaction's cost has nowhere on the wire to go. What they DO
	// affect is the AZ-29 breaker, and that is a core-owned safety control rather
	// than a ledger entry — a route whose primary provider keeps failing after doing
	// work above the hold is a route that should stop serving, and leaving it armed
	// only for the SERVING provider means a repeatedly-failing primary accumulates
	// unbounded platform loss with nothing to trip.
	//
	// The trip is derived from `billing_attempt_providers`, which is already the
	// authoritative record, and the breaker's own state is keyed on the triple rather
	// than on the attempt — so this is a projection of a fact the system holds, not a
	// second set of books.
	FailedInteractions []FailedInteraction

	// ReleaseReasonHint lets a caller name WHY a release happened when the outcome
	// alone does not say (which moderation rule fired, which local policy
	// refused). Empty takes the policy row's own wording.
	ReleaseReasonHint string

	Now time.Time
}

// pricingVersion is the version this settlement's figures were computed at.
//
// The attempt's own is the fallback rather than the primary answer, because that
// is the direction that fails safe: a caller that forgets to name the serving
// version gets the version the ceiling was frozen at, which is what the ordinary
// single-provider request rated against anyway.
func (r SettleRequest) pricingVersion(a *billingattempt.Attempt) string {
	if v := r.ServingPricingVersion; v != "" {
		return v
	}
	return a.PricingVersion
}

// FailedInteraction is one provider call that cost something and served nothing.
//
// It carries its OWN provider and pricing version, because AT-13 gives each child
// its own and the breaker is keyed on the triple that was mispriced — attributing a
// failed primary's overage to the fallback that rescued the request would take the
// healthy route offline and leave the broken one serving.
type FailedInteraction struct {
	// ChildSeq names WHICH interaction this was. The breaker itself is keyed on the
	// (route, provider, pricing_version) triple and is idempotent on it — a second
	// trip of the same triple is the same state — so this is not an idempotency key
	// and must not be read as one. It is here so the trip's reason, and the error if
	// it cannot be recorded, name the interaction an operator has to go and look at.
	ChildSeq int

	ProviderKey    string
	PricingVersion string
	RatedActual    decimal.Decimal
}

// Observed is the provider-reported usage a settlement is rated from.
type Observed struct {
	// RatedActualKnown is AT-28l's presence flag, and it is the most consequential
	// boolean here: with it false, no CAPTURE is lawful at all, because AT-39's
	// default rule requires durable evidence attributable to the serving provider
	// before a customer may be charged.
	RatedActualKnown bool

	// EvidenceKind is what was actually observed, cross-checked against
	// RatedActualKnown and the loss classification (AT-28l). AT-26 requires a
	// FALLBACK to be recorded, which is why this is what the caller used rather
	// than what it hoped for.
	EvidenceKind billingcontract.EvidenceKind

	// RatedActual is the observed usage priced at the attempt's pricing_version.
	RatedActual decimal.Decimal

	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	// CacheWrite1hTokens is the one-hour part of CacheWriteTokens, a subset.
	CacheWrite1hTokens int

	// Images and WebSearches are the whole-unit counts that HAPPENED, for the
	// catalogs that price them. They travelled as far as the rating call and
	// stopped there, so a settled image request looked, from here, like a charge
	// with no usage behind it — which is exactly the shape the
	// charge-without-usage detector (metrics.go) exists to page on. Carrying them
	// is what lets that detector tell "priced per image" from "the token figures
	// were lost".
	Images      int64
	WebSearches int64

	// The voice token classes (audio and image, on top of the text figures
	// above, which a realtime report keeps text-only) and a transcription's
	// billed seconds. The row's token columns carry text plus voice, so a
	// realtime row reads as the whole turn.
	VoiceInputTokens     int
	VoiceCacheReadTokens int
	VoiceOutputTokens    int
	AudioInputSeconds    int64
}

// UsageRow is the token_usage insert, expressed as what the settler needs rather
// than as the analytics package's own type.
//
// It is a domain struct rather than usagetracking.UsageEvent because R1 keeps
// this package free of the analytics layer's dependencies, and because the two
// fields that matter for money — the execution id and the cost — are set by the
// settler and not by the caller. Handing the caller's own event through would
// invite a caller to set them.
type UsageRow struct {
	RunID *string

	CostBasis       string
	PricingVersion  *string
	RoutingDecision *string

	UserID         uint
	OrganizationID *uint
	ConversationID *string
	Model          string
	Provider       string
	RoutingTarget  string
	Source         string
	Stream         bool
	UserAgent      *string
	ClientName     *string
	// Request dimensions survive settlement just as they do analytics ingestion.
	TeamID   *uint
	APIKeyID *string
	// AgentType / AgentID / AgentRevision: the key's manual agent
	// classification as admitted. Carried for the same reason as
	// WorkloadClass — the gated row must not lose a column the bypassed row
	// carries.
	AgentType          *string
	AgentID            *string
	AgentRevision      *int
	DurationMS         *int
	TimeToFirstTokenMS *int
	Status             *int
	UpstreamStatus     *int
	ErrorClass         string
	UsageReported      *bool
	FinishReason       string

	// ProviderCostUSD is the cost to serve — what the provider charged for the
	// tokens, as the PRODUCER priced it from the admitted provider model's catalog
	// lines. Carried, not recomputed: the settlement has no pricing of its
	// own, and a gated row that dropped it read as "$0 provider cost, 100% margin"
	// while the bypassed row carried the figure. Nil when the model had no line.
	ProviderCostUSD *decimal.Decimal

	// ProjectID and RequestID are the analytics correlation values the pre-billing
	// recorder already wrote, carried through so making the tail synchronous does
	// not silently drop columns a support query reads.
	//
	// RequestID is the caller's or the producer's own NON-unique correlation value
	// (A0 EX-5): the Responses producer puts its public response id here. It is
	// never the money key — the execution id is (EX-3) — which is why it travels as
	// an opaque string the settlement has no opinion about.
	ProjectID *string
	RequestID *string

	// WorkloadClass is the caller-declared class of work, carried so
	// the gated write agrees with the bypassed one — the row must not lose a
	// column because the write moved into the settlement.
	WorkloadClass *string

	// LaunchID, ClientSessionID and UpstreamRequestID are the client-attached
	// join labels: the `tokamak launch` process id, the agent's own
	// session id and the request id the client saw on the response. Insights
	// links client telemetry to this row by them, so a settled row that dropped
	// them could only ever be linked by time window. Labels only — the settlement
	// reads none of them, and none is a money, pricing or quota input.
	LaunchID          *string
	ClientSessionID   *string
	UpstreamRequestID *string
	// Tags are the caller X-Tokamak-Tag labels; labels only.
	Tags []string

	// The token figures as the PRODUCER recorded them — the provider's raw report.
	// The settler replaces them with the rated figures when it has a rated figure
	// and keeps them when it does not (a refused or absent report), so the row
	// never says "zero" about a provider that said something.
	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	// CacheWrite1hTokens is the one-hour part of CacheWriteTokens, written to
	// token_usage.cache_creation_1h_tokens.
	CacheWrite1hTokens int

	// ExecutionID and Cost are OVERWRITTEN by the settler. They are on the struct
	// so the type is complete for the infra adapter that writes it.
	ExecutionID uuid.UUID
	Cost        decimal.Decimal

	// LimitGroupID is the usage-limit reservation to finalize. It is taken from the
	// ATTEMPT rather than from the caller, for the same reason as the two above.
	LimitGroupID *string

	// CredentialSource and PoolCredentialID say which secret served the request
	// (domain/credentialsource): "provider_key" or "pool", plus the Claude Pool
	// row when pooled. Nil means the producer did not say, which reads as the
	// provider key. Carried for the same reason as ProjectID/RequestID: moving the
	// write into the settlement must not change what the row CONTAINS.
	CredentialSource *string
	PoolCredentialID *int64
}

// Resolution is the AT-18 record, in production precision.
type Resolution struct {
	ExecutionID   uuid.UUID
	ChargeEventID *uuid.UUID

	Kind  billingcontract.SettlementResolution
	Money Money

	ReleaseReason           string
	Currency                string
	PricingVersion          string
	SettlementPolicyVersion string

	FenceToken     int64
	OperationEpoch time.Time
	OccurredAt     time.Time
	CreatedAt      time.Time
}

// Observation is the SHADOW/FREE counterfactual (AT-4).
type Observation struct {
	ExecutionID      uuid.UUID
	BillingSubjectID string
	AdmissionKind    billingcontract.AdmissionKind
	RouteProducer    string
	ProviderKey      string

	RatedActualKnown bool
	RatedActual      decimal.Decimal
	// WouldHaveCharged is what a CREDIT_AUTHORIZED attempt with this evidence
	// would have been debited. It is the number the plan §9 soak compares against,
	// and it has nowhere else to live: the resolution row is CHECK-constrained to a
	// zero charge for a shadow observation, which is correct and is the point.
	WouldHaveCharged decimal.Decimal

	Currency                string
	PricingVersion          string
	SettlementPolicyVersion string
	ObservedAt              time.Time
}

// SettleResult is what the settlement committed.
type SettleResult struct {
	// Stored is true when the answer came from an ALREADY-SETTLED attempt rather
	// than from this call. It is the idempotent success case: a handler that
	// retried, or a handler that finished after a finalizer had already resolved
	// the attempt.
	Stored bool

	Resolution Resolution
	// Queued is true when an envelope was appended, i.e. the attempt was billable.
	Queued bool

	// FailedTrips are the AZ-29 trips this settlement recorded as owed by provider
	// interactions that did NOT serve the request (AT-14). They are committed with the
	// settlement and discharged by the finalizer's drain — see BreakerWork.
	FailedTrips []PendingTrip

	Obligations Obligations
}

// Deps is the settler's dependency set.
type Deps struct {
	Evidence     SettlementEvidence
	Attempts     billingattempt.Repository
	UOW          billingattempt.UnitOfWork
	Resolutions  Resolutions
	Observations Observations
	Usage        UsageWriter
	Limits       LimitFinalizer
	Outbox       Outbox
	Breaker      BreakerTripper
	BreakerWork  BreakerWork
	Clock        Clock
}

// Settler commits settlements.
type Settler struct {
	deps Deps
	log  zerolog.Logger
}

// NewSettler wires the settler.
func NewSettler(deps Deps, log zerolog.Logger) *Settler {
	return &Settler{deps: deps, log: log.With().Str("component", "billing-settler").Logger()}
}

// Settle commits one settlement in one transaction.
//
// It contacts no peer, so nothing here is held open across a network call
// (AT-31), and the resolution reaches billing through the outbox rather than from
// inside the transaction that decided it.
func (s *Settler) Settle(ctx context.Context, req SettleRequest) (SettleResult, error) {
	if req.Attempt == nil {
		return SettleResult{}, fmt.Errorf("billingsettle: Settle needs an attempt")
	}
	a := req.Attempt
	if !req.Outcome.Valid() {
		return SettleResult{}, fmt.Errorf(
			"billingsettle: %q is not a settlement outcome this build knows; a settlement whose "+
				"outcome nobody classified is unmetered spend (AT-39, AT-41)", req.Outcome)
	}
	if req.Now.IsZero() {
		req.Now = s.deps.Clock.Now()
	}

	// PostgreSQL timestamps retain microseconds. Store and send the same instant.
	req.Now = req.Now.UTC().Truncate(time.Microsecond)

	// THE POLICY THE ATTEMPT NAMES, not the current one. AT-40: changing the
	// matrix MUST NOT retroactively re-rate an attempt admitted under an earlier
	// version, so an attempt naming a version this build does not carry is refused
	// rather than settled under today's rules.
	policy, err := PolicyFor(PolicyVersion(a.SettlementPolicyVersion))
	if err != nil {
		return SettleResult{}, err
	}
	row, err := policy.RowFor(a.RouteProducer, req.Outcome)
	if err != nil {
		return SettleResult{}, err
	}

	plan, planErr := s.plan(a, row, req)
	if planErr != nil {
		// AT-28f: A CAPPED CAPTURE THAT FAILS VALIDATION STILL OWES ITS TRIP.
		//
		// The mispricing is real whether or not the record was well-formed, and there
		// is no settlement transaction to put the trip in — so it is discharged on
		// its own, before the refusal is returned. The obligation is about the ROUTE
		// rather than about this attempt's money, which is what makes that coherent:
		// nothing about the attempt is being asserted, only that this
		// (route, provider, pricing_version) triple has now been observed over its
		// ceiling.
		s.tripForRefusedPlan(ctx, a, plan, req)
		return SettleResult{}, planErr
	}
	req.Usage.RoutingDecision = routeBaseline(plan, req)

	var out SettleResult
	if err := s.deps.UOW.Within(ctx, func(txCtx context.Context) error {
		res, terr := s.commit(txCtx, a, plan, req)
		out = res
		return terr
	}); err != nil {
		if errors.Is(err, ErrAlreadySettled) {
			// IDEMPOTENT SUCCESS. The stored resolution is read OUTSIDE the aborted
			// transaction and answered with: AT-38 makes it the answer, and a caller
			// that treated this as a failure would strand a settled attempt.
			stored, rerr := s.deps.Resolutions.Get(ctx, a.ExecutionID)
			if rerr != nil {
				return SettleResult{}, fmt.Errorf(
					"billingsettle: attempt %s is already settled and its resolution could not be "+
						"read back: %w", a.ExecutionID, rerr)
			}
			if stored == nil {
				// A SETTLED attempt with no resolution violates AT-I3. It is reported
				// rather than papered over: the reconciler's whole job is to find this,
				// and something has produced it inside one transaction.
				return SettleResult{}, fmt.Errorf(
					"billingsettle: attempt %s is SETTLED and carries no resolution, which AT-I3 "+
						"forbids; this is a reconciliation-visible inconsistency", a.ExecutionID)
			}
			return SettleResult{Stored: true, Resolution: *stored}, nil
		}
		return SettleResult{}, err
	}
	// COMMITTED. This is the post-commit boundary, and the only place a settlement
	// counter may be touched: everything above returns on a path where the
	// transaction was rolled back, so a counter written earlier would claim money
	// moved that no row supports. See observeCommitted.
	s.observeCommitted(a, plan, req)
	return out, nil
}

// pendingFailedTrips turns the failed interactions that exceeded the hold into the
// work rows a settlement owes.
//
// It is pure, so the settle transaction decides WHAT is owed while it commits and
// does nothing else about it.
func pendingFailedTrips(a *billingattempt.Attempt, ceiling decimal.Decimal,
	failed []FailedInteraction) []PendingTrip {
	var out []PendingTrip
	for _, f := range failed {
		if !f.RatedActual.GreaterThan(ceiling) {
			continue
		}
		out = append(out, PendingTrip{
			ExecutionID:    a.ExecutionID,
			ChildSeq:       f.ChildSeq,
			RouteProducer:  a.RouteProducer,
			ProviderKey:    f.ProviderKey,
			PricingVersion: f.PricingVersion,
			Excess:         f.RatedActual.Sub(ceiling),
			Reason: fmt.Sprintf(
				"a failed provider interaction on %s (child %d) rated %s against a ceiling "+
					"of %s (AT-14: its cost is platform loss)",
				a.ExecutionID, f.ChildSeq, Canonical(f.RatedActual), Canonical(ceiling)),
		})
	}
	return out
}

// DrainBreakerWork discharges the AZ-29 trips owed by provider interactions that did
// not serve their request (AT-14).
//
// It is a DRAIN over durable rows rather than an effect attempted inline, for the
// reason BreakerWork states: neither the customer's authorization nor the settle
// transaction may depend on the breaker store being reachable, and a trip attempted
// after the commit is one a crash drops before it can even be logged.
//
// Per-row failures do not abort the pass, and they back off on the row.
//
// EVERY EXTERNAL CALL HERE IS BOUNDED ON ITS OWN, and the bookkeeping runs on a
// context the trip cannot have spent. One breaker store that accepts a connection and
// never answers would otherwise consume the whole pass's deadline, then take the
// deferral write down with it — leaving the row immediately due and the next pass
// repeating the same stall. A hung dependency is allowed to cost one row's timeout; it
// is not allowed to cost the sweep behind it.
func (s *Settler) DrainBreakerWork(ctx context.Context, limit int) (drained, failed int, err error) {
	if s == nil || s.deps.BreakerWork == nil || s.deps.Breaker == nil {
		return 0, 0, nil
	}
	now := s.deps.Clock.Now()
	readCtx, cancelRead := context.WithTimeout(ctx, breakerWorkStepTimeout)
	owed, err := s.deps.BreakerWork.ClaimPending(readCtx, now, limit)
	cancelRead()
	if err != nil {
		return 0, 0, fmt.Errorf("billingsettle: read the owed breaker work: %w", err)
	}
	for _, w := range owed {
		// The caller's deadline still governs the PASS. Stopping here rather than
		// starting a trip that cannot finish is what keeps a drained-but-unrecorded
		// row from being manufactured on the way out.
		if ctx.Err() != nil {
			break
		}
		tripCtx, cancelTrip := context.WithTimeout(ctx, breakerWorkStepTimeout)
		terr := s.deps.Breaker.Trip(tripCtx, w.RouteProducer, w.ProviderKey, w.PricingVersion,
			w.Excess, w.Reason)
		cancelTrip()
		if terr != nil {
			failed++
			// FROM THE CLOCK AFTER THE FAILURE, not from the start of the pass. A trip
			// that consumed its ten-second bound would otherwise be backed off to an
			// instant already past, leaving the row immediately due and the next pass
			// repeating the same stall — the bug this whole section exists to end,
			// reintroduced by measuring the delay from the wrong instant.
			next := s.deps.Clock.Now().Add(breakerWorkBackoff(w.Attempts))
			// WithoutCancel, because the deferral is the record that the attempt
			// happened: writing it under the context the trip just exhausted would
			// discard the backoff exactly when the backoff is what is needed.
			deferCtx, cancelDefer := context.WithTimeout(
				context.WithoutCancel(ctx), breakerWorkStepTimeout)
			derr := s.deps.BreakerWork.Defer(deferCtx, w.ExecutionID, w.ChildSeq,
				terr.Error(), next)
			cancelDefer()
			if derr != nil {
				s.log.Error().Err(derr).Str("execution_id", w.ExecutionID.String()).
					Msg("could not record a failed breaker-work attempt")
			}
			s.log.Error().Err(terr).
				Str("event", FailedInteractionTripEvent).
				Str("alert", "page").
				Str("execution_id", w.ExecutionID.String()).
				Int("child_seq", w.ChildSeq).
				Str("failed_provider", w.ProviderKey).
				Str("failed_pricing_version", w.PricingVersion).
				Str("excess", Canonical(w.Excess)).
				Msg("a failed provider interaction exceeded its hold and its AZ-29 trip could " +
					"not be recorded; that route is still serving, and the work is retained " +
					"for the next pass (AT-14)")
			continue
		}
		completeCtx, cancelComplete := context.WithTimeout(
			context.WithoutCancel(ctx), breakerWorkStepTimeout)
		cerr := s.deps.BreakerWork.Complete(completeCtx, w.ExecutionID, w.ChildSeq, now)
		cancelComplete()
		if cerr != nil {
			// The TRIP landed; only the bookkeeping did not. The next pass retries it,
			// and Breaker.Trip is idempotent on the triple — a second trip of an
			// already-tripped route is the same state.
			s.log.Warn().Err(cerr).Str("execution_id", w.ExecutionID.String()).
				Msg("the breaker trip landed and the work row could not be closed; it will " +
					"be retried, which the breaker answers idempotently")
		}
		drained++
	}
	return drained, failed, nil
}

// PendingBreakerWork is the standing depth of owed trips, for the lag SLO.
//
// It is read on EVERY pass including the ones that drain nothing, because the figure
// an operator needs is "is the backlog falling", and a gauge that is only written when
// there is work to do holds its last value while a backlog quietly grows.
func (s *Settler) PendingBreakerWork(ctx context.Context) (int64, error) {
	if s == nil || s.deps.BreakerWork == nil {
		return 0, nil
	}
	cctx, cancel := context.WithTimeout(ctx, breakerWorkStepTimeout)
	defer cancel()
	return s.deps.BreakerWork.PendingCount(cctx)
}

// breakerWorkStepTimeout bounds ONE call to the breaker store or to the work table.
//
// It is per step rather than per pass because the two failures are different: a pass
// that runs long is fine, and a pass where one call never returns must not become a
// pass that never finishes. Ten seconds is long enough for a loaded write and short
// enough that a full batch of hung trips still leaves the sweep behind it a deadline.
const breakerWorkStepTimeout = 10 * time.Second

// breakerWorkBackoff doubles from five seconds to ten minutes, deterministically so
// the stored next_attempt_at is a figure an operator can reason about.
func breakerWorkBackoff(attempts int) time.Duration {
	delay := 5 * time.Second
	for i := 0; i < attempts && delay < 10*time.Minute; i++ {
		delay *= 2
	}
	if delay > 10*time.Minute {
		delay = 10 * time.Minute
	}
	return delay
}

// FailedInteractionTripEvent is the stable log event name an alert rule keys on.
const FailedInteractionTripEvent = "billing_failed_interaction_trip_lost"

// Resolution reads the stored resolution for one attempt, or nil when it has none.
//
// It exists for the AT-24 caller: a worker that has been fenced out must be able to
// tell "the winner recorded its resolution" (nothing left to do) from "the winner
// claimed the fence and has not settled" (this generation is unsettled and the
// caller's evidence is about to be lost). A fence claim is ownership, not a
// resolution, and treating the two as the same is how a served generation gets
// released as platform exposure.
func (s *Settler) Resolution(ctx context.Context, executionID uuid.UUID) (*Resolution, error) {
	if s == nil || s.deps.Resolutions == nil {
		return nil, nil
	}
	return s.deps.Resolutions.Get(ctx, executionID)
}

// tripForRefusedPlan discharges an AZ-29 trip carried by a record that did not
// validate.
//
// A failure to record it is LOGGED and not returned: the caller is already
// returning the validation refusal, which is the more specific fault, and
// replacing it with "and also the breaker write failed" would hide why the
// settlement was refused in the first place. The rising log line is what an alert
// keys on.
func (s *Settler) tripForRefusedPlan(ctx context.Context, a *billingattempt.Attempt, plan settlementPlan, req SettleRequest) {
	if !plan.obligations.TripOverageBreaker || s.deps.Breaker == nil {
		return
	}
	if err := s.deps.Breaker.Trip(ctx, a.RouteProducer, req.ServingProvider, req.pricingVersion(a),
		plan.obligations.Excess, fmt.Sprintf(
			"settlement of %s was REFUSED as malformed and still rated %s over its ceiling of %s",
			a.ExecutionID, Canonical(plan.money.RatedActual), Canonical(plan.money.AuthorizedAmount)),
	); err != nil {
		s.log.Error().Err(err).
			Str("execution_id", a.ExecutionID.String()).
			Msg("a malformed settlement owed an AZ-29 overage trip and it could not be recorded; " +
				"the mispriced route is still serving (AT-28f)")
	}
}
