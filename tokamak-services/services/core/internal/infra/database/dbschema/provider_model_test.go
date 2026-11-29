package dbschema

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

func uptr(u uint) *uint { return &u }

// TestProviderModel_RoundTrip_PreservesOrgAndFields round-trips a provider
// model through NewSchemaProviderModel -> EtoD. Pricing is left zero-valued;
// the mapper still marshals/unmarshals it, exercising the jsonb path.
func TestProviderModel_RoundTrip_PreservesOrgAndFields(t *testing.T) {
	ts := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	in := &domainmodel.ProviderModel{
		ID:                      11,
		OrganizationID:          42,
		ProviderID:              7,
		PublicID:                "pm_abc",
		Kind:                    domainmodel.ProviderCustom,
		ModelCatalogID:          uptr(99),
		ModelPublicID:           "jan/jan-v2-30b",
		ModelDisplayName:        "Jan v2 30B",
		ProviderOriginalModelID: "jan-v2-30b",
		Category:                "chat",
		CategoryOrderNumber:     1,
		ModelOrderNumber:        2,
		SupportsAutoMode:        true,
		SupportsThinkingMode:    true,
		DefaultConversationMode: "standard",
		Active:                  true,
		CreatedAt:               ts,
		UpdatedAt:               ts,
	}

	schema, err := NewSchemaProviderModel(in)
	require.NoError(t, err)
	require.Equal(t, uptr(42), schema.OrganizationID)
	require.Equal(t, "pm_abc", schema.PublicID)

	out, err := schema.EtoD()
	require.NoError(t, err)
	require.Equal(t, in.ID, out.ID)
	require.Equal(t, in.OrganizationID, out.OrganizationID)
	require.Equal(t, in.ProviderID, out.ProviderID)
	require.Equal(t, in.PublicID, out.PublicID)
	require.Equal(t, in.Kind, out.Kind)
	require.Equal(t, in.ModelCatalogID, out.ModelCatalogID)
	require.Equal(t, in.ModelPublicID, out.ModelPublicID)
	require.Equal(t, in.Category, out.Category)
	require.True(t, out.SupportsAutoMode)
	require.True(t, out.SupportsThinkingMode)
	require.True(t, out.Active)
}

// TestProviderModel_RoundTrip_WithOptionalJSONFields populates the optional
// jsonb fields (TokenLimits, ReasoningConfig, ProviderFlags) so both the
// marshal (NewSchema) and unmarshal (EtoD) branches for each are exercised.
func TestProviderModel_RoundTrip_WithOptionalJSONFields(t *testing.T) {
	in := &domainmodel.ProviderModel{
		OrganizationID: 42,
		ProviderID:     7,
		PublicID:       "pm_full",
		ModelPublicID:  "x/y",
		TokenLimits:    &domainmodel.TokenLimits{ContextLength: 400000, MaxCompletionTokens: 128000},
		ReasoningConfig: &domainmodel.ReasoningConfig{
			EffortLevels:  []string{"low", "high"},
			DefaultEffort: "low",
		},
		ProviderFlags: map[string]any{"beta": true},
	}

	schema, err := NewSchemaProviderModel(in)
	require.NoError(t, err)
	require.NotEmpty(t, schema.TokenLimits)
	require.NotEmpty(t, schema.ReasoningConfig)
	require.NotEmpty(t, schema.ProviderFlags)

	out, err := schema.EtoD()
	require.NoError(t, err)
	require.NotNil(t, out.TokenLimits)
	require.Equal(t, 400000, out.TokenLimits.ContextLength)
	require.NotNil(t, out.ReasoningConfig)
	require.Equal(t, []string{"low", "high"}, out.ReasoningConfig.EffortLevels)
	require.Equal(t, true, out.ProviderFlags["beta"])
}

// TestProviderModel_EtoD_InvalidOptionalJSONErrors exercises the error returns
// for each optional jsonb field independently.
func TestProviderModel_EtoD_InvalidOptionalJSONErrors(t *testing.T) {
	cases := map[string]*ProviderModel{
		"token_limits":     {Pricing: []byte(`{}`), TokenLimits: []byte("{bad")},
		"reasoning_config": {Pricing: []byte(`{}`), ReasoningConfig: []byte("{bad")},
		"provider_flags":   {Pricing: []byte(`{}`), ProviderFlags: []byte("{bad")},
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := schema.EtoD()
			require.Error(t, err)
		})
	}
}

// TestProviderModel_NewSchema_InvalidOptionalJSON: a value that cannot be
// marshalled (a channel inside ProviderFlags) makes NewSchema return an error.
func TestProviderModel_NewSchema_InvalidOptionalJSON(t *testing.T) {
	in := &domainmodel.ProviderModel{
		OrganizationID: 1,
		PublicID:       "pm",
		ProviderFlags:  map[string]any{"bad": make(chan int)},
	}
	_, err := NewSchemaProviderModel(in)
	require.Error(t, err)
}

// TestProviderModel_EtoD_NilBoolsDefaultFalse: nil capability pointers map to
// false on the domain side.
func TestProviderModel_EtoD_NilBoolsDefaultFalse(t *testing.T) {
	schema := &ProviderModel{
		OrganizationID: uptr(2),
		PublicID:       "pm",
		Pricing:        []byte(`{}`),
	}
	out, err := schema.EtoD()
	require.NoError(t, err)
	require.Equal(t, uint(2), out.OrganizationID)
	require.False(t, out.SupportsAutoMode)
	require.False(t, out.SupportsThinkingMode)
	require.False(t, out.Active)
}

// TestProviderModel_EtoD_InvalidPricingErrors ensures malformed pricing jsonb
// surfaces as an error.
func TestProviderModel_EtoD_InvalidPricingErrors(t *testing.T) {
	schema := &ProviderModel{OrganizationID: uptr(1), PublicID: "pm", Pricing: []byte("{bad")}
	_, err := schema.EtoD()
	require.Error(t, err)
}
