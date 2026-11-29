package creditgate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/responses/usagecost"
)

// ── The settlement seam (ADR-0002 AT-16, AT-17, AT-21) ──────────────────────
//
// AT-16 removes the fire-and-forget usage write from the billable path in as many
// words: the recording "MUST become the synchronous tail of the request, bounded
// by the persist timeout" — because a dropped settlement is a dropped charge or an
// orphaned hold, and a goroutine nobody waits for drops one every time the process
// restarts mid-flight. What replaces it is this method, and it is ONE method for
// the reason Admit is one method: five producers each writing their own settlement
// tail is five places for the money truth table to drift.
//
// FOUR THINGS IT DOES THAT A PRODUCER MUST NOT DO FOR ITSELF:
//
//  1. IT DETACHES FROM CLIENT DELIVERY (AT-21). The settle context is derived with
//     context.WithoutCancel, so a client that disconnects mid-stream cancels the
//     RESPONSE and not the SETTLEMENT. That is the whole of AT-21 — "streaming
//     settles via the server-side path, independent of client delivery" — and it is
//     the part a producer cannot be trusted to remember, because the omission is
//     invisible until a customer disconnects and their generation goes unbilled.
//
//     WithoutCancel rather than context.Background(): the trace span, the request
//     id and the logger stay attached, so a settlement that fails is findable from
//     the request that caused it. Background() loses all of that for no benefit —
//     cancellation was the only thing that needed dropping.
//
//  2. IT BOUNDS THE TAIL. The persist timeout is the same bound the Responses
//     producer already applied to its own synchronous recording, so making the
//     other four synchronous does not make any of them unbounded.
//
//  3. IT RATES AGAINST THE FROZEN PRICES (AT-40), from the snapshot the serving
//     interaction was dispatched on — which after a fallback is not the primary's.
//
//  4. IT DECIDES WHICH TAIL APPLIES. A bypassed ticket goes through the pre-billing
//     analytics recorder unchanged — a DISABLED deployment must behave exactly as
//     it did before billing existed — and an admitted one goes through the AT-17
//     transaction, which writes the usage row itself. A producer branching on that
//     would be a producer with two tails, and the untested one leaks.

// SettleOutcome is what a producer observed after its provider call.
type SettleOutcome struct {
	// Outcome is the AT-39 row. The producer decides it because only the producer
	// watched the request happen: the attempt state says how far the machine got,
	// not what the provider did.
	Outcome billingsettle.Outcome

	// ServingProvider is the provider whose evidence justifies the charge. It
	// matters because the AZ-29 breaker is keyed on it, so a mispriced FALLBACK
	// trips the fallback's triple rather than the primary's healthy one. Empty takes
	// the provider the ticket was admitted against.
	ServingProvider string

	// UsageKnown is AT-28l's presence flag as the producer sees it: did the provider
	// report usage AT ALL.
	//
	// It is separate from the token counts because zero tokens reported and no
	// report are different facts with different settlements. Conflating them would
	// let an absent report be captured as a charge of zero — which AT-39's default
	// rule forbids, since a charge requires evidence — or let a genuine zero be
	// dressed up as platform exposure.
	UsageKnown bool

	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	// CacheWrite1hTokens is the part of CacheWriteTokens written with a one-hour
	// TTL: a subset, rated at the 1h line or, without one, at the cache-write
	// rate.
	CacheWrite1hTokens int

	// Images and WebSearches are the whole-unit counts that HAPPENED, for the
	// catalogs that price them. They are what was produced rather than what was
	// authorized: an image request admitted for ten and serving two is rated for
	// two, because rating prices the request and the ceiling bounded it.
	Images      int64
	WebSearches int64

	// The voice classes (billingceiling.Observed): audio and image tokens
	// DISJOINT from the text figures above, and a transcription's billed
	// seconds. Zero for every non-voice producer.
	AudioInputTokens     int64
	AudioCacheReadTokens int64
	AudioOutputTokens    int64
	ImageInputTokens     int64
	ImageCacheReadTokens int64
	AudioInputSeconds    int64

	// Usage is the analytics event the producer already builds. It is taken as-is
	// EXCEPT for the execution id, the cost and the token counts, which the
	// settlement owns: AT-30 makes `usage.cost` the customer charge and nothing
	// else, and A0 EX-3 makes the execution id the join between the metering half
	// and the money half.
	Usage usagetracking.UsageEvent

	// ReleaseReasonHint names why a release happened when the outcome alone does not
	// say — which moderation rule fired, which local policy refused.
	ReleaseReasonHint string
}

// SettleReport is what the producer needs to know afterwards.
type SettleReport struct {
	// Settled is true when a resolution now exists for this attempt, whether this
	// call wrote it or found one already there (AT-38).
	Settled bool

	// Resolution is what the settlement resolved to. Empty on the bypassed path,
	// which resolves nothing because it authorized nothing.
	Resolution billingcontract.SettlementResolution

	// LimitSettled reports that the usage-limit reservation is NOT the producer's to
	// compensate — either because it has been discharged, or because something else
	// owns discharging it.
	//
	// THE SECOND HALF IS THE PART THAT MATTERS, and an earlier version got it wrong.
	// It reported only "discharged", so a producer whose settlement FAILED fell back
	// to finalizing the reservation itself with the figures it had — an estimate, or
	// on the passthrough path a literal zero. That finalize is PERMANENT:
	// FinalizeReservationGroup selects only rows still `reserved`, so when the
	// finalizer later settles the attempt for a real amount the usage-limit record
	// keeps the wrong one forever, and a customer walks past their cost limit.
	//
	// So for an ADMITTED ticket this is ALWAYS true: the settle transaction discharges
	// the reservation when it commits, and the fenced finalizer discharges it when it
	// does not. Leaving it reserved in the meantime is the conservative direction —
	// temporarily over-reserved beats permanently under-counted.
	//
	// On the BYPASSED path there is no attempt and no finalizer, so it is true only
	// when the analytics row was actually written; otherwise the producer's deferred
	// lattice is the only thing that can release it.
	LimitSettled bool

	// Cost is the AT-30 public view of what this settlement decided, ready for a
	// dialect to merge into its `usage` object.
	//
	// IT IS BUILT HERE, ONCE, FOR THE SAME REASON Settle IS ONE METHOD. Five
	// producers deriving "what do I show the customer" from the four tagged money
	// fields is five chances to publish `rated_actual` as `cost`, and the one that
	// drifts shows a customer a figure larger than the one they were debited.
	// The zero value renders nothing at all, so a producer that has not been taught
	// about it emits exactly the bytes it emitted before this PR.
	Cost usagecost.Cost
}

// Settle is the synchronous settlement tail.
//
// A returned error means the settlement did not commit. Provider evidence may
// already be durable. The producer logs the error and serves the response anyway: the generation happened,
// and withholding it because the accounting failed would give the customer nothing
// AND charge them nothing. The attempt stays unsettled and RESOLVABLE, so the
// fenced finalizer picks it up.
func (g *Gate) Settle(ctx context.Context, t Ticket, obs SettleOutcome) (SettleReport, error) {
	if g == nil {
		return SettleReport{}, nil
	}
	// AT-21. Cancellation is dropped and everything else is kept.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.persistTimeout())
	defer cancel()

	if t.Bypassed() {
		// Mode DISABLED, or an org that is not enrolled. The pre-billing recorder,
		// unchanged — and now awaited, which is the only behavioural difference: a
		// failure is visible to the caller instead of being logged inside a goroutine
		// nobody joins.
		//
		// PRICE_SOURCE=shadow compares it too, at the snapshots admission
		// kept, and charges nothing either way.
		observeShadowBypass(t, obs)
		return g.recordBypassed(sctx, t, obs)
	}

	a := billingadmission.AttemptOf(t.Decision)
	if a == nil {
		// Not bypassed and no attempt row: a gate bug rather than a request outcome.
		// Settling nothing silently would lose the charge, so it is reported.
		return SettleReport{}, fmt.Errorf(
			"creditgate: Settle was given an admitted ticket with no attempt row")
	}
	// The rated figure is derived ONCE, here, because it is needed twice: the
	// settlement is validated against it, and an attempt that never resolves still
	// owes the customer an honest answer about what the generation would have cost.
	// Deriving it a second time later would re-read the pricing snapshot at a
	// different moment and could disagree with the figure the settlement used.
	observed := g.rate(t, obs)

	if g.deps.Settler == nil {
		// Billing admitted the request and there is nothing to settle it with. That is
		// a WIRING failure and it is reported rather than swallowed: the attempt holds
		// the customer's credit at PROVIDER_ACCEPTED, and only the finalizer will
		// release it.
		return SettleReport{LimitSettled: true, Cost: unresolvedCost(a, observed)}, fmt.Errorf(
			"creditgate: attempt %s was admitted and no settler is configured, so its hold "+
				"stays until the finalizer resolves it", a.ExecutionID)
	}

	serving := obs.ServingProvider
	if serving == "" {
		serving = t.providerKey
	}
	_, pricingVersion := t.RatingSnapshot()

	// Reserve half the remaining tail for accounting if evidence storage stalls.
	// Both operations remain inside the original AT-16 deadline.
	deadline, _ := sctx.Deadline()
	evidenceCtx, evidenceCancel := context.WithTimeout(sctx, time.Until(deadline)/2)
	req, err := g.deps.Settler.Remember(evidenceCtx, billingsettle.SettleRequest{
		Attempt:               a,
		Outcome:               obs.Outcome,
		Observed:              observed,
		ServingProvider:       serving,
		ServingPricingVersion: pricingVersion,
		Usage:                 g.usageRowFrom(sctx, obs),
		ReleaseReasonHint:     obs.ReleaseReasonHint,
		Now:                   g.now(),
	})
	evidenceCancel()
	// The evidence has its own commit, so AT-17 rollback cannot erase it.
	var res billingsettle.SettleResult
	if errors.Is(err, billingsettle.ErrEvidenceUnavailable) {
		g.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).
			Msg("recovery evidence unavailable; attempting the atomic settlement directly")
		// Reuse the original deadline; invalid requests do not take this branch.
		res, err = g.deps.Settler.Settle(sctx, req)
	} else if err == nil {
		res, err = g.deps.Settler.Settle(sctx, req)
	}
	if err != nil {
		if errors.Is(err, billingsettle.ErrFencedOut) {
			// A finalizer took the fence while this request was still running. This
			// handler must not retry under its old token (AT-24) — but it must NOT report
			// the accounting complete either, and an earlier version did.
			//
			// A FENCE CLAIM IS OWNERSHIP, NOT A RESOLUTION. The finalizer may claim the
			// fence and then DEFER (no evidence yet, window still open) or fail; the
			// attempt is then unsettled with nobody's evidence recorded, and answering
			// "settled" here told the producer to stop compensating a reservation that is
			// still reserved. What this handler saw — the provider's own usage report — is
			// also the best evidence anybody will ever have for this generation, and the
			// finalizer will be working from the child record's partial figures or from
			// nothing at all.
			//
			// So the stored resolution is READ. If it exists, the winner owns the
			// settlement and there is nothing left to do; if it does not, this is
			// reported as a settlement that did not happen, which is what it is.
			return g.fencedOut(sctx, t, a, observed)
		}
		// THE RESERVATION IS STILL THE SETTLEMENT'S, not the producer's. The attempt is
		// admitted and unsettled, so the finalizer will settle it and finalize the
		// reservation with the committed charge; a compensating finalize here would put
		// an estimate — or a zero — in a record the finalizer can no longer correct.
		return SettleReport{LimitSettled: true, Cost: unresolvedCost(a, observed)}, err
	}
	if res.Stored {
		// Somebody settled it first — a finalizer that claimed the fence, or a retry of
		// this same tail. AT-38 makes the stored resolution the answer, and it is a
		// success rather than an error.
		g.log.Info().
			Str("execution_id", t.ExecutionID.String()).
			Str("resolution", string(res.Resolution.Kind)).
			Msg("the attempt was already settled; the stored resolution stands (AT-38)")
	}
	return SettleReport{
		Settled:    true,
		Resolution: res.Resolution.Kind,
		// The settle transaction finalized the reservation the attempt carries, in the
		// same transaction as everything else (AT-17) — and that holds for the
		// already-settled answer too, because the settlement that won did the same.
		LimitSettled: true,
		Cost:         resolvedCost(res.Resolution),
	}, nil
}

// resolvedCost is AT-30 applied to a committed resolution.
//
// The whole rule is the switch below, and the branch people get wrong is the
// middle one: a SHADOW_OBSERVATION also carries `customer_charge = 0` — the table
// CHECK guarantees it — so reading only the charge would render a shadow request
// as `"cost": 0, "billing_status": "final"`, telling an org that is not enrolled
// that it was billed and charged nothing. It was not billed at all, and AT-4 says
// it never will be, so it gets its own status and its rated counterfactual.
func resolvedCost(res billingsettle.Resolution) usagecost.Cost {
	if res.Kind == billingcontract.ResolutionShadowObservation {
		return usagecost.NotBilled(res.Money.RatedActual, res.Money.RatedActualKnown, res.Currency)
	}
	// CAPTURE and RELEASE alike. A RELEASE's charge is exactly zero and that is a
	// FINAL answer — the customer was billed for this generation and debited
	// nothing, which is a different sentence from "this generation is not billable".
	return usagecost.Final(res.Money.CustomerCharge, res.Currency)
}

// unresolvedCost is what a billable attempt shows when no resolution exists yet.
//
// The distinction it draws is the one AT-1 makes orthogonal to lifecycle: an
// attempt's ADMISSION KIND already decides whether it can ever be debited, and it
// decided that at admission. So a SHADOW or FREE_STATUS_APPROVED attempt answers
// `not_billed` even with its settlement unwritten — the answer cannot change, and
// making the customer poll `/v1/generation` for a zero we already know is a
// pointless round trip. A CREDIT_AUTHORIZED one answers `pending`, because its
// charge is genuinely undecided and rendering the rated figure as `cost` would
// publish a number the finalizer is about to cap.
func unresolvedCost(a *billingattempt.Attempt, observed billingsettle.Observed) usagecost.Cost {
	if a != nil && a.AdmissionKind != billingcontract.AdmissionCreditAuthorized {
		return usagecost.NotBilled(observed.RatedActual, observed.RatedActualKnown, a.Currency)
	}
	return usagecost.Pending()
}

// fencedOut answers the AT-24 case: another worker holds a higher token.
//
// It is a READ rather than an assumption. The distinction it draws is between "the
// winner already recorded a resolution" (nothing left to do) and "the winner claimed
// the fence and has not settled" — which is a settlement that did not happen, and
// must be reported as one so the producer's compensation lattice still runs and the
// operator can see it.
func (g *Gate) fencedOut(ctx context.Context, t Ticket, a *billingattempt.Attempt,
	observed billingsettle.Observed) (SettleReport, error) {
	stored, err := g.deps.Settler.Resolution(ctx, a.ExecutionID)
	if err == nil && stored != nil {
		g.log.Info().
			Str("execution_id", t.ExecutionID.String()).
			Str("resolution", string(stored.Kind)).
			Msg("the settlement fence was taken while this request was in flight and the winner " +
				"has recorded its resolution; it owns the settlement (AT-24, AT-38)")
		return SettleReport{
			Settled:      true,
			Resolution:   stored.Kind,
			LimitSettled: true,
			// THE WINNER'S FIGURE, not this handler's evidence. The stored resolution is
			// what the customer is debited (AT-38), and showing them what this request
			// would have settled to instead would print a number nothing charges.
			Cost: resolvedCost(*stored),
		}, nil
	}
	// Either the read failed or there is no resolution. Both mean this generation is
	// unsettled, and the evidence this handler holds is the best that will exist for
	// it: the finalizer works from the child record (PARTIAL) or from nothing, and
	// with nothing it releases the whole ceiling as platform exposure (AT-36).
	g.log.Error().Err(err).
		Str("execution_id", t.ExecutionID.String()).
		Msg("the settlement fence was taken while this request was in flight and the winner " +
			"has recorded no resolution; this generation is unsettled and the evidence this " +
			"handler observed is lost to the finalizer, which will settle it from the child " +
			"record or absorb the ceiling (AT-36)")
	return SettleReport{
			// The attempt is admitted, so the reservation is the SETTLEMENT's to discharge
			// either way — see SettleReport.LimitSettled.
			LimitSettled: true,
			Cost:         unresolvedCost(a, observed),
		}, fmt.Errorf(
			"creditgate: the settlement fence for attempt %s was taken by another worker and no "+
				"resolution exists yet; this handler's evidence could not be recorded", a.ExecutionID)
}

// rate prices the observed usage at the SERVING interaction's own pricing
// snapshot.
//
// AT-40 freezes the pricing version at admission, and re-rating a settlement
// against today's catalog is exactly the retroactive re-rate it forbids: the
// ceiling the settlement is validated against (AT-20) was computed at the frozen
// version, so a charge computed at a newer one can exceed it for reasons that have
// nothing to do with the request — and AZ-29 would then trip the breaker on a
// route that is priced correctly.
//
// AN UNRATABLE SNAPSHOT IS NOT A LICENCE TO CHARGE SOMETHING ELSE. The honest
// record is "we have no rated figure", which the settler turns into a conservative
// release rather than a guess (AT-39's default rule: a charge requires evidence).
func (g *Gate) rate(t Ticket, obs SettleOutcome) billingsettle.Observed {
	out := billingsettle.Observed{
		RatedActualKnown:   obs.UsageKnown,
		PromptTokens:       obs.PromptTokens,
		CompletionTokens:   obs.CompletionTokens,
		CacheReadTokens:    obs.CacheReadTokens,
		CacheWriteTokens:   obs.CacheWriteTokens,
		CacheWrite1hTokens: obs.CacheWrite1hTokens,
		// The whole-unit counts reach the settler too, not only the rating call
		// below: without them an image generation settles as a positive charge over
		// four zero token figures, indistinguishable from a report that was lost.
		Images:       obs.Images,
		WebSearches:  obs.WebSearches,
		EvidenceKind: billingcontract.EvidenceAbsent,

		VoiceInputTokens:     int(obs.AudioInputTokens + obs.ImageInputTokens),
		VoiceCacheReadTokens: int(obs.AudioCacheReadTokens + obs.ImageCacheReadTokens),
		VoiceOutputTokens:    int(obs.AudioOutputTokens),
		AudioInputSeconds:    obs.AudioInputSeconds,
	}
	if !obs.UsageKnown {
		observeShadowSettleUnavailable(t)
		return out
	}
	snapshot, _ := t.RatingSnapshot()
	observed := observedOf(obs)
	// THE IMAGES DIALECT IS RATED ON ITS WHOLE-UNIT LINES ONLY, as are a
	// transcription and a web tool call (billingceiling Dialect.RatedUsage).
	// The token figures stay on `out` and on the usage row: analytics keeps
	// the provider's counts; money is the per-image line.
	rated, err := billingceiling.RateFromSnapshot(snapshot, t.dialect.RatedUsage(observed))
	if err != nil {
		observeShadowSettleUnavailable(t)
		g.log.Error().Err(err).
			Str("execution_id", t.ExecutionID.String()).
			Msg("could not re-rate the settlement from the pricing snapshot the request was " +
				"dispatched on; settling with NO rated figure rather than against a catalog that " +
				"may have moved (AT-40)")
		out.RatedActualKnown = false
		return out
	}
	out.RatedActual = rated
	observeShadowSettle(t, t.dialect.RatedUsage(observed), rated)
	// AUTHORITATIVE: the provider reported the usage and the frozen catalog priced
	// it. It is the one evidence kind that permits a capture.
	out.EvidenceKind = billingcontract.EvidenceAuthoritative
	return out
}

// observedOf is what the provider reported, as the ceiling rates it.
func observedOf(obs SettleOutcome) billingceiling.Observed {
	return billingceiling.Observed{
		PromptTokens:       int64(obs.PromptTokens),
		CompletionTokens:   int64(obs.CompletionTokens),
		CacheReadTokens:    int64(obs.CacheReadTokens),
		CacheWriteTokens:   int64(obs.CacheWriteTokens),
		CacheWrite1hTokens: int64(obs.CacheWrite1hTokens),
		// One request happened. The per-request line is part of what the ceiling
		// authorized, so omitting it here would under-rate every request against a
		// catalog that charges one.
		Requests:    1,
		Images:      obs.Images,
		WebSearches: obs.WebSearches,

		AudioInputTokens:     obs.AudioInputTokens,
		AudioCacheReadTokens: obs.AudioCacheReadTokens,
		AudioOutputTokens:    obs.AudioOutputTokens,
		ImageInputTokens:     obs.ImageInputTokens,
		ImageCacheReadTokens: obs.ImageCacheReadTokens,
		AudioInputSeconds:    obs.AudioInputSeconds,
	}
}

// CostBasisBYOKInternal is the basis of a row an organization's own provider
// key served: estimated_cost_usd is the org's internal price, nothing was
// charged.
const CostBasisBYOKInternal = "byok_internal"

// recordBypassed writes the pre-billing analytics row for a request billing never
// admitted.
//
// Explicit request facts are retained even without measured usage. They are
// marked unknown and leave the reservation with the producer's deferred release.
// Known usage retains the analytics estimate; a bypass never creates a charge.
func (g *Gate) recordBypassed(ctx context.Context, t Ticket, obs SettleOutcome) (SettleReport, error) {
	if g.deps.Usage == nil || (!obs.UsageKnown && !obs.Usage.RecordTokenUsage) {
		// No recorder or explicit request evidence: there is nothing to persist.
		return SettleReport{Cost: usagecost.NotBilled(decimal.Zero, false, "")}, nil
	}
	event := obs.Usage
	// A row an organization's own key served keeps its own basis: it is metered
	// at the org's internal price, which is not an estimate of a charge.
	if event.CostBasis != CostBasisBYOKInternal {
		event.CostBasis = "not_billed_bypass"
	}
	event.ExecutionID = t.UsageExecutionID()
	event.UsageLimitReservationGroupID = t.ReservationGroupID()
	if !obs.UsageKnown {
		event.UsageLimitReservationGroupID = nil
	}

	// THE SAME FUNCTION THE PERSISTED ROW GETS, called with the same inputs, so the
	// figure the customer is shown is the figure `token_usage.estimated_cost_usd`
	// holds for this request. Re-deriving it from a different catalog — or, worse,
	// publishing the ceiling — would make the response and the analytics row
	// disagree about a request whose whole point is that neither is a charge.
	estimate := usagetracking.EstimateCost(event)
	if event.HasExplicitCost {
		estimate = event.CostUSD
	}
	cost := usagecost.NotBilled(estimate, obs.UsageKnown, "")

	if err := g.deps.Usage.Record(ctx, event); err != nil {
		// Record finalizes the reservation only after the row is written, so a failure
		// leaves it outstanding — and on this path there is no attempt and no finalizer,
		// so the producer's lattice is the only thing that can release it.
		//
		// The COST still stands: this request is not billable whether or not its
		// analytics row survived, and that is the only claim the field makes.
		return SettleReport{Cost: cost}, err
	}
	return SettleReport{
		LimitSettled: event.UsageLimitReservationGroupID != nil,
		Cost:         cost,
	}, nil
}

// usageRowFrom projects the producer's analytics event onto the settler's row.
//
// The fields the SETTLEMENT owns — the execution id, the cost, the token counts
// and the reservation group — are deliberately not carried across: the settler
// sets them from the attempt and from the evidence, and passing the producer's
// values would invite a caller to believe they matter. Everything else is the
// producer's observation of the request, which the settlement has no opinion about.
func (g *Gate) usageRowFrom(ctx context.Context, obs SettleOutcome) billingsettle.UsageRow {
	e := obs.Usage
	return billingsettle.UsageRow{
		RunID:           e.RunID,
		RoutingDecision: e.RoutingDecision,
		UserID:          e.UserID,
		// THE PROVIDER'S OWN FIGURES, as the producer recorded them on the event —
		// raw, consistent or not. The settler overwrites them with the RATED figures
		// whenever it has a rated figure; when the report was refused or absent it
		// keeps these, so the row still says what the provider said instead of
		// landing as zeros (see Settler.commit). Before they were carried, every
		// producer's "the analytics event records what the provider said" was true
		// of the event and false of the row.
		PromptTokens:       e.InputTokens,
		CompletionTokens:   e.OutputTokens,
		CacheReadTokens:    e.CacheReadTokens,
		CacheWriteTokens:   e.CacheCreationTokens,
		CacheWrite1hTokens: e.CacheCreation1hTokens,
		// THE ORG IS RESOLVED HERE, OUTSIDE THE TRANSACTION, and it has to be resolved
		// at all: usagetracking.Record fills a missing organization id from the user's
		// sole membership, and passthrough relies on it — so a settled row that skipped
		// the step would silently lose org attribution for every passthrough forward.
		OrganizationID: g.organizationFor(ctx, e),
		ProjectID:      e.ProjectID,
		RequestID:      e.RequestID,
		WorkloadClass:  e.WorkloadClass,
		// The Insights join labels, stamped by usagemeta.Collect and, for
		// the upstream request id, by passthrough.RecordUsage. The bypassed row has
		// always carried them; without them a settled row links by window at best.
		LaunchID:          e.LaunchID,
		Tags:              e.Tags,
		ClientSessionID:   e.ClientSessionID,
		UpstreamRequestID: e.UpstreamRequestID,
		Model:             e.Model,
		Provider:          e.Provider,
		RoutingTarget:     e.RoutingTarget,
		Source:            sourceOr(e.Source),
		Stream:            e.Stream,
		UserAgent:         e.UserAgent,
		ClientName:        e.ClientName,
		TeamID:            e.TeamID,
		APIKeyID:          e.APIKeyID,
		// The agent classification admitted for the request. The
		// settled row must carry every column the bypassed row does.
		AgentType:          e.AgentType,
		AgentID:            e.AgentID,
		AgentRevision:      e.AgentRevision,
		DurationMS:         e.DurationMS,
		TimeToFirstTokenMS: e.TimeToFirstTokenMS,
		Status:             e.Status,
		UpstreamStatus:     e.UpstreamStatus,
		ErrorClass:         e.ErrorClass,
		FinishReason:       e.FinishReason,
		UsageReported:      e.UsageReported,
		// Which secret served the request (Claude Pool attribution). Empty maps to
		// NULL exactly as usagetracking.Record does, so a settled row and a bypassed
		// one agree.
		CredentialSource: credentialSourceOr(e.CredentialSource),
		PoolCredentialID: e.PoolCredentialID,

		// The cost to serve, as the producer priced it. The settled row
		// must carry every column the bypassed row does.
		ProviderCostUSD: e.ProviderCostUSD,
	}
}

func credentialSourceOr(src string) *string {
	if src == "" {
		return nil
	}
	v := src
	return &v
}

// organizationFor mirrors usagetracking.Record's own attribution so a settled row
// and a bypassed one are attributed identically.
func (g *Gate) organizationFor(ctx context.Context, e usagetracking.UsageEvent) *uint {
	if e.OrganizationID != nil || g.deps.Usage == nil {
		return e.OrganizationID
	}
	return g.deps.Usage.ResolveOrganization(ctx, e.UserID)
}

// sourceOr defaults the analytics source the way usagetracking's own normalize
// does, so a settled row and a bypassed one are labelled identically.
func sourceOr(s string) string {
	if s == "" {
		return "proxy"
	}
	return s
}

// persistTimeout bounds the settlement tail.
func (g *Gate) persistTimeout() time.Duration {
	if g.deps.PersistTimeout > 0 {
		return g.deps.PersistTimeout
	}
	// The Responses producer's own pre-existing bound, which is the value this
	// default exists to preserve for the four producers that had none.
	return 30 * time.Second
}

// now samples the clock the settlement is stamped with.
func (g *Gate) now() time.Time {
	if g.deps.Now != nil {
		return g.deps.Now()
	}
	return time.Now()
}
