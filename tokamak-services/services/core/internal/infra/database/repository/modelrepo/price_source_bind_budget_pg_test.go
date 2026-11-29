package modelrepo

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/pricesource"
)

// manyEligible is an EligibleRows returning rows as listed.
type manyEligible []*domainmodel.ProviderModel

func (m manyEligible) FindInferenceEligible(context.Context) ([]*domainmodel.ProviderModel, error) {
	return m, nil
}

// bindBudgetIDs is more ids per list than Postgres' 65,535 bind parameters
// allow once the offering list is bound twice and the model list once.
const bindBudgetIDs = 22000

// TestOpenPricesBindsEachIDListAsOneArrayPostgres:
// the per-request price read and the boot preflight bind each id list as
// ONE array parameter (= ANY), never one parameter per id, so a catalog of
// 22,000 models and offerings (66,000 ids in all) is read in one statement
// instead of failing on the 65,535 bind parameter limit.
func TestOpenPricesBindsEachIDListAsOneArrayPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.db.Exec(`UPDATE providers SET active = true WHERE id IN (?, ?)`, f.pm1.ProviderID, f.pm2.ProviderID).Error)
	prices := NewOfferingPriceRepository(f.tx)
	sell, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(3000, 15000), Reason: "v1"})
	require.NoError(t, err)
	cost, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "cost"})
	require.NoError(t, err)
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm2.ID, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "cost"})
	require.NoError(t, err)

	// The model list and the offering list, each 22,000 ids, the
	// fixture's among ids that do not exist.
	models := []uint{f.catalog.ID}
	offerings := []uint{f.pm1.ID, f.pm2.ID}
	for i := uint(0); len(models) < bindBudgetIDs; i++ {
		models = append(models, 10_000_000+i)
	}
	for i := uint(0); len(offerings) < bindBudgetIDs; i++ {
		offerings = append(offerings, 10_000_000+i)
	}
	sells, costs, identities, err := prices.OpenPrices(ctx, models, offerings)
	require.NoError(t, err, "22,000 ids per list are read in one statement")
	require.Len(t, sells[f.catalog.ID], 1)
	require.Equal(t, sell.ID, sells[f.catalog.ID][0].ID)
	require.Len(t, costs[f.pm1.ID], 1)
	require.Equal(t, cost.ID, costs[f.pm1.ID][0].ID)
	require.Len(t, identities, 2, "only the offerings that exist have an identity")
	require.Equal(t, "offered", identities[f.pm1.ID].Upstream)

	// The preflight's read: 22,000 routable offerings, each on its own
	// model, judged from one statement.
	rows := manyEligible{f.pm1, f.pm2}
	for i := uint(0); len(rows) < bindBudgetIDs; i++ {
		model := 10_000_000 + i
		rows = append(rows, &domainmodel.ProviderModel{ID: 10_000_000 + i, ProviderID: f.pm1.ProviderID,
			ModelCatalogID: &model, ModelPublicID: "acme/ghost", Active: true})
	}
	report, err := pricesource.Preflight(ctx, activeProviders{db: f.db}, rows, prices)
	require.NoError(t, err, "the preflight reads 22,000 offerings and models in one statement")
	require.Equal(t, bindBudgetIDs, report.Checked)
	require.Len(t, report.Violations, bindBudgetIDs-2, "every offering without versions, and only those, is named")
	for _, v := range report.Violations {
		require.NotEqual(t, f.pm1.ID, v.OfferingID)
		require.NotEqual(t, f.pm2.ID, v.OfferingID)
	}
}
