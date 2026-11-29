package model

import (
	"context"
	"testing"

	"tokamak/core/internal/utils/httpclients/chat"
)

// idsOnly is the shape of an upstream /v1/models entry that carries no
// limits — Jan Router's lists id, object, owned_by and created, nothing else.
func idsOnly(id string) chat.Model {
	return chat.Model{ID: id, Object: "model", OwnedBy: "anthropic", Created: 1,
		Raw: map[string]any{"id": id, "object": "model", "owned_by": "anthropic", "created": 1}}
}

// catalogsByPublicID answers the two calls a catalog sync makes; every other
// repository method is the embedded nil interface and would panic.
type catalogsByPublicID struct {
	ModelCatalogRepository
	rows    map[string]*ModelCatalog
	updated []*ModelCatalog
}

func (c *catalogsByPublicID) FindByPublicIDs(_ context.Context, ids []string) ([]*ModelCatalog, error) {
	var out []*ModelCatalog
	for _, id := range ids {
		if row, ok := c.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (c *catalogsByPublicID) Update(_ context.Context, catalog *ModelCatalog) error {
	c.updated = append(c.updated, catalog)
	return nil
}

func TestCatalogSyncKeepsAContextWindowTheUpstreamOmits(t *testing.T) {
	window, disabled := 1_000_000, false
	upstream := idsOnly("claude-fable-5-1")
	existing := &ModelCatalog{ID: 25, PublicID: catalogPublicID(ProviderCustom, upstream.ID, ""),
		ContextLength: &window, Status: ModelCatalogStatusInit, Active: &disabled}
	repo := &catalogsByPublicID{rows: map[string]*ModelCatalog{existing.PublicID: existing}}

	_, _, err := NewModelCatalogService(repo).BatchUpsertCatalogs(context.Background(),
		&Provider{ID: 1, Kind: ProviderCustom}, []chat.Model{upstream})
	if err != nil {
		t.Fatalf("BatchUpsertCatalogs: %v", err)
	}
	if len(repo.updated) != 1 {
		t.Fatalf("updated %d catalogs, want the one existing row rebuilt", len(repo.updated))
	}
	got := repo.updated[0]
	if got.ContextLength == nil || *got.ContextLength != window {
		t.Errorf("context_length = %v, want the stored 1,000,000: the rebuild cleared it", got.ContextLength)
	}
	if got.ID != existing.ID || got.Active == nil || *got.Active {
		t.Errorf("id/active = %d/%v, want the existing row's 25 and its operator's disable kept", got.ID, got.Active)
	}

	t.Run("a window the upstream reports wins", func(t *testing.T) {
		built := &ModelCatalog{ContextLength: new(int)}
		*built.ContextLength = 200_000
		carryOverCatalog(built, existing)
		if *built.ContextLength != 200_000 {
			t.Errorf("context_length = %d, want the reported 200,000", *built.ContextLength)
		}
	})
}

// The discovered rows and the offerings are read separately. When an admin
// remap from m-v1 to m-v2 commits between the reads, the older read still
// maps the m-v1 row to the offering the newer read shows forwarding m-v2:
// that row's listing is not the offering's evidence. m-v1's reported price is
// not planned for it, and m-v1's absence is no miss of an offering whose
// own id, m-v2, is listed.
func TestPlanOfferingSyncIgnoresARowNamingAnotherUpstreamID(t *testing.T) {
	id := uint(7)
	price := &Pricing{Lines: []PriceLine{{Unit: Per1KPromptTokens, Amount: 3, Currency: "USD"}}}
	stale := []DiscoveredModel{{ID: 1, UpstreamModelID: "m-v1", ProviderModelID: &id, ReportedPrice: price}, {ID: 2, UpstreamModelID: "m-v2"}}
	offerings := []*ProviderModel{{ID: id, ProviderOriginalModelID: "m-v2", ModelPublicID: "acme/m"}}

	listedBoth := map[string]DiscoveredModel{"m-v1": stale[0], "m-v2": stale[1]}
	for _, countMisses := range []bool{false, true} {
		if groups := planOfferingSync(stale, offerings, listedBoth, countMisses); len(groups) != 0 {
			t.Fatalf("countMisses %v: planned %+v from the m-v1 row for an offering forwarding m-v2", countMisses, groups)
		}
	}
	onlyNew := map[string]DiscoveredModel{"m-v2": stale[1]}
	if groups := planOfferingSync(stale, offerings, onlyNew, true); len(groups) != 0 {
		t.Fatalf("planned %+v: m-v1's absence counted as a miss of an offering whose m-v2 is listed", groups)
	}
	onlyOld := map[string]DiscoveredModel{"m-v1": stale[0]}
	groups := planOfferingSync(stale, offerings, onlyOld, true)
	if len(groups) != 1 || len(groups[0].items) != 1 {
		t.Fatalf("planned %+v, want one miss of the offering, whose m-v2 is not listed", groups)
	}
	it := groups[0].items[0]
	if !it.miss || it.listed || it.reported != nil || it.upstream != "m-v2" {
		t.Fatalf("planned %+v, want a miss on m-v2 with no listing or price", it)
	}

	// A remapped offering no discovered row maps to misses once its stored
	// upstream id is gone, although another listed entry normalizes to its
	// model key; a row with no stored id still falls back to that key
	// (offeringListed, the legacy rule).
	remapped := &ProviderModel{ID: 8, ProviderOriginalModelID: "gpt-4o-2024-05-13", ModelPublicID: "gpt-4o"}
	keyOnly := &ProviderModel{ID: 9, ModelPublicID: "gpt-4o"}
	suggested := "gpt-4o"
	sameKey := DiscoveredModel{ID: 3, UpstreamModelID: "gpt-4o", SuggestedModelPublicID: &suggested}
	groups = planOfferingSync(nil, []*ProviderModel{remapped, keyOnly}, map[string]DiscoveredModel{"gpt-4o": sameKey}, true)
	if len(groups) != 1 || len(groups[0].items) != 1 || groups[0].items[0].offeringID != 8 || !groups[0].items[0].miss {
		t.Fatalf("planned %+v, want exactly one miss, of offering 8 forwarding the unlisted gpt-4o-2024-05-13", groups)
	}

	// A row naming the offering's own id is its evidence, as before.
	fresh := []DiscoveredModel{{ID: 2, UpstreamModelID: "m-v2", ProviderModelID: &id, ReportedPrice: price}}
	groups = planOfferingSync(fresh, offerings, map[string]DiscoveredModel{"m-v2": fresh[0]}, false)
	if len(groups) != 1 || len(groups[0].items) != 1 || !groups[0].items[0].listed || groups[0].items[0].reported == nil {
		t.Fatalf("planned %+v, want the listed m-v2 row's price", groups)
	}
}
