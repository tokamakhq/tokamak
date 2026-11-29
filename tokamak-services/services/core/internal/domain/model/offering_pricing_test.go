package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func routePos(v int) *int { return &v }

func linePrice(micro MicroUSD) Pricing {
	return Pricing{Lines: []PriceLine{{Unit: Per1KPromptTokens, Amount: micro}, {Unit: Per1KCompletionTokens, Amount: micro}}}
}

// TestRouteOrderSelect pins the rule: the admins' order picks the
// offering, a missing position comes after every number, and ties fall back
// to the legacy selection in the candidates' own (id) order.
func TestRouteOrderSelect(t *testing.T) {
	require.Nil(t, RouteOrderSelect(nil))
	require.Nil(t, RouteOrderSelect([]*ProviderModel{nil}))

	first := &ProviderModel{ID: 1, Pricing: linePrice(9000), RoutePosition: routePos(1)}
	cheap := &ProviderModel{ID: 2, Pricing: linePrice(1000), RoutePosition: routePos(2)}
	unordered := &ProviderModel{ID: 3, Pricing: linePrice(10)}
	require.Equal(t, first, RouteOrderSelect([]*ProviderModel{cheap, unordered, first}),
		"the lowest position wins over a cheaper line")
	require.Equal(t, cheap, RouteOrderSelect([]*ProviderModel{cheap, unordered}),
		"an offering with no position comes after every positioned one")

	tieA := &ProviderModel{ID: 4, Pricing: linePrice(5000), RoutePosition: routePos(1)}
	tieB := &ProviderModel{ID: 5, Pricing: linePrice(4000), RoutePosition: routePos(1)}
	require.Equal(t, tieB, RouteOrderSelect([]*ProviderModel{tieA, tieB, cheap}),
		"equal positions keep the legacy tie-break (cheapest line)")

	noneA := &ProviderModel{ID: 6, Pricing: linePrice(5000)}
	noneB := &ProviderModel{ID: 7, Pricing: linePrice(3000)}
	require.Equal(t, LegacySelect([]*ProviderModel{noneA, noneB}), RouteOrderSelect([]*ProviderModel{noneA, noneB}),
		"a key nobody ordered keeps exactly its legacy choice")

	sameA := &ProviderModel{ID: 8, Pricing: linePrice(5000)}
	sameB := &ProviderModel{ID: 9, Pricing: linePrice(5000)}
	require.Equal(t, sameA, RouteOrderSelect([]*ProviderModel{sameA, sameB}), "full ties keep id order")
	require.Equal(t, sameA, RouteOrderSelect([]*ProviderModel{sameB, sameA}), "whatever the input order: the legacy order, then id")
}
