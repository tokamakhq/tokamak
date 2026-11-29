package passthrough

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/inference"
)

// TestShadowForwardOfASameOfferingRemapCostsUnavailablePostgres: the cost half, end to end from the repository read to
// the observation: a warm shadow replica has cached offering 1 (upstream
// x-one, cost v1). Another replica then remaps that same offering to
// x-one-v2 AND publishes a new sell and cost version in ONE committed
// transaction. The warm replica's next forward still goes to x-one at the
// legacy price, which is the cost written; the cost comparison is counted
// unavailable, never rated at the replacement's cost version.
func TestShadowForwardOfASameOfferingRemapCostsUnavailablePostgres(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	ctx := context.Background()
	schema := "shadow_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, closeErr := db.DB(); closeErr == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	txdb := transaction.NewDatabase(db)
	models := modelrepo.NewProviderModelGormRepository(txdb)
	catalogs := modelrepo.NewModelCatalogGormRepository(txdb)
	prices := modelrepo.NewOfferingPriceRepository(txdb)

	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_shadow', 'anthropic', 'Shadow', true) RETURNING id`).Scan(&providerID).Error)
	catalog := &domainmodel.ModelCatalog{PublicID: "acme/shadowed", ModelDisplayName: "Shadowed"}
	require.NoError(t, catalogs.Create(ctx, catalog))
	require.NoError(t, db.Exec(`UPDATE model_catalogs SET active = true, lifecycle = 'live' WHERE id = ?`, catalog.ID).Error)
	legacy := tokenPrice(1000, 1000)
	offering := &domainmodel.ProviderModel{
		PublicID: "pmdl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], ProviderID: providerID,
		Kind: domainmodel.ProviderAnthropic, ModelCatalogID: &catalog.ID, ModelPublicID: catalog.PublicID,
		ModelDisplayName: "Shadowed", ProviderOriginalModelID: "x-one", Pricing: legacy, Active: true,
	}
	require.NoError(t, models.Create(ctx, offering))
	one := 1
	require.NoError(t, models.SetRoutePositions(ctx, map[uint]*int{offering.ID: &one}))
	_, err = prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: catalog.ID, Price: tokenPrice(3000, 15000), Reason: "v1"})
	require.NoError(t, err)
	cost1, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: offering.ID, Price: tokenPrice(1000, 1000), Source: domainmodel.CostSourceManual, Reason: "v1"})
	require.NoError(t, err)

	// The warm replica: its resolution cache, read before the remap.
	cached, err := domainmodel.NewProviderModelService(models, catalogs).FindActiveByModelKey(ctx, catalog.PublicID)
	require.NoError(t, err)
	require.Len(t, cached, 1)
	warmReplica := pricesource.New(pricesource.Shadow, offeringprice.NewResolver(prices))
	warm, err := warmReplica.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, cost1.ID, *warm.Offering.CostVersionID)
	require.False(t, warm.Offering.ProducerChanged)

	// Another replica: remap and reprice in ONE committed transaction.
	var cost2 domainmodel.CostVersion
	require.NoError(t, txdb.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := models.SetUpstreamModelID(ctx, offering.ID, "x-one-v2"); err != nil {
			return err
		}
		if _, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: catalog.ID, Price: tokenPrice(12000, 60000), Reason: "v2"}); err != nil {
			return err
		}
		var err error
		cost2, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: offering.ID, Price: tokenPrice(8000, 40000), Source: domainmodel.CostSourceManual, Reason: "v2"})
		return err
	}))

	served, err := warmReplica.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, "x-one", served.ProviderOriginalModelID, "legacy forwards to the cached upstream")
	require.Equal(t, cost2.ID, *served.Offering.CostVersionID, "the read found the replacement's cost version")

	stage := inferencemetrics.PriceStageCost
	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	match := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch)
	_, row := forwardAndRecord(t, Admission{ModelKey: catalog.PublicID, ProviderModel: served},
		&inference.PassthroughUsage{Found: true, PromptTokens: 1000, CompletionTokens: 1000})
	require.Equal(t, "0.002", row.ProviderCostUSD.String(), "the legacy cost is written")
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable))
	require.Equal(t, differs, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers), "never rated at the v2 cost version")
	require.Equal(t, match, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch))
}
