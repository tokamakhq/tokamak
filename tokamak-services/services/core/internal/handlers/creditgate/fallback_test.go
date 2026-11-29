package creditgate_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingattempt"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// ── DispatchFallback: the second provider, against the first one's hold ──────
//
// DispatchFallback re-prices the request for the provider it is falling back TO
// and refuses when that ceiling exceeds the hold the attempt already froze. It is
// new money logic reached from chat_handler.go and messages_handler.go, and until
// these tests it had no coverage at all — which matters because the two ways to
// get the comparison wrong fail in opposite and equally expensive directions:
//
//   - Inverted or absent, a dearer fallback is served on a hold that never
//     covered it. AT-28d caps the customer debit at the authorized amount and the
//     excess becomes platform loss, on every fallback, with no breaker trip that
//     names the provider responsible.
//   - Too strict, and every legitimate fallback is blocked. The primary has
//     already failed by the time this runs, so over-refusing here turns a
//     recoverable upstream 429 into a hard error for the caller — an availability
//     regression on exactly the path that exists to prevent one.
//
// So both branches are pinned, and so is the boundary between them.

// fallbackProbe records what DispatchFallback did.
//
// It captures the error VALUE rather than a rendered body because the contract is
// errors.Is(err, ErrFallbackExceedsHold) — that sentinel is what the producers
// branch on, and a test that matched on message text would pass against a handler
// that returned the right words with the wrong type.
type fallbackProbe struct {
	plan creditgate.FallbackPlan

	// primaryFails makes the first provider call return an error, which is what
	// really happens before a fallback. It is OFF for the hold-comparison tests,
	// and TestDispatchFallback_AfterAFailedPrimaryIsRefusedByTheStateMachine below
	// is why: a failed primary strands the attempt UNCERTAIN, and the coordinator
	// then refuses to open ANY further call — so a test that failed the primary
	// would never reach the ceiling comparison it means to be testing, and would
	// pass for the wrong reason.
	primaryFails bool

	primaryContacted  bool
	fallbackContacted bool
	err               error
	held              string
}

// mountFallback registers a producer shaped like the real fallback path: admit,
// contact the primary, then offer the SAME ticket to DispatchFallback.
//
// It goes through a mounted route rather than building a Ticket directly because
// it has to: Ticket.dialect and Ticket.units are unexported, and they are the two
// fields the re-price depends on. A hand-built ticket would re-price against a
// zero dialect and empty units and quietly test nothing.
func (r *rig) mountFallback(path string, build func(*gin.Context) creditgate.Request, probe *fallbackProbe) {
	r.engine.POST(path, func(c *gin.Context) {
		setPrincipal(c)
		ticket, err := r.gate.Admit(c.Request.Context(), c, build(c))
		if err != nil {
			if creditgate.WriteAdmissionRefusal(c, err) {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if a := ticket.Decision.Attempt; a != nil && a.AuthorizedAmount != nil {
			probe.held = a.AuthorizedAmount.String()
		}

		_ = r.gate.Dispatch(c.Request.Context(), ticket,
			func(context.Context, uuid.UUID) error {
				probe.primaryContacted = true
				if probe.primaryFails {
					return errors.New("primary provider: 429 rate limited")
				}
				return nil
			})

		// BY POINTER, which is C2's change and not an accident of the call: the
		// fallback records the served interaction's identity ON the ticket, so the
		// settlement rates against the provider that actually answered. Passing a copy
		// would leave the producer's ticket naming the primary and rate the request at
		// the wrong prices.
		probe.err = r.gate.DispatchFallback(c.Request.Context(), &ticket, probe.plan,
			func(context.Context, uuid.UUID) error {
				probe.fallbackContacted = true
				return nil
			})
		c.JSON(http.StatusOK, gin.H{"execution_id": ticket.ExecutionID.String()})
	})
}

// fallbackCatalog builds a priced catalog for the provider being fallen back to,
// at the given per-1000-token rates. The primary (paidModel) is 3000 prompt /
// 15000 completion with the same caps, so passing those values reproduces the
// primary's own price exactly.
func fallbackCatalog(prompt, completion int64) *pricing.Catalog {
	return &pricing.Catalog{
		Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, prompt),
			line(domainmodel.Per1KCompletionTokens, completion),
		},
		MaxCompletionTokens: 8192,
		ContextLength:       200000,
	}
}

// TestDispatchFallback_WithinTheHoldIsServed is the availability half.
//
// The hold is the primary's own ceiling, so a fallback at or below the primary's
// prices must go through. If it did not, every fallback would be refused and the
// path would be dead code that only ever converted a retryable upstream failure
// into a hard one.
//
// The primary's ceiling, checkable by hand: 1000 prompt tokens at 3000 µUSD/1k
// plus the injected 4096-token output bound at 15000 µUSD/1k.
//
//	prompt     = 1000 * 3000  / 1e9 = 0.003
//	completion = 4096 * 15000 / 1e9 = 0.06144
//	                                = 0.06444
//
// The primary here SUCCEEDS, which is not what triggers a fallback in production.
// That is deliberate and it is not the shape being dodged: a failed primary
// strands the attempt UNCERTAIN and the coordinator then refuses to open any
// further call at all, so a test written that way would never reach the ceiling
// comparison and would pass on a refusal that has nothing to do with the hold.
// TestDispatchFallback_AfterAFailedPrimaryIsRefusedByTheStateMachine covers that
// shape on its own, and explains why it is C2's to resolve.
func TestDispatchFallback_WithinTheHoldIsServed(t *testing.T) {
	for name, catalog := range map[string]*pricing.Catalog{
		// Strictly cheaper: the ordinary case, a cheaper provider standing in.
		"a cheaper fallback": fallbackCatalog(2000, 10000),
		// EXACTLY the hold. The comparison is GreaterThan, not GreaterOrEqual, and
		// that is deliberate: a fallback priced identically to the primary is
		// covered to the last digit by the hold the primary's price produced.
		// Refusing it would refuse the commonest fallback of all — the same model
		// on a second provider at list price.
		"a fallback priced exactly at the hold": fallbackCatalog(3000, 15000),
	} {
		r := buildRig(t, newPeer(), billing.CeilingAuthority)
		probe := &fallbackProbe{plan: creditgate.FallbackPlan{
			ProviderKey: "fallback-provider",
			Catalog:     catalog,
		}}
		r.mountFallback("/chat", chatRequest(paidModel), probe)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusOK, rec.Code, "%s: body %s", name, rec.Body.String())
		require.True(t, probe.primaryContacted, "%s", name)
		require.NoError(t, probe.err, "%s: this fallback fits the hold", name)
		require.True(t, probe.fallbackContacted,
			"%s: a fallback within its hold must actually reach the provider", name)
		require.Equal(t, "0.06444", probe.held,
			"%s: the hold is the PRIMARY's ceiling, which is what the fallback is measured "+
				"against", name)

		children := r.attempts.providers()
		require.Len(t, children, 2, "%s: the primary child and the fallback child", name)
		primary, fallback := children[0], children[1]
		require.Equal(t, "anthropic", primary.ProviderKey, "%s", name)
		require.Equal(t, "fallback-provider", fallback.ProviderKey, "%s", name)
		require.Equal(t, 1, primary.ChildSeq, "%s", name)
		require.Equal(t, 2, fallback.ChildSeq, "%s", name)

		// A FALLBACK IS A SECOND INTERACTION AND NEEDS ITS OWN REQUEST KEY. A retry
		// must present the COMMITTED key, or a provider honouring request
		// idempotency bills one generation twice; a fallback must present a NEW one,
		// or a settlement summing the children counts one interaction twice. That is
		// why DispatchFallback is a separate method rather than a flag.
		require.NotNil(t, primary.RequestKey, "%s", name)
		require.NotNil(t, fallback.RequestKey, "%s", name)
		require.NotEqual(t, *primary.RequestKey, *fallback.RequestKey, "%s", name)

		// AND ITS OWN PRICING VERSION (AT-13). A fallback rated at the parent's is
		// rated against a catalog that never applied to it — and the AZ-29 breaker
		// key derived from it would name the PRIMARY's triple, so a mispriced
		// fallback would take a healthy route offline instead of its own.
		require.NotEmpty(t, fallback.PricingVersion, "%s", name)
		if name == "a cheaper fallback" {
			require.NotEqual(t, primary.PricingVersion, fallback.PricingVersion,
				"%s: different prices must content-address to a different version", name)
		}
	}
}

// TestDispatchFallback_OverTheHoldIsRefusedBeforeContact is the money half, and
// the assertion that matters most is the negative one: the provider is never
// reached. A refusal that still made the call would be a log line, not a bound.
func TestDispatchFallback_OverTheHoldIsRefusedBeforeContact(t *testing.T) {
	for name, plan := range map[string]creditgate.FallbackPlan{
		// A dearer provider — the case the check exists for.
		"a dearer fallback": {
			ProviderKey: "expensive-provider",
			Catalog:     fallbackCatalog(3000, 30000),
		},
		// ONE MICRO-USD DEARER, which pins the direction of the comparison. An
		// inverted or absent test would let this through, and a test that only used
		// the obviously-dearer catalog above could not tell the difference.
		"a fallback dearer by the smallest representable amount": {
			ProviderKey: "expensive-provider",
			Catalog:     fallbackCatalog(3000, 15001),
		},
		// NO CATALOG AT ALL. A fallback whose price cannot be established cannot be
		// shown to fit the hold, and AZ-27 refuses what cannot be bounded — so this
		// must not silently inherit the primary's version and dispatch unchecked,
		// which is what an earlier version did by making the re-price conditional.
		"no catalog supplied": {
			ProviderKey: "unknown-provider",
		},
		// A catalog that exists but prices nothing this request consumes: the
		// completion line is missing, so the output side would be priced at zero.
		"a fallback catalog with no completion line": {
			ProviderKey: "half-priced-provider",
			Catalog: &pricing.Catalog{
				Lines: []domainmodel.PriceLine{
					line(domainmodel.Per1KPromptTokens, 3000),
				},
				MaxCompletionTokens: 8192,
				ContextLength:       200000,
			},
		},
	} {
		r := buildRig(t, newPeer(), billing.CeilingAuthority)
		probe := &fallbackProbe{plan: plan}
		r.mountFallback("/chat", chatRequest(paidModel), probe)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusOK, rec.Code, "%s: body %s", name, rec.Body.String())
		require.True(t, probe.primaryContacted,
			"%s: the primary ran, so the fallback is a genuine second interaction", name)

		require.Error(t, probe.err, "%s", name)
		require.ErrorIs(t, probe.err, creditgate.ErrFallbackExceedsHold,
			"%s: the producers branch on this sentinel, so the type is the contract", name)
		require.False(t, probe.fallbackContacted,
			"%s: refused BEFORE contact — a hold that is checked after the provider has "+
				"already been asked bounds nothing", name)

		// The attempt keeps its hold and settles against the primary's failed child,
		// which AT-14 already makes platform loss. No second child is opened for a
		// provider that was never contacted.
		children := r.attempts.providers()
		require.Len(t, children, 1,
			"%s: only the primary's child — a refused fallback is not an interaction", name)
		require.Equal(t, "anthropic", children[0].ProviderKey, "%s", name)
	}
}

// TestDispatchFallback_AfterAFailedPrimaryIsRefusedByTheStateMachine pins a
// CONFLICT rather than a desired behaviour, and it is written down because
// discovering it from the passing tests above would be impossible.
//
// Every real fallback follows a FAILED primary — that is the only thing that
// triggers one (chat_handler.go and messages_handler.go both reach it from
// isRateLimitError). But Coordinator.Dispatch answers a failed provider call by
// stranding the attempt to UNCERTAIN (callshape.go S6, AT-8: no cancellation path
// exists past DISPATCHING), and OpenProviderCall admits a call only from ADMITTED,
// DISPATCHING or PROVIDER_ACCEPTED — "UNCERTAIN and SETTLING are the finalizer's"
// (coordinator.go). So the fallback is refused ErrProviderCallNotOpenable before
// its ceiling is ever compared against the hold.
//
// TWO RULES THAT ARE EACH RIGHT AND DISAGREE. AT-13 says a resolved interaction
// may be followed by a fallback; AT-8/AT-9 say a failed call leaves an outcome
// only evidence can settle. A 429 is the case that breaks the tie badly: the
// provider definitively generated nothing, so there is nothing uncertain about it,
// but Dispatch cannot tell a definite refusal from a lost response and strands
// both.
//
// The money is SAFE either way — the hold stays, the failed child is evidence, and
// AT-14 already makes it platform loss. What is lost is availability: the fallback
// never runs, and chat_handler.go swallows the error into BuildFallbackResponse,
// so the caller gets a synthetic answer rather than the fallback provider's real
// one. Resolving it means either letting a caller declare a failure DEFINITE, or
// letting OpenProviderCall admit a fallback from UNCERTAIN when every child has
// resolved — both changes to the finalizer's contract, which is C2's.
//
// This test exists so that stays a decision rather than a surprise: when C2
// resolves it, this test fails and says so.
func TestDispatchFallback_AfterAFailedPrimaryIsRefusedByTheStateMachine(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	probe := &fallbackProbe{
		primaryFails: true,
		plan: creditgate.FallbackPlan{
			ProviderKey: "fallback-provider",
			// Comfortably within the hold, so nothing here refuses on price.
			Catalog: fallbackCatalog(1000, 5000),
		},
	}
	r.mountFallback("/chat", chatRequest(paidModel), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, probe.primaryContacted)

	require.Error(t, probe.err,
		"if this now succeeds, the AT-13/AT-8 conflict described above has been resolved — "+
			"delete this test and fold the failed-primary shape into the tests above, which "+
			"are the ones that then become reachable in production")
	require.NotErrorIs(t, probe.err, creditgate.ErrFallbackExceedsHold,
		"the refusal is the attempt's STATE, not its ceiling: this fallback is cheaper than "+
			"the primary and fits the hold easily")
	require.ErrorContains(t, probe.err, "admits no provider call")
	require.False(t, probe.fallbackContacted)
}

// TestDispatchFallback_ABypassedTicketNeedsNoCatalog is the other side of the
// mandatory-catalog rule, and it is why that rule is scoped to admitted tickets.
//
// A DISABLED or unenrolled org holds nothing, so there is no hold for a fallback
// to exceed and nothing for a catalog to be compared against. Demanding one there
// would refuse fallbacks for orgs that are never charged — a bound with nothing to
// protect, taken out of the availability budget.
func TestDispatchFallback_ABypassedTicketNeedsNoCatalog(t *testing.T) {
	peer := newPeer()
	peer.mode = billingattempt.ModeDisabled
	r := buildRig(t, peer, billing.CeilingAuthority)

	probe := &fallbackProbe{plan: creditgate.FallbackPlan{ProviderKey: "fallback-provider"}}
	r.mountFallback("/chat", chatRequest(paidModel), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.NoError(t, probe.err,
		"a bypassed ticket holds nothing, so no catalog is needed to show a fallback fits it")
	require.True(t, probe.fallbackContacted)
	require.Zero(t, r.peer.authorizes, "a disabled org takes no hold at all")
}
