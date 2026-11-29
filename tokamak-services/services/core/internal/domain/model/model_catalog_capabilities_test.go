package model

import (
	"testing"

	"tokamak/core/internal/utils/httpclients/chat"
)

// upstreamModel builds a chat.Model whose Raw payload mirrors what a provider's
// GET /v1/models actually returns.
func upstreamModel(raw map[string]any) chat.Model {
	id, _ := raw["id"].(string)
	return chat.Model{ID: id, Raw: raw}
}

func providerWithMetadata(md map[string]string) *Provider {
	return &Provider{Metadata: md}
}

// TestCapabilityFlags_FromUpstreamCapabilitiesObject covers the regression that
// motivated this file: a provider advertising
// {"capabilities":{"vision":true,"function_calling":true}} was synced with every
// supports_* flag false, because the only signals read were the OpenRouter-style
// architecture.input_modalities / supported_parameters, which such servers never
// emit. supports_tools was additionally never assigned at all, so it took Go's
// zero value and overrode the column's `default:true`.
func TestCapabilityFlags_FromUpstreamCapabilitiesObject(t *testing.T) {
	raw := map[string]any{
		"id":       "tokamak-1-preview",
		"object":   "model",
		"owned_by": "tokamak",
		"capabilities": map[string]any{
			"vision":           true,
			"function_calling": true,
		},
	}

	got := capabilityFlags(raw)
	if !got["vision"] {
		t.Error("vision: want true, got false")
	}
	if !got["function_calling"] {
		t.Error("function_calling: want true, got false")
	}
}

func TestCapabilityFlags_MissingOrMalformed(t *testing.T) {
	tests := map[string]map[string]any{
		"absent":        {"id": "m"},
		"wrong type":    {"id": "m", "capabilities": "vision"},
		"null":          {"id": "m", "capabilities": nil},
		"non-bool vals": {"id": "m", "capabilities": map[string]any{"vision": "yes"}},
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			got := capabilityFlags(raw)
			if len(got) != 0 {
				t.Errorf("want empty flags, got %v", got)
			}
			// Must be safe to index without a nil-map panic.
			if got["vision"] {
				t.Error("vision: want false")
			}
		})
	}
}

func TestCapabilityFlags_KeysAreNormalised(t *testing.T) {
	raw := map[string]any{"capabilities": map[string]any{"  Function_Calling  ": true}}
	if !capabilityFlags(raw)["function_calling"] {
		t.Error("want key trimmed and lowercased to function_calling")
	}
}

// TestResolveToolSupport pins the precedence rule: explicit provider metadata
// wins in either direction; the upstream hint is only a fallback when the key is
// absent. Without that, setting tool_support=false to deliberately disable tools
// would be silently overridden by the upstream advertisement.
func TestResolveToolSupport(t *testing.T) {
	tests := []struct {
		name     string
		provider *Provider
		caps     map[string]bool
		want     bool
	}{
		{
			name:     "explicit metadata true wins",
			provider: providerWithMetadata(map[string]string{MetadataKeyToolSupport: "true"}),
			caps:     map[string]bool{},
			want:     true,
		},
		{
			name:     "explicit metadata false wins over upstream hint",
			provider: providerWithMetadata(map[string]string{MetadataKeyToolSupport: "false"}),
			caps:     map[string]bool{"function_calling": true},
			want:     false,
		},
		{
			name:     "absent metadata falls back to upstream function_calling",
			provider: providerWithMetadata(map[string]string{"environment": "remote"}),
			caps:     map[string]bool{"function_calling": true},
			want:     true,
		},
		{
			name:     "absent metadata falls back to upstream tools",
			provider: providerWithMetadata(nil),
			caps:     map[string]bool{"tools": true},
			want:     true,
		},
		{
			name:     "no signal anywhere stays false",
			provider: providerWithMetadata(nil),
			caps:     map[string]bool{},
			want:     false,
		},
		{
			name:     "nil provider falls back to upstream",
			provider: nil,
			caps:     map[string]bool{"function_calling": true},
			want:     true,
		},
		{
			name:     "nil provider with no hint stays false",
			provider: nil,
			caps:     map[string]bool{},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveToolSupport(tc.provider, tc.caps); got != tc.want {
				t.Errorf("resolveToolSupport = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBuildCatalog_ToolsNoLongerDefaultFalse is the end-to-end shape of the bug:
// the exact upstream payload from the Tokamak LLM proxy, with a provider whose
// metadata says tool_support=true, must produce supports_tools=true and
// supports_images=true — and must list tools/tool_choice as supported params.
func TestBuildCatalog_ToolsNoLongerDefaultFalse(t *testing.T) {
	provider := providerWithMetadata(map[string]string{MetadataKeyToolSupport: "true"})
	m := upstreamModel(map[string]any{
		"id":       "tokamak-1-preview",
		"object":   "model",
		"owned_by": "tokamak",
		"capabilities": map[string]any{
			"vision":           true,
			"function_calling": true,
		},
	})

	catalog := buildModelCatalogFromModel(provider, m)

	if !catalog.SupportsTools {
		t.Error("SupportsTools: want true (regression — was silently false)")
	}
	if !catalog.SupportsImages {
		t.Error("SupportsImages: want true from capabilities.vision")
	}

	var hasTools, hasToolChoice bool
	for _, n := range catalog.SupportedParameters.Names {
		switch n {
		case "tools":
			hasTools = true
		case "tool_choice":
			hasToolChoice = true
		}
	}
	if !hasTools || !hasToolChoice {
		t.Errorf("SupportedParameters.Names missing tools/tool_choice: %v", catalog.SupportedParameters.Names)
	}
}

// A provider that says nothing and an upstream that advertises nothing must stay
// exactly as before this change — no capability inflation.
func TestBuildCatalog_NoSignalsUnchanged(t *testing.T) {
	catalog := buildModelCatalogFromModel(providerWithMetadata(nil), upstreamModel(map[string]any{
		"id":     "plain-model",
		"object": "model",
	}))

	if catalog.SupportsTools {
		t.Error("SupportsTools: want false when nothing advertises tools")
	}
	if catalog.SupportsImages {
		t.Error("SupportsImages: want false when nothing advertises vision")
	}
	if catalog.SupportsReasoning {
		t.Error("SupportsReasoning: want false when nothing advertises reasoning")
	}
}
