package infrastructure

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/pricesource"
)

type legacyListPrices struct {
	orgcredential.Repository
	prices map[string]orgcredential.ListPrice
}

func (l legacyListPrices) ListPrices(context.Context, []string) (map[string]orgcredential.ListPrice, error) {
	return l.prices, nil
}

type keyRows map[string][]*model.ProviderModel

func (k keyRows) FindActiveByModelKey(_ context.Context, key string) ([]*model.ProviderModel, error) {
	return k[key], nil
}

type listResolver map[uint]offeringprice.Resolved

func (l listResolver) ResolveMany(_ context.Context, rows []*model.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	out := map[uint]offeringprice.Resolved{}
	for _, pm := range rows {
		out[pm.ID] = l[pm.ID]
	}
	return out, nil
}

func linePrice(prompt model.MicroUSD) model.Pricing {
	return model.Pricing{Lines: []model.PriceLine{
		{Unit: model.Per1KPromptTokens, Amount: prompt, Currency: "USD"},
		{Unit: model.Per1KCompletionTokens, Amount: prompt, Currency: "USD"},
	}}
}

// TestBYOKListPriceFollowsThePriceSource: the
// default internal price of an organization's own key is
// provider_models.pricing until PRICE_SOURCE=offerings, then the sell
// price of the offering the admins' route order serves.
func TestBYOKListPriceFollowsThePriceSource(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	first, second := 1, 2
	rows := keyRows{"acme/m": {
		{ID: 1, ModelPublicID: "acme/m", Active: true, Pricing: linePrice(10), RoutePosition: &second},
		{ID: 2, ModelPublicID: "acme/m", Active: true, Pricing: linePrice(90), RoutePosition: &first},
	}}
	legacy := legacyListPrices{prices: map[string]orgcredential.ListPrice{"acme/m": {ModelPublicID: "acme/m", Pricing: linePrice(10)}}}
	repo := listPricesRepository(legacy, rows, activeProviders{0: true})

	got, err := repo.ListPrices(context.Background(), []string{"acme/m"})
	require.NoError(t, err)
	require.Equal(t, linePrice(10), got["acme/m"].Pricing, "legacy: provider_models.pricing")

	pricesource.Install(pricesource.New(pricesource.Offerings, listResolver{
		1: {Sell: linePrice(300), SellPriced: true, Cost: linePrice(1), CostPriced: true},
		2: {Sell: linePrice(500), SellPriced: true, Cost: linePrice(1), CostPriced: true},
	}))
	got, err = repo.ListPrices(context.Background(), []string{"acme/m", "acme/none"})
	require.NoError(t, err)
	require.Equal(t, linePrice(500), got["acme/m"].Pricing, "offerings: the route order's first offering at its sell version")
	require.NotContains(t, got, "acme/none", "a model nothing serves has no list price")
}

// activeProviders answers GetByIDs: each id it names, active or not.
type activeProviders map[uint]bool

func (a activeProviders) GetByIDs(_ context.Context, ids []uint) (map[uint]*model.Provider, error) {
	out := map[uint]*model.Provider{}
	for _, id := range ids {
		if active, ok := a[id]; ok {
			out[id] = &model.Provider{ID: id, Active: active}
		}
	}
	return out, nil
}

// TestBYOKListPriceUsesInferencesCandidates: the
// list price is chosen among the rows inference may route to (model
// .ServableRows), so an offering ordered first on an inactive provider, or
// one with no provider, never sets it.
func TestBYOKListPriceUsesInferencesCandidates(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	first, second := 1, 2
	rows := keyRows{"acme/m": {
		{ID: 1, ProviderID: 70, ModelPublicID: "acme/m", Active: true, RoutePosition: &first},
		{ID: 3, ProviderID: 90, ModelPublicID: "acme/m", Active: true, RoutePosition: &first},
		{ID: 2, ProviderID: 80, ModelPublicID: "acme/m", Active: true, RoutePosition: &second},
	}}
	pricesource.Install(pricesource.New(pricesource.Offerings, listResolver{
		1: {Sell: linePrice(900), SellPriced: true, Cost: linePrice(1), CostPriced: true},
		3: {Sell: linePrice(800), SellPriced: true, Cost: linePrice(1), CostPriced: true},
		2: {Sell: linePrice(500), SellPriced: true, Cost: linePrice(1), CostPriced: true},
	}))
	repo := listPricesRepository(legacyListPrices{}, rows, activeProviders{70: false, 80: true})
	got, err := repo.ListPrices(context.Background(), []string{"acme/m"})
	require.NoError(t, err)
	require.Equal(t, linePrice(500), got["acme/m"].Pricing, "provider 70 is inactive and 90 is gone: offering 2 serves")
}
