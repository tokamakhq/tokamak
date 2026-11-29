package dbschema

import (
	"testing"
	"time"

	decimal "github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

func boolptr(b bool) *bool { return &b }
func intptr(i int) *int    { return &i }

// fullCatalog builds a domain ModelCatalog with every field populated so the
// round-trip test exercises all mapping branches.
func fullCatalog() *domainmodel.ModelCatalog {
	temp := decimal.NewFromFloat(0.7)
	return &domainmodel.ModelCatalog{
		ID:               101,
		OrganizationID:   42,
		PublicID:         "jan/jan-v2-30b",
		ModelDisplayName: "Jan v2 30B",
		Description:      strptr("a model"),
		SupportedParameters: domainmodel.SupportedParameters{
			Names:   []string{"temperature", "max_tokens"},
			Default: map[string]*decimal.Decimal{"temperature": &temp},
		},
		Architecture: domainmodel.Architecture{
			Modality:         "text->text",
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
			Tokenizer:        "GPT",
		},
		Tags:                []string{"chat", "reasoning"},
		Notes:               strptr("note"),
		ContextLength:       intptr(8192),
		IsModerated:         boolptr(true),
		Active:              boolptr(true),
		Extras:              map[string]any{"k": "v"},
		Status:              domainmodel.ModelCatalogStatusFilled,
		Experimental:        true,
		RequiresFeatureFlag: strptr("flag_x"),
		SupportsImages:      true,
		SupportsEmbeddings:  false,
		SupportsReasoning:   true,
		SupportsInstruct:    false,
		SupportsAudio:       false,
		SupportsVideo:       true,
		SupportsTools:       true,
		SupportsBrowser:     false,
		Family:              "jan",
		CreatedAt:           time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt:           time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
	}
}

// TestModelCatalog_RoundTrip_PreservesOrgAndFields confirms a domain catalog
// survives NewSchemaModelCatalog -> EtoD unchanged for the fields that matter
// to per-org isolation and admin display.
func TestModelCatalog_RoundTrip_PreservesOrgAndFields(t *testing.T) {
	in := fullCatalog()

	schema, err := NewSchemaModelCatalog(in)
	require.NoError(t, err)
	require.Equal(t, uptr(42), schema.OrganizationID, "org id carried onto schema")
	require.Equal(t, "jan/jan-v2-30b", schema.PublicID)
	require.Equal(t, string(domainmodel.ModelCatalogStatusFilled), schema.Status)

	out, err := schema.EtoD()
	require.NoError(t, err)

	require.Equal(t, in.ID, out.ID)
	require.Equal(t, in.OrganizationID, out.OrganizationID)
	require.Equal(t, in.PublicID, out.PublicID)
	require.Equal(t, in.ModelDisplayName, out.ModelDisplayName)
	require.Equal(t, in.Description, out.Description)
	require.Equal(t, in.SupportedParameters.Names, out.SupportedParameters.Names)
	require.Equal(t, in.Architecture.Modality, out.Architecture.Modality)
	require.Equal(t, in.Tags, out.Tags)
	require.Equal(t, in.Notes, out.Notes)
	require.Equal(t, in.ContextLength, out.ContextLength)
	require.Equal(t, in.IsModerated, out.IsModerated)
	require.Equal(t, in.Status, out.Status)
	require.Equal(t, in.Experimental, out.Experimental)
	require.Equal(t, in.RequiresFeatureFlag, out.RequiresFeatureFlag)
	require.Equal(t, in.SupportsImages, out.SupportsImages)
	require.Equal(t, in.SupportsReasoning, out.SupportsReasoning)
	require.Equal(t, in.SupportsVideo, out.SupportsVideo)
	require.Equal(t, in.SupportsTools, out.SupportsTools)
	require.Equal(t, in.Family, out.Family)
}

// TestNewSchemaModelCatalog_DefaultsStatusWhenEmpty: an empty status maps to
// the "init" default rather than an empty string.
func TestNewSchemaModelCatalog_DefaultsStatusWhenEmpty(t *testing.T) {
	in := fullCatalog()
	in.Status = ""

	schema, err := NewSchemaModelCatalog(in)
	require.NoError(t, err)
	require.Equal(t, string(domainmodel.ModelCatalogStatusInit), schema.Status)
}

// TestModelCatalog_EtoD_NilCapabilityPointersDefault verifies the EtoD
// defaults: nil capability pointers become their documented defaults
// (SupportsTools defaults true, the rest false) and an empty status becomes
// "init".
func TestModelCatalog_EtoD_NilCapabilityPointersDefault(t *testing.T) {
	schema := &ModelCatalog{
		BaseModel:           BaseModel{ID: 5},
		OrganizationID:      uptr(3),
		PublicID:            "x/y",
		SupportedParameters: []byte(`{}`),
		Architecture:        []byte(`{}`),
		Status:              "", // -> init
		// All *bool capability + Experimental left nil.
	}

	out, err := schema.EtoD()
	require.NoError(t, err)

	require.Equal(t, uint(3), out.OrganizationID)
	require.Equal(t, domainmodel.ModelCatalogStatusInit, out.Status)
	require.False(t, out.Experimental)
	require.False(t, out.SupportsImages)
	require.False(t, out.SupportsEmbeddings)
	require.False(t, out.SupportsReasoning)
	require.True(t, out.SupportsTools, "SupportsTools defaults to true when nil")
	require.False(t, out.SupportsBrowser)
}

// TestModelCatalog_EtoD_InvalidJSONErrors ensures malformed JSON in the
// jsonb columns surfaces as an error (not a silent zero value).
func TestModelCatalog_EtoD_InvalidJSONErrors(t *testing.T) {
	schema := &ModelCatalog{
		BaseModel:           BaseModel{ID: 1},
		OrganizationID:      uptr(1),
		PublicID:            "x/y",
		SupportedParameters: []byte("{bad"),
		Architecture:        []byte(`{}`),
	}
	_, err := schema.EtoD()
	require.Error(t, err)
}

// TestModelCatalog_RoundTrip_MinimalNoTagsNoExtras covers the branches where
// Tags and Extras are empty (so no JSON is emitted) and nilable scalars are
// nil — the common shape for a freshly-synced catalog.
func TestModelCatalog_RoundTrip_MinimalNoTagsNoExtras(t *testing.T) {
	in := &domainmodel.ModelCatalog{
		ID:               1,
		OrganizationID:   2,
		PublicID:         "min/model",
		ModelDisplayName: "Minimal",
		SupportedParameters: domainmodel.SupportedParameters{
			Names: []string{"temperature"},
		},
		Architecture: domainmodel.Architecture{Modality: "text->text"},
		Status:       domainmodel.ModelCatalogStatusInit,
		// Tags, Extras, Description, Notes, ContextLength, IsModerated, Active nil/empty.
	}

	schema, err := NewSchemaModelCatalog(in)
	require.NoError(t, err)
	require.Nil(t, schema.Tags, "empty tags emit no JSON")
	require.Nil(t, schema.Extras, "empty extras emit no JSON")

	out, err := schema.EtoD()
	require.NoError(t, err)
	require.Equal(t, uint(2), out.OrganizationID)
	require.Equal(t, "min/model", out.PublicID)
	require.Empty(t, out.Tags)
	require.Nil(t, out.Description)
	require.Nil(t, out.ContextLength)
	require.Nil(t, out.IsModerated)
}

// TestModelCatalog_TableName is implicit via GORM, but pin the org-unique tag
// intent by asserting the round trip keeps org + public id together (the
// per-org uniqueness key). This is a schema-shape regression guard.
func TestModelCatalog_OrgPublicIDPairPreserved(t *testing.T) {
	in := fullCatalog()
	in.OrganizationID = 9
	in.PublicID = "shared/model"

	schema, err := NewSchemaModelCatalog(in)
	require.NoError(t, err)
	out, err := schema.EtoD()
	require.NoError(t, err)

	require.Equal(t, uint(9), out.OrganizationID)
	require.Equal(t, "shared/model", out.PublicID)
}
