package inference

import (
	"net/http"
	"testing"

	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
)

// The Claude Pool's only contract with this layer: a bearer credential is sent
// as Authorization: Bearer (plus Anthropic-Version for Anthropic), and the
// provider-key path is byte-for-byte what it was.
func TestApplyProviderAuth_Schemes(t *testing.T) {
	anthropic := &domainmodel.Provider{Kind: domainmodel.ProviderAnthropic}

	h := http.Header{}
	applyProviderAuth(h, anthropic, credentialsource.ProviderKey("sk-ant-api03-key"))
	if h.Get("X-API-Key") != "sk-ant-api03-key" || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("Authorization") != "" {
		t.Fatalf("provider key must use x-api-key: %v", h)
	}

	h = http.Header{}
	applyProviderAuth(h, anthropic, &credentialsource.Credential{Secret: "sk-ant-oat01-tok", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool})
	if h.Get("Authorization") != "Bearer sk-ant-oat01-tok" || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("X-API-Key") != "" {
		t.Fatalf("setup-token must be sent as bearer, never as x-api-key: %v", h)
	}

	// A caller-supplied Anthropic-Version survives (passthrough forwards it).
	h = http.Header{"Anthropic-Version": {"2024-01-01"}}
	applyProviderAuth(h, anthropic, &credentialsource.Credential{Secret: "t", Scheme: credentialsource.SchemeBearer})
	if h.Get("Anthropic-Version") != "2024-01-01" {
		t.Fatal("must not clobber the caller's anthropic-version")
	}

	// nil / empty / "none" set nothing.
	h = http.Header{}
	applyProviderAuth(h, anthropic, nil)
	applyProviderAuth(h, anthropic, credentialsource.ProviderKey(""))
	applyProviderAuth(h, anthropic, credentialsource.ProviderKey("none"))
	if len(h) != 0 {
		t.Fatalf("empty credentials must set no header: %v", h)
	}

	// Non-Anthropic kinds keep their native header for the provider key.
	azure := &domainmodel.Provider{Kind: domainmodel.ProviderAzureOpenAI}
	h = http.Header{}
	applyProviderAuth(h, azure, credentialsource.ProviderKey("azkey"))
	if h.Get("api-key") != "azkey" {
		t.Fatalf("azure must keep api-key: %v", h)
	}
}

func TestCreateRestyClientWithKey_BearerArm(t *testing.T) {
	ip := NewInferenceProvider(nil)
	provider := &domainmodel.Provider{PublicID: "p1", DisplayName: "Anthropic", Kind: domainmodel.ProviderAnthropic, BaseURL: "https://api.anthropic.com/v1"}

	client, _, err := ip.createRestyClientWithKey(t.Context(), provider, &credentialsource.Credential{Secret: "sk-ant-oat01-tok", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool})
	if err != nil {
		t.Fatal(err)
	}
	if got := client.Header().Get("Authorization"); got != "Bearer sk-ant-oat01-tok" {
		t.Fatalf("bearer arm: Authorization = %q", got)
	}
	if client.Header().Get("X-API-Key") != "" || client.Header().Get("Anthropic-Version") != "2023-06-01" {
		t.Fatalf("bearer arm headers wrong: %v", client.Header())
	}

	client, _, err = ip.createRestyClientWithKey(t.Context(), provider, credentialsource.ProviderKey("sk-ant-api03-k"))
	if err != nil {
		t.Fatal(err)
	}
	if client.Header().Get("X-API-Key") != "sk-ant-api03-k" || client.Header().Get("Authorization") != "" {
		t.Fatalf("api_key arm headers wrong: %v", client.Header())
	}
}
