package catalog

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

// Legacy discovery stored a price that carries both text rates and a unit
// this build cannot price. The billing ceiling refuses that whole price, so
// pausing the cheaper valid offering, which would route the key to it, is
// refused and nothing is written.
func TestRoutedGuardRefusesAReplacementPricedWithAnUnknownUnitPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	m := &domainmodel.ModelCatalog{PublicID: "acme/unknown-unit", ModelDisplayName: "M"}
	require.NoError(t, repos.Catalogs.Create(ctx, m))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleLive))
	text := func(amount domainmodel.MicroUSD, extra ...domainmodel.PriceLine) domainmodel.Pricing {
		return domainmodel.Pricing{Lines: append([]domainmodel.PriceLine{
			{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"},
			{Unit: domainmodel.Per1KCompletionTokens, Amount: amount, Currency: "USD"}}, extra...)}
	}
	var ids [2]uint
	for i, price := range []domainmodel.Pricing{
		text(1),
		text(9, domainmodel.PriceLine{Unit: "per_1k_future_tokens", Amount: 3, Currency: "USD"}),
	} {
		var provider uint
		require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES (?, 'openai', 'P') RETURNING id`, fmt.Sprintf("prov_unknown_unit_%d", i)).Scan(&provider).Error)
		model := m.ID
		pm := &domainmodel.ProviderModel{
			PublicID: fmt.Sprintf("pmdl_unknown_unit_%d", i), ProviderID: provider, Kind: domainmodel.ProviderOpenAI,
			ModelCatalogID: &model, ModelPublicID: m.PublicID, ModelDisplayName: "M", ProviderOriginalModelID: fmt.Sprintf("m%d", i),
			Active: true, Pricing: price,
		}
		require.NoError(t, repos.Offerings.Create(ctx, pm))
		ids[i] = pm.ID
	}
	// The stored price kept the unknown unit.
	var stored int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM provider_models WHERE id = ? AND pricing::text LIKE '%per_1k_future_tokens%'`, ids[1]).Scan(&stored).Error)
	require.EqualValues(t, 1, stored)

	paused := true
	_, err := svc.UpdateOffering(ctx, "", ids[0], catalogadmin.OfferingChange{Paused: &paused}, "maintenance")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
	require.Contains(t, err.Error(), fmt.Sprintf("offering %d", ids[1]))
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM provider_models WHERE id = ? AND paused_at IS NOT NULL`, ids[0]).Scan(&n).Error)
	require.Zero(t, n)
}
