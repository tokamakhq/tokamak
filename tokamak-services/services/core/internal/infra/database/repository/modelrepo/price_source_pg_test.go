package modelrepo

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// activeProviders lists the fixture's active providers, the one read the
// preflight needs from the provider service.
type activeProviders struct{ db *gorm.DB }

func (a activeProviders) FindAllActiveProviders(ctx context.Context) ([]*domainmodel.Provider, error) {
	var ids []uint
	if err := a.db.WithContext(ctx).Raw(`SELECT id FROM providers WHERE active AND deleted_at IS NULL`).Scan(&ids).Error; err != nil {
		return nil, err
	}
	out := make([]*domainmodel.Provider, 0, len(ids))
	for _, id := range ids {
		out = append(out, &domainmodel.Provider{ID: id, Active: true})
	}
	return out, nil
}

func textPrice(prompt, completion domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: prompt, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: completion, Currency: "USD"},
	}}
}

// TestPriceSourcePreflightAndCutoverPostgres runs PRICE_SOURCE's boot
// preflight and the offerings-mode selection against the real repositories
// on a throwaway schema:
//
//  1. two routable offerings with no price versions: the preflight names
//     both, so boot refuses PRICE_SOURCE=offerings;
//  2. a model default sell price, an override on the second offering and a
//     cost version on each (what the offerings backfill writes): ready;
//  3. the offerings-mode selection serves the admins' first offering
//     (route_position), priced at its resolved sell version with the
//     version ids the database assigned, and the hold lists both sells;
//  4. a closed cost version makes the preflight refuse again, naming only
//     that offering.
func TestPriceSourcePreflightAndCutoverPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.db.Exec(`UPDATE providers SET active = true WHERE id IN (?, ?)`, f.pm1.ProviderID, f.pm2.ProviderID).Error)
	require.NoError(t, f.db.Exec(`UPDATE model_catalogs SET active = true, lifecycle = 'live' WHERE id = ?`, f.catalog.ID).Error)
	// The admins' order: the dearer legacy row first.
	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(2), f.pm2.ID: intPtr(1)}))

	prices := NewOfferingPriceRepository(f.tx)
	service := domainmodel.NewProviderModelService(f.models, f.catalogs)
	providers := activeProviders{db: f.db}

	report, err := pricesource.Preflight(ctx, providers, service, prices)
	require.NoError(t, err)
	require.Equal(t, 2, report.Checked)
	require.Len(t, report.Violations, 2, "no versions: both routable offerings are refused")
	for _, v := range report.Violations {
		require.Equal(t, []string{pricesource.ProblemNoSell, pricesource.ProblemNoCost}, v.Problems)
	}

	def, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(3000, 15000), Reason: "default"})
	require.NoError(t, err)
	override, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, ProviderModelID: &f.pm2.ID, Price: textPrice(4000, 16000), Reason: "override"})
	require.NoError(t, err)
	cost1, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceLegacy, Reason: "backfill"})
	require.NoError(t, err)
	cost2, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm2.ID, Price: textPrice(2500, 11000), Source: domainmodel.CostSourceManual, Reason: "manual"})
	require.NoError(t, err)

	report, err = pricesource.Preflight(ctx, providers, service, prices)
	require.NoError(t, err)
	require.True(t, report.Ready(), report.Summary())

	candidates, err := service.FindActiveByModelKey(ctx, f.catalog.PublicID)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	src := pricesource.New(pricesource.Offerings, offeringprice.NewResolver(prices))
	served, err := src.Select(ctx, candidates)
	require.NoError(t, err)
	require.Equal(t, f.pm2.ID, served.ID, "route_position 1 serves")
	require.Equal(t, textPrice(4000, 16000), served.Pricing, "at its override, not the model default or its legacy price")
	require.Equal(t, override.ID, *served.Offering.SellVersionID)
	require.True(t, served.Offering.SellOverride)
	require.Equal(t, cost2.ID, *served.Offering.CostVersionID)
	require.Equal(t, domainmodel.CostSourceManual, served.Offering.CostSource)
	holds := []domainmodel.Pricing{}
	for _, h := range served.Offering.Holds {
		require.True(t, h.SellPriced)
		holds = append(holds, h.Sell)
	}
	require.ElementsMatch(t, []domainmodel.Pricing{textPrice(3000, 15000), textPrice(4000, 16000)}, holds)
	_ = def
	_ = cost1

	require.NoError(t, prices.CloseCost(ctx, f.pm1.ID, domainmodel.CostSourceLegacy, nil, "test"))
	report, err = pricesource.Preflight(ctx, providers, service, prices)
	require.NoError(t, err)
	require.Len(t, report.Violations, 1)
	require.Equal(t, f.pm1.ID, report.Violations[0].OfferingID)
	require.Equal(t, []string{pricesource.ProblemNoCost}, report.Violations[0].Problems)
}

// TestResolverReadsSellAndCostInOneStatementPostgres: the open sell and cost versions are read
// by ONE statement (one snapshot at any isolation level, one round trip),
// so a sell and a cost published together are never paired with the
// other's old version; and the resolver, which keeps no cache, returns
// what was published since its last read.
func TestResolverReadsSellAndCostInOneStatementPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	prices := NewOfferingPriceRepository(f.tx)
	oldSell, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(3000, 15000), Reason: "old"})
	require.NoError(t, err)
	override, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, ProviderModelID: &f.pm2.ID, Price: textPrice(3500, 16000), Reason: "override"})
	require.NoError(t, err)
	oldCost, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "old"})
	require.NoError(t, err)
	legacyCost, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(1000, 5000), Source: domainmodel.CostSourceLegacy, Reason: "backfill"})
	require.NoError(t, err)

	var statements atomic.Int32
	count := func(*gorm.DB) { statements.Add(1) }
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:count_query", count))
	require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("test:count_row", count))
	require.NoError(t, f.db.Callback().Raw().Before("gorm:raw").Register("test:count_raw", count))
	t.Cleanup(func() {
		_ = f.db.Callback().Query().Remove("test:count_query")
		_ = f.db.Callback().Row().Remove("test:count_row")
		_ = f.db.Callback().Raw().Remove("test:count_raw")
	})

	resolver := offeringprice.NewResolver(prices)
	resolved, err := resolver.ResolveMany(ctx, []*domainmodel.ProviderModel{f.pm1, f.pm2})
	require.NoError(t, err)
	require.Equal(t, int32(1), statements.Load(), "the sells and costs of every offering are read by one statement")
	require.Equal(t, oldSell.ID, *resolved[f.pm1.ID].SellVersionID)
	require.Equal(t, oldCost.ID, *resolved[f.pm1.ID].CostVersionID, "manual over legacy, both read")
	require.Equal(t, override.ID, *resolved[f.pm2.ID].SellVersionID)
	require.False(t, resolved[f.pm2.ID].CostPriced)
	_ = legacyCost

	_, err = prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(5000, 25000), Reason: "new"})
	require.NoError(t, err)
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(4000, 20000), Source: domainmodel.CostSourceManual, Reason: "new"})
	require.NoError(t, err)
	resolved, err = resolver.ResolveMany(ctx, []*domainmodel.ProviderModel{f.pm1})
	require.NoError(t, err)
	require.Equal(t, textPrice(5000, 25000), resolved[f.pm1.ID].Sell, "the next read sees both new versions")
	require.Equal(t, textPrice(4000, 20000), resolved[f.pm1.ID].Cost)
}
