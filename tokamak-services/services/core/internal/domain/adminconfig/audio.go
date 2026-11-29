package adminconfig

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The audio settings: speech (POST /v1/audio/speech), the Realtime surface
// and its transcription default. All are hot — handlers/realtime reads them
// per request or per session from config.Runtime() — and the typed endpoint
// (handlers/adminconfig/audio.go) edits them as one form, so the keys and
// bounds are defined once, here.
const (
	KeySpeechEnabled       = "TOKAMAK_CORE_SPEECH_ENABLED"
	KeySpeechModel         = "TOKAMAK_CORE_SPEECH_MODEL"
	KeySpeechFallbackModel = "TOKAMAK_CORE_SPEECH_FALLBACK_MODEL"
	KeySpeechVoice         = "TOKAMAK_CORE_SPEECH_VOICE"
	KeySpeechFormat        = "TOKAMAK_CORE_SPEECH_FORMAT"
	KeySpeechRetries       = "TOKAMAK_CORE_SPEECH_RETRIES"
	KeySpeechMaxInputChars = "TOKAMAK_CORE_SPEECH_MAX_INPUT_CHARS"

	KeyRealtimeEnabled            = "TOKAMAK_CORE_REALTIME_ENABLED"
	KeyRealtimeMaxSessionSeconds  = "TOKAMAK_CORE_REALTIME_MAX_SESSION_SECONDS"
	KeyRealtimeIdleTimeoutSeconds = "TOKAMAK_CORE_REALTIME_IDLE_TIMEOUT_SECONDS"
	KeyRealtimeOutputCap          = "TOKAMAK_CORE_REALTIME_OUTPUT_CAP"
	KeyRealtimeMaxSessionsPerOrg  = "TOKAMAK_CORE_REALTIME_MAX_SESSIONS_PER_ORG"
	KeyRealtimeTranscriptionModel = "TOKAMAK_CORE_REALTIME_TRANSCRIPTION_MODEL"
)

// AudioKeys is every audio setting, in the order the console shows them.
var AudioKeys = []string{
	KeySpeechEnabled, KeySpeechModel, KeySpeechFallbackModel, KeySpeechVoice, KeySpeechFormat,
	KeySpeechRetries, KeySpeechMaxInputChars,
	KeyRealtimeEnabled, KeyRealtimeTranscriptionModel, KeyRealtimeMaxSessionSeconds,
	KeyRealtimeIdleTimeoutSeconds, KeyRealtimeOutputCap, KeyRealtimeMaxSessionsPerOrg,
}

// SpeechVoices are the OpenAI Realtime voices a speech request may name.
var SpeechVoices = []string{"alloy", "ash", "ballad", "coral", "echo", "sage", "shimmer", "verse", "marin", "cedar"}

// SpeechFormats are the response formats speech serves: what a Realtime
// model emits (24 kHz 16-bit PCM), raw or in a WAV container. Compressed
// formats would need an encoder core does not carry.
var SpeechFormats = []string{"wav", "pcm"}

// IntBound is the range an integer audio setting accepts.
type IntBound struct{ Min, Max int }

// AudioIntBounds are the integer settings' ranges, shared by the registry's
// validation and the typed endpoint's.
var AudioIntBounds = map[string]IntBound{
	KeySpeechRetries:       {0, 5},
	KeySpeechMaxInputChars: {1, 4096}, // OpenAI's own input limit
	// OpenAI ends a Realtime session at 60 minutes.
	KeyRealtimeMaxSessionSeconds:  {60, 3600},
	KeyRealtimeIdleTimeoutSeconds: {30, 3600},
	// 4096 is the most one Realtime response may produce.
	KeyRealtimeOutputCap:         {64, 4096},
	KeyRealtimeMaxSessionsPerOrg: {0, 1000}, // 0 is no cap
}

func audioInt(key string) func(string) error {
	return func(value string) error {
		b := AudioIntBounds[key]
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return errors.New("setting requires a whole number")
		}
		if n < b.Min || n > b.Max {
			return fmt.Errorf("setting must be between %d and %d", b.Min, b.Max)
		}
		return nil
	}
}

// audioModel validates a catalog model id; required ones may not be empty.
// Whether the model exists and is priced is checked where it is used (a
// request for an unknown default is answered 404), since the catalog
// changes independently of this setting.
func audioModel(required bool) func(string) error {
	return func(value string) error {
		v := strings.TrimSpace(value)
		if v == "" {
			if required {
				return errors.New("setting requires a model id")
			}
			return nil
		}
		if len(v) > 200 || strings.ContainsAny(v, " \t\n\r") {
			return errors.New("setting must be a catalog model id such as openai/gpt-realtime-2.1-mini")
		}
		return nil
	}
}
