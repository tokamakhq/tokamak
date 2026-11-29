package config

import (
	"net/url"
	"os"
	"strings"
)

// ProviderBootstrapEntry describes a provider that should be bootstrapped on startup.
type ProviderBootstrapEntry struct {
	Name                string
	Vendor              string
	Category            string // "llm" or "image"; defaults to "llm"
	BaseURL             string
	Endpoints           []EndpointConfig
	APIKey              string
	Active              bool
	Metadata            map[string]string
	AutoEnableNewModels bool
	SyncModels          bool
}

// EndpointConfig describes a single endpoint for a provider.
type EndpointConfig struct {
	URL      string `yaml:"url"`
	Weight   int    `yaml:"weight"`
	Priority int    `yaml:"priority"`
}

// BuildProviderEntryFromEnv reads REMOTE_LLM_ENABLED, REMOTE_LLM_PROVIDER_URL,
// and REMOTE_API_KEY from environment and returns a single ProviderBootstrapEntry.
// Returns nil if disabled or URL is empty.
func BuildProviderEntryFromEnv() *ProviderBootstrapEntry {
	enabled := strings.TrimSpace(os.Getenv("REMOTE_LLM_ENABLED"))
	if enabled != "" && enabled != "true" && enabled != "1" {
		return nil
	}

	providerURL := strings.TrimSpace(os.Getenv("REMOTE_LLM_PROVIDER_URL"))
	if providerURL == "" {
		return nil
	}

	parsed, err := url.Parse(providerURL)
	if err != nil || parsed.Host == "" {
		return nil
	}
	normalizedURL := strings.TrimSuffix(parsed.String(), "/")

	apiKey := strings.TrimSpace(os.Getenv("REMOTE_API_KEY"))

	return &ProviderBootstrapEntry{
		Name:     "Remote LLM Provider",
		Vendor:   "custom",
		Category: "llm",
		BaseURL:  normalizedURL,
		Endpoints: []EndpointConfig{
			{URL: normalizedURL, Weight: 1},
		},
		APIKey: apiKey,
		Active: true,
		Metadata: map[string]string{
			"environment":            "remote",
			"auto_enable_new_models": "false",
			"tool_support":           "true",
			"image_input":            `{"supported":true,"url":true,"base64":true}`,
			"file_attachment":        `{"supported":true,"url":true,"base64":true,"file_upload":true}`,
		},
		AutoEnableNewModels: false,
		SyncModels:          true,
	}
}
