package passthrough

import (
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
)

func TestCanonicalModelKey(t *testing.T) {
	pm := &domainmodel.ProviderModel{ModelPublicID: "anthropic/claude-opus-5-5"}
	for _, tc := range []struct {
		requested string
		pm        *domainmodel.ProviderModel
		want      string
	}{
		{"anthropic/claude-opus-5-5[1m]", pm, "anthropic/claude-opus-5-5"}, // alias
		{"claude-opus-5-5", pm, "anthropic/claude-opus-5-5"},               // bare id
		{"  anthropic/claude-opus-5-5 ", pm, "anthropic/claude-opus-5-5"},  // padding
		{" acme/x ", &domainmodel.ProviderModel{}, "acme/x"},               // no id resolved
		{"acme/x", nil, "acme/x"},
	} {
		if got := CanonicalModelKey(tc.requested, tc.pm); got != tc.want {
			t.Errorf("CanonicalModelKey(%q) = %q, want %q", tc.requested, got, tc.want)
		}
	}
}
