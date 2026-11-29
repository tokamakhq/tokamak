package adminconfig

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/adminconfig"
)

// A TYPED surface over the audio settings (domain/adminconfig/audio.go):
// speech (POST /v1/audio/speech) and the Realtime API. The console edits them
// as one form, so the page never handles thirteen keys one PATCH at a time,
// and a save is validated whole before any key is stored.
//
// Storage is adminconfig.UpdateEntry, the same override store, audit record,
// hot-reload publish and validators as the generic /config editor. Every key
// is hot: handlers/realtime reads the runtime snapshot per request.

type audioField struct {
	name string
	key  string
	kind string // bool, int, string
}

// audioFields map the form's field names to the settings, in AudioKeys order.
var audioFields = []audioField{
	{"speech_enabled", adminconfig.KeySpeechEnabled, "bool"},
	{"speech_model", adminconfig.KeySpeechModel, "string"},
	{"speech_fallback_model", adminconfig.KeySpeechFallbackModel, "string"},
	{"speech_voice", adminconfig.KeySpeechVoice, "string"},
	{"speech_format", adminconfig.KeySpeechFormat, "string"},
	{"speech_retries", adminconfig.KeySpeechRetries, "int"},
	{"speech_max_input_chars", adminconfig.KeySpeechMaxInputChars, "int"},
	{"realtime_enabled", adminconfig.KeyRealtimeEnabled, "bool"},
	{"realtime_transcription_model", adminconfig.KeyRealtimeTranscriptionModel, "string"},
	{"realtime_max_session_seconds", adminconfig.KeyRealtimeMaxSessionSeconds, "int"},
	{"realtime_idle_timeout_seconds", adminconfig.KeyRealtimeIdleTimeoutSeconds, "int"},
	{"realtime_output_cap", adminconfig.KeyRealtimeOutputCap, "int"},
	{"realtime_max_sessions_per_org", adminconfig.KeyRealtimeMaxSessionsPerOrg, "int"},
}

type audioBound struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

type audioOptions struct {
	Voices  []string `json:"voices"`
	Formats []string `json:"formats"`
}

// audioSettingsResponse is the whole form: current values, the values a reset
// returns to, where each value comes from, and what each field accepts.
type audioSettingsResponse struct {
	Settings map[string]any        `json:"settings"`
	Defaults map[string]any        `json:"defaults"`
	Sources  map[string]string     `json:"sources"` // admin | env
	Bounds   map[string]audioBound `json:"bounds"`
	Options  audioOptions          `json:"options"`
	Hot      bool                  `json:"hot"`
}

// typed reads a stored string as the field's JSON type.
func (f audioField) typed(raw string) any {
	raw = strings.TrimSpace(raw)
	switch f.kind {
	case "bool":
		b, _ := strconv.ParseBool(raw)
		return b
	case "int":
		n, _ := strconv.Atoi(raw)
		return n
	}
	return raw
}

// encode spells a submitted JSON value the way config.Config parses it, or
// answers false when it is not of the field's type.
func (f audioField) encode(v any) (string, bool) {
	switch f.kind {
	case "bool":
		b, ok := v.(bool)
		return strconv.FormatBool(b), ok
	case "int":
		n, ok := v.(float64)
		if !ok || n != float64(int(n)) {
			return "", false
		}
		return strconv.Itoa(int(n)), true
	}
	s, ok := v.(string)
	return strings.TrimSpace(s), ok
}

// optionalAudioModels may be empty: clearing one resets its override.
var optionalAudioModels = map[string]bool{
	adminconfig.KeySpeechFallbackModel:        true,
	adminconfig.KeyRealtimeTranscriptionModel: true,
}

func audioHot() bool {
	for _, f := range audioFields {
		if adminconfig.RegistryMap[f.key].Reload != adminconfig.ReloadHot {
			return false
		}
	}
	return true
}

func (h *Handler) audioSettings(c *gin.Context) (audioSettingsResponse, error) {
	ctx := c.Request.Context()
	resp := audioSettingsResponse{
		Settings: map[string]any{}, Defaults: map[string]any{}, Sources: map[string]string{},
		Bounds:  map[string]audioBound{},
		Options: audioOptions{Voices: adminconfig.SpeechVoices, Formats: adminconfig.SpeechFormats},
		Hot:     audioHot(),
	}
	for _, f := range audioFields {
		entry, err := h.service.GetEntry(ctx, f.key)
		if err != nil {
			return resp, err
		}
		resp.Settings[f.name] = f.typed(entry.ConfigValue)
		// A reset returns to the deployment's environment value, which is
		// the catalog default when the environment sets none.
		def := entry.EnvValue
		if strings.TrimSpace(def) == "" {
			def = entry.DefaultValue
		}
		resp.Defaults[f.name] = f.typed(def)
		resp.Sources[f.name] = string(entry.Source)
		if b, ok := adminconfig.AudioIntBounds[f.key]; ok {
			resp.Bounds[f.name] = audioBound{Min: b.Min, Max: b.Max}
		}
	}
	return resp, nil
}

// GetAudioSettings handles GET /v1/admin/audio-settings.
func (h *Handler) GetAudioSettings(c *gin.Context) {
	resp, err := h.audioSettings(c)
	if err != nil {
		h.respondError(c, err, "failed to read the audio settings")
		return
	}
	c.JSON(http.StatusOK, resp)
}

// UpdateAudioSettings handles PUT /v1/admin/audio-settings: the fields sent
// are stored as admin overrides, the others left as they are. Every field is
// validated before any is written, so a refused field cannot leave the save
// half-applied.
func (h *Handler) UpdateAudioSettings(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: expected an object of audio settings"})
		return
	}
	known := map[string]audioField{}
	for _, f := range audioFields {
		known[f.name] = f
	}
	type write struct {
		field audioField
		value string
		reset bool
	}
	var writes []write
	for name, v := range body {
		f, ok := known[name]
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown audio setting: " + name})
			return
		}
		value, ok := f.encode(v)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": name + " must be a " + f.kind})
			return
		}
		// An optional model cleared in the form drops its override: the
		// store keeps no empty values, and the deployment's value (empty
		// unless the environment sets one) applies again.
		if value == "" && optionalAudioModels[f.key] {
			writes = append(writes, write{field: f, reset: true})
			continue
		}
		if err := adminconfig.ValidateValue(f.key, value); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": name + ": " + err.Error()})
			return
		}
		writes = append(writes, write{field: f, value: value})
	}
	if len(writes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no audio setting to update"})
		return
	}
	for _, w := range writes {
		if w.reset {
			entry, err := h.service.ResetEntry(c.Request.Context(), w.field.key)
			h.logAudit(c, "reset_audio_setting", w.field.key, entry, err, errorStatus(err))
			if err != nil {
				h.respondError(c, err, "failed to clear "+w.field.name)
				return
			}
			continue
		}
		entry, err := h.service.UpdateEntry(c.Request.Context(), w.field.key, w.value, h.updatedBy(c))
		h.logAudit(c, "update_audio_setting", w.field.key, entry, err, errorStatus(err))
		if err != nil {
			h.respondError(c, err, "failed to update "+w.field.name)
			return
		}
	}
	h.GetAudioSettings(c)
}

// ResetAudioSettings handles DELETE /v1/admin/audio-settings/override: every
// audio setting returns to the deployment's environment value.
func (h *Handler) ResetAudioSettings(c *gin.Context) {
	for _, f := range audioFields {
		entry, err := h.service.ResetEntry(c.Request.Context(), f.key)
		h.logAudit(c, "reset_audio_setting", f.key, entry, err, errorStatus(err))
		if err != nil {
			h.respondError(c, err, "failed to reset "+f.name)
			return
		}
	}
	h.GetAudioSettings(c)
}
