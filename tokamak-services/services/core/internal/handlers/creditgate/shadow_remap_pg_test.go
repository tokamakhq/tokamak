package creditgate_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// TestShadowSameOfferingRemapPostgres, end to end
// from the repository read to the observation: a warm shadow replica has
// cached offering 1 (upstream x-one, sell v1, cost v1). Another replica
// then remaps that same offering to x-one-v2 AND publishes a new sell and
// cost version in ONE committed transaction. The warm replica's next
// request still forwards to its cached x-one; the price read finds the
// replacement's versions. The hold is compared at the fresh route (the
// new sell price), and the settlement is counted unavailable, never rated
// at the replacement's sell version.
func TestShadowSameOfferingRemapPostgres(t *testing.T) {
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
	offering := &domainmodel.ProviderModel{
		PublicID: "pmdl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], ProviderID: providerID,
		Kind: domainmodel.ProviderAnthropic, ModelCatalogID: &catalog.ID, ModelPublicID: catalog.PublicID,
		ModelDisplayName: "Shadowed", ProviderOriginalModelID: "x-one", Pricing: sellPricing(3000, 15000), Active: true,
		TokenLimits: &domainmodel.TokenLimits{MaxCompletionTokens: 8192, ContextLength: 200000},
	}
	require.NoError(t, models.Create(ctx, offering))
	require.NoError(t, models.SetRoutePositions(ctx, map[uint]*int{offering.ID: intPtr(1)}))
	v1, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: catalog.ID, Price: sellPricing(3000, 15000), Reason: "v1"})
	require.NoError(t, err)
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: offering.ID, Price: sellPricing(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "v1"})
	require.NoError(t, err)

	// The warm replica: its resolution cache, read before the remap.
	cached, err := domainmodel.NewProviderModelService(models, catalogs).FindActiveByModelKey(ctx, catalog.PublicID)
	require.NoError(t, err)
	require.Len(t, cached, 1)
	warmReplica := pricesource.New(pricesource.Shadow, offeringprice.NewResolver(prices))
	warm, err := warmReplica.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, v1.ID, *warm.Offering.SellVersionID)
	require.False(t, warm.Offering.ProducerChanged, "unchanged: the producer's own versions")

	// Another replica: remap and reprice in ONE committed transaction.
	var v2 domainmodel.SellPriceVersion
	var cost2 domainmodel.CostVersion
	require.NoError(t, txdb.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := models.SetUpstreamModelID(ctx, offering.ID, "x-one-v2"); err != nil {
			return err
		}
		var err error
		if v2, err = prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: catalog.ID, Price: sellPricing(12000, 60000), Reason: "v2"}); err != nil {
			return err
		}
		cost2, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: offering.ID, Price: sellPricing(8000, 40000), Source: domainmodel.CostSourceManual, Reason: "v2"})
		return err
	}))

	served, err := warmReplica.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, offering.ID, served.ID)
	require.Equal(t, "x-one", served.ProviderOriginalModelID, "legacy forwards to the cached upstream")
	require.Equal(t, v2.ID, *served.Offering.SellVersionID, "the read found the replacement's sell version")
	require.Equal(t, cost2.ID, *served.Offering.CostVersionID, "and its cost version")
	require.True(t, served.Offering.ProducerChanged, "those are not the producer's versions")
	require.NotNil(t, served.Offering.Route, "the prospective hold is at the fresh route")
	require.Equal(t, offering.ID, served.Offering.Route.OfferingID)
	require.Equal(t, sellPricing(12000, 60000), served.Offering.Route.Sell)

	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	gate := settlingGate(t, r, newSettleStubs())
	hold := inferencemetrics.PriceStageHold
	holdDiffers := inferencemetrics.PriceShadowCount(hold, inferencemetrics.PriceResultDiffers)
	holdDiff := inferencemetrics.PriceShadowDiffUSD(hold)
	ticket := shadowAdmit(t, gate, creditgate.OfferingPricesOf(served))
	require.Equal(t, holdDiffers+1, inferencemetrics.PriceShadowCount(hold, inferencemetrics.PriceResultDiffers),
		"the hold is compared at the prospective route")
	gotHold := inferencemetrics.PriceShadowDiffUSD(hold) - holdDiff
	holdDiff = inferencemetrics.PriceShadowDiffUSD(hold)
	shadowAdmit(t, gate, &creditgate.OfferingPrices{Catalog: sellCatalog(12000, 60000), Holds: []pricing.Catalog{sellCatalog(12000, 60000)}})
	require.InDelta(t, inferencemetrics.PriceShadowDiffUSD(hold)-holdDiff, gotHold, 1e-12, "at the published v2 sell price")

	settle := inferencemetrics.PriceStageSettle
	unavailable := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultUnavailable)
	differs := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultDiffers)
	match := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultMatch)
	_, err = gate.Settle(ctx, ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultUnavailable))
	require.Equal(t, differs, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultDiffers), "never rated at v2")
	require.Equal(t, match, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultMatch))
}

func intPtr(v int) *int { return &v }
