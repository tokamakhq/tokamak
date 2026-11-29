package model

import "strings"

// IsVoiceModel reports whether a provider model serves only the voice
// surfaces (/v1/realtime, /v1/audio/transcriptions, /v1/audio/speech) and
// not the text APIs a coding agent calls, so the agent-facing model list
// leaves it out. Serving by id is unaffected.
//
// Either signal is enough. The price lines are the rule the console's Audio
// page uses: spoken output (per_1k_audio_output_tokens, a Realtime model) or
// billing by the second (per_1k_audio_input_seconds, a transcription model).
// The upstream or public id is checked as well, on every row, so a voice
// model that is unpriced (synced, not yet priced) or priced on text lines
// only is not listed either.
func IsVoiceModel(pm *ProviderModel) bool {
	if pm == nil {
		return false
	}
	if PricesAudioSeconds(pm.Pricing) {
		return true
	}
	for _, l := range pm.Pricing.Lines {
		if l.Unit == Per1KAudioOutputTokens {
			return true
		}
	}
	return IsVoiceModelID(pm.ProviderOriginalModelID) || IsVoiceModelID(pm.ModelPublicID)
}

// voiceModelPrefixes and voiceModelMarks name OpenAI's voice-only models:
// gpt-realtime-*, gpt-live-transcribe, gpt-transcribe, gpt-4o-*-transcribe,
// whisper-1, tts-1, gpt-4o-mini-tts.
var (
	voiceModelPrefixes = []string{"gpt-realtime", "gpt-live-", "whisper-", "tts-"}
	voiceModelMarks    = []string{"transcribe", "-tts", "-realtime"}
)

// IsVoiceModelID is IsVoiceModel's name rule alone, for rows with no price
// lines to read (an organization's own-key models).
func IsVoiceModelID(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	if id == "" {
		return false
	}
	for _, p := range voiceModelPrefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	for _, m := range voiceModelMarks {
		if strings.Contains(id, m) {
			return true
		}
	}
	return false
}
