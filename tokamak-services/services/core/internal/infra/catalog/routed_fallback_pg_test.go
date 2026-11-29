package catalog

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// dbProviders reads providers from the test schema once it exists.
type dbProviders struct {
	repo domainmodel.ProviderRepository
}

func (p *dbProviders) GetByIDs(ctx context.Context, ids []uint) (map[uint]*domainmodel.Provider, error) {
	rows, err := p.repo.FindByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[uint]*domainmodel.Provider{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

func (p *dbProviders) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	return p.repo.ActiveForShare(ctx, ids)
}

// The bot's B1 scenario on PostgreSQL: a live text model whose only routable
// offering is unpriced, so admission prices it at the model-wide rate of its
// key, which an active offering on a disabled provider supplies. A
// prompt-only override on that offering would leave the rate without a
// completion rate and every text request refused: refused 409, nothing
// written. An override that keeps the rate complete is allowed.
func TestRoutedGuardJudgesTheModelKeyFallbackRatePostgres(t *testing.T) {
	providers := &dbProviders{}
	svc, repos, db := newCatalogAdminWith(t, providers)
	providers.repo = modelrepo.NewProviderGormRepository(transaction.NewDatabase(db))
	ctx := context.Background()

	var live, disabled uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_live','openai','Live', true) RETURNING id`).Scan(&live).Error)
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_off','openai','Off', false) RETURNING id`).Scan(&disabled).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/fallback", ModelDisplayName: "F"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	complete := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 3, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 9, Currency: "USD"}}}
	unpriced := &domainmodel.ProviderModel{PublicID: "pmdl_fb_unpriced", ProviderID: live, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: "acme/fallback", ModelDisplayName: "F", ProviderOriginalModelID: "f", Active: true}
	source := &domainmodel.ProviderModel{PublicID: "pmdl_fb_source", ProviderID: disabled, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: "acme/fallback", ModelDisplayName: "F", ProviderOriginalModelID: "f", Active: true, Pricing: complete}
	require.NoError(t, repos.Offerings.Create(ctx, unpriced))
	require.NoError(t, repos.Offerings.Create(ctx, source))
	require.NoError(t, db.Exec(`UPDATE provider_models SET pricing = '{"lines":[]}'::jsonb WHERE id = ?`, unpriced.ID).Error)

	count := func(q string, args ...any) int64 {
		var n int64
		require.NoError(t, db.Raw(q, args...).Scan(&n).Error)
		return n
	}
	pricingOf := func(id uint) string {
		var s string
		require.NoError(t, db.Raw(`SELECT pricing::text FROM provider_models WHERE id = ?`, id).Scan(&s).Error)
		return s
	}
	before := pricingOf(source.ID)

	promptOnly := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}}
	_, err := svc.AppendSellPrice(ctx, "", model.ID, &source.ID, promptOnly, "prompt only")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "error %v; want 409", err)
	require.Contains(t, err.Error(), "model-wide rate")
	require.Equal(t, before, pricingOf(source.ID), "the refused write left the price")
	require.EqualValues(t, 0, count(`SELECT count(*) FROM model_sell_prices WHERE model_catalog_id = ?`, model.ID), "no sell version was written")

	keep := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 4, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 8, Currency: "USD"}}}
	_, err = svc.AppendSellPrice(ctx, "", model.ID, &source.ID, keep, "reprice")
	require.NoError(t, err, "an override that keeps the model-wide rate complete")
	require.EqualValues(t, 1, count(`SELECT count(*) FROM model_sell_prices WHERE model_catalog_id = ? AND superseded_at IS NULL`, model.ID))
}
