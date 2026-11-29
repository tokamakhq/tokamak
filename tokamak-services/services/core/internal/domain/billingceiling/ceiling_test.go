package billingceiling_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// line builds one price line at a micro-USD amount.
func line(unit domainmodel.PriceUnit, micro int64) domainmodel.PriceLine {
	return domainmodel.PriceLine{Unit: unit, Amount: domainmodel.MicroUSD(micro), Currency: "USD"}
}

// tokenCatalog is a plausible priced text model: $3/M prompt, $15/M completion.
// Price lines are micro-USD per 1000 tokens, so $3/M is 3000.
func tokenCatalog(lines ...domainmodel.PriceLine) billingceiling.Catalog {
	if len(lines) == 0 {
		lines = []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 3000),
			line(domainmodel.Per1KCompletionTokens, 15000),
		}
	}
	return billingceiling.Catalog{Lines: lines, MaxCompletionTokens: 8192, ContextLength: 200000}
}

func tokens(v int64) *int64 { return &v }

// noSafety turns the prompt-estimate margin off so the arithmetic in these tests
// is the plan's own formula and a reader can check it by hand. The margin has its
// own test below.
func noSafety() billingceiling.Config {
	// The sentinel: zero means "use the default", so only an explicit negative can
	// mean "no margin".  See billingceiling.NoInputSafetyMargin.
	return billingceiling.Config{InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin}
}

// TestCeiling_InjectsTheDocumentedDefaultWhenTheCallerDeclaresNoLimit is AZ-27's
// inject half, and the value is pinned per dialect because it is a documented
// number that a settlement is read against.
func TestCeiling_InjectsTheDocumentedDefaultWhenTheCallerDeclaresNoLimit(t *testing.T) {
	for _, tc := range []struct {
		dialect billingceiling.Dialect
		want    int64
		source  billingceiling.MaxOutputSource
	}{
		{billingceiling.DialectOpenAIChat, 4096, billingceiling.MaxOutputInjectedDefault},
		{billingceiling.DialectOpenAIResponses, 4096, billingceiling.MaxOutputInjectedDefault},
		{billingceiling.DialectAnthropicMessages, 4096, billingceiling.MaxOutputInjectedDefault},
		// Passthrough may inject NOTHING — the forward is byte-for-byte — so its
		// bound falls back to the catalog's own cap.
		{billingceiling.DialectPassthrough, 8192, billingceiling.MaxOutputFromCatalogCap},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: tc.dialect,
			Catalog: tokenCatalog(),
			Units:   billingceiling.Units{InputTokens: 1000, Requests: 1},
			Config:  noSafety(),
		})
		require.Equal(t, billingceiling.OutcomePriced, q.Outcome, "%s", tc.dialect)
		require.Equal(t, tc.want, q.EffectiveMaxOutputTokens, "%s", tc.dialect)
		require.Equal(t, tc.source, q.MaxOutputSource, "%s", tc.dialect)
		require.False(t, q.ClampedMaxOutputTokens,
			"%s: nothing was clamped — the caller asked for nothing", tc.dialect)

		// The injected figure is RECORDED on the snapshot, which is what a
		// settlement re-reads. A bound that was applied and not recorded is a bound
		// nobody can verify was applied.
		var snap struct {
			Bound struct {
				MaxOutputTokens int64  `json:"max_output_tokens"`
				MaxOutputSource string `json:"max_output_source"`
			} `json:"bound"`
		}
		require.NoError(t, json.Unmarshal(q.Snapshot, &snap))
		require.Equal(t, tc.want, snap.Bound.MaxOutputTokens, "%s", tc.dialect)
		require.Equal(t, string(tc.source), snap.Bound.MaxOutputSource, "%s", tc.dialect)
	}
}

// TestCeiling_ClampsToTheCatalogCapAndSaysSo is AZ-27's clamp half. The `clamped`
// flag is what tells the producer to reduce the OUTBOUND request: pricing the
// reduced figure while forwarding the original would bound less than the request
// can do.
func TestCeiling_ClampsToTheCatalogCapAndSaysSo(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(),
		Units: billingceiling.Units{
			InputTokens:     1000,
			MaxOutputTokens: tokens(1_000_000), // far past the model's 8192
			Requests:        1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome)
	require.Equal(t, int64(8192), q.EffectiveMaxOutputTokens)
	require.True(t, q.ClampedMaxOutputTokens)
	require.Equal(t, billingceiling.MaxOutputFromCatalogCap, q.MaxOutputSource)

	// The arithmetic, checkable by hand: 1000 prompt tokens at 3000 µUSD/1k plus
	// 8192 completion tokens at 15000 µUSD/1k.
	//   prompt     = 1000  * 3000  / 1e9 = 0.003
	//   completion = 8192  * 15000 / 1e9 = 0.12288
	require.Equal(t, "0.125880000000", q.Amount.StringFixed(12))
}

// TestCeiling_UnboundableCases enumerates every shape AZ-27 refuses 422, and the
// reason each is a refusal rather than a guess.
func TestCeiling_UnboundableCases(t *testing.T) {
	for name, in := range map[string]billingceiling.Input{
		// Nothing may be injected and the catalog declares no cap, so there is no
		// bound left at all.
		"passthrough with no declared limit and no catalog cap": {
			Dialect: billingceiling.DialectPassthrough,
			Catalog: billingceiling.Catalog{Lines: tokenCatalog().Lines},
			Units:   billingceiling.Units{InputTokens: 100, Requests: 1},
		},
		// An unpriced model. Distinct from a FREE one: see the next test.
		"no price lines at all": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{MaxCompletionTokens: 4096},
			Units:   billingceiling.Units{InputTokens: 100, Requests: 1},
		},
		// A unit this build cannot price is not a unit that costs nothing:
		// ignoring it would drop a real charge out of the bound.
		"a price unit this build does not know": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line("per_quantum_flux", 42)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 100, Requests: 1},
		},
		"a negative price": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, -1)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 100, Requests: 1},
		},
		// The catalog charges per internal-reasoning unit and the request cannot
		// bound how many it will use.
		"per_internal_reasoning with no bound": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines: []domainmodel.PriceLine{
					line(domainmodel.Per1KPromptTokens, 3000),
					line(domainmodel.PerInternalReasoning, 500),
				},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 100, Requests: 1},
		},
		// An image model priced only for tokens prices nothing an image request
		// consumes.
		"image request against a token-only catalog": {
			Dialect: billingceiling.DialectImages,
			Catalog: tokenCatalog(),
			Units:   billingceiling.Units{Images: 2, Requests: 1},
		},
		"image request with no declared count": {
			Dialect: billingceiling.DialectImages,
			Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{line(domainmodel.PerImage, 40000)}},
			Units:   billingceiling.Units{Requests: 1},
		},
		// An ABSENT price line is not a price of zero. A catalog that prices the
		// output side and not the input silently valued a 200k-token prompt at
		// nothing, which for a long-context request is most of the bill.
		"no prompt-side line for a request with a prompt": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KCompletionTokens, 15000)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 200_000, Requests: 1},
		},
		// And the converse. The output line is required UNCONDITIONALLY, because the
		// one value that used to slip through — an explicit max_tokens of 0 — still
		// gets 4096 injected, and pricing that at an absent rate makes the whole
		// output side free.
		"no completion line at all": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 1000, Requests: 1},
		},
		"no completion line and an explicit max_tokens of zero": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 1000, MaxOutputTokens: tokens(0), Requests: 1},
		},
		// A lone zero-valued per_request line used to make a TOKEN model classify as
		// FREE — which admits through FREE_STATUS_APPROVED and AT-4 makes
		// permanently undebitable.
		"only a zero per_request line on a token model": {
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: billingceiling.Catalog{
				Lines:               []domainmodel.PriceLine{line(domainmodel.PerRequest, 0)},
				MaxCompletionTokens: 4096,
			},
			Units: billingceiling.Units{InputTokens: 1000, Requests: 1},
		},
	} {
		q := billingceiling.Compute(in)
		require.Equalf(t, billingceiling.OutcomeUnboundable, q.Outcome, "%s must be 422", name)
		require.Falsef(t, q.Boundable(), "%s", name)
		require.NotEmptyf(t, q.Problem, "%s: an unactionable 422 is a support ticket", name)
		require.Truef(t, q.Amount.IsZero(), "%s", name)
	}
}

// TestCeiling_FreeIsNotTheSameAsUnpriced is the distinction the whole three-way
// outcome exists for. Both produce a zero and they mean opposite things: a
// catalog that priced every unit at zero is a FREE model (admitted through
// FREE_STATUS_APPROVED per plan §4.7), and a catalog with no rows is unmetered
// spend admitted on the strength of a missing row.
func TestCeiling_FreeIsNotTheSameAsUnpriced(t *testing.T) {
	free := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 0),
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 4096,
		},
		Units: billingceiling.Units{InputTokens: 10_000, Requests: 1},
	})
	require.Equal(t, billingceiling.OutcomeFree, free.Outcome)
	require.True(t, free.Free())
	require.True(t, free.Boundable(), "a free model IS bounded — at zero")
	require.True(t, free.Amount.IsZero())

	unpriced := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{MaxCompletionTokens: 4096},
		Units:   billingceiling.Units{InputTokens: 10_000, Requests: 1},
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, unpriced.Outcome)
	require.False(t, unpriced.Free(), "an unpriced model must never read as free")
}

// TestCeiling_PromptIsPricedAtTheDEAREST_OfPromptAndCacheRates.
//
// Cache writes are dearer than ordinary prompt tokens and the split is unknowable
// at admission. A ceiling at the ordinary rate would be exceeded by any request
// that writes cache — routinely — and every one would trip AZ-29's breaker.
func TestCeiling_PromptIsPricedAtTheDearestOfPromptAndCacheRates(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 3000),        // $3/M
				line(domainmodel.Per1KCacheCreationTokens, 3750), // $3.75/M — dearer
				line(domainmodel.Per1KCacheReadTokens, 300),      // $0.30/M — cheaper
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 4096,
		},
		Units:  billingceiling.Units{InputTokens: 1_000_000, Requests: 1},
		Config: noSafety(),
	})
	// 1e6 tokens at the CACHE-CREATION rate: 1e6 * 3750 / 1e9 = 3.75, not 3.00.
	require.Equal(t, "3.750000000000", q.Amount.StringFixed(12))
}

// TestCeiling_TheSafetyMarginInflatesThePromptAndIsCappedByTheContext.
//
// The prompt figure is a heuristic, and an under-estimate is the direction that
// trips the breaker. The margin makes that rare; the context length makes it
// impossible for the margin to exceed what the provider could physically accept.
func TestCeiling_TheSafetyMarginInflatesThePromptAndIsCappedByTheContext(t *testing.T) {
	// +25% of 1000 = 1250.
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 1_000_000),
				// A completion line is REQUIRED now: an absent one is unboundable rather
				// than free, because silently pricing the output side at zero was how a
				// catalog omission became platform loss.
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 4096,
			ContextLength:       200000,
		},
		Units:  billingceiling.Units{InputTokens: 1000, Requests: 1},
		Config: billingceiling.Config{InputSafetyBasisPoints: 2500},
	})
	require.Equal(t, int64(1250), q.EffectiveInputTokens)

	// The same margin against a 1100-token context is capped at 1100 rather than
	// 1375: the provider could not accept more, so a bound above it bounds nothing
	// extra and only over-reserves.
	capped := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 1_000_000),
				// A completion line is REQUIRED now: an absent one is unboundable rather
				// than free, because silently pricing the output side at zero was how a
				// catalog omission became platform loss.
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 4096,
			ContextLength:       1100,
		},
		Units:  billingceiling.Units{InputTokens: 1000, Requests: 1},
		Config: billingceiling.Config{InputSafetyBasisPoints: 2500},
	})
	require.Equal(t, int64(1100), capped.EffectiveInputTokens)

	// The margin can never SHRINK the bound below the estimate, whatever a
	// mis-signed configuration says.
	shrunk := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(),
		Units:   billingceiling.Units{InputTokens: 1000, Requests: 1},
		Config:  billingceiling.Config{InputSafetyBasisPoints: -9999},
	})
	require.GreaterOrEqual(t, shrunk.EffectiveInputTokens, int64(1000))
}

// TestCeiling_ImageAndPerRequestUnits covers the unit that has no token analogue
// at all. An image model typically carries NO token line, which is exactly why
// the calculator reads raw price lines rather than the collapsed token rate.
func TestCeiling_ImageAndPerRequestUnits(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectImages,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{
			line(domainmodel.PerImage, 40_000),  // $0.04 per image
			line(domainmodel.PerRequest, 1_000), // $0.001 per request
		}},
		Units: billingceiling.Units{Images: 3, Requests: 1},
	})
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome)
	// 3 * 0.04 + 1 * 0.001 = 0.121
	require.Equal(t, "0.121000000000", q.Amount.StringFixed(12))
	require.Equal(t, int64(3), q.ImagesPriced(),
		"the producer needs the priced count back so it can clamp the outbound n")
}

// TestCeiling_WebSearchUnitsAreIgnoredForAModelThatDoesNotChargeForThem.
//
// The gate substitutes a configured cap when a request enables server-side
// search. That must not inflate the ceiling of a model with no per_web_search
// line, or every search-capable request against an ordinary model would reserve
// credit for a unit it cannot consume.
func TestCeiling_WebSearchUnitsAreIgnoredForAModelThatDoesNotChargeForThem(t *testing.T) {
	without := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(),
		Units:   billingceiling.Units{InputTokens: 1000, Requests: 1},
		Config:  noSafety(),
	})
	with := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(),
		Units:   billingceiling.Units{InputTokens: 1000, Requests: 1, WebSearches: 5},
		Config:  noSafety(),
	})
	require.True(t, without.Amount.Equal(with.Amount),
		"a model with no per_web_search line must price identically either way")

	priced := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines:               append(tokenCatalog().Lines, line(domainmodel.PerWebSearch, 10_000)),
			MaxCompletionTokens: 8192,
		},
		Units:  billingceiling.Units{InputTokens: 1000, Requests: 1, WebSearches: 5},
		Config: noSafety(),
	})
	require.True(t, priced.Amount.GreaterThan(with.Amount),
		"a model that charges for search must price the bound")
}

// TestPricingVersion_IsStableOverTheLinesAndBlindToTheRequest is what makes the
// version usable as the AZ-29 breaker key. A version that varied with the prompt
// length would give every request its own triple, and a breaker keyed on it could
// never trip anything a second request would notice.
func TestPricingVersion_IsStableOverTheLinesAndBlindToTheRequest(t *testing.T) {
	cat := tokenCatalog()

	a := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat, Catalog: cat,
		Units: billingceiling.Units{InputTokens: 10, Requests: 1},
	})
	b := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat, Catalog: cat,
		Units: billingceiling.Units{InputTokens: 999_999, MaxOutputTokens: tokens(4000), Requests: 1},
	})
	require.Equal(t, a.PricingVersion, b.PricingVersion,
		"the version identifies the PRICES, not the request")
	require.NotEmpty(t, a.PricingVersion)

	// Line ORDER must not change it: the version is hashed over a canonical
	// (sorted) rendering, and the catalog read returns lines in map order.
	reordered := billingceiling.Catalog{
		Lines:               []domainmodel.PriceLine{cat.Lines[1], cat.Lines[0]},
		MaxCompletionTokens: cat.MaxCompletionTokens,
	}
	require.Equal(t, a.PricingVersion, billingceiling.PricingVersionOf(reordered.Lines))

	// A PRICE change must change it — that is the whole mechanism by which
	// correcting a mispriced row produces a version the breaker has not tripped.
	dearer := billingceiling.Catalog{Lines: []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 3001),
		line(domainmodel.Per1KCompletionTokens, 15000),
	}}
	require.NotEqual(t, a.PricingVersion, billingceiling.PricingVersionOf(dearer.Lines))
}

// TestCeiling_DuplicateUnitTakesTheMaximum. A duplicate is a catalog error, but
// the two resolutions are not equally safe: picking arbitrarily can pick the
// lower rate, and then the ceiling under-bounds every request.
func TestCeiling_DuplicateUnitTakesTheMaximum(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 1000),
				line(domainmodel.Per1KPromptTokens, 9000),
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 4096,
		},
		Units:  billingceiling.Units{InputTokens: 1_000_000, Requests: 1},
		Config: noSafety(),
	})
	require.Equal(t, "9.000000000000", q.Amount.StringFixed(12))
}

// TestCeiling_AmountNeverExceedsTheCanonicalScale. The coordinator refuses a
// ceiling with more precision than the wire can carry, with a message about the
// grant rather than the request — so rounding has to happen where the figure is
// made.
func TestCeiling_AmountNeverExceedsTheCanonicalScale(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			// 1 µUSD per 1k tokens is 1e-9 per token: three tokens is 3e-9, well
			// inside scale 12, but the division is what could produce a repeating
			// expansion.
			Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 7)},
			MaxCompletionTokens: 4096,
		},
		Units:  billingceiling.Units{InputTokens: 3, Requests: 1},
		Config: noSafety(),
	})
	require.GreaterOrEqual(t, q.Amount.Exponent(), int32(-billingceiling.Scale))
}

// TestCeiling_AnOverflowingOutputCountIsRefusedRatherThanPricedFree pins the
// exploit that made this check exist, and it is a money test rather than an
// arithmetic one.
//
// Two factors reach the completion multiply with no bound of their own.
// boundOutput returns the caller's `max_tokens` VERBATIM when the catalog declares
// no max_completion_tokens (a documented normal state), and `choices` is floored
// at one but never capped here. In native int64 `tokens * choices` wraps silently,
// and every landing place is a wrong answer that fails in the unsafe direction:
//
//   - Wrapping NEGATIVE makes perThousand read the count as nothing to charge for,
//     so the output side — the whole cost of a generation — prices at zero.
//   - With no prompt tokens to carry the total, the quote then comes out FREE,
//     which is strictly worse than a small number: FREE is admitted through
//     FREE_STATUS_APPROVED with no hold at all, and creditgate's unboundable
//     override only replaces a PRICED quote, so nothing downstream can catch it.
//   - Wrapping to a small POSITIVE number is quieter and just as wrong: the quote
//     is priced, for a handful of tokens, on a request that can produce 2^62.
//
// In every case MustApplyMaxOutputTokens is false — the caller's own figure was
// the one "priced" — so the oversized parameters are forwarded unchanged. That is
// unmetered spend admitted on an overflow, which is the exact thing AZ-27 exists
// to refuse.
func TestCeiling_AnOutputCountOverflowCannotPriceARequestFree(t *testing.T) {
	// No MaxCompletionTokens: the catalog declares no cap, so boundOutput has
	// nothing to clamp the caller's figure to and passes it through as sent.
	uncapped := billingceiling.Catalog{Lines: tokenCatalog().Lines}

	for name, tc := range map[string]struct {
		dialect billingceiling.Dialect
		units   billingceiling.Units
	}{
		// The headline exploit: 2^62 x 2 wraps to exactly MinInt64, the whole total
		// is zero, and the outcome was OutcomeFree.
		"wraps negative, and with no prompt the whole quote was free": {
			dialect: billingceiling.DialectPassthrough,
			units: billingceiling.Units{
				InputTokens: 0, MaxOutputTokens: tokens(int64(1) << 62), Choices: 2, Requests: 1,
			},
		},
		// The same wrap with an ordinary prompt. The outcome was priced, but for the
		// prompt side alone: a $0.003 hold authorizing 2 x 2^62 output tokens.
		"wraps negative, and with a prompt the quote covered the prompt only": {
			dialect: billingceiling.DialectPassthrough,
			units: billingceiling.Units{
				InputTokens: 1000, MaxOutputTokens: tokens(int64(1) << 62), Choices: 2, Requests: 1,
			},
		},
		// (2^62+1) x 4 wraps to 4. Priced, plausible-looking, and four tokens is not
		// a bound on 2^62.
		"wraps to a small positive count": {
			dialect: billingceiling.DialectOpenAIChat,
			units: billingceiling.Units{
				InputTokens: 0, MaxOutputTokens: tokens((int64(1) << 62) + 1), Choices: 4, Requests: 1,
			},
		},
		// The other factor. A modest output bound with an absurd `n` overflows just
		// as well, so the check cannot live on max_tokens alone.
		"overflows through the choice count rather than the token count": {
			dialect: billingceiling.DialectOpenAIChat,
			units: billingceiling.Units{
				InputTokens: 1000, MaxOutputTokens: tokens(4096), Choices: int64(1) << 52, Requests: 1,
			},
		},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: tc.dialect,
			Catalog: uncapped,
			Units:   tc.units,
			Config:  noSafety(),
		})

		// REFUSED, not clamped and not floored at the pricing boundary. Flooring the
		// wrapped product at perThousand would price a bound nobody stated while the
		// original parameters still went to the provider; AZ-27 answers
		// unboundable-and-unclampable with a 422 before any hold.
		//
		// The refusal now comes from the AMOUNT rather than from the token count —
		// these all price in the trillions, past what numeric(24,12) can carry — which
		// is the honest reason: what cannot be bounded is the money.
		require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome,
			"%s: a ceiling this large cannot be represented, so it must be refused", name)
		require.False(t, q.Free(),
			"%s: a wrapped-around zero is not a free model — FREE would be admitted "+
				"through FREE_STATUS_APPROVED with no hold at all", name)
		require.True(t, q.Amount.IsZero(), "%s: an unboundable quote carries no amount", name)
		require.NotEmpty(t, q.Problem, "%s: the 422 detail is what makes the answer actionable", name)
		require.NotEmpty(t, q.PricingVersion,
			"%s: AdmitRequest.validate requires a version even for a refusal", name)
	}
}

// TestCeiling_AFreeModelStaysFreeHoweverLargeTheCountsAre is the other side of
// the overflow fix, and getting it wrong is how a safe-looking fix refuses
// legitimate traffic.
//
// A catalog whose completion rate is an EXPLICIT ZERO prices this request at zero
// however many output tokens it asks for — nothing times anything is nothing, and
// arbitrary-precision arithmetic has no intermediate to overflow. An earlier
// version of this fix refused on the int64 token product instead, before knowing
// what the tokens were worth, and turned exactly this catalog into a 422.
//
// "Priced at zero" and "priced by nobody" must keep producing the same number and
// different decisions, which is why the three-way outcome exists at all.
func TestCeiling_AFreeModelStaysFreeHoweverLargeTheCountsAre(t *testing.T) {
	free := billingceiling.Catalog{Lines: []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 0),
		line(domainmodel.Per1KCompletionTokens, 0),
	}}

	for name, units := range map[string]billingceiling.Units{
		"an ordinary request": {
			InputTokens: 1000, MaxOutputTokens: tokens(4096), Choices: 2, Requests: 1,
		},
		// The counts that used to wrap. They cost nothing here, so they bound
		// nothing, so there is nothing to refuse.
		"counts whose int64 product would wrap": {
			InputTokens: 1000, MaxOutputTokens: tokens(int64(1) << 62), Choices: 2, Requests: 1,
		},
		"the largest counts expressible at all": {
			InputTokens: math.MaxInt64, MaxOutputTokens: tokens(math.MaxInt64),
			Choices: math.MaxInt64, Requests: 1,
		},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: free,
			Units:   units,
			Config:  noSafety(),
		})
		require.Equal(t, billingceiling.OutcomeFree, q.Outcome,
			"%s: every unit this request consumes is priced at zero", name)
		require.True(t, q.Free(), "%s", name)
		require.True(t, q.Amount.IsZero(), "%s", name)
	}
}

// TestCeiling_AnAmountTheWireCannotCarryIsRefused pins the magnitude half of the
// canonical-scale constraint, which had no guard anywhere before.
//
// Both sides store money as numeric(24,12): twelve digits for the whole part. A
// ceiling past that cannot be written to the column the hold lives in, so sending
// it would fail on the database AFTER core had committed to the figure — a 500
// naming a numeric field rather than a 422 naming the request. atCanonicalScale
// and the coordinator's exponent check already handle the fractional half; this
// is the other end of the same problem.
func TestCeiling_AnAmountTheWireCannotCarryIsRefused(t *testing.T) {
	dear := billingceiling.Catalog{Lines: []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 3000),
		line(domainmodel.Per1KCompletionTokens, 15000),
	}}

	// 1e11 output tokens at $15/M is $1.5e6 — large, representable, settleable, priced.
	//
	// THIS FIGURE MOVED WHEN C2 LANDED, and the reason is worth stating rather than
	// silently editing: there are now TWO magnitude bounds, and the tighter one is
	// not this file's. The wire bound below is about the numeric(24,12) column money
	// is stored in; the settlement bound is about the int64 at 1e-12 that a
	// settlement's money record is validated in, and it bites two hundred thousand
	// times earlier, at about $9.22M. A ceiling between them is representable
	// everywhere it is stored and resolvable nowhere — see the middle case.
	under := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: dear,
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(100_000_000_000), Choices: 1, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, under.Outcome,
		"an enormous but representable ceiling is a bound, and a bound is priced — the "+
			"caller is then refused for insufficient credit, which is the honest answer")
	require.True(t, under.Amount.IsPositive())

	// 1e15 output tokens at $15/M is $1.5e10: inside the wire's twelve whole digits
	// and far outside what a settlement can represent. Authorizing it would create a
	// hold no settler and no finalizer pass could ever resolve — the same customer's
	// credit held forever, deterministically.
	unsettleable := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: dear,
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(1_000_000_000_000_000), Choices: 1, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, unsettleable.Outcome)
	require.Contains(t, unsettleable.Problem, "a settlement can represent",
		"between the two bounds the refusal must name the settlement, not the wire — an "+
			"operator told the wrong constraint widens the wrong column")

	// 1e18 output tokens at $15/M is $1.5e13, past the twelve whole digits.
	over := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: dear,
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(1_000_000_000_000_000_000), Choices: 1, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, over.Outcome)
	require.Contains(t, over.Problem, "billing wire",
		"the detail must name the real constraint, so the answer is actionable")

	// AND THE TWO BOUNDS ARE ORDERED, which is what makes the two messages reachable.
	// If the settlement's bound ever rose above the wire's, the middle case above
	// would start reporting the wire and this assertion would say so first.
	require.True(t, billingceiling.MaxSettleableAmount().LessThan(
		decimal.RequireFromString("999999999999.999999999999")),
		"the settlement bound is the binding one; a change that reversed them would "+
			"silently change which constraint every refusal names")
}

// TestCeiling_TheOverflowRefusalCannotBiteALegitimateRequest is the other half of
// the fix, and the half a bad fix fails: a refusal that also refuses real traffic
// is an availability regression traded for a money bug.
//
// The threshold is 2^63 BILLABLE TOKENS, which at any real completion rate is a
// ceiling of billions of dollars. Nothing a model can produce approaches it.
func TestCeiling_TheOverflowRefusalCannotBiteALegitimateRequest(t *testing.T) {
	uncapped := billingceiling.Catalog{Lines: tokenCatalog().Lines}

	for name, units := range map[string]billingceiling.Units{
		"the largest output bound any current model declares, x the usual n": {
			InputTokens: 200_000, MaxOutputTokens: tokens(200_000), Choices: 8, Requests: 1,
		},
		"a million output tokens across a hundred completions": {
			InputTokens: 1_000_000, MaxOutputTokens: tokens(1_000_000), Choices: 100, Requests: 1,
		},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: uncapped,
			Units:   units,
			Config:  noSafety(),
		})
		require.Equal(t, billingceiling.OutcomePriced, q.Outcome,
			"%s: this is representable, so it must be priced rather than refused", name)
		require.True(t, q.Amount.IsPositive(), "%s", name)
	}

	// A TOKEN PRODUCT PAST int64 IS FORMED RATHER THAN WRAPPED, which is the property
	// this test exists for and the one the old int64 threshold could not express.
	//
	// 1e18 tokens on each of 100 completions is 1e20 billable tokens — ten times
	// MaxInt64, so the old native multiply could not even produce the figure. It
	// prices to $1e11, and with C2 merged that IS refused: the settlement's money
	// record tops out near $9.22M, so a hold of $1e11 would have no resolver. But the
	// refusal has to be a statement about the MONEY, and the amount in its message is
	// the proof — a wrapped product would name a different figure or none at all.
	cheap := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 1),
			line(domainmodel.Per1KCompletionTokens, 1),
		}},
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(1_000_000_000_000_000_000),
			Choices: 100, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, cheap.Outcome)
	require.Contains(t, cheap.Problem, "100000000000.000001",
		"1e20 tokens at 1 µUSD/1k = $1e11, plus 1000 prompt tokens at the same rate — "+
			"the refusal must name the amount it computed, or it is refusing the token "+
			"count under another name")
	require.Contains(t, cheap.Problem, "a settlement can represent")

	// And the same arithmetic UNDER the settlement bound is priced, which is what
	// keeps the paragraph above a statement about the amount rather than about size.
	// 9e15 billable tokens at 1 µUSD/1k is $9e6 — past MaxInt64 once multiplied by
	// the rate's 1e6, inside what a settlement can carry.
	big := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 1),
			line(domainmodel.Per1KCompletionTokens, 1),
		}},
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(1_000_000_000_000_000),
			Choices: 9, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, big.Outcome,
		"a product past int64 is not the same thing as a cost past what can hold it")
	require.Equal(t, "9000000.000001000000", big.Amount.StringFixed(12))

	// And the clamp still takes precedence over the refusal. A catalog that
	// declares a cap bounds the caller's absurd figure at the cap, which is
	// AZ-27's own order: clamp first, refuse only what no clamp reaches.
	clamped := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(), // MaxCompletionTokens: 8192
		Units: billingceiling.Units{
			InputTokens: 1000, MaxOutputTokens: tokens(int64(1) << 62), Choices: 2, Requests: 1,
		},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, clamped.Outcome,
		"a declared cap is a clamp, and AZ-27 clamps before it refuses")
	require.Equal(t, int64(8192), clamped.EffectiveMaxOutputTokens)
	require.True(t, clamped.ClampedMaxOutputTokens)
	//   prompt     = 1000 * 3000 / 1e9          = 0.003
	//   completion = 8192 * 2 * 15000 / 1e9     = 0.24576
	require.Equal(t, "0.248760000000", clamped.Amount.StringFixed(12))
}

// TestCeiling_TheSafetyMarginSurvivesCountsThatUsedToWrapIt is the input side of
// the same defect, and it pins why the old `if inflated < tokens` line was not a
// guard — and then why refusing on the overflow was not the fix either.
//
// int64 wrap-around lands wherever the low 64 bits fall, not necessarily below the
// original value. 2500 is 625 x 4, so `tokens * 2500` for tokens = 2^62 is a whole
// multiple of 2^64 and wraps to exactly ZERO; for 2^62+1 it wraps to 2500. Both
// land at or ABOVE `tokens`, both sail past a guard that only looks downward, and
// both silently dropped the entire 25% margin. Under-bounding the prompt is the
// money-leak direction, and it travels: PricedUnits carries this pre-clamp figure
// into the fallback re-price.
//
// The margin is now computed in decimal, so these counts are not refused either —
// they are simply CORRECT. An intermediate that does not fit in int64 says nothing
// about whether the result does.
func TestCeiling_TheSafetyMarginSurvivesCountsThatUsedToWrapIt(t *testing.T) {
	withMargin := billingceiling.Config{InputSafetyBasisPoints: 2500}

	// Priced at 1 µUSD/1k and with no context length, so the inflated figure is
	// visible rather than clamped, and an enormous prompt does not trip the separate
	// wire-magnitude bound — which is a different test.
	cheap := billingceiling.Catalog{Lines: []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 1),
		line(domainmodel.Per1KCompletionTokens, 1),
	}, MaxCompletionTokens: 8192}

	// The band the `+9999` round-up refused: the product does not fit, but the
	// RESULT (about 4.6e15) fits with room to spare — and at 1 µUSD/1k it prices to
	// about $4.6M, inside what a settlement can represent, so it is a priced bound
	// and the effective count is directly observable.
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: cheap,
		Units:   billingceiling.Units{InputTokens: math.MaxInt64/2500 + 1, Requests: 1},
		Config:  withMargin,
	})
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome,
		"the margin is representable, so this is a bound and must be priced")
	require.Equal(t, int64(4611686018427389), q.EffectiveInputTokens,
		"the full 25% margin must be applied, not dropped and not wrapped")

	// THE TWO WRAP CASES PRICE PAST WHAT A SETTLEMENT CAN CARRY, so with C2 merged
	// they are refused — and the refusal is where the margin is now observable,
	// because the amount it names is the priced figure.
	//
	// That is not a weaker test. A wrap to zero would price 2^62 tokens at $4.61e9
	// and a correct margin prices 2^62 x 1.25 at $5.76e9: the two differ in the
	// message, so the assertion still separates "the margin was applied" from "the
	// margin was silently dropped", which is the entire subject of this test.
	//
	// The trailing 0.000004096 in each expected figure is the injected 4096-token
	// default output at the same 1 µUSD/1k — priced, as it must be.
	for name, tc := range map[string]struct {
		in   int64
		want string
	}{
		// Used to wrap to 0, so the old guard saw inflated == tokens and allowed it,
		// dropping the margin entirely. 2^62 is the only count under MaxInt64 whose
		// product with 2500 is a whole multiple of 2^64.
		"a count whose product wrapped to exactly zero": {
			int64(1) << 62, "5764607523.034238976",
		},
		// Used to wrap to 2500, giving inflated = tokens + 1.
		"a count whose product wrapped to a small positive": {
			(int64(1) << 62) + 1, "5764607523.034238978",
		},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: cheap,
			Units:   billingceiling.Units{InputTokens: tc.in, Requests: 1},
			Config:  withMargin,
		})
		require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome,
			"%s: %s exceeds what a settlement can represent", name, tc.want)
		require.Contains(t, q.Problem, tc.want,
			"%s: the refusal must name the POST-MARGIN amount", name)
		require.NotContains(t, q.Problem, "4611686018.427",
			"%s: naming the PRE-margin amount is the dropped-margin bug wearing a "+
				"refusal — the 25%% is the money and it must be in the figure", name)
	}

	// A total that genuinely cannot fit IS refused — the honest case, and the only
	// one left. tokens x 1.25 past MaxInt64 has no representable answer.
	over := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: cheap,
		Units:   billingceiling.Units{InputTokens: math.MaxInt64 - 1000, Requests: 1},
		Config:  withMargin,
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, over.Outcome,
		"a margin that cannot be applied is not a margin of zero")
	require.NotEmpty(t, over.Problem)

	// And the margin is still applied exactly where it always was: +25%, rounded up.
	normal := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: tokenCatalog(),
		Units:   billingceiling.Units{InputTokens: 1001, Requests: 1},
		Config:  withMargin,
	})
	require.Equal(t, int64(1252), normal.EffectiveInputTokens,
		"1001 + ceil(1001*2500/10000) = 1001 + 251")
}
