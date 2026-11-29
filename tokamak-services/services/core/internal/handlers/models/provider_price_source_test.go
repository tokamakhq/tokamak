package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	modelresponses "tokamak/core/internal/responses/model"
)

type stubPriceResolver struct {
	resolved map[uint]offeringprice.Resolved
	err      error
}

func (s stubPriceResolver) ResolveMany(_ context.Context, rows []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.resolved, nil
}

func pos(v int) *int { return &v }

// textPrice bills text: a prompt and a completion line at micro.
func textPrice(micro domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: micro, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: micro, Currency: "USD"},
	}}
}

// TestSelectionGoesThroughThePriceSource: every inference selection reads
// the installed price source, so PRICE_SOURCE=offerings routes by the
// admins' order and hands admission the offering prices, while the cached
// candidates stay untouched.
func TestSelectionGoesThroughThePriceSource(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	sv := uint(77)
	sell := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 3000}, {Unit: domainmodel.Per1KCompletionTokens, Amount: 3000}}}
	cheap := &domainmodel.ProviderModel{ID: 1, ProviderID: 10, Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1}}}, RoutePosition: pos(2)}
	first := &domainmodel.ProviderModel{ID: 2, ProviderID: 20, Pricing: sell, RoutePosition: pos(1)}
	res := domainmodel.Resolution{Miss: domainmodel.ResolutionFound, Candidates: []*domainmodel.ProviderModel{cheap, first},
		Providers: map[uint]*domainmodel.Provider{10: {ID: 10}, 20: {ID: 20}}}

	pm, _, err := selectFromResolution(context.Background(), res, "a", "b")
	require.NoError(t, err)
	require.Equal(t, uint(1), pm.ID, "legacy (nothing installed): the cheapest line")
	require.Nil(t, pm.Offering)

	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{resolved: map[uint]offeringprice.Resolved{
		2: {Sell: sell, SellPriced: true, SellVersionID: &sv, Cost: sell, CostPriced: true},
	}}))
	pm, provider, err := selectFromResolution(context.Background(), res, "a", "b")
	require.NoError(t, err)
	require.Equal(t, uint(2), pm.ID, "offerings: the admins' first offering")
	require.Equal(t, uint(20), provider.ID)
	require.Equal(t, sv, *pm.Offering.SellVersionID)
	require.Nil(t, first.Offering, "the cached candidate is untouched")

	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{err: errors.New("down")}))
	_, _, err = selectFromResolution(context.Background(), res, "a", "b")
	require.Error(t, err, "a request that cannot be priced is not routed")
}

// TestProviderOriginalIDSelectorsGoThroughThePriceSource: the selectors by provider-original id route and price like the
// model-key ones, through the installed price source.
func TestProviderOriginalIDSelectorsGoThroughThePriceSource(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	on := true
	catalogID := uint(1)
	legacy := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1}}}
	row := func(id uint, position int, prompt domainmodel.MicroUSD) *domainmodel.ProviderModel {
		p := legacy
		p.Lines = []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: prompt}}
		return &domainmodel.ProviderModel{ID: id, ProviderID: 1, ModelPublicID: "vendor/x", ProviderOriginalModelID: "x",
			ModelCatalogID: &catalogID, Active: true, Pricing: p, RoutePosition: pos(position)}
	}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{catalogID: {ID: catalogID, Active: &on}},
		row(10, 2, 1), row(11, 1, 50))

	pm, _, err := h.SelectProviderModelForProviderOriginalModelID(context.Background(), "x")
	require.NoError(t, err)
	require.Equal(t, uint(10), pm.ID, "legacy: the cheapest line")

	sell := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 7000}, {Unit: domainmodel.Per1KCompletionTokens, Amount: 7000}}}
	sv := uint(9)
	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{resolved: map[uint]offeringprice.Resolved{
		10: {Sell: sell, SellPriced: true, Cost: sell, CostPriced: true}, 11: {Sell: sell, SellPriced: true, SellVersionID: &sv, Cost: sell, CostPriced: true},
	}}))
	for name, sel := range map[string]func(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error){
		"active":             h.SelectProviderModelForProviderOriginalModelID,
		"including inactive": h.SelectProviderModelForProviderOriginalModelIDIncludingInactive,
	} {
		pm, _, err := sel(context.Background(), "x")
		require.NoError(t, err, name)
		require.Equal(t, uint(11), pm.ID, "%s: offerings routes by the admins' order", name)
		require.Equal(t, sell, pm.Pricing, "%s: at the sell version", name)
		require.Equal(t, sv, *pm.Offering.SellVersionID, name)
	}
}

// TestCallProviderForModelKeyReadsNoPrice: the
// provider of a realtime call recorded without offering ids is found by the
// legacy selection over the key's rows, with no offering price read, so it
// answers in every PRICE_SOURCE mode, where a selection fails on an
// unreadable price.
func TestCallProviderForModelKeyReadsNoPrice(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	on := true
	catalogID := uint(1)
	row := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "vendor/rt", ProviderOriginalModelID: "rt",
		ModelCatalogID: &catalogID, Active: true, Pricing: textPrice(1)}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{catalogID: {ID: catalogID, Active: &on}}, row)
	for _, mode := range []pricesource.Mode{pricesource.Legacy, pricesource.Shadow, pricesource.Offerings} {
		pricesource.Install(pricesource.New(mode, stubPriceResolver{err: errors.New("down")}))
		p, err := h.CallProviderForModelKey(context.Background(), "vendor/rt")
		require.NoError(t, err, mode)
		require.NotNil(t, p, mode)
		require.Equal(t, uint(1), p.ID, mode)
	}
	pm, _, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "vendor/rt")
	require.NoError(t, err, "the known-model check reads no price")
	require.Equal(t, uint(10), pm.ID)
}

// TestRealtimeSelectionIsLegacyInEveryMode is decision D-6a2: the selection realtime uses (SelectProviderModelAtLegacyPrices) picks
// as PRICE_SOURCE=legacy does, the cheapest provider_models.pricing, and
// returns that column with no offering prices, in every mode; it reads no
// offering price, so an unreadable price store changes nothing. Inference's
// own selection still routes and prices from the offerings.
func TestRealtimeSelectionIsLegacyInEveryMode(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	on := true
	catalogID := uint(1)
	cheap := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "vendor/rt", ProviderOriginalModelID: "rt",
		ModelCatalogID: &catalogID, Active: true, Pricing: textPrice(1), RoutePosition: pos(2)}
	first := &domainmodel.ProviderModel{ID: 11, ProviderID: 1, ModelPublicID: "vendor/rt", ProviderOriginalModelID: "rt",
		ModelCatalogID: &catalogID, Active: true, Pricing: textPrice(2), RoutePosition: pos(1)}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{catalogID: {ID: catalogID, Active: &on}}, cheap, first)
	for _, mode := range []pricesource.Mode{pricesource.Legacy, pricesource.Shadow, pricesource.Offerings} {
		pricesource.Install(pricesource.New(mode, stubPriceResolver{err: errors.New("down")}))
		pm, provider, err := h.SelectProviderModelAtLegacyPrices(context.Background(), "vendor/rt")
		require.NoError(t, err, "%s: no price read", mode)
		require.NotNil(t, provider, mode)
		require.Equal(t, uint(10), pm.ID, "%s: the legacy pick, the cheapest provider_models.pricing", mode)
		require.Equal(t, textPrice(1), pm.Pricing, "%s: at provider_models.pricing", mode)
		require.Nil(t, pm.Offering, "%s: no offering prices", mode)
	}

	sell := textPrice(5)
	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{resolved: map[uint]offeringprice.Resolved{
		10: {Sell: sell, SellPriced: true, Cost: sell, CostPriced: true}, 11: {Sell: sell, SellPriced: true, Cost: sell, CostPriced: true},
	}}))
	pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "vendor/rt")
	require.NoError(t, err)
	require.Equal(t, uint(11), pm.ID, "inference routes by the admins' order")
	require.Equal(t, sell, pm.Pricing, "inference is priced at the sell version")
	pm, _, err = h.SelectProviderModelAtLegacyPrices(context.Background(), "vendor/rt")
	require.NoError(t, err)
	require.Equal(t, uint(10), pm.ID)
	require.Equal(t, textPrice(1), pm.Pricing, "realtime is not")
}

// TestKnownModelCheckIgnoresServingEligibility:
// SelectProviderModelForModelPublicIDIncludingInactive (policy validation,
// the JEV classifier's catalog check) answers whether a model key is
// known. A model whose only offering is inactive or paused, on an active
// provider, is known in every PRICE_SOURCE mode, as in legacy, whatever the
// offering price read says of its serving eligibility, and even when that
// read fails.
func TestKnownModelCheckIgnoresServingEligibility(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	on := true
	catalogID := uint(1)
	row := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "vendor/off", ProviderOriginalModelID: "off",
		ModelCatalogID: &catalogID, Active: false, Pricing: textPrice(1), RoutePosition: pos(1)}
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{catalogID: {ID: catalogID, Active: &on}}, row)
	inactive := stubPriceResolver{resolved: map[uint]offeringprice.Resolved{10: {
		Sell: textPrice(5), SellPriced: true, Cost: textPrice(1), CostPriced: true,
		Identity: &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: &catalogID, ModelPublicID: "vendor/off",
			Upstream: "off", Active: false, ProviderActive: true, RoutePosition: pos(1)},
	}}}
	for _, mode := range []pricesource.Mode{pricesource.Legacy, pricesource.Shadow, pricesource.Offerings} {
		for name, resolver := range map[string]stubPriceResolver{"inactive in the read": inactive, "unreadable": {err: errors.New("down")}} {
			pricesource.Install(pricesource.New(mode, resolver))
			pm, provider, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "vendor/off")
			require.NoError(t, err, "%s, %s: a known model", mode, name)
			require.NotNil(t, provider, "%s, %s", mode, name)
			require.Equal(t, uint(10), pm.ID, "%s, %s", mode, name)
		}
	}
	_, _, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "vendor/unknown")
	require.Error(t, err, "an unknown model is still unknown")
}

// twoOfferings is one model served by two offerings with distinct legacy
// prices (1 and 2) and sell versions (7000 and 5000) under offerings, 2
// ordered first.
func twoOfferings() (*domainmodel.AccessibleModels, stubPriceResolver) {
	models := accessible("vendor/x", "vendor/x")
	models.ProviderModels[0].Pricing, models.ProviderModels[0].RoutePosition = textPrice(1), pos(2)
	models.ProviderModels[1].Pricing, models.ProviderModels[1].RoutePosition = textPrice(2), pos(1)
	return models, stubPriceResolver{resolved: map[uint]offeringprice.Resolved{
		1: {Sell: textPrice(7000), SellPriced: true, Cost: textPrice(1), CostPriced: true},
		2: {Sell: textPrice(5000), SellPriced: true, Cost: textPrice(1), CostPriced: true},
	}}
}

// TestModelsProviderDataRowsCarryTheirOwnSellVersions goes through GET /v1/models with X-PROVIDER-DATA: true. Under
// PRICE_SOURCE=offerings each row is listed at its OWN sell version, not
// provider_models.pricing, and the response keeps the same shape.
func TestModelsProviderDataRowsCarryTheirOwnSellVersions(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	models, resolver := twoOfferings()
	route := &ModelRoute{modelHandler: &stubSource{models: models}}
	// decode returns the raw items and each row's prompt price in USD per
	// 1M tokens, by row (offering 1, then 2).
	decode := func(rec *httptest.ResponseRecorder) ([]map[string]json.RawMessage, map[uint]string) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var raw struct {
			Data []map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		var typed modelresponses.ModelWithProviderResponseList
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &typed))
		prices := map[uint]string{}
		for i, item := range typed.Data {
			require.NotNil(t, item.Pricing)
			require.NotNil(t, item.Pricing.PerMillionTokens)
			prices[uint(i+1)] = item.Pricing.PerMillionTokens.Prompt
		}
		return raw.Data, prices
	}

	legacyRows, legacy := decode(newModelsRequest(t, route, 0, "true"))
	require.Equal(t, map[uint]string{1: "0.001", 2: "0.002"}, legacy, "legacy: provider_models.pricing")

	pricesource.Install(pricesource.New(pricesource.Offerings, resolver))
	offeringRows, offered := decode(newModelsRequest(t, route, 0, "true"))
	require.Equal(t, map[uint]string{1: "7", 2: "5"}, offered, "each row at its own sell version")
	require.Len(t, offeringRows, len(legacyRows))
	for i := range legacyRows {
		require.Equal(t, keysOf(legacyRows[i]), keysOf(offeringRows[i]), "the same response shape")
	}
	require.Equal(t, textPrice(1), models.ProviderModels[0].Pricing, "the shared rows are untouched")

	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{err: errors.New("down")}))
	require.Equal(t, http.StatusInternalServerError, newModelsRequest(t, route, 0, "true").Code)
}

// TestModelsListOverHTTPShowsTheRoutedSellPrice: without X-PROVIDER-DATA the model
// is listed once, at the sell version of the offering the route order
// serves.
func TestModelsListOverHTTPShowsTheRoutedSellPrice(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	models, resolver := twoOfferings()
	route := &ModelRoute{modelHandler: &stubSource{models: models}}
	pricesource.Install(pricesource.New(pricesource.Offerings, resolver))
	rec := newModelsRequest(t, route, 0, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list modelresponses.ModelResponseList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Data, 1, "one row per model")
	require.NotNil(t, list.Data[0].Pricing)
	require.NotNil(t, list.Data[0].Pricing.PerMillionTokens)
	require.Equal(t, "5", list.Data[0].Pricing.PerMillionTokens.Prompt,
		"offering 2, first in the route order, at its sell version (5000 µUSD per 1K = $5 per 1M), not its legacy 2 nor offering 1's 7000")
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestModelsListShowsTheServingOfferingsSellPrice
// for /v1/models: under PRICE_SOURCE=offerings each model is listed from
// the offering the route order serves, at its sell version, not from the
// cheapest provider_models.pricing row.
func TestModelsListShowsTheServingOfferingsSellPrice(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	cheap := &domainmodel.ProviderModel{ID: 1, ModelPublicID: "vendor/x", Active: true, RoutePosition: pos(2),
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1}}}}
	first := &domainmodel.ProviderModel{ID: 2, ModelPublicID: "vendor/x", Active: true, RoutePosition: pos(1),
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 2}}}}
	rows := []*domainmodel.ProviderModel{cheap, first}

	got, err := offeringDisplayRows(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, rows, got, "legacy: the rows as read; MergeModels picks the cheapest")

	sell := textPrice(7000)
	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{resolved: map[uint]offeringprice.Resolved{
		1: {Sell: textPrice(5000), SellPriced: true, Cost: textPrice(1), CostPriced: true},
		2: {Sell: sell, SellPriced: true, Cost: textPrice(1), CostPriced: true},
	}}))
	got, err = offeringDisplayRows(context.Background(), rows)
	require.NoError(t, err)
	require.Len(t, got, 1, "one row per model")
	require.Equal(t, uint(2), got[0].ID, "the offering the route order serves")
	require.Equal(t, sell, got[0].Pricing, "at its sell version")
	merged := (&ModelHandler{}).MergeModels(got, map[uint]*domainmodel.Provider{0: {}})
	require.Len(t, merged, 1)
	require.Equal(t, sell, merged[0].Pricing, "and that is the price listed")

	pricesource.Install(pricesource.New(pricesource.Offerings, stubPriceResolver{err: errors.New("down")}))
	_, err = offeringDisplayRows(context.Background(), rows)
	require.Error(t, err)
}

// countingPriceResolver counts its reads (ResolveMany calls) and the rows
// each read asked for.
type countingPriceResolver struct {
	resolved map[uint]offeringprice.Resolved
	calls    atomic.Int32
	rows     atomic.Int32
}

func (s *countingPriceResolver) ResolveMany(_ context.Context, rows []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	s.calls.Add(1)
	s.rows.Add(int32(len(rows)))
	return s.resolved, nil
}

// TestModelsListReadsEveryKeysPricesInOneRead:
// under PRICE_SOURCE=offerings GET /v1/models reads the offering prices of
// every key in the response with ONE resolver call (one statement), not one
// per key. 100 keys of two offerings each: one read of all 200 rows, and
// each key is still listed from its own route-order winner at its sell.
func TestModelsListReadsEveryKeysPricesInOneRead(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	const keys = 100
	ids := make([]string, 0, 2*keys)
	for k := 0; k < keys; k++ {
		key := fmt.Sprintf("vendor/m%03d", k)
		ids = append(ids, key, key)
	}
	models := accessible(ids...)
	resolver := &countingPriceResolver{resolved: map[uint]offeringprice.Resolved{}}
	want := map[string]string{}
	for i, pm := range models.ProviderModels {
		// The second offering of each key is first in the route order.
		pm.RoutePosition = pos(2 - i%2)
		sell := domainmodel.MicroUSD(1000 * (i + 1))
		resolver.resolved[pm.ID] = offeringprice.Resolved{Sell: textPrice(sell), SellPriced: true, Cost: textPrice(1), CostPriced: true}
		if i%2 == 1 {
			want[pm.ModelPublicID] = fmt.Sprint(i + 1) // µUSD per 1K × 1000 = USD per 1M
		}
	}
	route := &ModelRoute{modelHandler: &stubSource{models: models}}
	pricesource.Install(pricesource.New(pricesource.Offerings, resolver))

	rec := newModelsRequest(t, route, 0, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, int32(1), resolver.calls.Load(), "one price read for the whole response, not one per key")
	require.Equal(t, int32(2*keys), resolver.rows.Load(), "and it asked for every key's offerings")
	var list modelresponses.ModelResponseList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Data, keys, "one row per key")
	listed := map[string]bool{}
	for _, m := range list.Data {
		require.False(t, listed[m.ID], "%s listed twice", m.ID)
		listed[m.ID] = true
		require.NotNil(t, m.Pricing, m.ID)
		require.NotNil(t, m.Pricing.PerMillionTokens, m.ID)
		require.Equal(t, want[m.ID], m.Pricing.PerMillionTokens.Prompt, "%s: its own route-order winner at its sell", m.ID)
	}
}
