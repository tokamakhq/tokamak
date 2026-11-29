package model

import (
	"encoding/json"
	"strings"

	"tokamak/core/internal/utils/httpclients/chat"
)

// chatModelOf turns a discovered row back into the upstream listing entry it
// was stored from, so the attribute extraction sync uses applies to it. An
// unreadable payload (or a size/validity marker) leaves only the id.
func chatModelOf(d DiscoveredModel) chat.Model {
	var m chat.Model
	if len(d.Raw) > 0 {
		if err := json.Unmarshal(d.Raw, &m); err != nil {
			m = chat.Model{}
		}
	}
	if m.Raw == nil {
		m.Raw = map[string]any{}
	}
	m.ID = strings.TrimSpace(d.UpstreamModelID)
	return m
}

// OfferingFromDiscovered builds the offering an administrator maps a
// discovered row to. The attributes come from the row's raw payload,
// as sync builds them. The offering is keyed by the model's public id, sends
// the upstream id upstream, takes its limits from what the provider
// reported, and starts unpriced: the caller writes the mirrored sell price.
// The listing text it copies is bounded to its columns (boundListingText),
// for sync's exact match and an administrator's map alike, so a long or
// malformed listing entry cannot fail the write. PublicID, Active and the
// route position are the caller's.
func OfferingFromDiscovered(provider *Provider, catalog *ModelCatalog, d DiscoveredModel) *ProviderModel {
	catalogID := catalog.ID
	pm := buildProviderModelFromRaw(provider, &catalogID, chatModelOf(d))
	pm.ModelPublicID = catalog.PublicID
	pm.ProviderOriginalModelID = strings.TrimSpace(d.UpstreamModelID)
	boundListingText(pm, catalog)
	pm.TokenLimits = nil
	if d.ReportedLimits != nil {
		limits := *d.ReportedLimits
		pm.TokenLimits = &limits
	}
	pm.Pricing = Pricing{}
	pm.PricingSource = PricingSourceManual
	pm.Active = false
	return pm
}

// CatalogFromDiscovered prefills a new model's attributes from a discovered
// row, as sync builds a catalog from the same listing entry. The text it
// copies is bounded to model_catalogs' columns (boundCatalogText), so a long
// or malformed listing entry cannot fail the draft's insert. The
// public id, lifecycle and active flag are the caller's; a display name left
// empty is the caller's to derive (CreateModel uses the public id).
func CatalogFromDiscovered(provider *Provider, d DiscoveredModel) *ModelCatalog {
	m := buildModelCatalogFromModel(provider, chatModelOf(d))
	boundCatalogText(m)
	return m
}

// Column limits of model_catalogs for the free text a draft copies from a
// listing entry, in characters (varchar).
const (
	maxCatalogDisplayNameLen = 255
	maxCatalogFamilyLen      = 128
)

// boundCatalogText makes the text a model built from a listing entry copies
// storable in model_catalogs: the display name (varchar(255)) and family
// (varchar(128)) cut on a rune boundary (storableText), the text columns
// (notes, description) cleaned of what PostgreSQL rejects, and the jsonb
// columns dropped when they hold a NUL (jsonbStorable). A display name that
// is empty once cleaned is left empty, for the caller to derive its text
// (CreateModel uses the public id).
func boundCatalogText(m *ModelCatalog) {
	m.ModelDisplayName = storableText(m.ModelDisplayName, maxCatalogDisplayNameLen)
	m.Family = storableText(m.Family, maxCatalogFamilyLen)
	for _, p := range []**string{&m.Notes, &m.Description} {
		if *p == nil {
			continue
		}
		if s := strings.ReplaceAll(strings.ToValidUTF8(**p, ""), "\x00", ""); s != "" {
			*p = &s
		} else {
			*p = nil
		}
	}
	if m.Extras != nil && !jsonbStorable(m.Extras) {
		m.Extras = nil
	}
	if !jsonbStorable(m.Architecture) {
		m.Architecture = Architecture{}
	}
	if !jsonbStorable(m.SupportedParameters) {
		m.SupportedParameters = SupportedParameters{}
	}
}
