package pricesource_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/pricesource"
)

type fakeProviders struct {
	active []*domainmodel.Provider
	err    error
}

func (f fakeProviders) FindAllActiveProviders(context.Context) ([]*domainmodel.Provider, error) {
	return f.active, f.err
}

type fakeRows struct {
	rows []*domainmodel.ProviderModel
	err  error
}

func (f fakeRows) FindInferenceEligible(context.Context) ([]*domainmodel.ProviderModel, error) {
	return f.rows, f.err
}

// fakePrices serves the two reads offeringprice.Load makes.
type fakePrices struct {
	domainmodel.OfferingPriceRepository
	sells map[uint][]domainmodel.SellPriceVersion
	costs map[uint][]domainmodel.CostVersion
}

func (f fakePrices) OpenSells(_ context.Context, ids []uint) (map[uint][]domainmodel.SellPriceVersion, error) {
	out := map[uint][]domainmodel.SellPriceVersion{}
	for _, id := range ids {
		if v, ok := f.sells[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f fakePrices) OpenCosts(_ context.Context, ids []uint) (map[uint][]domainmodel.CostVersion, error) {
	out := map[uint][]domainmodel.CostVersion{}
	for _, id := range ids {
		if v, ok := f.costs[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func offering(id, provider uint, model *uint) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ID: id, PublicID: "pmdl_" + string(rune('a'+id)), ProviderID: provider,
		ModelCatalogID: model, ModelPublicID: "vendor/m", Active: true}
}

func TestPreflightNamesEveryRoutableOfferingItCannotPrice(t *testing.T) {
	m1, m2 := uintp(100), uintp(200)
	paused := time.Now()
	rows := []*domainmodel.ProviderModel{
		offering(1, 1, m1), // priced: default sell + cost
		offering(2, 1, m1), // override sell, no cost
		offering(3, 1, m2), // no sell at all (model 200 has none), cost
		offering(4, 1, nil),
		offering(5, 1, m1), // prompt-only override: unbillable for text
		offering(6, 2, m2), // provider 2 is inactive: not routable
		offering(7, 1, m2), // paused: not routable
	}
	rows[6].PausedAt = &paused
	cost := func(id uint) []domainmodel.CostVersion {
		return []domainmodel.CostVersion{{ID: id + 1000, ProviderModelID: id, Price: price(1, 1), Source: domainmodel.CostSourceLegacy}}
	}
	prices := fakePrices{
		sells: map[uint][]domainmodel.SellPriceVersion{100: {
			{ID: 1, ModelCatalogID: 100, Price: price(3000, 15000)},
			{ID: 2, ModelCatalogID: 100, ProviderModelID: uintp(2), Price: price(4000, 16000)},
			{ID: 5, ModelCatalogID: 100, ProviderModelID: uintp(5), Price: price(4000)},
		}},
		costs: map[uint][]domainmodel.CostVersion{1: cost(1), 3: cost(3), 5: cost(5)},
	}
	report, err := pricesource.Preflight(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1, Active: true}}}, fakeRows{rows: rows}, prices)
	require.NoError(t, err)
	require.Equal(t, 5, report.Checked, "the paused offering and the inactive provider's are not routable")
	require.False(t, report.Ready())
	got := map[uint][]string{}
	for _, v := range report.Violations {
		got[v.OfferingID] = v.Problems
	}
	require.Equal(t, map[uint][]string{
		2: {pricesource.ProblemNoCost},
		3: {pricesource.ProblemNoSell},
		4: {pricesource.ProblemNoModel, pricesource.ProblemNoCost},
		5: {pricesource.ProblemUnbillable},
	}, got)
	require.Contains(t, report.Summary(), "no cost version")
}

func TestPreflightIsReadyWhenEveryRoutableOfferingIsPriced(t *testing.T) {
	m := uintp(100)
	prices := fakePrices{
		sells: map[uint][]domainmodel.SellPriceVersion{100: {{ID: 1, ModelCatalogID: 100, Price: price(3000, 15000)}}},
		costs: map[uint][]domainmodel.CostVersion{1: {{ID: 9, ProviderModelID: 1, Price: price(1, 1), Source: domainmodel.CostSourceManual}}},
	}
	report, err := pricesource.Preflight(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1, Active: true}}}, fakeRows{rows: []*domainmodel.ProviderModel{offering(1, 1, m)}}, prices)
	require.NoError(t, err)
	require.True(t, report.Ready())
	require.Equal(t, 1, report.Checked)
}

func TestPreflightReportsAReadFailure(t *testing.T) {
	_, err := pricesource.Preflight(context.Background(), fakeProviders{err: errors.New("down")}, fakeRows{}, fakePrices{})
	require.Error(t, err)
	_, err = pricesource.Preflight(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, fakeRows{err: errors.New("down")}, fakePrices{})
	require.Error(t, err)
}
