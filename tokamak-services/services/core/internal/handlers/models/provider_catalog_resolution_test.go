package models

import (
	"context"
	"testing"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
)

// catalogsByID answers FindByIDs. A catalog missing from the map is what a
// soft-deleted one looks like: the read skips it.
type catalogsByID struct {
	domainmodel.ModelCatalogRepository
	rows map[uint]*domainmodel.ModelCatalog
}

func (c *catalogsByID) FindByIDs(_ context.Context, ids []uint) ([]*domainmodel.ModelCatalog, error) {
	var out []*domainmodel.ModelCatalog
	for _, id := range ids {
		if row, ok := c.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// modelsByEitherKey answers FindByFilter on ModelPublicID or
// ProviderOriginalModelID (+Active).
type modelsByEitherKey struct {
	domainmodel.ProviderModelRepository
	rows []*domainmodel.ProviderModel
}

func (m *modelsByEitherKey) ListModelPublicIDs(context.Context) ([]string, error) {
	ids := make([]string, 0, len(m.rows))
	for _, pm := range m.rows {
		ids = append(ids, pm.ModelPublicID)
	}
	return ids, nil
}

func (m *modelsByEitherKey) FindByFilter(_ context.Context, f domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	var out []*domainmodel.ProviderModel
	for _, pm := range m.rows {
		if f.ModelPublicID != nil && pm.ModelPublicID != *f.ModelPublicID {
			continue
		}
		if f.ProviderOriginalModelID != nil && pm.ProviderOriginalModelID != *f.ProviderOriginalModelID {
			continue
		}
		if f.Active != nil && pm.Active != *f.Active {
			continue
		}
		out = append(out, pm)
	}
	return out, nil
}

func newCatalogAwareHandler(catalogs map[uint]*domainmodel.ModelCatalog, rows ...*domainmodel.ProviderModel) *ProviderHandler {
	models := &modelsByEitherKey{rows: rows}
	providers := &providersByID{rows: map[uint]*domainmodel.Provider{
		1: {ID: 1, DisplayName: "Anthropic", Active: true, BaseURL: "https://api.anthropic.com/v1"},
	}}
	pmService := domainmodel.NewProviderModelService(models, &catalogsByID{rows: catalogs})
	return NewProviderHandler(domainmodel.NewProviderService(providers, pmService, nil, nil), pmService, nil, nil)
}

// Inference must not serve what /v1/models hides. A catalog switched off by
// PATCH (which does not cascade to its rows) or soft-deleted leaves active
// provider-model rows behind; resolution drops them as the listing does.
func TestSelectProviderModel_SkipsRowsOfInactiveOrDeletedCatalogs(t *testing.T) {
	on, off := true, false
	live, paused, deleted := uint(1), uint(2), uint(3)
	row := func(id uint, model string, catalogID uint) *domainmodel.ProviderModel {
		return &domainmodel.ProviderModel{ID: id, ProviderID: 1, ModelPublicID: model,
			ProviderOriginalModelID: model, ModelCatalogID: &catalogID, Active: true}
	}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{
		live:   {ID: live, Active: &on},
		paused: {ID: paused, Active: &off},
	},
		row(10, "vendor/live", live),
		row(11, "vendor/paused", paused),
		row(12, "vendor/deleted", deleted),
	)

	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "vendor/live"); err != nil || pm == nil || pm.ID != 10 {
		t.Fatalf("an active catalog's model must resolve: pm=%v err=%v", pm, err)
	}
	for _, model := range []string{"vendor/paused", "vendor/deleted"} {
		if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), model); !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			t.Errorf("%s: err = %v, want not found", model, err)
		}
		if _, _, err := h.SelectProviderModelForProviderOriginalModelID(context.Background(), model); !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			t.Errorf("%s by upstream id: err = %v, want not found", model, err)
		}
	}
}

// A catalog write must drop cached resolutions, or a PATCHed-off catalog keeps
// serving from this replica's cache for the whole TTL. The catalog repository
// calls NoteCatalogWrite on every write (modelrepo tests pin that).
func TestSelectProviderModel_ACatalogWriteDropsTheCachedResolution(t *testing.T) {
	on, off := true, false
	catalogID := uint(1)
	catalog := &domainmodel.ModelCatalog{ID: catalogID, Active: &on}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{catalogID: catalog},
		&domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "vendor/model", ModelCatalogID: &catalogID, Active: true})

	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "vendor/model"); err != nil {
		t.Fatalf("first resolution: %v", err)
	}
	catalog.Active = &off
	domainmodel.NoteCatalogWrite()
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "vendor/model"); !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("after the catalog was switched off: err = %v, want not found", err)
	}
}
