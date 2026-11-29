package dbschema

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

// TestProvider_RoundTrip_PreservesOrgAndFields round-trips a fully populated
// provider through NewSchemaProvider -> EtoD, with emphasis on the org id and
// the jsonb endpoints/metadata.
func TestProvider_RoundTrip_PreservesOrgAndFields(t *testing.T) {
	synced := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	in := &domainmodel.Provider{
		ID:              7,
		OrganizationID:  42,
		PublicID:        "prov_abc",
		DisplayName:     "Org42 LLM",
		Kind:            domainmodel.ProviderCustom,
		Category:        domainmodel.ProviderCategoryLLM,
		BaseURL:         "http://host:9000/v1",
		Endpoints:       domainmodel.EndpointList{{URL: "http://host:9000/v1", Weight: 1, Healthy: true}},
		EncryptedAPIKey: "enc",
		APIKeyHint:      strptr("sk-…abcd"),
		IsModerated:     true,
		Active:          true,
		Metadata:        map[string]string{"region": "us"},
		LastSyncedAt:    &synced,
		CreatedAt:       synced,
		UpdatedAt:       synced,
	}

	schema := NewSchemaProvider(in)
	require.Equal(t, uptr(42), schema.OrganizationID)
	require.Equal(t, "prov_abc", schema.PublicID)

	out := schema.EtoD()
	require.Equal(t, in.ID, out.ID)
	require.Equal(t, in.OrganizationID, out.OrganizationID)
	require.Equal(t, in.PublicID, out.PublicID)
	require.Equal(t, in.DisplayName, out.DisplayName)
	require.Equal(t, in.Kind, out.Kind)
	require.Equal(t, in.Category, out.Category)
	require.Equal(t, in.BaseURL, out.BaseURL)
	require.Len(t, out.Endpoints, 1)
	require.Equal(t, "http://host:9000/v1", out.Endpoints[0].URL)
	require.Equal(t, in.EncryptedAPIKey, out.EncryptedAPIKey)
	require.Equal(t, in.APIKeyHint, out.APIKeyHint)
	require.True(t, out.IsModerated)
	require.True(t, out.Active)
	require.Equal(t, "us", out.Metadata["region"])
	require.Equal(t, &synced, out.LastSyncedAt)
}

// TestProvider_NewSchema_DefaultsCategoryWhenEmpty: an empty category maps to
// the LLM default on the schema row.
func TestProvider_NewSchema_DefaultsCategoryWhenEmpty(t *testing.T) {
	in := &domainmodel.Provider{OrganizationID: 1, PublicID: "p", Category: ""}
	schema := NewSchemaProvider(in)
	require.Equal(t, string(domainmodel.ProviderCategoryLLM), schema.Category)
}

// TestProvider_EtoD_EmptyEndpointsFallBackToBaseURL: when no endpoints are
// stored but a base URL exists, EtoD synthesises a single healthy endpoint,
// and an empty category resolves to LLM.
func TestProvider_EtoD_EmptyEndpointsFallBackToBaseURL(t *testing.T) {
	schema := &Provider{
		OrganizationID: uptr(3),
		PublicID:       "p2",
		BaseURL:        "http://only-base/v1",
		Category:       "",
	}
	out := schema.EtoD()
	require.Equal(t, uint(3), out.OrganizationID)
	require.Equal(t, domainmodel.ProviderCategoryLLM, out.Category)
	require.Len(t, out.Endpoints, 1)
	require.Equal(t, "http://only-base/v1", out.Endpoints[0].URL)
	require.True(t, out.Endpoints[0].Healthy)
	require.False(t, out.IsModerated, "nil IsModerated defaults false")
	require.False(t, out.Active, "nil Active defaults false")
}
