package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/caarlos0/env/v10"
	"github.com/shopspring/decimal"
)

func Load() (*Config, error) {
	cfg := &Config{}
	if err := env.Parse(cfg); err != nil {
		return nil, fmt.Errorf("parse env: %w", err)
	}

	// Retention is enforced on reads; reject immediate expiry and duration overflow.
	const maxMediaRetentionDays = int((1<<63 - 1) / (24 * time.Hour))
	if cfg.MediaRetentionDays <= 0 || cfg.MediaRetentionDays > maxMediaRetentionDays {
		return nil, fmt.Errorf("MEDIA_RETENTION_DAYS must be between 1 and %d", maxMediaRetentionDays)
	}

	if cfg.GitHubAppID != 0 || cfg.GitHubPrivateKey != "" || cfg.GitHubWebhookSecret != "" || cfg.GitHubApprovedBindings != "" {
		if cfg.GitHubAppID <= 0 || cfg.GitHubPrivateKey == "" || len(cfg.GitHubWebhookSecret) < 32 {
			return nil, errors.New("GitHub requires App ID, private key and a webhook secret of at least 32 bytes")
		}
		if err := json.Unmarshal([]byte(cfg.GitHubApprovedBindings), &cfg.GitHubBindings); err != nil || len(cfg.GitHubBindings) == 0 {
			return nil, errors.New("GitHub requires approved installation-to-organization bindings as JSON")
		}
		for installation, org := range cfg.GitHubBindings {
			if installation <= 0 || org <= 0 {
				return nil, errors.New("invalid GitHub approved binding")
			}
		}
	}

	// The Claude Pool stores third-party secrets; enabling it without a key would
	// fall back to nothing, so refuse to boot rather than guess.
	if cfg.ClaudePoolEnabled {
		if strings.TrimSpace(cfg.ClaudePoolTokenEncryptionKey) == "" {
			return nil, errors.New("TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY is required when TOKAMAK_CLAUDE_POOL_ENABLED=true")
		}
		if strings.TrimSpace(cfg.ClaudePoolTokenEncryptionKeyID) == "" {
			return nil, errors.New("TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID must not be empty")
		}
		if cfg.ClaudePoolUtilizationCeiling < 0 || cfg.ClaudePoolUtilizationCeiling > 1 {
			return nil, errors.New("TOKAMAK_CLAUDE_POOL_UTILIZATION_CEILING must be between 0 and 1")
		}
	}

	if llmLogLevel := strings.TrimSpace(os.Getenv("LLM_API_LOG_LEVEL")); llmLogLevel != "" {
		cfg.LogLevel = llmLogLevel
	}
	if llmLogFormat := strings.TrimSpace(os.Getenv("LLM_API_LOG_FORMAT")); llmLogFormat != "" {
		cfg.LogFormat = llmLogFormat
	}

	// Build provider entry from env vars
	cfg.providerEntry = BuildProviderEntryFromEnv()

	// Dormant legacy constructors receive an ephemeral key when impersonation
	// is disabled. Enabling impersonation requires explicit stable material.
	if cfg.JWTSigningSecret == "" {
		if cfg.AdminImpersonationEnabled {
			return nil, errors.New("TOKAMAK_CORE_IMPERSONATION_SIGNING_SECRET is required when ADMIN_IMPERSONATION_ENABLED=true")
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, errors.New("could not initialize disabled impersonation issuer")
		}
		cfg.JWTSigningSecret = base64.RawURLEncoding.EncodeToString(key)
	} else if len(cfg.JWTSigningSecret) < 32 {
		return nil, errors.New("TOKAMAK_CORE_IMPERSONATION_SIGNING_SECRET must be at least 32 characters long")
	}

	cfg.DBSchema = strings.TrimSpace(cfg.DBSchema)
	if cfg.DBSchema == "" {
		cfg.DBSchema = "llm_api"
	}
	if !pgIdentRE.MatchString(cfg.DBSchema) {
		return nil, fmt.Errorf("TOKAMAK_CORE_DB_SCHEMA %q is not a valid Postgres identifier", cfg.DBSchema)
	}

	if cfg.APIKeyDefaultTTL <= 0 {
		return nil, errors.New("API_KEY_DEFAULT_TTL must be > 0")
	}
	if cfg.APIKeyMaxTTL < cfg.APIKeyDefaultTTL {
		return nil, errors.New("API_KEY_MAX_TTL must be >= API_KEY_DEFAULT_TTL")
	}
	if cfg.APIKeyMaxPerUser <= 0 {
		cfg.APIKeyMaxPerUser = 100
	}
	cfg.APIKeyPrefix = strings.TrimSpace(cfg.APIKeyPrefix)
	if cfg.APIKeyPrefix == "" {
		cfg.APIKeyPrefix = "sk_live"
	}

	if err := validateDialectRefusalRoutes(cfg.InferenceDialectRefusals); err != nil {
		return nil, err
	}

	if cfg.AuthClockSkew < 0 {
		cfg.AuthClockSkew = -cfg.AuthClockSkew
	}
	cfg.AuthServiceURL = strings.TrimRight(strings.TrimSpace(cfg.AuthServiceURL), "/")
	cfg.AuthServiceToken = strings.TrimSpace(cfg.AuthServiceToken)

	// Keycloak OIDC validation
	if cfg.KeycloakEnabled {
		cfg.KeycloakBaseURL = strings.TrimRight(strings.TrimSpace(cfg.KeycloakBaseURL), "/")
		cfg.KeycloakRealm = strings.TrimSpace(cfg.KeycloakRealm)
		if cfg.KeycloakBaseURL == "" || cfg.KeycloakRealm == "" {
			return nil, errors.New("TOKAMAK_OIDC_BASE_URL and TOKAMAK_OIDC_REALM are required when KEYCLOAK_ENABLED=true")
		}
		if cfg.KeycloakJWKSURL == "" {
			cfg.KeycloakJWKSURL = fmt.Sprintf("%s/realms/%s/protocol/openid-connect/certs", cfg.KeycloakBaseURL, cfg.KeycloakRealm)
		}
		if cfg.KeycloakIssuer == "" {
			cfg.KeycloakIssuer = fmt.Sprintf("%s/realms/%s", cfg.KeycloakBaseURL, cfg.KeycloakRealm)
		}
		cfg.KeycloakClientID = strings.TrimSpace(cfg.KeycloakClientID)
	}

	cfg.LogLevel = strings.ToLower(cfg.LogLevel)
	cfg.LogFormat = strings.ToLower(cfg.LogFormat)
	cfg.EnvReloadedAt = time.Now()
	cfg.PreviewAuthMode = strings.ToLower(strings.TrimSpace(cfg.PreviewAuthMode))
	if cfg.PreviewAuthMode == "" {
		cfg.PreviewAuthMode = "oauth"
	}
	if cfg.PreviewAuthMode != "oauth" && cfg.PreviewAuthMode != "local" {
		return nil, fmt.Errorf("invalid PREVIEW_AUTH_MODE %q: expected oauth or local", cfg.PreviewAuthMode)
	}
	methods, err := normalizeLoginMethods(cfg.LoginMethods)
	if err != nil {
		return nil, err
	}
	cfg.LoginMethods = methods
	cfg.RedisMode = strings.ToLower(strings.TrimSpace(cfg.RedisMode))
	if cfg.RedisMode == "" {
		cfg.RedisMode = "single"
	}
	if cfg.RedisMode != "single" && cfg.RedisMode != "sentinel" && cfg.RedisMode != "cluster" {
		return nil, fmt.Errorf("invalid REDIS_MODE %q: expected single, sentinel or cluster", cfg.RedisMode)
	}
	if cfg.RedisMode == "sentinel" && strings.TrimSpace(cfg.RedisURL) != "" && strings.TrimSpace(cfg.RedisSentinelMasterName) == "" {
		return nil, errors.New("REDIS_SENTINEL_MASTER_NAME is required when REDIS_MODE=sentinel")
	}
	if cfg.RedisPoolSize < 0 {
		return nil, errors.New("REDIS_POOL_SIZE must be >= 0")
	}
	if cfg.RedisMinIdleConns < 0 {
		return nil, errors.New("REDIS_MIN_IDLE_CONNS must be >= 0")
	}

	// ── Billing (PR C0) ────────────────────────────────────────────────────
	//
	// The default is DISABLED everywhere, and that is the whole safety story of
	// this PR: with mode DISABLED the admission coordinator writes no attempt
	// row, contacts no peer, and the request path behaves exactly as it did
	// before billing existed.
	cfg.BillingURL = strings.TrimRight(strings.TrimSpace(cfg.BillingURL), "/")
	cfg.BillingServiceToken = strings.TrimSpace(cfg.BillingServiceToken)
	cfg.BillingServiceTokenScope = strings.TrimSpace(cfg.BillingServiceTokenScope)
	cfg.BillingMode = strings.ToUpper(strings.TrimSpace(cfg.BillingMode))
	if cfg.BillingMode == "" {
		cfg.BillingMode = BillingModeDisabled
	}
	switch cfg.BillingMode {
	case BillingModeDisabled, BillingModeShadow, BillingModeAuthority:
		// These three are CEILINGS on what billing's per-org answer may mean here,
		// not assertions about any org's state.
	case "ENFORCING", "ENFORCED", "PAUSED_CLOSED":
		return nil, fmt.Errorf(
			"TOKAMAK_BILLING_MODE=%s is a per-organization activation state reached through the "+
				"two-phase cutover (billing plan §4.8) and cannot be set process-wide; a blanket "+
				"%s would enrol every org at once, including ones with no wallet. Set "+
				"TOKAMAK_BILLING_MODE=%s to act on the per-org states billing publishes",
			cfg.BillingMode, cfg.BillingMode, BillingModeAuthority)
	default:
		return nil, fmt.Errorf(
			"invalid TOKAMAK_BILLING_MODE %q: expected DISABLED or SHADOW or %s",
			cfg.BillingMode, BillingModeAuthority)
	}
	if cfg.BillingMode != BillingModeDisabled &&
		(cfg.BillingURL == "" || cfg.BillingServiceToken == "") {
		// Refused at boot rather than discovered from traffic. SHADOW without a
		// reachable peer writes attempt rows that nothing will ever settle, and the
		// operator would find that out from a growing table.
		return nil, fmt.Errorf(
			"TOKAMAK_BILLING_MODE=%s requires TOKAMAK_BILLING_URL and "+
				"TOKAMAK_BILLING_SERVICE_TOKEN", cfg.BillingMode)
	}
	if cfg.BillingMode != BillingModeDisabled {
		// Forced, not merely defaulted. An enabled billing mode with the sweeper
		// switched off would leave every crashed DISPATCHING attempt holding a
		// credit authorization that nothing releases — the operator's symptom is
		// customers who cannot spend credit they have not used.
		cfg.BillingJobsEnabled = true
	}
	if cfg.BillingHTTPTimeout <= 0 {
		cfg.BillingHTTPTimeout = 3 * time.Second
	}
	if cfg.BillingActivationLeaseTTL <= 0 {
		cfg.BillingActivationLeaseTTL = 30 * time.Second
	}
	if cfg.BillingReaperInterval <= 0 {
		cfg.BillingReaperInterval = 30 * time.Second
	}
	if cfg.BillingOutboxDispatchInterval <= 0 {
		cfg.BillingOutboxDispatchInterval = 5 * time.Second
	}

	// ── Billing (PR C2) ────────────────────────────────────────────────────
	if cfg.BillingSettlePersistTimeout <= 0 {
		cfg.BillingSettlePersistTimeout = 30 * time.Second
	}
	if cfg.BillingChargeDispatchInterval <= 0 {
		cfg.BillingChargeDispatchInterval = 5 * time.Second
	}
	cfg.BillingChargeDispatchBatch = clampBillingBatch(cfg.BillingChargeDispatchBatch, 50)
	if cfg.BillingChargeClaimLease <= 0 {
		cfg.BillingChargeClaimLease = 2 * time.Minute
	}
	if cfg.BillingChargeBackoffBase <= 0 {
		cfg.BillingChargeBackoffBase = 5 * time.Second
	}
	if cfg.BillingChargeBackoffMax <= 0 {
		cfg.BillingChargeBackoffMax = 10 * time.Minute
	}
	if cfg.BillingChargeMaxAttempts <= 0 {
		cfg.BillingChargeMaxAttempts = 12
	}
	if cfg.BillingFinalizerInterval <= 0 {
		cfg.BillingFinalizerInterval = 30 * time.Second
	}
	cfg.BillingFinalizerBatch = clampBillingBatch(cfg.BillingFinalizerBatch, 50)
	if cfg.BillingFinalizerLease <= 0 {
		cfg.BillingFinalizerLease = 2 * time.Minute
	}
	if cfg.BillingReconcileInterval <= 0 {
		cfg.BillingReconcileInterval = time.Minute
	}
	cfg.BillingReconcileBatch = clampBillingBatch(cfg.BillingReconcileBatch, 500)
	// A DISPATCH CLAIM SHORTER THAN THE CALL IT COVERS is refused at boot rather
	// than tolerated. It is not a correctness failure — billing is idempotent on
	// charge_event_id, so a duplicate send is a no-op — but it makes every slow
	// resolution get sent twice, which doubles the peer's work for nothing and
	// makes the delivery log unreadable. The two knobs are independently sensible
	// and their RELATION is the thing nobody checks.
	if cfg.BillingChargeClaimLease <= cfg.BillingHTTPTimeout {
		return nil, fmt.Errorf(
			"TOKAMAK_BILLING_CHARGE_CLAIM_LEASE (%s) must exceed TOKAMAK_BILLING_HTTP_TIMEOUT "+
				"(%s): a claim that expires while its own resolve call is still in flight lets a "+
				"second worker send the same envelope on every slow delivery",
			cfg.BillingChargeClaimLease, cfg.BillingHTTPTimeout)
	}
	// Likewise the finalizer's fence lease against the query it covers. Here the
	// consequence IS worse than waste: the second finalizer raises the token, so
	// the first one's settle matches zero rows and its whole pass — including any
	// provider queries it paid for — is discarded.
	if cfg.BillingFinalizerLease <= cfg.BillingHTTPTimeout {
		return nil, fmt.Errorf(
			"TOKAMAK_BILLING_FINALIZER_LEASE (%s) must exceed TOKAMAK_BILLING_HTTP_TIMEOUT "+
				"(%s): a fence claim that expires mid-query is a claim a second finalizer takes "+
				"over, and the first worker's settlement then writes nothing",
			cfg.BillingFinalizerLease, cfg.BillingHTTPTimeout)
	}
	if cfg.BillingMaxRequestDuration <= 0 {
		cfg.BillingMaxRequestDuration = time.Hour
	}
	if cfg.BillingClockSkewAllowance < 0 {
		cfg.BillingClockSkewAllowance = -cfg.BillingClockSkewAllowance
	}
	if cfg.BillingClockSkewAllowance == 0 {
		cfg.BillingClockSkewAllowance = time.Minute
	}
	if cfg.BillingEvidenceWindow <= 0 {
		cfg.BillingEvidenceWindow = 24 * time.Hour
	}
	// AT-9: stale_after is derived from the enforced maximum request duration
	// PLUS a clock-skew allowance and MUST NOT be shorter. The evidence window
	// (AT-34) has to outlast that, or an attempt could pass its single-resolution
	// deadline before it is even eligible to be swept — and AT-36 would then
	// release a hold the finalizer never had a chance to resolve.
	if cfg.BillingEvidenceWindow <= cfg.BillingMaxRequestDuration+cfg.BillingClockSkewAllowance {
		return nil, fmt.Errorf(
			"TOKAMAK_BILLING_EVIDENCE_WINDOW (%s) must exceed "+
				"TOKAMAK_BILLING_MAX_REQUEST_DURATION + TOKAMAK_BILLING_CLOCK_SKEW (%s); otherwise "+
				"an attempt's AT-34 evidence window can expire before it is even eligible to be "+
				"swept, and AT-36 would release a hold the finalizer never had a chance to resolve",
			cfg.BillingEvidenceWindow,
			cfg.BillingMaxRequestDuration+cfg.BillingClockSkewAllowance)
	}
	if cfg.StreamTimeout <= 0 {
		cfg.StreamTimeout = time.Hour
	}
	if err := cfg.ValidateStreamLifetime(); err != nil {
		return nil, err
	}

	// ── Billing (PR C1) ────────────────────────────────────────────────────
	if cfg.BillingCeilingOpaqueInputEnvelopeTokens < 0 {
		return nil, fmt.Errorf("TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS must be non-negative")
	}
	if cfg.BillingCeilingInputSafetyBasisPoints < 0 {
		// A NEGATIVE value is the explicit "no margin" sentinel
		// (billingceiling.NoInputSafetyMargin), normalised to -1 so every negative
		// spelling means the same thing. It is not clamped to zero, because zero
		// already means "use the default" — the ceiling's Config is a plain struct and
		// a zero field is indistinguishable from an unset one, so defaulting an unset
		// margin to zero would silently remove the protection for anyone who did not
		// think about it.
		cfg.BillingCeilingInputSafetyBasisPoints = -1
	}
	if cfg.BillingMaxInFlightPerSubject < 0 {
		cfg.BillingMaxInFlightPerSubject = 0
	}
	cfg.BillingMaxExposurePerSubject = strings.TrimSpace(cfg.BillingMaxExposurePerSubject)
	if cfg.BillingMaxExposurePerSubject != "" {
		v, err := decimal.NewFromString(cfg.BillingMaxExposurePerSubject)
		if err != nil {
			return nil, fmt.Errorf(
				"invalid TOKAMAK_BILLING_MAX_EXPOSURE_PER_SUBJECT %q: it must be a decimal amount "+
					"(a malformed cap would silently disable the exposure bound): %w",
				cfg.BillingMaxExposurePerSubject, err)
		}
		if v.IsNegative() {
			return nil, fmt.Errorf(
				"TOKAMAK_BILLING_MAX_EXPOSURE_PER_SUBJECT=%s is negative; a negative cap refuses "+
					"every request", cfg.BillingMaxExposurePerSubject)
		}
	}
	if cfg.BillingMaxImagesPerRequest <= 0 {
		// An unbounded image count is an unbounded cost, which AZ-27 refuses rather
		// than authorizes — so 0 cannot mean "no cap" here the way it does for the
		// exposure bounds.
		cfg.BillingMaxImagesPerRequest = 10
	}
	if cfg.BillingMaxChoicesPerRequest < 0 {
		cfg.BillingMaxChoicesPerRequest = 0
	}
	// The realtime bounds price every turn's hold, so none of them may be
	// unbounded: a non-positive value takes the default.
	if cfg.RealtimeMaxSessionSeconds <= 0 {
		cfg.RealtimeMaxSessionSeconds = 900
	}
	if cfg.RealtimeIdleTimeoutSeconds <= 0 {
		cfg.RealtimeIdleTimeoutSeconds = 300
	}
	if cfg.RealtimeMaxOutputTokens <= 0 {
		cfg.RealtimeMaxOutputTokens = 4096
	}
	// 0 is the deliberate "no cap"; a negative value is a mistake and must
	// not lift the limit, so it takes the default.
	if cfg.RealtimeMaxSessionsPerOrg < 0 {
		cfg.RealtimeMaxSessionsPerOrg = 20
	}
	if cfg.BillingMaxWebSearchesPerRequest < 0 {
		cfg.BillingMaxWebSearchesPerRequest = 0
	}

	// Update global singletons for backwards compatibility
	globalConfig = cfg

	return cfg, nil
}

// knownLoginMethods are the identity-provider buttons the clients can draw.
var knownLoginMethods = map[string]bool{"google": true, "microsoft": true}

// LoginMethodsNone is the explicit "no provider buttons" value.
const LoginMethodsNone = "none"

// normalizeLoginMethods lower-cases, de-duplicates and checks LOGIN_METHODS,
// keeping the configured order. An unknown name fails boot: a typo would
// otherwise silently drop a button from the sign-in page. An empty list means
// the historical default, Google; "none" (alone) is how to ask for no buttons.
func normalizeLoginMethods(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, m := range raw {
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "" || seen[m] {
			continue
		}
		if m != LoginMethodsNone && !knownLoginMethods[m] {
			return nil, fmt.Errorf("invalid LOGIN_METHODS entry %q: expected google, microsoft or none", m)
		}
		seen[m] = true
		out = append(out, m)
	}
	if seen[LoginMethodsNone] && len(out) > 1 {
		return nil, fmt.Errorf("invalid LOGIN_METHODS: %q cannot be combined with other entries", LoginMethodsNone)
	}
	if len(out) == 0 {
		out = []string{"google"}
	}
	return out, nil
}

// ParseLoginMethods validates a comma-separated LOGIN_METHODS value with the
// same rules boot applies, so the console cannot store what boot would refuse.
func ParseLoginMethods(value string) ([]string, error) {
	return normalizeLoginMethods(strings.Split(value, ","))
}
