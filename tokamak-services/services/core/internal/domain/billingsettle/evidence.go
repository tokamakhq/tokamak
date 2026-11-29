package billingsettle

import (
	"context"
	"fmt"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// gather collects the best evidence available for one attempt.
//
// AT-26: "A finalizer MUST query or cancel the provider BEFORE resolving, and
// MUST prefer authoritative provider evidence over local inference. Local
// inference is a fallback, and its use MUST be recorded in `evidence_kind`."
//
// So there are three sources, in that order, and the LAST one is not a source at
// all:
//
//  1. THE PROVIDER, if it can be asked. Authoritative — the provider is the party
//     that will bill us — so its figure is the one a capture may rest on.
//  2. THE CHILD RECORD, which was committed BEFORE the outbound call (AT-7/AT-13)
//     and may have been annotated with the provider's reported usage afterwards.
//     A rated figure here came from the provider too, so it is authoritative in
//     substance; what makes it a fallback is that it may be STALE — the request
//     may have continued after the annotation — and that is what evidence_kind
//     records.
//  3. NOTHING. Not an error and not a zero: AT-28l makes "the provider reported
//     zero cost" and "we never obtained a figure" different facts, and the
//     settler's classification turns on which one this is.
//
// # Why "no provider is queryable" is not a failure
//
// None of core's provider clients exposes a generation lookup — ChatCompletionClient,
// AnthropicMessagesClient and the image service all take a request and return a
// response, with no "what did interaction X cost" surface — so in this build the
// authoritative source answers "not queryable" every time. Modelling that as an
// error would make every finalizer pass log a failure for behaving correctly, and
// would bury the passes that failed for a real reason. It answers `queryable:
// false` and the fallback runs.
//
// The seam exists anyway, and deliberately: it is where a provider that DOES have
// such a surface gets wired in, and a port added later is a port whose callers
// were never reviewed against AT-26's ordering.
func (f *Finalizer) gather(ctx context.Context, a *billingattempt.Attempt) (Observed, servingIdentity, []FailedInteraction, string, error) {
	kids, err := f.providers.ListProviders(ctx, a.ExecutionID)
	if err != nil {
		return Observed{}, servingIdentity{}, nil, "", fmt.Errorf(
			"billingsettle: read the provider children of %s: %w", a.ExecutionID, err)
	}

	// THE SERVING CHILD is the last one, not the first. AT-13 appends a child per
	// provider interaction, so on a fallback the last one is the provider that
	// actually served the request — and AT-39's "multi-provider fallback then
	// success" row charges the SERVING provider only, with the failed provider's
	// cost as platform loss.
	child := servingChild(kids)
	// THE SERVING IDENTITY COMES OUT OF THIS SAME READ, and that is the point of
	// returning it rather than asking again. An earlier version listed the children a
	// second time to name the provider, so a child appended between the two reads
	// could pair one interaction's evidence with another's provider — and the AZ-29
	// breaker would then be keyed on a provider that did not produce the figure.
	//
	// It carries the PRICING VERSION too. AT-13 gives a fallback child its own, so a
	// settlement rated from the fallback's snapshot and keyed on the parent's version
	// would trip a triple the mispricing has nothing to do with.
	serving := servingIdentityOf(child)
	failed := failedInteractions(kids, child)

	// 1. The provider itself.
	//
	// A child with no PROVIDER REQUEST ID cannot be looked up at all: AT-32 S7 says
	// the id is persisted "as early as possible" precisely because it is the only
	// handle a finalizer has, so its absence means this attempt can only ever fall
	// back to local inference.
	if f.evidence != nil && child != nil && child.ProviderRequestID != nil && *child.ProviderRequestID != "" {
		obs, queryable, found, err := f.evidence.Lookup(ctx, child.ProviderKey, *child.ProviderRequestID)
		switch {
		case err != nil:
			// A queryable provider that could not be reached. It is NOT fatal: the
			// child may still carry a figure, and failing the whole pass would leave
			// the hold standing for a reason the fallback could have resolved.
			f.log.Warn().Err(err).
				Str("execution_id", a.ExecutionID.String()).
				Str("provider", child.ProviderKey).
				Msg("could not query the provider for settlement evidence; falling back to the " +
					"child record committed before the call (AT-26)")
		case queryable && found:
			// AUTHORITATIVE. The provider told us what it charged.
			obs.EvidenceKind = billingcontract.EvidenceAuthoritative
			return obs, serving, failed, "provider", nil
		case queryable && !found:
			// The provider has a lookup surface and does not recognise the request.
			// That is a POSITIVE statement: it never billed us for it. AT-28l's
			// known-zero case, and it is the one path that legitimately produces a
			// zero-cost capture rather than a release.
			return Observed{
				RatedActualKnown: true,
				EvidenceKind:     billingcontract.EvidenceAuthoritative,
				RatedActual:      decimal.Zero,
			}, serving, failed, "provider_absent", nil
		}
	}

	// 2. The child record.
	if child != nil && child.RatedActualKnown && child.RatedActual != nil {
		return Observed{
			RatedActualKnown: true,
			// PARTIAL, not authoritative, and the distinction is AT-26's fallback
			// being RECORDED. The figure came from the provider, but it was annotated
			// at a point that may not have been the end of the generation — a stream
			// that continued after the annotation is rated short here — so the record
			// says the evidence is partial and the settlement's loss classification
			// gets to reflect that.
			EvidenceKind:     billingcontract.EvidencePartial,
			RatedActual:      *child.RatedActual,
			PromptTokens:     intOrZero(child.PromptTokens),
			CompletionTokens: intOrZero(child.CompletionTokens),
		}, serving, failed, "child_record", nil
	}

	// 3. Nothing. Explicitly nothing, with the evidence kind saying so, because a
	// zero rated figure and no rated figure settle differently (AT-28l).
	return Observed{
		RatedActualKnown: false,
		EvidenceKind:     billingcontract.EvidenceAbsent,
	}, serving, failed, "none", nil
}

// failedInteractions collects every child that cost something and did not serve the
// request.
//
// It is derived from the SAME read that produced the evidence, so a child appended
// between two reads cannot pair one interaction's cost with another's identity. The
// serving child is excluded by identity rather than by outcome, because "the one
// whose cost this settlement charges" is exactly the one that must not be
// double-counted against a breaker.
func failedInteractions(kids []billingattempt.ProviderAttempt,
	serving *billingattempt.ProviderAttempt) []FailedInteraction {
	var out []FailedInteraction
	for i := range kids {
		k := &kids[i]
		if serving != nil && k.ChildSeq == serving.ChildSeq {
			continue
		}
		if !k.RatedActualKnown || k.RatedActual == nil || !k.RatedActual.IsPositive() {
			// No evidenced cost. AT-28l again: not knowing what it cost is not the same
			// as it having cost nothing, and neither one is an overage to trip on.
			continue
		}
		out = append(out, FailedInteraction{
			ChildSeq:       k.ChildSeq,
			ProviderKey:    k.ProviderKey,
			PricingVersion: k.PricingVersion,
			RatedActual:    *k.RatedActual,
		})
	}
	return out
}

// servingIdentity is the interaction a settlement is attributed to: who served it
// and at which prices.
//
// The two travel together because they are ONE fact, and the AZ-29 breaker key is
// built from both. Splitting them let a caller supply half — which is what happened:
// the finalizer named the serving provider and silently kept the parent's pricing
// version, so an abandoned fallback tripped the primary's healthy triple.
type servingIdentity struct {
	ProviderKey    string
	PricingVersion string
}

func servingIdentityOf(child *billingattempt.ProviderAttempt) servingIdentity {
	if child == nil {
		return servingIdentity{}
	}
	return servingIdentity{ProviderKey: child.ProviderKey, PricingVersion: child.PricingVersion}
}

// servingChild returns the provider interaction that actually served the request.
//
// It is the highest child_seq with a non-failed outcome, falling back to the
// highest child_seq at all. The fallback matters: when EVERY child failed there is
// no serving provider, and the last one is still the right key for the breaker and
// the observation — attributing a settlement to the first provider tried would
// name a provider that may have been perfectly healthy.
//
// # KNOWN LIMITATION: a failed provider's own cost is not recorded
//
// AT-14 makes the cost of a provider interaction that failed after doing work
// PLATFORM LOSS. This settlement does not record it: the resolution carries ONE
// rated figure — the serving child's — and AT-28's equations tie every other money
// field to it (`loss_amount = rated - charge` on a capped capture, and so on), so
// there is no field on the ADR-0001 wire that a second interaction's cost could go
// in. Adding it to `rated_actual` would charge the customer for the failed attempt;
// adding it to `loss_amount` would break the AT-28 validation the contract enforces.
//
// The consequence, stated so it is not rediscovered: on a failed-primary-then-
// successful-fallback generation, the primary's evidenced spend is absent from the
// settlement and from loss accounting, and an overage on the primary alone cannot
// trip its own breaker. It is bounded — the fallback path is rare and the primary
// failed, so its consumption is usually the prompt only — and closing it needs a
// linked per-child loss effect on the BILLING side, which is a B-stack change
// rather than something this side can invent a field for.
func servingChild(kids []billingattempt.ProviderAttempt) *billingattempt.ProviderAttempt {
	var last, lastOK *billingattempt.ProviderAttempt
	for i := range kids {
		k := &kids[i]
		if last == nil || k.ChildSeq > last.ChildSeq {
			last = k
		}
		if k.Billable || k.RatedActualKnown {
			if lastOK == nil || k.ChildSeq > lastOK.ChildSeq {
				lastOK = k
			}
		}
	}
	if lastOK != nil {
		return lastOK
	}
	return last
}

// intOrZero reads a nullable token count. A nil is zero rather than an error:
// the child's counts are annotations, and their absence is what
// RatedActualKnown already reports.
func intOrZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
