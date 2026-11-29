package billingsettle

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
)

// commit is the AT-17 transaction. Every write below is in it, and the ORDER is
// the design.
//
//  1. THE FENCED TRANSITION FIRST, RAISING THE TOKEN. AT-19a guards the whole
//     commit on `settlement_fence_token = :held`, and putting the guarded write
//     first means a fenced-out worker aborts before it has written anything — so
//     "a worker not holding the current fence produces NO envelope" is structural
//     rather than a property of what happens to be rolled back. That is what makes
//     ADR-0001 §11 row 32 unreachable rather than merely detected. The token is
//     RAISED in the same statement because AT-19 requires a positive one on every
//     envelope, and a separate ClaimFence call would be two statements with a
//     window between them plus a lease the caller discards microseconds later.
//
//  2. THE RESOLUTION SECOND, and its execution_id primary key is what makes
//     AT-18/AT-35's "exactly one" impossible to violate rather than unlikely. A
//     duplicate here is a race that lost, not a broken database, so it surfaces as
//     ErrAlreadySettled and the caller answers with the stored result.
//
//  3. THE USAGE ROW AND THE LIMIT FINALIZE, in that order, because the finalize is
//     the one that consumes a customer's window: a quota charged for a settlement
//     whose usage row then failed to write would be a window spent on nothing.
//     Both join the ambient transaction, so neither survives a rollback of the
//     other.
//
//  4. THE ENVELOPE OR THE OBSERVATION, never both. A billable attempt gets an
//     outbox row; a shadow one gets an observation row and no path to the
//     authorization surface at all (AT-22, AT-I10).
//
//  5. THE BREAKER TRIP LAST, and INSIDE the transaction. AZ-29a makes the trip a
//     returned obligation rather than a predicate somebody may consult, because a
//     dropped trip leaves a mispriced route bleeding — and a trip issued after the
//     commit is a trip a crash can drop. In the transaction it commits with the
//     settlement that owed it, or not at all.
func (s *Settler) commit(ctx context.Context, a *billingattempt.Attempt, plan settlementPlan, req SettleRequest) (SettleResult, error) {
	held := a.SettlementFenceToken
	// THE TOKEN THE ENVELOPE WILL CARRY. It must be the RAISED value, not `held`:
	// the reconciler cross-checks attempt, resolution and envelope for one token
	// (AT-25), and — the sharper reason — a later finalizer claiming `held + 1`
	// would present the SAME token to billing, so AZ-22's fence precedence could
	// not tell the two writers apart.
	newToken := held + 1

	// 1. SETTLED, fenced, token raised.
	//
	// The From set is exactly the states ADR-0002 §2 gives a SETTLED edge:
	// PROVIDER_ACCEPTED (AT-17, the live handler), SETTLING (AT-24, a finalizer
	// that claimed the fence) and UNCERTAIN (AT-34, a finalizer resolving a
	// stranded attempt). DISPATCHING is deliberately absent: AT-8 gives it no
	// settlement edge, because a failure there cannot distinguish "no byte left"
	// from "served then reset", so it strands and the finalizer decides.
	outcome, err := s.deps.Attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From: []billingcontract.AttemptState{
			billingcontract.AttemptProviderAccepted,
			billingcontract.AttemptSettling,
			billingcontract.AttemptUncertain,
		},
		To:             billingcontract.AttemptSettled,
		HeldFenceToken: &held,
		SetFenceToken:  &newToken,
		// The reaper's bookkeeping is no longer relevant to a terminal attempt, and
		// leaving a due compensation_next_at on a SETTLED row would keep it in the
		// sweep's sight forever.
		ClearCompensation: true,
	})
	switch {
	case errors.Is(err, billingattempt.ErrFenceLost):
		return SettleResult{}, fmt.Errorf("%w: %w", ErrFencedOut, err)
	case err != nil:
		return SettleResult{}, fmt.Errorf("billingsettle: transition %s to SETTLED: %w",
			a.ExecutionID, err)
	case outcome == billingattempt.OutcomeAlreadyAtTarget:
		// Already SETTLED. The resolution that goes with it is the answer (AT-38),
		// and it is read outside this transaction because this one is about to be
		// rolled back.
		return SettleResult{}, ErrAlreadySettled
	}

	// 2. The resolution.
	res := Resolution{
		ExecutionID:             a.ExecutionID,
		ChargeEventID:           a.ChargeEventID,
		Kind:                    plan.kind,
		Money:                   plan.money,
		ReleaseReason:           plan.releaseReason,
		Currency:                a.Currency,
		PricingVersion:          req.pricingVersion(a),
		SettlementPolicyVersion: a.SettlementPolicyVersion,
		FenceToken:              newToken,
		// AZ-17's epoch is "when core CREATED the operation", and the operation here
		// is the CAPTURE or RELEASE — which core creates now. It is deliberately NOT
		// the attempt's creation instant: billing evaluates its replay horizon
		// against this field, so an UNCERTAIN attempt legitimately finalized after
		// the 30-day horizon would arrive as 410 outside_replay_horizon and strand
		// permanently.
		OperationEpoch: req.Now,
		// AT-19c/AT-19a: the sender's own timestamp, stored so the envelope that is
		// redelivered is the one that was sent rather than one re-derived at receipt.
		// It equals the epoch because for a resolution the two are the same instant —
		// the envelope is stored at creation and never re-derived.
		OccurredAt: req.Now,
		CreatedAt:  req.Now,
	}
	if plan.kind == billingcontract.ResolutionShadowObservation {
		// AT-3/AT-I10: a shadow observation has NO charge event, and the table CHECK
		// makes the two facts one. Clearing it here rather than trusting the attempt
		// means a mis-stamped attempt cannot smuggle a money key onto something that
		// must never be debited.
		res.ChargeEventID = nil
	}
	if err := s.deps.Resolutions.Insert(ctx, res); err != nil {
		if errors.Is(err, ErrAlreadySettled) {
			return SettleResult{}, ErrAlreadySettled
		}
		return SettleResult{}, fmt.Errorf("billingsettle: write the resolution for %s: %w",
			a.ExecutionID, err)
	}

	// 3. The usage row, then the limit finalize.
	//
	// `usage.cost` IS THE CUSTOMER CHARGE (AT-30) and nothing else. It is set here
	// rather than taken from the caller because the caller's own figure is the
	// analytics ESTIMATE the pre-billing code recorded, and leaving it in place
	// would put a guess in the column an invoice is read from. The execution id is
	// likewise the ATTEMPT's, so a caller cannot attribute a charge to another
	// generation (A0 EX-3).
	usage := req.Usage
	usage.CostBasis = "committed_charge"
	if plan.kind == billingcontract.ResolutionShadowObservation {
		usage.CostBasis = "not_billed_shadow"
	}
	pricingVersion := req.pricingVersion(a)
	usage.PricingVersion = &pricingVersion
	usage.ExecutionID = a.ExecutionID
	usage.Cost = plan.money.CustomerCharge
	// THE TOKEN FIGURES FOLLOW THE EVIDENCE, NOT THE OTHER WAY ROUND. When the
	// provider's report was rated, the row carries the RATED figures — the
	// disjoint prompt/cache split the money was computed from — so the customer's
	// row and the customer's charge describe the same breakdown. When there is NO
	// rated figure (the report was absent, or the producer refused an
	// inconsistent one under AT-28l), Observed holds zeros that mean "nothing was
	// rated", not "nothing was said": the producers deliberately keep the raw
	// figures on the analytics event so the anomaly stays recorded, and this used
	// to overwrite them with those zeros. The row keeps what the provider said.
	// The money is untouched either way — `usage.cost` is still the charge and a
	// refused report still charges nothing.
	if req.Observed.RatedActualKnown {
		usage.PromptTokens = req.Observed.PromptTokens + req.Observed.VoiceInputTokens
		usage.CompletionTokens = req.Observed.CompletionTokens + req.Observed.VoiceOutputTokens
		usage.CacheReadTokens = req.Observed.CacheReadTokens + req.Observed.VoiceCacheReadTokens
		usage.CacheWriteTokens = req.Observed.CacheWriteTokens
		usage.CacheWrite1hTokens = req.Observed.CacheWrite1hTokens
	}
	usage.LimitGroupID = a.UsageLimitReservationGroupID
	if err := s.deps.Usage.Record(ctx, usage); err != nil {
		return SettleResult{}, fmt.Errorf("billingsettle: write the usage row for %s: %w",
			a.ExecutionID, err)
	}
	if g := a.UsageLimitReservationGroupID; g != nil && *g != "" {
		if err := s.deps.Limits.Finalize(ctx, *g,
			limitTotalFor(req.Observed.RatedActualKnown, a.RouteProducer, usage),
			plan.money.CustomerCharge); err != nil {
			return SettleResult{}, fmt.Errorf(
				"billingsettle: finalize the usage-limit reservation for %s: %w", a.ExecutionID, err)
		}
	}

	// 4. The envelope, or the observation.
	out := SettleResult{Resolution: res, Obligations: plan.obligations}
	if plan.kind == billingcontract.ResolutionShadowObservation {
		if err := s.deps.Observations.Record(ctx, observationOf(a, plan, req)); err != nil {
			return SettleResult{}, fmt.Errorf(
				"billingsettle: write the shadow observation for %s: %w", a.ExecutionID, err)
		}
	} else {
		row, err := envelopeRowFor(a, res)
		if err != nil {
			return SettleResult{}, err
		}
		if err := s.deps.Outbox.Append(ctx, row); err != nil {
			if errors.Is(err, billingcharge.ErrAlreadyQueued) {
				// AT-I11 permits one envelope per attempt, so this is a writer that lost.
				// It is reported as already-settled because that is what it means: the
				// winner committed a resolution, and this transaction must not add a
				// second envelope for it.
				return SettleResult{}, ErrAlreadySettled
			}
			return SettleResult{}, fmt.Errorf(
				"billingsettle: append the resolution envelope for %s: %w", a.ExecutionID, err)
		}
		out.Queued = true
	}

	// 5. The breaker.
	if plan.obligations.TripOverageBreaker {
		if err := s.deps.Breaker.Trip(ctx, a.RouteProducer, req.ServingProvider, req.pricingVersion(a),
			plan.obligations.Excess, fmt.Sprintf(
				"settlement of %s rated %s against a ceiling of %s", a.ExecutionID,
				Canonical(plan.money.RatedActual), Canonical(plan.money.AuthorizedAmount)),
		); err != nil {
			// THE TRIP IS PART OF THE TRANSACTION, so a failure to record it fails the
			// settlement. That is the strict reading of AZ-29a and it is the right one:
			// the alternative is a committed capped capture whose breaker never
			// tripped, which is a mispriced route serving on forever with the evidence
			// of the mispricing already banked. The attempt stays resolvable and the
			// next pass tries again.
			return SettleResult{}, fmt.Errorf(
				"billingsettle: record the AZ-29 overage trip for %s: %w", a.ExecutionID, err)
		}
	}
	// 5b. THE FAILED INTERACTIONS' OWED TRIPS, as durable WORK rather than as an
	// attempted effect (AT-14 + AZ-29).
	//
	// The row commits with the settlement — so a crash cannot lose it — and the
	// finalizer's own loop discharges it with retries. Neither the customer's
	// authorization nor this transaction's success depends on the breaker store being
	// reachable, which is the property both of the earlier shapes lacked: inside the
	// transaction a failing breaker held their credit, and after it a crash dropped
	// the trip silently.
	//
	// NOT FOR A SHADOW OBSERVATION, and this is the THIRD place the same rule has
	// had to be written. The contract predicate and `Money`'s conversion fallback
	// were both fixed to exclude it; this call was not, and it reaches the same
	// breaker table by a different route — a FAILED SIBLING interaction. `planShadow`
	// leaves `Money.AuthorizedAmount` at its zero value, so any failed interaction
	// carrying a positive rated cost read as exceeding a zero ceiling and enqueued
	// breaker work that `billingadmission.refuseTrippedBreaker` then uses to refuse
	// real ENFORCED admissions on the route.
	//
	// Three copies of one rule is the actual defect here. The exclusion is not a
	// property of any one predicate; it is a property of the RESOLUTION — a
	// settlement with no ceiling cannot be over one — and every path that reaches
	// the breaker has to know it.
	if plan.kind != billingcontract.ResolutionShadowObservation {
		if owed := pendingFailedTrips(a, plan.money.AuthorizedAmount, req.FailedInteractions); len(owed) > 0 {
			if err := s.deps.BreakerWork.Enqueue(ctx, owed); err != nil {
				return SettleResult{}, fmt.Errorf(
					"billingsettle: record the failed-interaction breaker work for %s: %w",
					a.ExecutionID, err)
			}
			out.FailedTrips = owed
		}
	}

	// The in-memory attempt is advanced so a caller that keeps using it — the
	// finalizer's own loop, a producer that logs afterwards — sees the state that
	// was actually committed rather than the one it read.
	a.State = billingcontract.AttemptSettled
	a.SettlementFenceToken = newToken
	return out, nil
}

// observationOf builds the AT-4 counterfactual.
func observationOf(a *billingattempt.Attempt, plan settlementPlan, req SettleRequest) Observation {
	// WHAT A PAID ATTEMPT WOULD HAVE BEEN CHARGED. There is no ceiling on a shadow
	// attempt — it never obtained one — so the counterfactual is the rated cost
	// itself, uncapped. That is the honest figure for the plan §9 soak: capping it
	// against a ceiling that was never computed would understate what enforcement
	// is going to cost, which is the exact question the soak exists to answer.
	would := decimal.Zero
	if plan.money.RatedActualKnown {
		would = plan.money.RatedActual
	}
	return Observation{
		ExecutionID:             a.ExecutionID,
		BillingSubjectID:        a.BillingSubjectID,
		AdmissionKind:           a.AdmissionKind,
		RouteProducer:           string(a.RouteProducer),
		ProviderKey:             req.ServingProvider,
		RatedActualKnown:        plan.money.RatedActualKnown,
		RatedActual:             plan.money.RatedActual,
		WouldHaveCharged:        would,
		Currency:                a.Currency,
		PricingVersion:          req.pricingVersion(a),
		SettlementPolicyVersion: a.SettlementPolicyVersion,
		ObservedAt:              req.Now,
	}
}

// limitTotalFor is the figure the usage-limit reservation is finalized at.
//
// With a RATED report the four figures are disjoint by construction (the
// producers split OpenAI's cache-inclusive prompt, and Anthropic's classes are
// disjoint already), so their sum is the tokens consumed. WITHOUT one the four
// are the provider's raw figures, and the relationship between prompt and
// cache-read is exactly what a refused report failed to state: under OpenAI's
// schema the cached tokens are INSIDE the prompt, so adding them again counts
// them twice, and under Anthropic's they are outside it. A refused report used
// to finalize at ZERO (Observed's zeros were summed), which let real usage
// through every limit; summing the raw four would over-count the other way.
//
// So the unrated figure is branched on the SHAPE of the report, and the shape is
// read from the attempt's route producer because that is the one marker the
// settlement carries — neither Observed nor UsageRow says which dialect the raw
// figures were spoken in:
//
//   - The Anthropic Messages producers (messages.create, messages.count_tokens)
//     only ever decode Anthropic's schema, whose cache-read class is DISJOINT
//     from input_tokens. Their refusal is a negative or a backwards-running
//     count, never a cache/prompt overlap, so the four raw figures are the four
//     classes consumed and all four count. Excluding cache-read here undercounted
//     a cached Claude Code request by the whole cache — 120k tokens against a
//     limit that recorded 4 — which is the same bypass in the other direction.
//   - Every other producer either decodes OpenAI's cache-inclusive prompt
//     (chat.completions, responses.create) or, for passthrough.forward, does not
//     say which upstream it spoke to: a refused passthrough report is either an
//     OpenAI `cached_tokens` larger than the prompt it is a subset of — where
//     cache-read IS the contradicted figure — or a negative count in either
//     dialect. Those stay on the headline pair plus the cache-write class, which
//     is disjoint in every dialect that reports it — never zero, never doubled.
func limitTotalFor(rated bool, producer billingroute.Producer, usage UsageRow) int {
	if rated || cacheReadIsDisjointFor(producer) {
		return usage.PromptTokens + usage.CompletionTokens +
			usage.CacheReadTokens + usage.CacheWriteTokens
	}
	return usage.PromptTokens + usage.CompletionTokens + usage.CacheWriteTokens
}

// cacheReadIsDisjointFor reports whether a producer's RAW usage figures already
// keep cache-read outside the prompt, i.e. whether it speaks Anthropic's schema
// and nothing else. See limitTotalFor for why passthrough is not on this list.
func cacheReadIsDisjointFor(producer billingroute.Producer) bool {
	switch producer {
	case billingroute.ProducerMessages, billingroute.ProducerMessagesCount:
		return true
	default:
		return false
	}
}
