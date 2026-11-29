package billingceiling_test

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// realtimeLines is gpt-realtime-2.1 at LiteLLM's list rates, in micro-USD per
// 1K tokens: text $4 / $0.40 cached / $24 out, audio $32 / $0.40 / $64,
// image $5 / $0.50.
func realtimeLines() []domainmodel.PriceLine {
	return []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 4000),
		line(domainmodel.Per1KCacheReadTokens, 400),
		line(domainmodel.Per1KCompletionTokens, 24000),
		line(domainmodel.Per1KAudioInputTokens, 32000),
		line(domainmodel.Per1KAudioCacheReadTokens, 400),
		line(domainmodel.Per1KAudioOutputTokens, 64000),
		line(domainmodel.Per1KImageInputTokens, 5000),
		line(domainmodel.Per1KImageCacheReadTokens, 500),
	}
}

// A realtime turn's split between text, audio and image is unknown before it
// runs, so the ceiling prices the input bound at the dearest input rate
// (audio, $32/M) and the output bound at the dearest output rate (audio,
// $64/M): 32000 tokens x $32/M + 4096 x $64/M = $1.024 + $0.262144.
func TestCeiling_RealtimePricesEachSideAtItsDearestRate(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectRealtime,
		Catalog: billingceiling.Catalog{Lines: realtimeLines(), ContextLength: 32000},
		Units:   billingceiling.Units{InputTokens: 32000, MaxOutputTokens: tokens(4096), Requests: 1},
		Config:  noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome, q.Problem)
	require.True(t, q.Amount.Equal(decimal.RequireFromString("1.286144")), q.Amount.String())
}

func TestCeiling_RealtimeRequiresBothModalitiesOnBothSides(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectRealtime,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 4000),
			line(domainmodel.Per1KCompletionTokens, 24000),
		}, ContextLength: 32000},
		Units:  billingceiling.Units{InputTokens: 1000, MaxOutputTokens: tokens(100), Requests: 1},
		Config: noSafety(),
	})
	require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome)
	require.Contains(t, q.Problem, string(domainmodel.Per1KAudioInputTokens))
	require.Contains(t, q.Problem, string(domainmodel.Per1KAudioOutputTokens))
}

// gpt-transcribe: $0.000075/s is 75000 micro-USD per 1K seconds, so a
// 3-second bound holds $0.000225.
func TestCeiling_TranscriptionPricesTheDurationBound(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectTranscription,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KAudioInputSeconds, 75000)}},
		Units:   billingceiling.Units{AudioInputSeconds: 3, Requests: 1},
		Config:  noSafety(),
	})
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome, q.Problem)
	require.True(t, q.Amount.Equal(decimal.RequireFromString("0.000225")), q.Amount.String())
	require.NotEmpty(t, q.Snapshot)

	rated, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{AudioInputSeconds: 3, Requests: 1})
	require.NoError(t, err)
	require.True(t, rated.Equal(q.Amount), "a settlement for the bound duration must rate at the ceiling")
}

func TestCeiling_TranscriptionNeedsABoundAndASecondsLine(t *testing.T) {
	cat := billingceiling.Catalog{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KAudioInputSeconds, 75000)}}
	q := billingceiling.Compute(billingceiling.Input{Dialect: billingceiling.DialectTranscription, Catalog: cat,
		Units: billingceiling.Units{Requests: 1}, Config: noSafety()})
	require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome)

	q = billingceiling.Compute(billingceiling.Input{Dialect: billingceiling.DialectTranscription,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 1000)}},
		Units:   billingceiling.Units{AudioInputSeconds: 10, Requests: 1}, Config: noSafety()})
	require.Equal(t, billingceiling.OutcomeUnboundable, q.Outcome)
	require.Contains(t, q.Problem, string(domainmodel.Per1KAudioInputSeconds))
}

// The turn verified live on 2026-11-02 (gpt-realtime-2.1, turn 1): 21 text
// and 23 audio input tokens, 46 text and 103 audio output tokens.
func TestRate_RealtimeTurnRatesEachClassAtItsOwnRate(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectRealtime,
		Catalog: billingceiling.Catalog{Lines: realtimeLines(), ContextLength: 32000},
		Units:   billingceiling.Units{InputTokens: 32000, MaxOutputTokens: tokens(4096), Requests: 1},
		Config:  noSafety(),
	})
	rated, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{
		PromptTokens: 21, CompletionTokens: 46, AudioInputTokens: 23, AudioOutputTokens: 103, Requests: 1,
	})
	require.NoError(t, err)
	// 21x4000 + 46x24000 + 23x32000 + 103x64000 = 8 516 000 micro-USD per 1K -> $0.008516.
	require.True(t, rated.Equal(decimal.RequireFromString("0.008516")), rated.String())
	require.True(t, rated.LessThan(q.Amount))
}

// A catalog without the cached-audio or image lines rates those tokens at the
// matching uncached input rate, never at zero.
func TestRate_AbsentVoiceCacheAndImageLinesFallBackToTheInputRate(t *testing.T) {
	lines := []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, 4000),
		line(domainmodel.Per1KCompletionTokens, 24000),
		line(domainmodel.Per1KAudioInputTokens, 32000),
		line(domainmodel.Per1KAudioOutputTokens, 64000),
	}
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectRealtime,
		Catalog: billingceiling.Catalog{Lines: lines, ContextLength: 32000},
		Units:   billingceiling.Units{InputTokens: 32000, MaxOutputTokens: tokens(4096), Requests: 1},
		Config:  noSafety(),
	})
	rated, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{
		AudioCacheReadTokens: 1000, ImageInputTokens: 1000, ImageCacheReadTokens: 1000, Requests: 1,
	})
	require.NoError(t, err)
	// 1000 cached audio at the audio rate ($0.032), 1000 image and 1000 cached
	// image at the text prompt rate ($0.004 each).
	require.True(t, rated.Equal(decimal.RequireFromString("0.04")), rated.String())
}

func TestRate_VoiceTokensWithNoPricingLineAtAllAreAnError(t *testing.T) {
	q := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectTranscription,
		Catalog: billingceiling.Catalog{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KAudioInputSeconds, 75000)}},
		Units:   billingceiling.Units{AudioInputSeconds: 3, Requests: 1},
		Config:  noSafety(),
	})
	_, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{AudioOutputTokens: 10})
	require.Error(t, err)
}
