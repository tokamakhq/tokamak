package pricesource_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// TestOfferingsSkipsACachedCandidateTheFreshReadPutsElsewhere: a replica's cached candidate whose
// offering the same read finds gone, linked to another model, or under
// another model key is not this key's candidate any more, so its sibling
// serves; the identity a row is served with is the read's.
func TestOfferingsSkipsACachedCandidateTheFreshReadPutsElsewhere(t *testing.T) {
	link := uint(7)
	cached := func() []*domainmodel.ProviderModel {
		return []*domainmodel.ProviderModel{
			{ID: 1, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-old", Active: true, RoutePosition: intp(1)},
			{ID: 2, ModelCatalogID: uintp(link), ModelPublicID: "acme/x", ProviderOriginalModelID: "x-two", Active: true, RoutePosition: intp(2)},
		}
	}
	here := func(upstream string, pos int) *domainmodel.OfferingIdentity {
		return &domainmodel.OfferingIdentity{Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/x",
			Upstream: upstream, Active: true, ProviderActive: true, RoutePosition: intp(pos)}
	}
	for name, first := range map[string]*domainmodel.OfferingIdentity{
		"gone":                    {},
		"linked to another model": {Found: true, ModelCatalogID: uintp(8), ModelPublicID: "acme/x", Upstream: "x-old", Active: true, ProviderActive: true, RoutePosition: intp(1)},
		"unlinked":                {Found: true, ModelPublicID: "acme/x", Upstream: "x-old", Active: true, ProviderActive: true, RoutePosition: intp(1)},
		"under another key":       {Found: true, ModelCatalogID: uintp(link), ModelPublicID: "acme/y", Upstream: "x-old", Active: true, ProviderActive: true, RoutePosition: intp(1)},
	} {
		t.Run(name, func(t *testing.T) {
			one, two := sold(11, price(100, 200), 12, price(50, 60)), sold(21, price(300, 400), 22, price(70, 80))
			one.Identity, two.Identity = first, here("x-two-new", 2)
			src := pricesource.New(pricesource.Offerings, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})
			got, err := src.Select(context.Background(), cached())
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, uint(2), got.ID, "the sibling serves")
			require.Equal(t, "x-two-new", got.ProviderOriginalModelID, "at the upstream the read returned")
		})
	}

	// The control: the same identity as cached serves offering 1.
	one, two := sold(11, price(100, 200), 12, price(50, 60)), sold(21, price(300, 400), 22, price(70, 80))
	one.Identity, two.Identity = here("x-new", 1), here("x-two", 2)
	src := pricesource.New(pricesource.Offerings, &fakeResolver{resolved: map[uint]offeringprice.Resolved{1: one, 2: two}})
	got, err := src.Select(context.Background(), cached())
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID)
	require.Equal(t, "x-new", got.ProviderOriginalModelID)
}
