package runtime

import (
	"context"
	"sync/atomic"
	"testing"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

// countingPrices serves no versions and counts the reads. The embedded
// interface panics on any other method, which the resolver never calls.
type countingPrices struct {
	model.OfferingPriceRepository
	reads atomic.Int64
}

func (c *countingPrices) OpenSells(context.Context, []uint) (map[uint][]model.SellPriceVersion, error) {
	c.reads.Add(1)
	return map[uint][]model.SellPriceVersion{}, nil
}

func (c *countingPrices) OpenCosts(context.Context, []uint) (map[uint][]model.CostVersion, error) {
	c.reads.Add(1)
	return map[uint][]model.CostVersion{}, nil
}

// The offering price resolver keeps no cache: every
// resolve reads the store, so no price write, on this replica or another,
// needs an invalidation to reach the next request.
func TestPriceResolverReadsTheStoreOnEveryResolve(t *testing.T) {
	prices := &countingPrices{}
	resolver := offeringprice.NewResolver(prices)
	catalogID := uint(3)
	pm := &model.ProviderModel{ID: 7, ModelCatalogID: &catalogID}
	ctx := context.Background()

	if _, err := resolver.Resolve(ctx, pm); err != nil {
		t.Fatal(err)
	}
	first := prices.reads.Load()
	if _, err := resolver.Resolve(ctx, pm); err != nil {
		t.Fatal(err)
	}
	if got := prices.reads.Load(); got != 2*first {
		t.Fatalf("the second resolve made %d reads in all, want %d: something cached the first", got, 2*first)
	}
}
