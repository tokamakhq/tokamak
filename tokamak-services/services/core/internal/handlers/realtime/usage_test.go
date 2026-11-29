package realtime

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/offeringprice"
)

// The rows whose token columns sum every class are the ones the price
// preview leaves out as voice rows; a transcribed item is billed by the
// second and stays in.
func TestUsageSources_MatchThePreviewsVoiceRows(t *testing.T) {
	require.True(t, offeringprice.VoiceTurnSource(sourceTurn))
	require.True(t, offeringprice.VoiceTurnSource(sourceSpeech))
	require.False(t, offeringprice.VoiceTurnSource(sourceTranscription))
}

func TestParseTurnUsage_SplitsTheDisjointClasses(t *testing.T) {
	raw := json.RawMessage(`{"total_tokens":300,"input_tokens":200,"output_tokens":100,
		"input_token_details":{"text_tokens":120,"audio_tokens":60,"image_tokens":20,"cached_tokens":70,
			"cached_tokens_details":{"text_tokens":50,"audio_tokens":15,"image_tokens":5}},
		"output_token_details":{"text_tokens":30,"audio_tokens":70,"reasoning_tokens":12}}`)
	u, ok, err := parseTurnUsage(raw)
	require.NoError(t, err)
	require.True(t, ok)
	// Cached is a subset of each modality's input; reasoning is part of text output.
	require.Equal(t, turnUsage{TextInput: 70, TextCached: 50, AudioInput: 45, AudioCached: 15, ImageInput: 15, ImageCached: 5,
		TextOutput: 30, AudioOutput: 70, TotalInput: 200, TotalOutput: 100, TotalCached: 70, ReasoningInOut: 12}, u)
}

func TestParseTurnUsage_RefusesAContradictedReport(t *testing.T) {
	for _, raw := range []string{
		`{"input_tokens":10,"output_tokens":5,"input_token_details":{"text_tokens":5,"audio_tokens":2}}`,
		`{"input_tokens":10,"output_tokens":5,"input_token_details":{"text_tokens":10,"cached_tokens":12,"cached_tokens_details":{"text_tokens":12}}}`,
		`{"input_tokens":-1,"output_tokens":5}`,
	} {
		_, ok, err := parseTurnUsage(json.RawMessage(raw))
		require.False(t, ok, raw)
		require.Error(t, err, raw)
	}
	_, ok, err := parseTurnUsage(nil)
	require.False(t, ok)
	require.NoError(t, err)
}

func TestParseItemUsage_ReadsDurationRoundedUp(t *testing.T) {
	u, ok := parseItemUsage(json.RawMessage(`{"type":"duration","seconds":2.37}`))
	require.True(t, ok)
	require.EqualValues(t, 3, u.Seconds)
	_, ok = parseItemUsage(json.RawMessage(`{"type":"tokens","input_tokens":3}`))
	require.False(t, ok)
}

func TestCapTokens(t *testing.T) {
	require.Equal(t, 100, capTokens(float64(50000), 100))
	require.Equal(t, 100, capTokens("inf", 100))
	require.Equal(t, 100, capTokens(nil, 100))
	require.Equal(t, 40, capTokens(float64(40), 100))
}

func TestRestoreControls(t *testing.T) {
	on := []byte(`{"type":"session.updated","session":{"max_output_tokens":100,"audio":{"input":{"turn_detection":{"type":"semantic_vad","create_response":true}}}}}`)
	fix := restoreControls(on, 100)
	require.NotNil(t, fix)
	require.Contains(t, string(fix), `"create_response":false`)
	require.Contains(t, string(fix), `"semantic_vad"`)
	off := []byte(`{"type":"session.updated","session":{"max_output_tokens":100,"audio":{"input":{"turn_detection":{"type":"server_vad","create_response":false}}}}}`)
	require.Nil(t, restoreControls(off, 100))
	inf := []byte(`{"type":"session.updated","session":{"max_output_tokens":"inf","audio":{"input":{"turn_detection":null}}}}`)
	require.Contains(t, string(restoreControls(inf, 100)), `"max_output_tokens":100`)
}
