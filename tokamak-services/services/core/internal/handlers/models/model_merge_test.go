package models

import (
	"testing"

	"github.com/stretchr/testify/require"
	domainmodel "tokamak/core/internal/domain/model"
)

func TestMergeModelsCaseVariantsAreOrderIndependent(t *testing.T) {
	providers := map[uint]*domainmodel.Provider{
		1: {ID: 1, Kind: domainmodel.ProviderAnthropic},
		2: {ID: 2, Kind: domainmodel.ProviderJan},
	}
	for _, scenario := range []struct {
		name                    string
		firstPrice, secondPrice *domainmodel.MicroUSD
		secondProvider, winner  uint
	}{
		{"cheapest", mergePrice(200), mergePrice(100), 1, 20},
		{"known price", nil, mergePrice(100), 1, 20},
		{"Jan tie", mergePrice(100), mergePrice(100), 2, 20},
		{"stable row tie", mergePrice(100), mergePrice(100), 1, 10},
		{"unpriced tie", nil, nil, 1, 10},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			first := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "Anthropic/Model"}
			second := &domainmodel.ProviderModel{ID: 20, ProviderID: scenario.secondProvider, ModelPublicID: "anthropic/MODEL"}
			if scenario.firstPrice != nil {
				first.Pricing.Lines = []domainmodel.PriceLine{{Amount: *scenario.firstPrice}}
			}
			if scenario.secondPrice != nil {
				second.Pricing.Lines = []domainmodel.PriceLine{{Amount: *scenario.secondPrice}}
			}
			for _, rows := range [][]*domainmodel.ProviderModel{{first, second}, {second, first}} {
				merged := (&ModelHandler{}).MergeModels(rows, providers)
				require.Len(t, merged, 1)
				require.Equal(t, scenario.winner, merged[0].ID)
				require.Equal(t, "Anthropic/Model", first.ModelPublicID)
				require.Equal(t, "anthropic/MODEL", second.ModelPublicID)
			}
		})
	}
}

func mergePrice(amount domainmodel.MicroUSD) *domainmodel.MicroUSD { return &amount }

func TestMergeModelsStableListingOrderAndMissingProviders(t *testing.T) {
	providers := map[uint]*domainmodel.Provider{1: {ID: 1}, 2: {ID: 2, Kind: domainmodel.ProviderJan}}
	rows := []*domainmodel.ProviderModel{
		{ID: 40, ProviderID: 1, ModelPublicID: "four", CategoryOrderNumber: 2},
		{ID: 30, ProviderID: 1, ModelPublicID: "three", CategoryOrderNumber: 1, ModelOrderNumber: 2},
		{ID: 20, ProviderID: 1, ModelPublicID: "two", CategoryOrderNumber: 1, ModelOrderNumber: 1},
		{ID: 10, ProviderID: 2, ModelPublicID: "one", CategoryOrderNumber: 99},
		{ID: 50, ProviderID: 1, ModelPublicID: "five", CategoryOrderNumber: 2},
		nil, {ID: 60, ProviderID: 99, ModelPublicID: "missing"},
	}
	for range 20 {
		merged := (&ModelHandler{}).MergeModels(rows, providers)
		var ids []uint
		for _, row := range merged {
			ids = append(ids, row.ID)
		}
		require.Equal(t, []uint{10, 20, 30, 40, 50}, ids)
	}
}
