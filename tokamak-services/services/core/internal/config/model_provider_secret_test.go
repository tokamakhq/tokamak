package config

import "testing"

// Boot warns when MODEL_PROVIDER_SECRET is the built-in default, by comparing
// against DefaultModelProviderSecret; if the envDefault tag and the constant
// drift apart, that warning silently stops firing.
func TestDefaultModelProviderSecretMatchesTheEnvDefault(t *testing.T) {
	cfg, err := loadWithBilling(t, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ModelProviderSecret != DefaultModelProviderSecret {
		t.Fatalf("MODEL_PROVIDER_SECRET default = %q, DefaultModelProviderSecret = %q", cfg.ModelProviderSecret, DefaultModelProviderSecret)
	}
}
