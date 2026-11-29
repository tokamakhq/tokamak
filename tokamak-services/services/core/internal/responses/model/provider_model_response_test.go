package modelresponses

import (
	"encoding/json"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
)

// The legacy provider-model response carries the numeric offering id the
// Models area's routes take, so the console can price an offering with no
// model through PUT /v1/admin/models/manage/offerings/:offeringId/price.
func TestProviderModelResponseCarriesTheOfferingID(t *testing.T) {
	pm := &domainmodel.ProviderModel{ID: 42, PublicID: "pmdl_x", ModelPublicID: "acme/x"}
	raw, err := json.Marshal(BuildProviderModelResponse(pm, &domainmodel.Provider{PublicID: "prov_x", Kind: domainmodel.ProviderOpenAI}, nil))
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		ID         string `json:"id"`
		OfferingID uint   `json:"offering_id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.OfferingID != 42 || body.ID != "pmdl_x" {
		t.Fatalf("got %+v; want offering_id 42 and id pmdl_x", body)
	}
}

// upstream_model_key is the key of the upstream id the offering forwards to,
// under its provider's kind: the offering's own key until it is remapped to
// another upstream id, then that id's key, which the pricing script prices
// it from.
func TestProviderModelResponseCarriesTheUpstreamModelKey(t *testing.T) {
	provider := &domainmodel.Provider{PublicID: "prov_x", Kind: domainmodel.ProviderOpenAI}
	for _, tc := range []struct{ key, upstream string }{
		{"gpt-4o", "gpt-4o"},
		{"gpt-4o", "gpt-4o-mini"},
	} {
		pm := &domainmodel.ProviderModel{ID: 42, PublicID: "pmdl_x", ModelPublicID: tc.key, ProviderOriginalModelID: tc.upstream}
		got := BuildProviderModelResponse(pm, provider, nil).UpstreamModelKey
		if want := domainmodel.NormalizeModelKey(domainmodel.ProviderOpenAI, tc.upstream); got != want || got == "" {
			t.Fatalf("upstream %q: upstream_model_key = %q, want %q", tc.upstream, got, want)
		}
	}
}
