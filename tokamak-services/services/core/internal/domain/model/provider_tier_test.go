package model

import "testing"

func TestNormalizeProviderTier(t *testing.T) {
	tests := []struct {
		in   string
		want ProviderTier
	}{
		{"budget", ProviderTierBudget},
		{"  BUDGET ", ProviderTierBudget},
		{"premium", ProviderTierPremium},
		{"standard", ProviderTierStandard},
		{"", ProviderTierStandard},
		{"nonsense", ProviderTierStandard},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := NormalizeProviderTier(tt.in); got != tt.want {
				t.Errorf("NormalizeProviderTier(%q) = %q; want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestProvider_GetProviderTier(t *testing.T) {
	if tier := (&Provider{}).GetProviderTier(); tier != ProviderTierStandard {
		t.Errorf("nil metadata should default to standard, got %q", tier)
	}

	p := &Provider{Metadata: map[string]string{MetadataKeyProviderTier: "budget"}}
	if tier := p.GetProviderTier(); tier != ProviderTierBudget {
		t.Errorf("metadata budget should resolve to ProviderTierBudget, got %q", tier)
	}

	var nilProvider *Provider
	if tier := nilProvider.GetProviderTier(); tier != ProviderTierStandard {
		t.Errorf("nil provider should default to standard, got %q", tier)
	}
}
