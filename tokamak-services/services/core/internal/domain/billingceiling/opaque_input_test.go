package billingceiling_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

func TestOpaqueInput_ReproducesStagingOverage(t *testing.T) {
	output := int64(1)
	in := billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: tokenCatalog(
			line(domainmodel.Per1KPromptTokens, 5000),
			line(domainmodel.Per1KCompletionTokens, 25000),
			line(domainmodel.Per1KCacheCreationTokens, 6250),
			line(domainmodel.Per1KCacheReadTokens, 500),
		),
		Units: billingceiling.Units{InputTokens: 29, MaxOutputTokens: &output},
	}
	old := billingceiling.Compute(in)
	actual := decimal.RequireFromString("0.000690000000") // 133 input, 1 output
	require.Equal(t, "0.000256250000", old.Amount.StringFixed(12))
	require.True(t, actual.GreaterThan(old.Amount), "the old estimate trips AZ-29")
	in.Units.InputBytes = 116
	q := billingceiling.Compute(in)
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome)
	require.True(t, q.Amount.GreaterThan(actual))
	require.Equal(t, old.PricingVersion, q.PricingVersion, "an estimate fix must not evade a tripped breaker")
	var snapshot struct {
		Bound struct {
			Bytes    int64 `json:"input_bytes"`
			Envelope int64 `json:"input_envelope_tokens"`
		} `json:"bound"`
	}
	require.NoError(t, json.Unmarshal(q.Snapshot, &snapshot))
	require.Equal(t, int64(116), snapshot.Bound.Bytes)
	require.Equal(t, int64(1024), snapshot.Bound.Envelope)
}

func TestOpaqueInput_BoundsBytesAndPreservesFallback(t *testing.T) {
	output := int64(1)
	for _, body := range []string{`{"input":"OK"}`, strings.Repeat("漢🙂", 4096)} {
		in := billingceiling.Input{
			Dialect: billingceiling.DialectPassthrough,
			Catalog: tokenCatalog(),
			Units:   billingceiling.Units{InputBytes: int64(len(body)), InputTokens: 12, MaxOutputTokens: &output},
		}
		in.Catalog.ContextLength = 100
		q := billingceiling.Compute(in)
		require.Equal(t, int64(100), q.EffectiveInputTokens)
		in.Catalog.ContextLength = 1_000_000
		uncapped := billingceiling.Compute(in)
		require.Greater(t, uncapped.EffectiveInputTokens, int64(len(body)))
		in.Units = q.PricedUnits()
		in.Config = noSafety()
		repriced := billingceiling.Compute(in)
		require.True(t, repriced.Amount.Equal(uncapped.Amount), "fallback preserves pre-clamp bytes and applies envelope once")
	}
}

func TestOpaqueInput_RefusesInvalidBoundsAndMissingPromptPrice(t *testing.T) {
	output := int64(1)
	for _, bytes := range []int64{-1, math.MaxInt64} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectPassthrough, Catalog: tokenCatalog(),
			Units: billingceiling.Units{InputBytes: bytes, MaxOutputTokens: &output},
		})
		require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome)
	}
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough,
		Catalog: tokenCatalog(line(domainmodel.Per1KCompletionTokens, 25000)),
		Units:   billingceiling.Units{InputBytes: 116, MaxOutputTokens: &output},
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome)
}

func TestOpaqueInput_ConfiguredEnvelope(t *testing.T) {
	output := int64(1)
	in := billingceiling.Input{
		Dialect: billingceiling.DialectPassthrough, Catalog: tokenCatalog(),
		Units:  billingceiling.Units{InputBytes: 116, MaxOutputTokens: &output},
		Config: billingceiling.Config{OpaqueInputEnvelopeTokens: 4096},
	}
	q := billingceiling.Compute(in)
	require.Equal(t, int64(5265), q.EffectiveInputTokens)
	require.Contains(t, string(q.Snapshot), `"input_envelope_tokens":4096`)
	in.Units = q.PricedUnits()
	in.Config.InputSafetyBasisPoints = billingceiling.NoInputSafetyMargin
	require.True(t, billingceiling.Compute(in).Amount.Equal(q.Amount))
	in.Units.InputBytes = 116
	in.Config.OpaqueInputEnvelopeTokens = -1
	require.Equal(t, billingceiling.OutcomeUnboundable, billingceiling.Compute(in).Outcome)
	in.Config.OpaqueInputEnvelopeTokens = math.MaxInt64
	require.Equal(t, billingceiling.OutcomeUnboundable, billingceiling.Compute(in).Outcome)
}
