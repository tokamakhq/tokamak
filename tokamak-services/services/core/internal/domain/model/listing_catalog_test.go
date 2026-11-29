package model

import (
	"context"
	"testing"

	"tokamak/core/internal/domain/query"
)

type listingModelRepo struct {
	ProviderModelRepository
	rows []*ProviderModel
}

func (r *listingModelRepo) FindByFilter(_ context.Context, f ProviderModelFilter, _ *query.Pagination) ([]*ProviderModel, error) {
	var out []*ProviderModel
	for _, pm := range r.rows {
		if f.Active != nil && pm.Active != *f.Active {
			continue
		}
		out = append(out, pm)
	}
	return out, nil
}

// listingCatalogRepo answers FindByIDs. A catalog missing from the map is what
// a soft-deleted one looks like: the read skips it.
type listingCatalogRepo struct {
	ModelCatalogRepository
	rows map[uint]*ModelCatalog
}

func (r *listingCatalogRepo) FindByIDs(_ context.Context, ids []uint) ([]*ModelCatalog, error) {
	var out []*ModelCatalog
	for _, id := range ids {
		if c, ok := r.rows[id]; ok {
			out = append(out, c)
		}
	}
	return out, nil
}

func listingRow(model string, catalogID *uint, active bool) *ProviderModel {
	return &ProviderModel{ProviderID: 1, ModelPublicID: model, ModelCatalogID: catalogID, Active: active}
}

// /v1/models reads ListActiveProviderByIDs. A row whose catalog was switched
// off through PATCH (which does not cascade) or soft-deleted must not be listed.
func TestListActiveProviderByIDs_HidesRowsOfInactiveOrDeletedCatalogs(t *testing.T) {
	on, off := true, false
	live, unset, disabled, deleted := uint(1), uint(2), uint(3), uint(4)
	svc := NewProviderModelService(
		&listingModelRepo{rows: []*ProviderModel{
			listingRow("live", &live, true),
			listingRow("unset-flag", &unset, true),
			listingRow("no-catalog", nil, true),
			listingRow("catalog-off", &disabled, true),
			listingRow("catalog-deleted", &deleted, true),
			listingRow("row-off", &live, false),
		}},
		&listingCatalogRepo{rows: map[uint]*ModelCatalog{
			live:     {ID: live, Active: &on},
			unset:    {ID: unset},
			disabled: {ID: disabled, Active: &off},
		}},
	)

	rows, err := svc.ListActiveProviderByIDs(context.Background(), []uint{1})
	if err != nil {
		t.Fatalf("ListActiveProviderByIDs: %v", err)
	}
	got := map[string]bool{}
	for _, pm := range rows {
		got[pm.ModelPublicID] = true
	}
	for _, want := range []string{"live", "unset-flag", "no-catalog"} {
		if !got[want] {
			t.Errorf("%s must be listed", want)
		}
	}
	for _, hidden := range []string{"catalog-off", "catalog-deleted", "row-off"} {
		if got[hidden] {
			t.Errorf("%s must not be listed", hidden)
		}
	}
}

// The WithCatalogs read hands back exactly the listable catalogs it filtered
// by, so /v1/models can publish their capabilities without a second read.
func TestListActiveProviderByIDsWithCatalogs_ReturnsListedCatalogs(t *testing.T) {
	on, off := true, false
	live, disabled := uint(1), uint(3)
	svc := NewProviderModelService(
		&listingModelRepo{rows: []*ProviderModel{
			listingRow("live", &live, true),
			listingRow("no-catalog", nil, true),
			listingRow("catalog-off", &disabled, true),
		}},
		&listingCatalogRepo{rows: map[uint]*ModelCatalog{
			live:     {ID: live, Active: &on, SupportsImages: true},
			disabled: {ID: disabled, Active: &off},
		}},
	)

	rows, catalogs, err := svc.ListActiveProviderByIDsWithCatalogs(context.Background(), []uint{1})
	if err != nil {
		t.Fatalf("ListActiveProviderByIDsWithCatalogs: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want live + no-catalog", len(rows))
	}
	if len(catalogs) != 1 || catalogs[live] == nil || !catalogs[live].SupportsImages {
		t.Fatalf("catalogs = %+v, want only the live one", catalogs)
	}
}
