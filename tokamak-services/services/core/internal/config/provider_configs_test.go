package config

import "testing"

func TestBuildProviderEntryFromEnvAutoEnableOff(t *testing.T) {
	t.Setenv("REMOTE_LLM_ENABLED", "true")
	t.Setenv("REMOTE_LLM_PROVIDER_URL", "https://llm.example.test/v1")
	t.Setenv("REMOTE_API_KEY", "k")

	entry := BuildProviderEntryFromEnv()
	if entry == nil {
		t.Fatal("expected a bootstrap entry")
	}
	if entry.AutoEnableNewModels {
		t.Error("AutoEnableNewModels must default to false for a new provider")
	}
	if got := entry.Metadata["auto_enable_new_models"]; got != "false" {
		t.Errorf("auto_enable_new_models metadata = %q; want \"false\"", got)
	}
}
