package pricesource_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// TestShadowPredictsTheRouteFromTheFreshIdentity:
// shadow's prospective route and hold candidates come from the same fresh
// identity offerings forwards from. A replica's cached row that the read
// finds paused is served by legacy (shadow changes nothing), but shadow
// counts the route as one offerings would serve from its sibling, and the
// paused row is not among the holds.
func TestShadowPredictsTheRouteFromTheFreshIdentity(t *testing.T) {
	link := uint(7)
	paused := time.Now()
	cached := []*domainmodel.ProviderModel{
		{ID: 1, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-one", Active: true, RoutePosition: intp(1), Pricing: price(1, 2)},
		{ID: 2, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-two", Active: true, RoutePosition: intp(2), Pricing: price(5, 6)},
	}
	one, two := sold(11, price(100, 200), 12, price(50, 60)), sold(21, price(300, 400), 22, price(70, 80))
	one.Identity = &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
		Upstream: "x-one-remapped", Active: true, PausedAt: &paused, ProviderActive: true, RoutePosition: intp(1)}
	two.Identity = &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
		Upstream: "x-two", Active: true, ProviderActive: true, RoutePosition: intp(2)}
	src := pricesource.New(pricesource.Shadow, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})

	before := routeDiffers()
	got, err := src.Select(context.Background(), cached)
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID, "legacy still serves the cheaper cached row")
	require.Equal(t, "x-one", got.ProviderOriginalModelID, "at its cached upstream: shadow forwards nothing from the read")
	require.Nil(t, got.PausedAt, "the served row keeps its cached state")
	require.Equal(t, price(1, 2), got.Pricing, "at its legacy price")
	require.Equal(t, before+1, routeDiffers(), "offerings would serve the sibling")
	require.Len(t, got.Offering.Holds, 1)
	require.Equal(t, uint(2), got.Offering.Holds[0].OfferingID, "the paused row is not a hold candidate")
	require.Equal(t, "x-one", cached[0].ProviderOriginalModelID, "the cached rows are not written")
	require.Nil(t, cached[0].PausedAt)

	// The served row itself remapped (still a candidate), its sibling
	// paused: shadow predicts the same offering, holds only it, and the row
	// legacy serves still forwards to its cached upstream.
	one.Identity = &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
		Upstream: "x-one-remapped", Active: true, ProviderActive: true, RoutePosition: intp(1)}
	two.Identity = &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
		Upstream: "x-two", Active: true, PausedAt: &paused, ProviderActive: true, RoutePosition: intp(2)}
	src = pricesource.New(pricesource.Shadow, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})
	got, err = src.Select(context.Background(), cached)
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID)
	require.Equal(t, "x-one", got.ProviderOriginalModelID, "shadow forwards to the cached upstream, never the read's")
	require.Len(t, got.Offering.Holds, 1)
	require.Equal(t, uint(1), got.Offering.Holds[0].OfferingID, "the paused sibling is not a hold candidate")
}

func routeDiffers() float64 {
	return inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultDiffers)
}

// TestOfferingsSkipsAnOfferingDeactivatedWithoutAPause: an offering a fresh read finds active=false with paused_at NULL
// is not a candidate: its sibling serves, and with no sibling nothing does.
func TestOfferingsSkipsAnOfferingDeactivatedWithoutAPause(t *testing.T) {
	link := uint(7)
	cached := func() []*domainmodel.ProviderModel {
		return []*domainmodel.ProviderModel{
			{ID: 1, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-one", Active: true, RoutePosition: intp(1)},
			{ID: 2, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-two", Active: true, RoutePosition: intp(2)},
		}
	}
	identity := func(upstream string, active bool, pos int) *domainmodel.OfferingIdentity {
		return &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
			Upstream: upstream, Active: active, ProviderActive: true, RoutePosition: intp(pos)}
	}
	one, two := sold(11, price(100, 200), 12, price(50, 60)), sold(21, price(300, 400), 22, price(70, 80))
	one.Identity, two.Identity = identity("x-one", false, 1), identity("x-two", true, 2)
	src := pricesource.New(pricesource.Offerings, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})
	got, err := src.Select(context.Background(), cached())
	require.NoError(t, err)
	require.Equal(t, uint(2), got.ID, "the sibling serves")

	two.Identity = identity("x-two", false, 2)
	src = pricesource.New(pricesource.Offerings, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})
	got, err = src.Select(context.Background(), cached())
	require.NoError(t, err)
	require.Nil(t, got, "nothing serves the key")
}
