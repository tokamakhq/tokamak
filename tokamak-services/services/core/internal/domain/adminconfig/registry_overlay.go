package adminconfig

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/trafficlimit"
)

// This file is the hand-maintained overlay on top of the embedded configenv
// catalog: classification rules deciding which settings the platform-settings
// API exposes (and how), plus per-key display metadata, select-box options and
// extra validators. The catalog (services/contract/configenv/catalog.json)
// remains the source of truth for existence, type, default and sensitivity;
// this overlay only narrows and annotates it. registry_build_test.go pins the
// resulting classification of every core key, so a catalog addition fails
// tests until it is consciously triaged here.

// Classification rules, evaluated in order (first match wins):
//
//  1. excluded  — sensitive, forbidden or retired keys: never returned.
//  2. editable exception — explicitly editable despite a read-only prefix.
//  3. hidden    — security/financial policy. The configuration contract makes
//     these deployment-owned, and R7 forbids giving the authorization wall a
//     runtime knob. Never returned, never writable.
//  4. read-only — boot-structural, topology, build identity and observability
//     wiring: visible with catalog metadata, never writable.
//  5. non-core services — visible read-only metadata (core cannot see their
//     environment); editing them needs a delivery path that does not exist.
//  6. remainder — editable; applied online when on the hot list, otherwise
//     stored and applied at the next core boot.

// hiddenNames are individually hidden core keys (rule 3).
var hiddenNames = map[string]bool{
	"ADMIN_BYPASS":                true, // dev-only admin bypass — never operator-adjustable
	"DISABLE_ADMIN_AUTH":          true,
	"ENABLE_PREVIEW_BYPASS":       true,
	"PREVIEW_AUTH_MODE":           true,
	"INTERNAL_EMAIL":              true, // authorization gate on internal surfaces
	"WORKSPACE_ORGANIZATION":      true, // deployment-owned single-workspace authorization boundary
	"ADMIN_IMPERSONATION_ENABLED": true, // audited security control, deployment-owned
	// Admission-ceiling estimators: inputs to billing's cost ceiling, i.e.
	// financial policy even though their names carry no BILLING_ prefix.
	"TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS": true,
	"TOKAMAK_ROUTING_EXPECTED_OUTPUT_TOKENS":                    true,
	// Encryption keyring selection.
	"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID":          true,
	"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID_PREVIOUS": true,
	// GitHub app identity / authorization bindings.
	"TOKAMAK_GITHUB_APP_ID":            true,
	"TOKAMAK_GITHUB_APPROVED_BINDINGS": true,
}

// hiddenPrefixes hide whole families of security/financial keys (rule 3).
var hiddenPrefixes = []string{
	"TOKAMAK_MCP_",
	"JWT_",
	"AUTH_",
	"KEYCLOAK_",
	"TOKAMAK_OIDC_",
	"TOKAMAK_DELEGATION_",
	"OAUTH_REDIRECT_",
	"CORS_",
	"TOKAMAK_BILLING_", // financial policy; TOKAMAK_BILLING_URL is rescued below
}

// readonlyNames are individually read-only core keys (rule 4). Names listed
// here escape a later hidden prefix on purpose (e.g. TOKAMAK_BILLING_URL is
// topology, not financial policy) because readonlyNames is checked first.
var readonlyNames = map[string]bool{
	"HTTP_PORT":              true,
	"METRICS_PORT":           true,
	"PPROF_ADDR":             true,
	"PPROF_ENABLED":          true,
	"ENVIRONMENT":            true,
	"GIT_SHA":                true,
	"VERSION_TAG":            true,
	"SERVICE_NAME":           true,
	"TOKAMAK_RUN_MODE":       true,
	"AUTO_MIGRATE":           true,
	"TOKAMAK_CORE_DB_SCHEMA": true,
	"TOKAMAK_AUTH_URL":       true,
	"TOKAMAK_BILLING_URL":    true,
	"TOKAMAK_CORE_URL":       true,
	// What provider sync writes. Switching to inbox mode is a
	// deployment step ordered with the offerings backfill, so it is shown,
	// not edited, and read only at startup.
	"CATALOG_SYNC_MODE": true,
	// Where inference reads a price from. The cutover is ordered with
	// the offerings backfill and refused at boot by its preflight, so it is
	// shown, not edited, and read only at startup.
	"PRICE_SOURCE": true,
	// Egress allowlists stay deployment-owned; showing them is still useful.
	"TOKAMAK_CLAUDE_POOL_ALLOWED_HOSTS":       true,
	"TOKAMAK_CLAUDE_POOL_VALIDATION_BASE_URL": true,
	// Where organizations' own provider keys are sent: a stub override exists
	// for local runs only, and must never become a console edit.
	"TOKAMAK_BYOK_ALLOW_ENDPOINT_OVERRIDE": true,
	"TOKAMAK_BYOK_ENDPOINT_OVERRIDES":      true,
	// Lets organization capture buckets reach http and private addresses
	// (local MinIO); a console toggle would switch the SSRF guard off.
	"CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS": true,
	// Insights prompt summaries call one OpenAI-compatible endpoint; where it lives
	// is deployment topology, while the model and cadence beside it stay editable.
	"TOKAMAK_INSIGHTS_SUMMARY_BASE_URL": true,
	// Notification email transport and the link base in alerts are topology:
	// changing them from a console would reroute customer email.
	"TOKAMAK_NOTIFICATION_APP_URL":          true,
	"TOKAMAK_NOTIFICATION_SMTP_FROM":        true,
	"TOKAMAK_NOTIFICATION_SMTP_HOST":        true,
	"TOKAMAK_NOTIFICATION_SMTP_PORT":        true,
	"TOKAMAK_NOTIFICATION_SMTP_REQUIRE_TLS": true,
	"TOKAMAK_NOTIFICATION_SMTP_USERNAME":    true,
	// Storage/topology bound at boot.
	"MEDIA_STORAGE_BACKEND":        true,
	"MEDIA_LOCAL_STORAGE_PATH":     true,
	"MEDIA_LOCAL_STORAGE_BASE_URL": true,
	"USAGE_JOURNAL_DIR":            true,
	// Local-disk capture storage (single host, Tokamak Lite): which disk holds
	// the platform capture objects is fixed at boot and recorded as the owning
	// backend, so a console edit could only strand data.
	"CAPTURE_LOCAL_STORAGE_PATH": true,
	// Whether this deployment ships a billing service is packaging, decided
	// with TOKAMAK_BILLING_URL at deploy time; the apps read it per request.
	"BILLING_UI_DISABLED": true,
	"USAGE_JOURNAL_MODE":  true,
	"SWAGGER_ASSETS_DIR":  true,
	// Legacy log aliases: the canonical editable pair is LOG_LEVEL/LOG_FORMAT.
	"LLM_API_LOG_LEVEL":  true,
	"LLM_API_LOG_FORMAT": true,
	// No env-tagged Config field resolves this key, so an override could
	// never be applied; keep it visible but read-only.
	"USAGE_IDENTITY_MAINTENANCE": true,
	// Switches a frozen route's refusal bodies to its own dialect (B3): a
	// public wire-shape change that goes through deployment review, not a
	// console edit, and an unknown route name fails boot (config.Load).
	"INFERENCE_DIALECT_REFUSALS": true,
}

// readonlyPrefixes make whole families read-only (rule 4).
var readonlyPrefixes = []string{
	"REDIS_",
	"OTEL_",
	"PYROSCOPE_",
	"ARCHIVE_S3_",
	"MEDIA_S3_",
}

// editableExceptions are editable despite matching a read-only prefix (rule 2).
var editableExceptions = map[string]bool{
	"MEDIA_S3_URL_ENABLED": true,
}

// hotKeys apply online through the config.Runtime() snapshot: every consumer
// of these settings reads the snapshot per use rather than a boot-time copy.
// Promoting a key to this list REQUIRES migrating its consumption call sites
// first — a hot label on a boot-copied setting would lie to the operator.
var hotKeys = map[string]bool{
	"MODEL_SYNC_ENABLED": true,
	"OAUTH_FRONTEND_URL": true,
	// The identity-provider buttons on the sign-in page. GET /v1/auth-config
	// reads the runtime snapshot per request, so this label is honest.
	"LOGIN_METHODS": true,
	// Admission limits. trafficlimit.Service reads the policy per bucket from
	// the runtime snapshot (infra.livePolicy), so this label is honest; it was
	// read-only while the policy was value-copied at construction.
	"INFERENCE_TRAFFIC_POLICY": true,
	// The 429 cooldown ceiling. InferenceProvider resolves it per refusal
	// (inference.runtimeCooldownMax) rather than at construction, which is what
	// makes this label honest — and what lets an operator shorten a cooldown
	// while the stale one is still holding their own traffic down.
	"INFERENCE_COOLDOWN_MAX": true,
	// Stream keep-alives, the stream idle timeout and the early-commit window.
	// InferenceProvider reads all three per forward (inference.runtimeStream*),
	// so an operator can switch either behaviour off while streams misbehave.
	"STREAM_KEEPALIVE_INTERVAL": true,
	"STREAM_IDLE_TIMEOUT":       true,
	"STREAM_EARLY_COMMIT_AFTER": true,
	// Audio (audio.go). handlers/realtime reads every one of them from the
	// runtime snapshot: speech per request, Realtime per session (a session
	// keeps the limits it opened with) and per admission (the caps).
	KeySpeechEnabled:              true,
	KeySpeechModel:                true,
	KeySpeechFallbackModel:        true,
	KeySpeechVoice:                true,
	KeySpeechFormat:               true,
	KeySpeechRetries:              true,
	KeySpeechMaxInputChars:        true,
	KeyRealtimeEnabled:            true,
	KeyRealtimeMaxSessionSeconds:  true,
	KeyRealtimeIdleTimeoutSeconds: true,
	KeyRealtimeOutputCap:          true,
	KeyRealtimeMaxSessionsPerOrg:  true,
	KeyRealtimeTranscriptionModel: true,
}

// maskedDisplay keys are catalog-non-sensitive but may carry embedded
// credentials in some deployments (e.g. redis://:password@host); their values
// are masked in API responses.
var maskedDisplay = map[string]bool{
	"REDIS_URL": true,
}

type overlayEntry struct {
	Category    string
	Description string
	Options     []string
	Validate    func(value string) error
}

// Bounds on INFERENCE_COOLDOWN_MAX, exported because the typed traffic-limits
// endpoint enforces the SAME numbers and two copies would drift.
//
// They are the domain's own clamps, not a second opinion: trafficlimit.Cooldown
// brings any duration back inside [MinCooldown, MaxCooldown] before it is
// stored, so a larger number accepted here would be a value the operator saved,
// the page echoed back, and the service quietly ignored.
//
// The shipped default is 60 s, well under the 15-minute MaxCooldown
// ceiling: one upstream 429 used to park a model for up to 15 minutes of
// instant refusals for every caller. An operator can shorten it further, or
// lengthen it up to the ceiling for an upstream whose Retry-After is honest.
const (
	MinInferenceCooldown     = trafficlimit.MinCooldown
	MaxInferenceCooldown     = trafficlimit.MaxCooldown
	DefaultInferenceCooldown = 60 * time.Second
)

// overlay carries curated display metadata and per-key extra validation.
// Validators never echo the input, which might accidentally contain a secret.
var overlay = map[string]overlayEntry{
	KeySpeechEnabled: {Category: "Audio", Description: "Serve POST /v1/audio/speech (text read aloud by a Realtime model). Off answers 404."},
	KeySpeechModel: {Category: "Audio", Validate: audioModel(true),
		Description: "The catalog Realtime model that reads speech when a request names an OpenAI TTS model (tts-1, gpt-4o-mini-tts) or none."},
	KeySpeechFallbackModel: {Category: "Audio", Validate: audioModel(false),
		Description: "A second Realtime model tried for a sentence the default model did not read back verbatim. Empty retries on the default model only."},
	KeySpeechVoice: {Category: "Audio", Options: SpeechVoices,
		Description: "The voice used when a speech request names none."},
	KeySpeechFormat: {Category: "Audio", Options: SpeechFormats,
		Description: "The response format used when a speech request names none (OpenAI's default, mp3, is not served)."},
	KeySpeechRetries: {Category: "Audio", Validate: audioInt(KeySpeechRetries),
		Description: "Attempts per sentence after the first when the read-back does not match the text. Every attempt is billed."},
	KeySpeechMaxInputChars: {Category: "Audio", Validate: audioInt(KeySpeechMaxInputChars),
		Description: "The longest speech input accepted, in characters."},
	KeyRealtimeEnabled: {Category: "Audio", Description: "Serve the Realtime API (WebSocket, WebRTC calls, client secrets). Off answers 404; open sessions run on."},
	KeyRealtimeTranscriptionModel: {Category: "Audio", Validate: audioModel(false),
		Description: "The transcription model a transcription-only Realtime session is admitted on before its client names one. Empty tries gpt-live-transcribe, gpt-realtime-whisper, then gpt-transcribe."},
	KeyRealtimeMaxSessionSeconds: {Category: "Audio", Validate: audioInt(KeyRealtimeMaxSessionSeconds),
		Description: "A Realtime session or call closes after this many seconds. Applies to sessions opened after a change."},
	KeyRealtimeIdleTimeoutSeconds: {Category: "Audio", Validate: audioInt(KeyRealtimeIdleTimeoutSeconds),
		Description: "A WebSocket session with no event in either direction for this many seconds is closed."},
	KeyRealtimeOutputCap: {Category: "Audio", Validate: audioInt(KeyRealtimeOutputCap),
		Description: "The most output tokens one Realtime response may produce, and the bound its credit hold is priced at."},
	KeyRealtimeMaxSessionsPerOrg: {Category: "Audio", Validate: audioInt(KeyRealtimeMaxSessionsPerOrg),
		Description: "Open WebRTC calls per organization (across replicas) and WebSocket sessions per organization on each replica. 0 is no cap."},
	"INFERENCE_TRAFFIC_POLICY": {
		Category: "Traffic",
		Description: "Admission limits per scope: concurrent leases, requests per minute and tokens per minute. " +
			"Zero in any dimension means that dimension is not enforced, not that it is blocked.",
		// The same parser the admission path uses, so a value the API accepts
		// is one trafficlimit can serve — including its ceilings, which exist
		// to catch a mistyped extra zero now that this is editable online.
		Validate: func(value string) error {
			if _, err := trafficlimit.ParsePolicy(value); err != nil {
				return fmt.Errorf("traffic policy is not valid: %w", err)
			}
			return nil
		},
	},
	"LOGIN_METHODS": {
		Category:    "OAuth",
		Description: "Identity-provider buttons on the sign-in page, in order: google, microsoft, or none. Only draws buttons; the providers are enabled in the Keycloak realm. Email sign-in methods are set on the Sign-in methods page.",
		Validate: func(value string) error {
			if _, err := config.ParseLoginMethods(value); err != nil {
				return errors.New("setting requires a comma-separated list of google, microsoft, or none")
			}
			return nil
		},
	},
	"OAUTH_FRONTEND_URL": {
		Category:    "OAuth",
		Description: "Frontend URL for OAuth callbacks",
		Validate: func(value string) error {
			u, err := url.Parse(value)
			if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return errors.New("setting requires an HTTP(S) URL without credentials, query or fragment")
			}
			return nil
		},
	},
	"MODEL_SYNC_ENABLED": {Category: "Models", Description: "Enable periodic model catalog sync"},
	"MODEL_SYNC_INTERVAL_MINUTES": {
		Category:    "Models",
		Description: "Minutes between model catalog sync runs",
	},
	"LOG_LEVEL":  {Category: "Logging", Description: "Minimum log level", Options: []string{"trace", "debug", "info", "warn", "error"}},
	"LOG_FORMAT": {Category: "Logging", Description: "Log output format", Options: []string{"console", "json"}},
	"INFERENCE_COOLDOWN_MAX": {
		Category:    "Inference",
		Description: "Upper bound on how long one upstream 429 parks a provider for every caller",
		Validate: func(value string) error {
			d, err := time.ParseDuration(strings.TrimSpace(value))
			if err != nil {
				return errors.New("setting requires a duration such as 15m or 90s")
			}
			if d < MinInferenceCooldown {
				// Zero is refused rather than rounded up: it reads as "no
				// cooldown", and the value the service would actually use is
				// one second, so accepting it would mean the stored setting and
				// the enforced one disagree.
				return fmt.Errorf("setting must be at least %s", MinInferenceCooldown)
			}
			if d > MaxInferenceCooldown {
				return fmt.Errorf("setting cannot exceed %s, which is the longest cooldown the router will apply", MaxInferenceCooldown)
			}
			return nil
		},
	},
	"STREAM_TIMEOUT": {Category: "Inference", Description: "Maximum duration of one upstream exchange, streaming or not; a backstop for runaway responses"},
	"STREAM_IDLE_TIMEOUT": {
		Category:    "Inference",
		Description: "End an upstream exchange after this long with nothing from the upstream (no headers, then no body bytes); 0 turns the check off",
		Validate:    streamSetting(config.MinStreamIdleTimeout, config.MaxStreamIdleTimeout),
	},
	"STREAM_KEEPALIVE_INTERVAL": {
		Category:    "Inference",
		Description: "Write an SSE keep-alive comment when a stream has been silent this long, so edge proxies keep it open; 0 turns keep-alives off, and with them early commit (STREAM_EARLY_COMMIT_AFTER)",
		Validate:    streamSetting(config.MinStreamKeepAliveInterval, config.MaxStreamKeepAliveInterval),
	},
	"STREAM_EARLY_COMMIT_AFTER": {
		Category: "Inference",
		Description: "How long a streaming request waits for the provider's first response before core starts the stream itself " +
			"(a 200 plus keep-alives, with a later provider error sent as an error event). Keep it under the shortest idle " +
			"timeout in front of core; 0 turns it off, and so does STREAM_KEEPALIVE_INTERVAL=0",
		Validate: streamSetting(config.MinStreamEarlyCommitAfter, config.MaxStreamEarlyCommitAfter),
	},
}

// streamSetting accepts 0 (off) or a duration inside [lo, hi]: the same
// bounds the inference provider clamps to, so a saved value is the one it
// uses. All three settings apply on the next forward, which is why a mistyped
// value is refused rather than stored.
func streamSetting(lo, hi time.Duration) func(string) error {
	return func(value string) error {
		d, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil {
			return errors.New("setting requires a duration such as 15s or 5m")
		}
		if d == 0 {
			return nil
		}
		if d < lo || d > hi {
			return fmt.Errorf("setting must be 0 (off) or between %s and %s", lo, hi)
		}
		return nil
	}
}

// categoryPrefixes derives a display category for keys the overlay does not
// name. Longest prefix wins; unmatched keys land in "General".
var categoryPrefixes = []struct {
	prefix   string
	category string
}{
	{"API_KEY_", "API keys"},
	{"ARCHIVE_", "Archive"},
	{"MEDIA_", "Media"},
	{"MODEL_SYNC_", "Models"},
	{"ORG_PROVISIONING_", "Organizations"},
	{"ORG_DOMAIN_", "Organizations"},
	{"USAGE_", "Usage"},
	{"LOG_", "Logging"},
	{"LLM_API_LOG_", "Logging"},
	{"REDIS_", "Redis"},
	{"OTEL_", "Observability"},
	{"PYROSCOPE_", "Observability"},
	{"TOKAMAK_CLAUDE_POOL_", "Claude Pool"},
	{"REMOTE_LLM_", "Providers"},
	{"RESPONSE_ROUTE_", "Inference"},
	{"STREAM_", "Inference"},
	{"TOKAMAK_", "Platform"},
	{"HTTP_", "Runtime"},
	{"METRICS_", "Runtime"},
	{"PPROF_", "Runtime"},
}

func deriveCategory(key string) string {
	best := ""
	bestLen := 0
	for _, cp := range categoryPrefixes {
		if strings.HasPrefix(key, cp.prefix) && len(cp.prefix) > bestLen {
			best, bestLen = cp.category, len(cp.prefix)
		}
	}
	if best == "" {
		return "General"
	}
	return best
}

func hasAnyPrefix(key string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}
