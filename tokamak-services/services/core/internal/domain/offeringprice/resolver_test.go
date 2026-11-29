package offeringprice

import (
	"context"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
)

// fakePrices serves open versions from memory and counts reads. The embedded
// nil interface makes any other call panic.
type fakePrices struct {
	domainmodel.OfferingPriceRepository
	sells map[uint][]domainmodel.SellPriceVersion
	costs map[uint][]domainmodel.CostVersion
	reads int
}

func (f *fakePrices) OpenSells(_ context.Context, ids []uint) (map[uint][]domainmodel.SellPriceVersion, error) {
	f.reads++
	out := map[uint][]domainmodel.SellPriceVersion{}
	for _, id := range ids {
		if v, ok := f.sells[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f *fakePrices) OpenCosts(_ context.Context, ids []uint) (map[uint][]domainmodel.CostVersion, error) {
	out := map[uint][]domainmodel.CostVersion{}
	for _, id := range ids {
		if v, ok := f.costs[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func price(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"}}}
}

func offering(id, modelID uint) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ID: id, ModelCatalogID: &modelID}
}

func uptr(v uint) *uint { return &v }

func TestSellOverrideWinsOverDefault(t *testing.T) {
	prices := &fakePrices{sells: map[uint][]domainmodel.SellPriceVersion{
		10: {
			{ID: 1, ModelCatalogID: 10, Price: price(100)},
			{ID: 2, ModelCatalogID: 10, ProviderModelID: uptr(5), Price: price(200)},
		},
	}}
	r := NewResolver(prices)

	got, err := r.Resolve(context.Background(), offering(5, 10))
	if err != nil || !got.SellPriced || got.Sell.Lines[0].Amount != 200 || *got.SellVersionID != 2 || !got.SellOverride {
		t.Fatalf("override offering resolved to %+v, %v; want the override (version 2)", got, err)
	}
	got, err = r.Resolve(context.Background(), offering(6, 10))
	if err != nil || !got.SellPriced || got.Sell.Lines[0].Amount != 100 || *got.SellVersionID != 1 || got.SellOverride {
		t.Fatalf("inheriting offering resolved to %+v, %v; want the default (version 1)", got, err)
	}
}

func TestDefaultWinsOverNotPriced(t *testing.T) {
	r := NewResolver(&fakePrices{})
	got, err := r.Resolve(context.Background(), offering(5, 10))
	if err != nil || got.SellPriced || got.SellVersionID != nil || len(got.Sell.Lines) != 0 {
		t.Fatalf("a model with no sell price resolved to %+v, %v; want not priced", got, err)
	}
	got, err = r.Resolve(context.Background(), &domainmodel.ProviderModel{ID: 9})
	if err != nil || got.SellPriced {
		t.Fatalf("an offering with no model resolved to %+v, %v; want not priced", got, err)
	}
}

func TestCostPrefersManualThenSyncedThenLegacy(t *testing.T) {
	legacy := domainmodel.CostVersion{ID: 1, Source: domainmodel.CostSourceLegacy, Price: price(1)}
	synced := domainmodel.CostVersion{ID: 2, Source: domainmodel.CostSourceSynced, Price: price(2)}
	manual := domainmodel.CostVersion{ID: 3, Source: domainmodel.CostSourceManual, Price: price(3)}
	for name, tc := range map[string]struct {
		open []domainmodel.CostVersion
		want uint
	}{
		"manual over synced":    {[]domainmodel.CostVersion{legacy, synced, manual}, 3},
		"synced over legacy":    {[]domainmodel.CostVersion{legacy, synced}, 2},
		"legacy when it is all": {[]domainmodel.CostVersion{legacy}, 1},
		"order does not matter": {[]domainmodel.CostVersion{manual, legacy, synced}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewResolver(&fakePrices{costs: map[uint][]domainmodel.CostVersion{5: tc.open}})
			got, err := r.Resolve(context.Background(), offering(5, 10))
			if err != nil || !got.CostPriced || *got.CostVersionID != tc.want {
				t.Fatalf("resolved cost %+v, %v; want version %d", got, err, tc.want)
			}
		})
	}
	r := NewResolver(&fakePrices{})
	got, _ := r.Resolve(context.Background(), offering(5, 10))
	if got.CostPriced || got.CostVersionID != nil {
		t.Fatalf("an offering with no cost resolved to %+v; want no cost", got)
	}
}

// TestEveryResolveReadsTheStore: the resolver keeps
// no cache, so a version another replica publishes is what the very next
// resolve returns.
func TestEveryResolveReadsTheStore(t *testing.T) {
	prices := &fakePrices{sells: map[uint][]domainmodel.SellPriceVersion{10: {{ID: 1, ModelCatalogID: 10, Price: price(100)}}}}
	r := NewResolver(prices)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, offering(5, 10)); err != nil {
		t.Fatal(err)
	}
	prices.sells[10] = []domainmodel.SellPriceVersion{{ID: 2, ModelCatalogID: 10, Price: price(300)}}
	got, _ := r.Resolve(ctx, offering(5, 10))
	if *got.SellVersionID != 2 || prices.reads != 2 {
		t.Fatalf("second resolve = version %d after %d reads; want version 2 after 2 reads", *got.SellVersionID, prices.reads)
	}
}

func TestResolveManyReadsOnce(t *testing.T) {
	prices := &fakePrices{sells: map[uint][]domainmodel.SellPriceVersion{
		10: {{ID: 1, ModelCatalogID: 10, Price: price(100)}},
		11: {{ID: 2, ModelCatalogID: 11, Price: price(200)}},
	}}
	r := NewResolver(prices)
	got, err := r.ResolveMany(context.Background(), []*domainmodel.ProviderModel{offering(5, 10), offering(6, 11), offering(7, 10)})
	if err != nil || len(got) != 3 || prices.reads != 1 {
		t.Fatalf("ResolveMany = %d results, %v after %d reads; want 3 results after 1 read", len(got), err, prices.reads)
	}
	if *got[6].SellVersionID != 2 || *got[7].SellVersionID != 1 {
		t.Fatalf("ResolveMany resolved %+v", got)
	}
}
