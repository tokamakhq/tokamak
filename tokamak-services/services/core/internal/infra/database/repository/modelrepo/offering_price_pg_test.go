package modelrepo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// offeringFixture is a throwaway schema with one provider, one model and two
// offerings of it.
type offeringFixture struct {
	db         *gorm.DB
	tx         *transaction.Database
	models     *ProviderModelGormRepository
	catalogs   *ModelCatalogGormRepository
	providerID uint
	catalog    *domainmodel.ModelCatalog
	pm1, pm2   *domainmodel.ProviderModel
}

func newOfferingFixture(t *testing.T) *offeringFixture {
	t.Helper()
	models, db, providerID := newSyncRepo(t)
	tx := models.db
	catalogs := &ModelCatalogGormRepository{db: tx}
	ctx := context.Background()
	catalog := &domainmodel.ModelCatalog{PublicID: "acme/offered", ModelDisplayName: "Offered", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, catalog))

	var second uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_second', 'openai', 'Second') RETURNING id`).Scan(&second).Error)
	mk := func(provider uint, amount domainmodel.MicroUSD) *domainmodel.ProviderModel {
		row := &domainmodel.ProviderModel{
			PublicID: "pmdl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], ProviderID: provider,
			Kind: domainmodel.ProviderAnthropic, ModelCatalogID: &catalog.ID, ModelPublicID: catalog.PublicID,
			ModelDisplayName: "Offered", ProviderOriginalModelID: "offered", Pricing: priceOf(amount), Active: true,
		}
		require.NoError(t, models.Create(ctx, row))
		return row
	}
	return &offeringFixture{
		db: db, tx: tx, models: models, catalogs: catalogs, providerID: providerID,
		catalog: catalog, pm1: mk(providerID, 100), pm2: mk(second, 200),
	}
}

func TestOfferingCostAppendClosesOnlySameKeyPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()

	synced1, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceSynced})
	require.NoError(t, err)
	require.NotZero(t, synced1.ID)
	require.False(t, synced1.EffectiveFrom.IsZero())
	legacy, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(11), Source: domainmodel.CostSourceLegacy})
	require.NoError(t, err)
	other, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm2.ID, Price: priceOf(12), Source: domainmodel.CostSourceSynced})
	require.NoError(t, err)

	synced2, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(13), Source: domainmodel.CostSourceSynced, Reason: "upstream change"})
	require.NoError(t, err)

	open, err := repo.OpenCosts(ctx, []uint{f.pm1.ID, f.pm2.ID})
	require.NoError(t, err)
	require.ElementsMatch(t, []uint{legacy.ID, synced2.ID}, costIDs(open[f.pm1.ID]), "the new synced version closed only the previous synced one")
	require.Equal(t, []uint{other.ID}, costIDs(open[f.pm2.ID]), "another offering's version stays open")
	seen := map[domainmodel.CostSource]bool{}
	for _, v := range open[f.pm1.ID] {
		require.False(t, seen[v.Source], "one open version per source")
		seen[v.Source] = true
		require.Nil(t, v.SupersededAt)
	}

	history, err := repo.CostHistory(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, []uint{synced2.ID, legacy.ID, synced1.ID}, costIDs(history), "newest first")
	require.NotNil(t, history[2].SupersededAt)
	require.Equal(t, "upstream change", history[0].Reason)
	require.Equal(t, priceOf(13), history[0].Price)

	err = repo.CloseCost(ctx, f.pm1.ID, domainmodel.CostSourceManual, nil, "nothing to close")
	require.True(t, errors.Is(err, domainmodel.ErrNoOpenVersion), "got %v", err)
	require.NoError(t, repo.CloseCost(ctx, f.pm1.ID, domainmodel.CostSourceLegacy, nil, "revert"))
	open, err = repo.OpenCosts(ctx, []uint{f.pm1.ID})
	require.NoError(t, err)
	require.Equal(t, []uint{synced2.ID}, costIDs(open[f.pm1.ID]))
}

func TestModelSellPriceAppendClosesOnlySameKeyPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()

	default1, err := repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: priceOf(100)})
	require.NoError(t, err)
	override, err := repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, ProviderModelID: &f.pm2.ID, Price: priceOf(200)})
	require.NoError(t, err)
	default2, err := repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: priceOf(150)})
	require.NoError(t, err)

	open, err := repo.OpenSells(ctx, []uint{f.catalog.ID})
	require.NoError(t, err)
	require.ElementsMatch(t, []uint{default2.ID, override.ID}, sellIDs(open[f.catalog.ID]), "a new default closed only the old default")

	require.NoError(t, repo.CloseSell(ctx, f.catalog.ID, &f.pm2.ID, nil, "inherit the default"))
	err = repo.CloseSell(ctx, f.catalog.ID, &f.pm2.ID, nil, "again")
	require.True(t, errors.Is(err, domainmodel.ErrNoOpenVersion), "got %v", err)
	open, err = repo.OpenSells(ctx, []uint{f.catalog.ID})
	require.NoError(t, err)
	require.Equal(t, []uint{default2.ID}, sellIDs(open[f.catalog.ID]))
	require.Nil(t, open[f.catalog.ID][0].ProviderModelID)

	history, err := repo.SellHistory(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, []uint{default2.ID, override.ID, default1.ID}, sellIDs(history))
}

// An append runs in the caller's transaction: a rollback undoes both the close
// and the insert.
func TestOfferingPriceAppendJoinsCallerTransactionPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()
	first, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceManual})
	require.NoError(t, err)

	boom := errors.New("boom")
	err = f.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		if _, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(20), Source: domainmodel.CostSourceManual}); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)

	open, err := repo.OpenCosts(ctx, []uint{f.pm1.ID})
	require.NoError(t, err)
	require.Equal(t, []uint{first.ID}, costIDs(open[f.pm1.ID]))
}

// A version cannot start before the open version it replaces.
func TestOfferingPriceAppendRefusesEarlierStartPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()
	now := time.Now().UTC()

	cost, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceManual, EffectiveFrom: now})
	require.NoError(t, err)
	_, err = repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(11), Source: domainmodel.CostSourceManual, EffectiveFrom: now.Add(-time.Hour)})
	require.Error(t, err)
	// Another source is another key, so an earlier start is fine there.
	_, err = repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(12), Source: domainmodel.CostSourceLegacy, EffectiveFrom: now.Add(-time.Hour)})
	require.NoError(t, err)
	open, err := repo.OpenCosts(ctx, []uint{f.pm1.ID})
	require.NoError(t, err)
	require.Contains(t, costIDs(open[f.pm1.ID]), cost.ID, "the refused append left the open version open")

	sell, err := repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: priceOf(100), EffectiveFrom: now})
	require.NoError(t, err)
	_, err = repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: priceOf(101), EffectiveFrom: now.Add(-time.Minute)})
	require.Error(t, err)
	_, err = repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: priceOf(102), EffectiveFrom: now})
	require.NoError(t, err, "the same instant is allowed")
	history, err := repo.SellHistory(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Equal(t, sell.ID, history[1].ID)
}

func costIDs(vs []domainmodel.CostVersion) []uint {
	out := make([]uint, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}

func sellIDs(vs []domainmodel.SellPriceVersion) []uint {
	out := make([]uint, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}
