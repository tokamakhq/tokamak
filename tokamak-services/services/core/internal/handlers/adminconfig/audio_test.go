package adminconfig

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/adminconfig"
)

// The form covers every audio setting, once, in the console's order.
func TestAudioFieldsCoverEveryAudioKey(t *testing.T) {
	var keys []string
	for _, f := range audioFields {
		keys = append(keys, f.key)
	}
	require.Equal(t, adminconfig.AudioKeys, keys)
}

// Every audio setting applies without a restart; the page says so only
// because the registry does.
func TestAudioSettingsAreHot(t *testing.T) {
	require.True(t, audioHot())
	for _, k := range adminconfig.AudioKeys {
		require.True(t, adminconfig.RegistryMap[k].Editable, k)
	}
}

func TestAudioFieldsEncodeTheirType(t *testing.T) {
	enabled := audioField{"speech_enabled", adminconfig.KeySpeechEnabled, "bool"}
	retries := audioField{"speech_retries", adminconfig.KeySpeechRetries, "int"}
	model := audioField{"speech_model", adminconfig.KeySpeechModel, "string"}

	v, ok := enabled.encode(true)
	require.True(t, ok)
	require.Equal(t, "true", v)
	_, ok = enabled.encode("yes")
	require.False(t, ok, "a bool field takes a JSON bool")

	v, ok = retries.encode(float64(3))
	require.True(t, ok)
	require.Equal(t, "3", v)
	_, ok = retries.encode(2.5)
	require.False(t, ok, "an int field takes a whole number")

	v, ok = model.encode("  openai/gpt-realtime-2.1-mini ")
	require.True(t, ok)
	require.Equal(t, "openai/gpt-realtime-2.1-mini", v)

	require.Equal(t, true, enabled.typed("true"))
	require.Equal(t, 3, retries.typed("3"))
	require.Equal(t, "m", model.typed(" m "))
}

// A save is validated by the same validators the generic editor runs, before
// anything is stored.
func TestAudioValuesAreValidatedByTheRegistry(t *testing.T) {
	require.NoError(t, adminconfig.ValidateValue(adminconfig.KeySpeechRetries, "5"))
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeySpeechRetries, "6"))
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeyRealtimeOutputCap, "8192"), "a Realtime response is at most 4096")
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeySpeechVoice, "nobody"))
	require.NoError(t, adminconfig.ValidateValue(adminconfig.KeySpeechVoice, "cedar"))
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeySpeechFormat, "mp3"))
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeySpeechModel, ""), "the default model is required")
	require.True(t, optionalAudioModels[adminconfig.KeySpeechFallbackModel], "clearing the fallback resets it")
	require.False(t, optionalAudioModels[adminconfig.KeySpeechModel])
	require.Error(t, adminconfig.ValidateValue(adminconfig.KeySpeechModel, "two words"))
}
