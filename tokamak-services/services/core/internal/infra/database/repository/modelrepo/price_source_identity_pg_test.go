package modelrepo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// TestPeerReplicaForwardsTheRemappedUpstreamAtTheNewPricePostgres: two core replicas share one database. The peer below is
// a warm replica whose resolution cache holds the model key's candidates as
// read before another replica remapped an offering's upstream id and
// published a new sell version. Under PRICE_SOURCE=offerings the peer's
// next request reads the candidates' prices AND identity in one statement,
// so it forwards to the replacement upstream at the new sell version: never
// the old upstream at the new price. A reorder, a pause and an inactive
// provider written by the other replica are followed the same way, and the
// cached rows themselves are never written.
func TestPeerReplicaForwardsTheRemappedUpstreamAtTheNewPricePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.db.Exec(`UPDATE providers SET active = true WHERE id IN (?, ?)`, f.pm1.ProviderID, f.pm2.ProviderID).Error)
	require.NoError(t, f.db.Exec(`UPDATE model_catalogs SET active = true, lifecycle = 'live' WHERE id = ?`, f.catalog.ID).Error)
	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(1), f.pm2.ID: intPtr(2)}))

	prices := NewOfferingPriceRepository(f.tx)
	v1, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(3000, 15000), Reason: "v1"})
	require.NoError(t, err)
	cost1, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "cost"})
	require.NoError(t, err)
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm2.ID, Price: textPrice(2500, 11000), Source: domainmodel.CostSourceManual, Reason: "cost"})
	require.NoError(t, err)

	// The peer's resolution cache: the candidates as read before the writes.
	service := domainmodel.NewProviderModelService(f.models, f.catalogs)
	cached, err := service.FindActiveByModelKey(ctx, f.catalog.PublicID)
	require.NoError(t, err)
	require.Len(t, cached, 2)
	peer := pricesource.New(pricesource.Offerings, offeringprice.NewResolver(prices))

	warm, err := peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, f.pm1.ID, warm.ID)
	require.Equal(t, "offered", warm.ProviderOriginalModelID)
	require.Equal(t, v1.ID, *warm.Offering.SellVersionID)

	// The other replica remaps offering 1 and reprices the model.
	require.NoError(t, f.models.SetUpstreamModelID(ctx, f.pm1.ID, "replacement"))
	v2, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(5000, 25000), Reason: "v2"})
	require.NoError(t, err)

	got, err := peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, f.pm1.ID, got.ID)
	require.Equal(t, "replacement", got.ProviderOriginalModelID, "forwarded to the upstream read with the price")
	require.Equal(t, v2.ID, *got.Offering.SellVersionID, "charged at the new sell version")
	require.Equal(t, textPrice(5000, 25000), got.Pricing)
	require.Equal(t, cost1.ID, *got.Offering.CostVersionID)
	for _, pm := range cached {
		require.Equal(t, "offered", pm.ProviderOriginalModelID, "the cached rows are not written")
	}

	// A reorder on the other replica: offering 2 is now first.
	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(2), f.pm2.ID: intPtr(1)}))
	got, err = peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, f.pm2.ID, got.ID, "the route position read with the price")

	// A pause of offering 2: offering 1 serves, at the replacement upstream.
	require.NoError(t, f.models.Pause(ctx, f.pm2.ID, domainmodel.PausedReasonAdmin, time.Now().UTC()))
	got, err = peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, f.pm1.ID, got.ID, "a paused offering is not a candidate")
	require.Equal(t, "replacement", got.ProviderOriginalModelID)

	// Offering 1's provider deactivated: nothing serves the key.
	require.NoError(t, f.db.Exec(`UPDATE providers SET active = false WHERE id = ?`, f.pm1.ProviderID).Error)
	got, err = peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Nil(t, got, "an offering on an inactive provider is not a candidate")
}

// TestPeerReplicaSkipsAnOfferingDeactivatedWithoutAPausePostgres: another replica sets an offering active = false and
// leaves paused_at NULL. The warm peer, whose cache still holds the row as
// active, routes its next request to the sibling, and refuses (nothing
// serves) once the sibling is deactivated the same way.
func TestPeerReplicaSkipsAnOfferingDeactivatedWithoutAPausePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.db.Exec(`UPDATE providers SET active = true WHERE id IN (?, ?)`, f.pm1.ProviderID, f.pm2.ProviderID).Error)
	require.NoError(t, f.db.Exec(`UPDATE model_catalogs SET active = true, lifecycle = 'live' WHERE id = ?`, f.catalog.ID).Error)
	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(1), f.pm2.ID: intPtr(2)}))
	prices := NewOfferingPriceRepository(f.tx)
	_, err := prices.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, Price: textPrice(3000, 15000), Reason: "v1"})
	require.NoError(t, err)
	for _, id := range []uint{f.pm1.ID, f.pm2.ID} {
		_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: id, Price: textPrice(2000, 10000), Source: domainmodel.CostSourceManual, Reason: "cost"})
		require.NoError(t, err)
	}
	service := domainmodel.NewProviderModelService(f.models, f.catalogs)
	cached, err := service.FindActiveByModelKey(ctx, f.catalog.PublicID)
	require.NoError(t, err)
	require.Len(t, cached, 2)
	peer := pricesource.New(pricesource.Offerings, offeringprice.NewResolver(prices))
	warm, err := peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Equal(t, f.pm1.ID, warm.ID)

	deactivate := func(id uint) {
		require.NoError(t, f.db.Exec(`UPDATE provider_models SET active = false, paused_at = NULL WHERE id = ?`, id).Error)
	}
	deactivate(f.pm1.ID)
	got, err := peer.Select(ctx, cached)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, f.pm2.ID, got.ID, "the sibling serves")
	require.True(t, cached[0].Active, "the cached row is not written")

	deactivate(f.pm2.ID)
	got, err = peer.Select(ctx, cached)
	require.NoError(t, err)
	require.Nil(t, got, "nothing serves the key")
}
