package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsVoiceModel(t *testing.T) {
	priced := func(id string, units ...PriceUnit) *ProviderModel {
		pm := &ProviderModel{ModelPublicID: id, ProviderOriginalModelID: id}
		for _, u := range units {
			pm.Pricing.Lines = append(pm.Pricing.Lines, PriceLine{Unit: u, Amount: 1})
		}
		return pm
	}
	for _, pm := range []*ProviderModel{
		priced("openai/gpt-realtime-2.1-mini", Per1KPromptTokens, Per1KCompletionTokens, Per1KAudioInputTokens, Per1KAudioOutputTokens),
		priced("openai/gpt-transcribe", Per1KAudioInputSeconds),
		// Unpriced voice models are named by their upstream id.
		priced("openai/gpt-live-transcribe"), priced("openai/gpt-realtime-whisper"), priced("openai/gpt-4o-realtime-preview"),
		priced("whisper-1"), priced("tts-1-hd"), priced("gpt-4o-mini-tts"), priced("openai/gpt-4o-mini-transcribe"),
		// A renamed public id: the upstream id still says what it is.
		{ModelPublicID: "acme/voice", ProviderOriginalModelID: "gpt-realtime-2.1"},
	} {
		require.True(t, IsVoiceModel(pm), pm.ModelPublicID)
	}
	for _, pm := range []*ProviderModel{
		nil,
		priced("openai/gpt-5.5", Per1KPromptTokens, Per1KCompletionTokens),
		// Image input alone does not make a model voice-only.
		priced("openai/gpt-5.6-sol", Per1KPromptTokens, Per1KCompletionTokens, Per1KImageInputTokens),
		priced("openai/gpt-image-2"), priced("anthropic/claude-sonnet-5"), priced("openai/codex-auto-review"),
	} {
		require.False(t, IsVoiceModel(pm))
	}
}
