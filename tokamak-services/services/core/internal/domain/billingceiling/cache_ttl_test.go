package billingceiling_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// 1h and 5m cache writes are metered separately. These tests
// are the epic's money gates.

// preSplitCatalog is a catalog as it stands before any 1h line exists: Anthropic
// list ratios on a $3/M model (5m write 1.25x, read 0.1x).
func preSplitCatalog() billingceiling.Catalog {
	return billingceiling.Catalog{
		Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 3000),
			line(domainmodel.Per1KCompletionTokens, 15000),
			line(domainmodel.Per1KCacheCreationTokens, 3750),
			line(domainmodel.Per1KCacheReadTokens, 300),
		},
		MaxCompletionTokens: 8192,
		ContextLength:       200000,
	}
}

// splitCatalog adds the 1h write line at 2x base input.
func splitCatalog() billingceiling.Catalog {
	c := preSplitCatalog()
	c.Lines = append(c.Lines, line(domainmodel.Per1KCacheCreation1hTokens, 6000))
	return c
}

// TestRate_ASnapshotFrozenBeforeTheSplitPricesOneHourWritesAtTheCacheWriteRate:
// a snapshot with no 1h line, settled against usage that carries 1h tokens,
// charges them at the cache-creation rate and never at zero.
func TestRate_ASnapshotFrozenBeforeTheSplitPricesOneHourWritesAtTheCacheWriteRate(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: preSplitCatalog(),
		Units:   billingceiling.Units{InputTokens: 10_000, MaxOutputTokens: tokens(0), Requests: 1},
		Config:  noSafety(),
	})
	require.True(t, q.Boundable(), q.Problem)

	allOneHour, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{
		CacheWriteTokens: 1_000_000, CacheWrite1hTokens: 1_000_000,
	})
	require.NoError(t, err)
	// 1e6 tokens at the 5m write rate: 1e6 * 3750 / 1e9 = 3.75.
	require.Equal(t, "3.750000000000", allOneHour.StringFixed(12))

	allFiveMinute, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{
		CacheWriteTokens: 1_000_000,
	})
	require.NoError(t, err)
	require.True(t, allOneHour.Equal(allFiveMinute),
		"with no 1h line, a 1h write costs exactly what a 5m write does")
}

// TestRate_OneHourWritesSettleAtTheOneHourLine: with a 1h line, the 1h part
// settles at its own rate and the rest of the writes at the 5m rate.
func TestRate_OneHourWritesSettleAtTheOneHourLine(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: splitCatalog(),
		Units:   billingceiling.Units{InputTokens: 10_000, MaxOutputTokens: tokens(0), Requests: 1},
		Config:  noSafety(),
	})
	require.True(t, q.Boundable(), q.Problem)

	got, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{
		PromptTokens:       1_000_000,
		CacheReadTokens:    1_000_000,
		CacheWriteTokens:   3_000_000,
		CacheWrite1hTokens: 1_000_000,
	})
	require.NoError(t, err)
	// prompt 3.00 + read 0.30 + 2e6 5m writes 7.50 + 1e6 1h writes 6.00 = 16.80
	require.Equal(t, "16.800000000000", got.StringFixed(12))
}

// TestRate_AOneHourFigureOutsideTheTotalIsRefused: 1h is a subset of the total,
// so a larger (or negative) 1h figure is an unratable report, not a charge.
func TestRate_AOneHourFigureOutsideTheTotalIsRefused(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: splitCatalog(),
		Units:   billingceiling.Units{InputTokens: 10, MaxOutputTokens: tokens(0), Requests: 1},
		Config:  noSafety(),
	})
	for _, obs := range []billingceiling.Observed{
		{CacheWriteTokens: 10, CacheWrite1hTokens: 11},
		{CacheWriteTokens: 10, CacheWrite1hTokens: -1},
	} {
		_, err := billingceiling.RateFromSnapshot(q.Snapshot, obs)
		require.Error(t, err, "%+v", obs)
	}
}

// TestCeiling_BoundsEverySettlementSplitOfThePrompt is AZ-29's invariant for the
// new class: for every way a request's prompt can split into fresh, 5m-write,
// 1h-write and read tokens, the settlement never exceeds the ceiling. It is
// checked against a catalog with a 1h line, one without, and one whose 1h line
// is the only cache-write line.
func TestCeiling_BoundsEverySettlementSplitOfThePrompt(t *testing.T) {
	only1h := billingceiling.Catalog{
		Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 3000),
			line(domainmodel.Per1KCompletionTokens, 15000),
			line(domainmodel.Per1KCacheCreation1hTokens, 6000),
			line(domainmodel.Per1KCacheReadTokens, 300),
		},
		MaxCompletionTokens: 8192,
		ContextLength:       200000,
	}
	// A 1h line cheaper than the 5m one is not a real price list, but the bound
	// must not depend on the lines being in their usual order.
	inverted := preSplitCatalog()
	inverted.Lines = append(inverted.Lines, line(domainmodel.Per1KCacheCreation1hTokens, 1000))

	const prompt = int64(12_000)
	const output = int64(2_000)
	for name, cat := range map[string]billingceiling.Catalog{
		"pre-split": preSplitCatalog(), "split": splitCatalog(), "1h-only": only1h, "inverted": inverted,
	} {
		t.Run(name, func(t *testing.T) {
			q := billingceiling.Compute(billingceiling.Input{
				Dialect: billingceiling.DialectPassthrough,
				Catalog: cat,
				Units:   billingceiling.Units{InputTokens: prompt, MaxOutputTokens: tokens(output), Requests: 1},
				Config:  noSafety(),
			})
			require.True(t, q.Boundable(), q.Problem)

			const step = prompt / 6
			for oneHour := int64(0); oneHour <= prompt; oneHour += step {
				for fiveMin := int64(0); oneHour+fiveMin <= prompt; fiveMin += step {
					for read := int64(0); oneHour+fiveMin+read <= prompt; read += step {
						obs := billingceiling.Observed{
							PromptTokens:       prompt - oneHour - fiveMin - read,
							CompletionTokens:   output,
							CacheReadTokens:    read,
							CacheWriteTokens:   fiveMin + oneHour,
							CacheWrite1hTokens: oneHour,
							Requests:           1,
						}
						rated, err := billingceiling.RateFromSnapshot(q.Snapshot, obs)
						require.NoError(t, err)
						require.Truef(t, rated.LessThanOrEqual(q.Amount),
							"split %+v settles at %s over the ceiling %s", obs, rated, q.Amount)
					}
				}
			}
		})
	}
}

// TestCeiling_TheOneHourLineRaisesThePromptRate: with a 1h line, the ceiling
// prices the prompt side at the 1h rate, the highest of the input rates.
func TestCeiling_TheOneHourLineRaisesThePromptRate(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: splitCatalog(),
		Units:   billingceiling.Units{InputTokens: 100_000, MaxOutputTokens: tokens(1_000), Requests: 1},
		Config:  noSafety(),
	})
	require.True(t, q.Boundable(), q.Problem)
	// 1e5 prompt tokens at the 1h rate (0.60) + 1e3 output at $15/M (0.015).
	require.Equal(t, "0.615000000000", q.Amount.StringFixed(12))

	// A 1h line alone prices the prompt side.
	q = billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KCacheCreation1hTokens, 6000),
			line(domainmodel.Per1KCompletionTokens, 0),
		}},
		Units:  billingceiling.Units{InputTokens: 1_000, MaxOutputTokens: tokens(100), Requests: 1},
		Config: noSafety(),
	})
	require.True(t, q.Boundable(), q.Problem)
}

// TestCeiling_AnUnknownUnitStillFailsClosed: adding the 1h unit did not open the
// closed set. A catalog with a unit this build cannot price is refused at
// admission, and a snapshot carrying one cannot be rated.
func TestCeiling_AnUnknownUnitStillFailsClosed(t *testing.T) {
	cat := splitCatalog()
	cat.Lines = append(cat.Lines, line(domainmodel.PriceUnit("per_1k_cache_creation_24h_tokens"), 9000))
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: cat,
		Units:   billingceiling.Units{InputTokens: 10, MaxOutputTokens: tokens(0), Requests: 1},
		Config:  noSafety(),
	})
	require.False(t, q.Boundable())
	require.Contains(t, q.Problem, "per_1k_cache_creation_24h_tokens")

	snapshot := []byte(`{"v":1,"lines":[{"unit":"per_1k_prompt_tokens","amount_micro_usd":3000,"currency":"USD"},` +
		`{"unit":"per_1k_cache_creation_24h_tokens","amount_micro_usd":9000,"currency":"USD"}]}`)
	_, err := billingceiling.RateFromSnapshot(snapshot, billingceiling.Observed{PromptTokens: 10})
	require.Error(t, err)
	require.Contains(t, err.Error(), "per_1k_cache_creation_24h_tokens")
}
