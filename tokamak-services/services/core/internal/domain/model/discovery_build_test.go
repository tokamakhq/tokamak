package model

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// A draft prefilled from a discovered row copies the listing text bounded to
// model_catalogs' columns: a 256-character display name is cut to 255
// characters on a rune boundary, the family to 128, NUL bytes and invalid
// UTF-8 are dropped from the text columns, and a name with nothing storable
// left is empty, for CreateModel to derive.
func TestCatalogFromDiscoveredBoundsTheListingText(t *testing.T) {
	long := strings.Repeat("é", 256)
	raw, err := json.Marshal(map[string]any{
		"id": "acme/long", "display_name": long, "description": "a\x00b", "notes": "\x00",
	})
	require.NoError(t, err)
	m := CatalogFromDiscovered(&Provider{Kind: ProviderCustom}, DiscoveredModel{UpstreamModelID: "acme/long", Raw: raw})
	require.Equal(t, strings.Repeat("é", maxCatalogDisplayNameLen), m.ModelDisplayName, "cut to 255 characters, not bytes")
	require.True(t, utf8.ValidString(m.ModelDisplayName))
	require.NotNil(t, m.Description)
	require.Equal(t, "ab", *m.Description)
	require.Nil(t, m.Notes, "a note with nothing storable left is dropped")

	// A name with nothing storable left is left for the caller to derive.
	raw, err = json.Marshal(map[string]any{"id": "acme/blank", "display_name": "\x00 "})
	require.NoError(t, err)
	m = CatalogFromDiscovered(&Provider{Kind: ProviderCustom}, DiscoveredModel{UpstreamModelID: "acme/blank", Raw: raw})
	require.Empty(t, m.ModelDisplayName)

	// The family is bounded to its varchar(128).
	b := &ModelCatalog{Family: strings.Repeat("f", 200), Extras: map[string]any{"x": "a\x00"}}
	boundCatalogText(b)
	require.Equal(t, strings.Repeat("f", maxCatalogFamilyLen), b.Family)
	require.Nil(t, b.Extras, "extras holding a NUL are dropped")
}
