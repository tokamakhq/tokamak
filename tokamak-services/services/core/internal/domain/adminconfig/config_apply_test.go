package adminconfig

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/trafficlimit"
)

type overrideFixture struct {
	Repository
	entries []AdminConfigEntry
}

func TestEffectiveStreamLifetimeRejectsLongerAdminOverride(t *testing.T) {
	for _, mode := range []string{config.BillingModeShadow, config.BillingModeAuthority} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{BillingMode: mode, BillingMaxRequestDuration: time.Hour, StreamTimeout: time.Hour}
			service := NewService(overrideFixture{entries: []AdminConfigEntry{
				{ConfigKey: "STREAM_TIMEOUT", ConfigValue: "2h", Source: SourceAdmin},
				{ConfigKey: "MODEL_SYNC_ENABLED", ConfigValue: "true", Source: SourceAdmin},
			}})
			if err := service.ApplyOverrides(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "must cover STREAM_TIMEOUT") {
				t.Fatalf("unsafe stored override was not rejected: %v", err)
			}
			if cfg.StreamTimeout != time.Hour || !cfg.ModelSyncEnabled {
				t.Fatal("unsafe override replaced the baseline or blocked an unrelated valid override")
			}
			if err := cfg.ValidateStreamLifetime(); err != nil {
				t.Fatalf("rejected override must leave core bootable: %v", err)
			}
			cfg.StreamTimeout = 0
			cfg.BillingMaxRequestDuration = 10 * time.Minute
			if err := cfg.ValidateStreamLifetime(); err == nil {
				t.Fatal("fallback hour must be covered too")
			}
		})
	}
}

func (r overrideFixture) List(context.Context) ([]AdminConfigEntry, error) { return r.entries, nil }

func TestInvalidStoredOverrideDoesNotBlockValidSettings(t *testing.T) {
	cfg := &config.Config{ModelSyncEnabled: false, OAuthFrontendURL: "https://app.example"}
	s := NewService(overrideFixture{entries: []AdminConfigEntry{
		{ConfigKey: "MODEL_SYNC_ENABLED", ConfigValue: "true", Source: SourceAdmin},
		{ConfigKey: "OAUTH_FRONTEND_URL", ConfigValue: "javascript:alert(1)", Source: SourceAdmin},
	}})
	if err := s.ApplyOverrides(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "OAUTH_FRONTEND_URL") {
		t.Fatal("rejected override must report its key")
	}
	if !cfg.ModelSyncEnabled || cfg.OAuthFrontendURL != "https://app.example" {
		t.Fatal("invalid entry blocked valid settings or replaced its environment value")
	}
}

func TestSecretsCannotBeOverridden(t *testing.T) {
	cfg := &config.Config{ModelProviderSecret: "unchanged", HTTPPort: 8080}
	for _, key := range append(RetiredKeys, "MODEL_PROVIDER_SECRET", "JWT_SIGNING_SECRET", "HTTP_PORT") {
		if _, ok := RegistryMap[key]; ok {
			t.Fatalf("unexpected registry key: %s", key)
		}
		applyToConfig(cfg, key, "unexpected")
	}
	if cfg.ModelProviderSecret != "unchanged" || cfg.HTTPPort != 8080 {
		t.Fatal("deployment settings changed")
	}
}
func TestRegistryIsApplicableAndNonSensitive(t *testing.T) {
	cfg := &config.Config{}
	for _, entry := range Registry {
		if entry.IsSensitive {
			t.Fatalf("secret in registry: %s", entry.ConfigKey)
		}
		if entry.Service != "core" {
			// A peer key is delivered to its own binary, never applied here.
			// The assertion inverts: it must resolve to NO core field, so a
			// peer runtime name that collides with a core env tag — which
			// would let a gateway setting rewrite core's configuration — is
			// caught at build time rather than in production.
			if _, ok := envField(cfg, entry.ConfigKey); ok {
				t.Fatalf("peer key %s (%s) collides with a core config field", entry.ConfigKey, entry.Service)
			}
			continue
		}
		if _, ok := envField(cfg, entry.ConfigKey); !ok {
			t.Fatalf("no field for %s", entry.ConfigKey)
		}
	}
	applyToConfig(cfg, "MODEL_SYNC_ENABLED", "true")
	applyToConfig(cfg, "OAUTH_FRONTEND_URL", "https://other.example")
	if !cfg.ModelSyncEnabled || cfg.OAuthFrontendURL != "https://other.example" {
		t.Fatal("active override did not apply")
	}
	applyToConfig(cfg, "MODEL_SYNC_ENABLED", "malformed")
	if !cfg.ModelSyncEnabled {
		t.Fatal("bad bool zeroed config")
	}
}
func TestValidateValue(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		valid      bool
	}{
		{"MODEL_SYNC_ENABLED", "false", true}, {"MODEL_SYNC_ENABLED", "disabled", false},
		{"OAUTH_FRONTEND_URL", "https://example.test", true}, {"OAUTH_FRONTEND_URL", "https://user:password@example.test", false},
		{"OAUTH_FRONTEND_URL", "javascript:alert(1)", false}, {"LOG_LEVEL", "debug", true},
		{"LOG_LEVEL", "loud", false}, {"SLACK_CLIENT_SECRET", "anything", false},
	} {
		if (validateValue(tc.key, tc.value) == nil) != tc.valid {
			t.Errorf("unexpected validation: %s", tc.key)
		}
	}
}

// TestAnUnparseableStoredOverrideIsRejectedAndTheEnvValueKept is the answer to
// "what happens on a rollback after a policy save".
//
// The concern raised in review was that a stored INFERENCE_TRAFFIC_POLICY
// containing a field an older build does not know ("enforce") would make that
// build fail to boot, because ParsePolicy uses DisallowUnknownFields and
// ProvideTrafficLimit turns a parse error into a boot failure.
//
// It does not. applyStoredOverrides validates BEFORE applying, so the entry
// lands in the rejected list and is never written to cfg; boot then parses the
// untouched environment value and succeeds. run.go logs the rejection as a
// WARNING, not a fatal.
//
// What a rollback DOES cost is the whole override: the operator's tuned limits
// revert to the environment value too, not just the unknown field. That is the
// real operational note, and it is a property of any new policy field rather
// than of this one.
func TestAnUnparseableStoredOverrideIsRejectedAndTheEnvValueKept(t *testing.T) {
	const envValue = `{"organization":{"concurrent":64,"rpm":1200,"tpm":0}}`
	cfg := &config.Config{InferenceTrafficPolicy: envValue}

	// A value from a NEWER build: valid JSON, unknown field to this parser.
	err := applyStoredOverrides(cfg, []AdminConfigEntry{{
		ConfigKey:   "INFERENCE_TRAFFIC_POLICY",
		ConfigValue: `{"organization":{"concurrent":8,"rpm":10,"tpm":0},"from_the_future":{"disable_everything":true}}`,
		Source:      SourceAdmin,
	}})

	if err == nil {
		t.Fatal("an unparseable override was accepted silently")
	}
	if !strings.Contains(err.Error(), "INFERENCE_TRAFFIC_POLICY") {
		t.Fatalf("the rejection does not name the setting: %v", err)
	}
	if cfg.InferenceTrafficPolicy != envValue {
		t.Fatalf("the rejected override reached the config: %q", cfg.InferenceTrafficPolicy)
	}
	// And the value boot will parse is one this build can parse.
	if _, err := trafficlimit.ParsePolicy(cfg.InferenceTrafficPolicy); err != nil {
		t.Fatalf("boot would fail on the retained environment value: %v", err)
	}
}

// TestAValidOverrideStillReachesTheConfig guards the other direction: the
// rejection path above must not be so eager that a good value is dropped.
func TestAValidOverrideStillReachesTheConfig(t *testing.T) {
	cfg := &config.Config{InferenceTrafficPolicy: `{"organization":{"concurrent":64,"rpm":1200,"tpm":0}}`}
	stored := `{"organization":{"concurrent":8,"rpm":10,"tpm":0},"enforce":{"disable_cooldown":true}}`
	if err := applyStoredOverrides(cfg, []AdminConfigEntry{{
		ConfigKey:   "INFERENCE_TRAFFIC_POLICY",
		ConfigValue: stored,
		Source:      SourceAdmin,
	}}); err != nil {
		t.Fatalf("a policy carrying the switches was rejected: %v", err)
	}
	if cfg.InferenceTrafficPolicy != stored {
		t.Fatalf("the override did not reach the config: %q", cfg.InferenceTrafficPolicy)
	}
}
