package model

import "testing"

// TestNormalizeModelKey_BareSelfHostedIDStaysAddressable is the regression guard
// for the relay-backed self-hosted catalogue. A custom provider that
// advertises a bare model id whose family matches no known vendor used to be
// rewritten to "unknown/<id>", which made it unreachable: /v1/models advertised
// "unknown/tokamak-1-preview" while a caller could only ask for the id the
// upstream actually serves.
func TestNormalizeModelKey_BareSelfHostedIDStaysAddressable(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind ProviderKind
		raw  string
		want string
	}{
		{"self-hosted tokamak model", ProviderCustom, "tokamak-1-preview", "tokamak-1-preview"},
		{"bare unknown family", ProviderCustom, "some-inhouse-model", "some-inhouse-model"},
		{"unknown family, default kind", ProviderKind("weird"), "tokamak-1-preview", "tokamak-1-preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeModelKey(tc.kind, tc.raw); got != tc.want {
				t.Fatalf("NormalizeModelKey(%q, %q) = %q, want %q", tc.kind, tc.raw, got, tc.want)
			}
		})
	}
}

// TestNormalizeModelKey_RecognizedVendorsUnchanged pins the behavior the fix
// must NOT alter: an id that already carries an owner keeps it, and a
// recognized family still gets its brand vendor. These are the shapes every
// existing provider_models row in a deployed database was built from.
func TestNormalizeModelKey_RecognizedVendorsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind ProviderKind
		raw  string
		want string
	}{
		{"owner-prefixed passthrough", ProviderCustom, "minimaxai/minimax-m3", "minimaxai/minimax-m3"},
		{"owner-prefixed qwen", ProviderCustom, "Qwen/Qwen3.6-35B-A3B", "qwen/qwen3.6-35b-a3b"},
		{"known family gets brand", ProviderCustom, "qwen3-coder-next", "qwen/qwen3-coder-next"},
		{"claude special case", ProviderCustom, "claude-opus-4-6", "anthropic/claude-opus-4-6"},
		{"gpt special case", ProviderCustom, "gpt-5.5", "openai/gpt-5.5"},
		{"gemini special case", ProviderCustom, "gemini-3-pro", "google/gemini-3-pro"},
		{"openai kind is namespaced", ProviderOpenAI, "gpt-4o", "openai/gpt-4o"},
		{"anthropic kind is namespaced", ProviderAnthropic, "claude-3-5-sonnet", "anthropic/claude-3-5-sonnet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeModelKey(tc.kind, tc.raw); got != tc.want {
				t.Fatalf("NormalizeModelKey(%q, %q) = %q, want %q", tc.kind, tc.raw, got, tc.want)
			}
		})
	}
}

// TestNormalizeModelKey_EmptyInput keeps the existing empty-string contract.
func TestNormalizeModelKey_EmptyInput(t *testing.T) {
	if got := NormalizeModelKey(ProviderCustom, "   "); got != "" {
		t.Fatalf("expected empty string for blank input, got %q", got)
	}
}
