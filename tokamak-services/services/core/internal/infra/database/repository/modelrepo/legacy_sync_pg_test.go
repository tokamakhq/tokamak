package modelrepo

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/utils/httpclients/chat"
)

// Legacy sync (a provider without native discovery) writes a listed price
// with the same conditional write native sync uses: only while the row's
// pricing_source is 'synced' at write time, and never the source as read.

// editBetweenReadAndWrite runs edit once, right after legacy sync has read the
// existing row and before it writes it, as an admin acting in between would.
type editBetweenReadAndWrite struct {
	*ProviderModelGormRepository
	edit func()
}

func (r *editBetweenReadAndWrite) FindByFilter(ctx context.Context, f domainmodel.ProviderModelFilter, p *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	rows, err := r.ProviderModelGormRepository.FindByFilter(ctx, f, p)
	if r.edit != nil {
		edit := r.edit
		r.edit = nil
		edit()
	}
	return rows, err
}

func createLegacyRow(t *testing.T, repo *ProviderModelGormRepository, providerID uint, source domainmodel.PricingSource) *domainmodel.ProviderModel {
	t.Helper()
	row := &domainmodel.ProviderModel{
		PublicID: "pmdl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], ProviderID: providerID, Kind: domainmodel.ProviderAnthropic,
		ModelPublicID: domainmodel.NormalizeModelKey(domainmodel.ProviderAnthropic, "priced"), ModelDisplayName: "Old name",
		ProviderOriginalModelID: "priced", Pricing: priceOf(100), PricingSource: source, Active: true,
	}
	require.NoError(t, repo.Create(context.Background(), row))
	return row
}

// pricedListingOf is a legacy listing entry carrying a price other than the
// row's priceOf(100).
func pricedListingOf(id string) chat.Model {
	return chat.Model{ID: id, DisplayName: "New name", Raw: map[string]any{"id": id, "pricing": map[string]any{
		"lines": []any{map[string]any{"unit": string(domainmodel.PerRequest), "amount": 0.5}},
	}}}
}

func legacyUpsert(t *testing.T, repo domainmodel.ProviderModelRepository, providerID uint) *domainmodel.ProviderModel {
	t.Helper()
	provider := &domainmodel.Provider{ID: providerID, Kind: domainmodel.ProviderAnthropic, Active: true}
	require.False(t, domainmodel.NativeModelsEnabled(provider), "the legacy path")
	pm, err := domainmodel.NewProviderModelService(repo, nil).UpsertProviderModel(context.Background(), provider, nil, pricedListingOf("priced"))
	require.NoError(t, err)
	return pm
}

func TestLegacySyncLeavesManualPriceAlonePostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	row := createLegacyRow(t, repo, providerID, domainmodel.PricingSourceManual)

	written := legacyUpsert(t, repo, providerID)
	require.NotEqual(t, priceOf(100), written.Pricing, "the listing carries another price")

	stored, err := repo.FindByID(context.Background(), row.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(100), stored.Pricing, "a manual price survives legacy sync")
	require.Equal(t, domainmodel.PricingSourceManual, stored.PricingSource)
	require.Equal(t, "New name", stored.ModelDisplayName, "the rest of the row is still refreshed")
}

func TestLegacySyncRewritesSyncedPricePostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	row := createLegacyRow(t, repo, providerID, domainmodel.PricingSourceSynced)

	written := legacyUpsert(t, repo, providerID)

	stored, err := repo.FindByID(context.Background(), row.ID)
	require.NoError(t, err)
	require.NotEqual(t, priceOf(100), stored.Pricing)
	require.Equal(t, written.Pricing, stored.Pricing, "a synced price follows the listing")
	require.Equal(t, domainmodel.PricingSourceSynced, stored.PricingSource)
}

// A manual edit committed after legacy sync read the row (still synced) and
// before it wrote: the price and the source stay the admin's.
func TestLegacySyncKeepsPriceOfEditBetweenReadAndWritePostgres(t *testing.T) {
	repo, db, providerID := newSyncRepo(t)
	row := createLegacyRow(t, repo, providerID, domainmodel.PricingSourceSynced)
	racing := &editBetweenReadAndWrite{ProviderModelGormRepository: repo, edit: func() {
		require.NoError(t, db.Exec(`UPDATE provider_models SET pricing_source = 'manual', pricing = ? WHERE id = ?`,
			`{"lines":[{"unit":"per_request","amount_micro_usd":777,"currency":"USD"}]}`, row.ID).Error)
	}}

	legacyUpsert(t, racing, providerID)
	require.Nil(t, racing.edit, "the edit ran between the read and the write")

	stored, err := repo.FindByID(context.Background(), row.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(777), stored.Pricing, "the admin's price is not overwritten")
	require.Equal(t, domainmodel.PricingSourceManual, stored.PricingSource, "the stale read does not reset the source")
	require.Equal(t, "New name", stored.ModelDisplayName)
}

// A legacy listing without price lines refreshes only metadata: it read the
// row at 100, a priced legacy sync committed the listed rate after that read,
// and the metadata-only write keeps that newer synced rate instead of
// restoring the 100 it read.
func TestLegacySyncMetadataOnlyListingKeepsANewerSyncedPricePostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	row := createLegacyRow(t, repo, providerID, domainmodel.PricingSourceSynced)
	var newer *domainmodel.ProviderModel
	racing := &editBetweenReadAndWrite{ProviderModelGormRepository: repo, edit: func() {
		newer = legacyUpsert(t, repo, providerID)
	}}

	provider := &domainmodel.Provider{ID: providerID, Kind: domainmodel.ProviderAnthropic, Active: true}
	metadataOnly := chat.Model{ID: "priced", DisplayName: "Newest name", Raw: map[string]any{"id": "priced"}}
	_, err := domainmodel.NewProviderModelService(racing, nil).UpsertProviderModel(context.Background(), provider, nil, metadataOnly)
	require.NoError(t, err)
	require.Nil(t, racing.edit, "the priced sync ran between the read and the write")
	require.NotEqual(t, priceOf(100), newer.Pricing, "the priced listing carries another rate")

	stored, err := repo.FindByID(context.Background(), row.ID)
	require.NoError(t, err)
	require.Equal(t, newer.Pricing, stored.Pricing, "the metadata-only refresh does not restore the rate it read")
	require.Equal(t, domainmodel.PricingSourceSynced, stored.PricingSource)
	require.Equal(t, "Newest name", stored.ModelDisplayName, "the metadata is still refreshed")
}
