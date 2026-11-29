package model

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/query"
)

func TestShippedNativePriceFeedIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../../../../config/claude-native-prices.json")
	require.NoError(t, err)
	var doc NativePriceDocument
	require.NoError(t, json.Unmarshal(raw, &doc))
	inventory := make([]claudepool.NativeModel, 0, len(doc.Models))
	for _, p := range doc.Models {
		inventory = append(inventory, claudepool.NativeModel{ID: p.ID, MaxInputTokens: 200000, MaxTokens: 64000})
	}
	models, err := PricedNativeModels(inventory, doc)
	require.NoError(t, err)
	require.Len(t, models, len(doc.Models))
}

func nativePriceFixture() NativePrice {
	return NativePrice{ID: "claude-opus-test", Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25", ContextLength: 200000, MaxCompletionTokens: 32000}
}

func TestNativePricingRequiresExactCompletePricesAndInventory(t *testing.T) {
	p := nativePriceFixture()
	inventory := []claudepool.NativeModel{{ID: p.ID}, {ID: "claude-unpriced"}}
	models, err := PricedNativeModels(inventory, NativePriceDocument{Version: "v1", Models: []NativePrice{p}})
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, p.ID, models[0].ID)
	require.Equal(t, MicroUSD(6250), extractPricing(models[0].Raw["pricing"]).Lines[3].Amount)
	for _, mutate := range []func(*NativePrice){
		func(p *NativePrice) { p.Input = "" },
		func(p *NativePrice) { p.CacheRead = "" },
		func(p *NativePrice) { p.Output = "-1" },
		func(p *NativePrice) { p.Input = "0.0000001" },
		func(p *NativePrice) { p.Input = "9223372036854776" },
		func(p *NativePrice) { p.MaxCompletionTokens = 0 },
		func(p *NativePrice) { p.ID = "claude-opus-test[1m]" },
	} {
		bad := p
		mutate(&bad)
		_, err := PricedNativeModels(inventory, NativePriceDocument{Version: "v1", Models: []NativePrice{bad}})
		require.Error(t, err)
	}
	_, err = PricedNativeModels(inventory, NativePriceDocument{Version: "v1", Models: []NativePrice{p, p}})
	require.Error(t, err)
	_, err = PricedNativeModels([]claudepool.NativeModel{{ID: "claude-unpriced"}}, NativePriceDocument{Version: "v1", Models: []NativePrice{p}})
	require.Error(t, err)
}

type nativeCatalogRepo struct {
	ModelCatalogRepository
	rows map[string]*ModelCatalog
}

func (r *nativeCatalogRepo) FindByPublicIDs(_ context.Context, ids []string) ([]*ModelCatalog, error) {
	out := []*ModelCatalog{}
	for _, id := range ids {
		if row := r.rows[id]; row != nil {
			out = append(out, row)
		}
	}
	return out, nil
}
func (r *nativeCatalogRepo) Create(_ context.Context, row *ModelCatalog) error {
	row.ID = uint(len(r.rows) + 1)
	r.rows[row.PublicID] = row
	return nil
}
func (r *nativeCatalogRepo) Update(_ context.Context, row *ModelCatalog) error {
	r.rows[row.PublicID] = row
	return nil
}

type nativeModelRepo struct {
	ProviderModelRepository
	rows map[string]*ProviderModel
}

func (r *nativeModelRepo) FindByFilter(_ context.Context, f ProviderModelFilter, _ *query.Pagination) ([]*ProviderModel, error) {
	if f.ModelPublicID != nil {
		if row := r.rows[*f.ModelPublicID]; row != nil {
			if f.Active != nil && row.Active != *f.Active {
				return nil, nil
			}
			copy := *row
			return []*ProviderModel{&copy}, nil
		}
	}
	return nil, nil
}
func (r *nativeModelRepo) Create(_ context.Context, row *ProviderModel) error {
	row.ID = uint(len(r.rows) + 1)
	r.rows[row.ModelPublicID] = row
	return nil
}
func (r *nativeModelRepo) Update(_ context.Context, row *ProviderModel) error {
	r.rows[row.ModelPublicID] = row
	return nil
}

func (r *nativeModelRepo) UpdateDiscovered(ctx context.Context, row *ProviderModel) error {
	row.Active = r.rows[row.ModelPublicID].Active
	return r.Update(ctx, row)
}

func TestNativeSyncEnablesNewRoutesPreservesDisablesAndRefreshesPrices(t *testing.T) {
	cr := &nativeCatalogRepo{rows: map[string]*ModelCatalog{}}
	mr := &nativeModelRepo{rows: map[string]*ProviderModel{}}
	s := NewProviderService(nil, NewProviderModelService(mr, cr), NewModelCatalogService(cr), nil)
	p := &Provider{ID: 1, Kind: ProviderAnthropic, Metadata: map[string]string{NativeModelsMetadata: "configured"}}
	price := nativePriceFixture()
	sync := func() {
		models, err := PricedNativeModels([]claudepool.NativeModel{{ID: price.ID}}, NativePriceDocument{Version: "v1", Models: []NativePrice{price}})
		require.NoError(t, err)
		_, err = s.SyncProviderModelsWithOptions(context.Background(), p, s.ListingStart(), models, true)
		require.NoError(t, err)
	}
	sync()
	key := "anthropic/" + price.ID
	require.True(t, mr.rows[key].Active)
	require.Equal(t, price.ID, mr.rows[key].ProviderOriginalModelID)
	mr.rows[key].Active = false
	mr.rows[key].Category = "admin-category"
	mr.rows[key].CategoryOrderNumber = 17
	mr.rows[key].ModelOrderNumber = 23
	price.Output = "30"
	sync()
	require.False(t, mr.rows[key].Active, "operator disable must survive discovery")
	require.Equal(t, MicroUSD(30000), mr.rows[key].Pricing.Lines[1].Amount)
	require.Equal(t, price.ID, mr.rows[key].ProviderOriginalModelID)
	require.Equal(t, "admin-category", mr.rows[key].Category)
	require.Equal(t, 17, mr.rows[key].CategoryOrderNumber)
	require.Equal(t, 23, mr.rows[key].ModelOrderNumber)
	mr.rows[key].Category = ""
	mr.rows[key].CategoryOrderNumber = 0
	mr.rows[key].ModelOrderNumber = 0
	sync()
	require.Empty(t, mr.rows[key].Category)
	require.Zero(t, mr.rows[key].CategoryOrderNumber)
	require.Zero(t, mr.rows[key].ModelOrderNumber)
}

func TestNativeSyncDoesNotActivateRoutesForDisabledCatalogs(t *testing.T) {
	for _, status := range []ModelCatalogStatus{ModelCatalogStatusInit, ModelCatalogStatusUpdated} {
		t.Run(string(status), func(t *testing.T) {
			price := nativePriceFixture()
			key := "anthropic/" + price.ID
			active := false
			cr := &nativeCatalogRepo{rows: map[string]*ModelCatalog{key: {ID: 1, PublicID: key, Active: &active, Status: status}}}
			mr := &nativeModelRepo{rows: map[string]*ProviderModel{}}
			modelService := NewProviderModelService(mr, cr)
			s := NewProviderService(nil, modelService, NewModelCatalogService(cr), nil)
			p := &Provider{ID: 1, Kind: ProviderAnthropic, Metadata: map[string]string{NativeModelsMetadata: "configured"}}
			for i := 0; i < 2; i++ {
				models, err := PricedNativeModels([]claudepool.NativeModel{{ID: price.ID}}, NativePriceDocument{Version: "v1", Models: []NativePrice{price}})
				require.NoError(t, err)
				rows, err := s.SyncProviderModelsWithOptions(context.Background(), p, s.ListingStart(), models, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.False(t, rows[0].Active)
				require.False(t, mr.rows[key].Active, "create and repeat sync must honor the catalog disable")
				require.False(t, *cr.rows[key].Active)
				resolved, err := modelService.FindActiveByModelKey(context.Background(), key)
				require.NoError(t, err)
				require.Empty(t, resolved, "disabled catalog must not acquire an active route")
			}
		})
	}
}
