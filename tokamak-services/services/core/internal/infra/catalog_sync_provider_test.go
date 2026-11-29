package infrastructure

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

type fakeStamps struct{}

func (fakeStamps) ClaimMissCount(context.Context, uint, time.Duration) (bool, error) {
	return false, nil
}

func (fakeStamps) Stamp(context.Context, uint) error { return nil }

// Legacy sync records last_synced_at through Stamps alone, so the stamps are
// wired in every sync mode, not only inbox.
func TestProvideInboxSyncWiresStampsInEveryMode(t *testing.T) {
	stamps := fakeStamps{}
	for _, mode := range []string{"legacy", "inbox", ""} {
		got := ProvideInboxSync(&config.Config{CatalogSyncMode: mode}, nil, stamps, nil, nil, nil, nil)
		require.Equal(t, model.SyncStamps(stamps), got.Stamps, "mode %q", mode)
	}
	require.Equal(t, model.SyncStamps(stamps), ProvideInboxSync(nil, nil, stamps, nil, nil, nil, nil).Stamps)
}

// openVersions answers the two open-version reads offeringprice.Load makes.
type openVersions struct {
	model.OfferingPriceRepository
	sells map[uint][]model.SellPriceVersion
	costs map[uint][]model.CostVersion
}

func (o openVersions) OpenSells(context.Context, []uint) (map[uint][]model.SellPriceVersion, error) {
	return o.sells, nil
}

func (o openVersions) OpenCosts(context.Context, []uint) (map[uint][]model.CostVersion, error) {
	return o.costs, nil
}

// TestProvideInboxSyncWiresTheOfferingsVersionGuard: the InboxSync wire builds
// judges an offering by the boot preflight's rule over its versions, read
// through the wired price repository, once PRICE_SOURCE=offerings is
// installed, and does not apply before it.
func TestProvideInboxSyncWiresTheOfferingsVersionGuard(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	modelID := uint(4)
	pm := &model.ProviderModel{ID: 9, ModelCatalogID: &modelID, ModelPublicID: "acme/m", Active: true}
	sell := model.Pricing{Lines: []model.PriceLine{
		{Unit: model.Per1KPromptTokens, Amount: 1, Currency: "USD"}, {Unit: model.Per1KCompletionTokens, Amount: 1, Currency: "USD"}}}
	prices := openVersions{sells: map[uint][]model.SellPriceVersion{modelID: {{ID: 1, ModelCatalogID: modelID, Price: sell}}},
		costs: map[uint][]model.CostVersion{}}
	sync := ProvideInboxSync(&config.Config{CatalogSyncMode: "inbox"}, nil, fakeStamps{}, nil, prices, nil, nil)
	require.NotNil(t, sync.OfferingProblems)

	problems, applies, err := sync.OfferingProblems(context.Background(), []*model.ProviderModel{pm})
	require.NoError(t, err)
	require.False(t, applies, "legacy: the legacy column decides")
	require.Empty(t, problems)

	pricesource.Install(pricesource.New(pricesource.Offerings, offeringprice.NewResolver(prices)))
	priced := &model.ProviderModel{ID: 10, ModelCatalogID: &modelID, ModelPublicID: "acme/m", Active: true}
	prices.costs[10] = []model.CostVersion{{ID: 2, ProviderModelID: 10, Price: sell, Source: model.CostSourceManual}}
	problems, applies, err = sync.OfferingProblems(context.Background(), []*model.ProviderModel{pm, priced})
	require.NoError(t, err)
	require.True(t, applies)
	require.Equal(t, map[uint][]string{pm.ID: {pricesource.ProblemNoCost}}, problems,
		"the versions the wired repository holds: 9 has a sell and no cost; 10, with a cost too, has no problem")
}
