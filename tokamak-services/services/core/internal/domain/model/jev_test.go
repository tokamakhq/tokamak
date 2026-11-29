package model

import (
	"testing"

	"tokamak/core/internal/utils/httpclients/chat"
)

func TestProviderKindFromVendor_JevAliases(t *testing.T) {
	for _, v := range []string{"jev", "Jev", "typesafe", "TypeSafe.ai", "typesafe_ai", "typesafe-ai"} {
		if got := ProviderKindFromVendor(v); got != ProviderJev {
			t.Fatalf("%q → %q, want %q", v, got, ProviderJev)
		}
	}
	if got := ProviderKindFromVendor("jevx"); got != ProviderCustom {
		t.Fatalf("unknown vendor must stay custom, got %q", got)
	}
}

func TestNormalizeModelKey_Jev(t *testing.T) {
	cases := map[string]string{
		"jev-latest":     "jev/jev-latest",
		"jev-preview":    "jev/jev-preview",
		"jev-1.13.0":     "jev/jev-1.13.0",
		"jev/jev-latest": "jev/jev-latest",
	}
	for in, want := range cases {
		if got := NormalizeModelKey(ProviderJev, in); got != want {
			t.Errorf("NormalizeModelKey(jev, %q) = %q, want %q", in, got, want)
		}
	}
}

func TestApplyProviderKindDefaults_JevFillsPricingAndLimitsOnly(t *testing.T) {
	provider := &Provider{Kind: ProviderJev}
	in := []chat.Model{
		{ID: "jev-latest", Raw: map[string]any{"name": "jev-latest", "description": "upstream text"}},
		{ID: "jev-preview", Raw: map[string]any{"pricing": map[string]any{"lines": []any{}}, "context_length": 1}},
	}
	out := ApplyProviderKindDefaults(provider, in)
	if len(out) != 2 {
		t.Fatalf("len %d", len(out))
	}
	// Nothing upstream stated is overwritten.
	if out[0].Raw["description"] != "upstream text" {
		t.Fatalf("description overwritten: %v", out[0].Raw["description"])
	}
	if out[1].Raw["context_length"] != 1 {
		t.Fatalf("upstream context_length overwritten: %v", out[1].Raw["context_length"])
	}
	if _, isDefault := out[1].Raw["pricing"].(Pricing); isDefault {
		t.Fatal("upstream pricing overwritten by the default")
	}
	// The gaps are filled with the published figures.
	pricing, ok := out[0].Raw["pricing"].(Pricing)
	if !ok || len(pricing.Lines) != 2 {
		t.Fatalf("default pricing missing: %#v", out[0].Raw["pricing"])
	}
	if pricing.Lines[0].Unit != Per1KPromptTokens || pricing.Lines[0].Amount != 42 {
		t.Fatalf("input price = %+v, want 42 micro-USD per 1K", pricing.Lines[0])
	}
	if pricing.Lines[1].Unit != Per1KCompletionTokens || pricing.Lines[1].Amount != 0 {
		t.Fatalf("output price = %+v, want free", pricing.Lines[1])
	}
	if out[0].Raw["context_length"] != 65536 {
		t.Fatalf("context_length = %v", out[0].Raw["context_length"])
	}
	// The input slice is not mutated.
	if _, touched := in[0].Raw["pricing"]; touched {
		t.Fatal("input raw map mutated")
	}
	// The whole row round-trips through the provider-model builder as priced.
	pm := buildProviderModelFromRaw(&Provider{ID: 1, Kind: ProviderJev}, nil, out[0])
	if pm.ModelPublicID != "jev/jev-latest" || len(pm.Pricing.Lines) != 2 || pm.TokenLimits == nil || pm.TokenLimits.ContextLength != 65536 {
		t.Fatalf("provider model from defaults: %+v pricing=%+v limits=%+v", pm.ModelPublicID, pm.Pricing, pm.TokenLimits)
	}
}

func TestApplyProviderKindDefaults_OtherKindsUntouched(t *testing.T) {
	in := []chat.Model{{ID: "gpt-x", Raw: map[string]any{}}}
	out := ApplyProviderKindDefaults(&Provider{Kind: ProviderOpenAI}, in)
	if _, ok := out[0].Raw["pricing"]; ok {
		t.Fatal("openai rows must not receive Jev defaults")
	}
}

func TestGetDefaultCapabilities_JevIsTextOnly(t *testing.T) {
	caps := GetDefaultCapabilities(ProviderJev)
	if caps.ImageInput.Supported || caps.FileAttachment.Supported {
		t.Fatalf("jev must be text-only: %+v", caps)
	}
}
