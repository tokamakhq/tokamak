package pricesource_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/domain/routingcost"
)

func price(micro ...int64) domainmodel.Pricing {
	units := []domainmodel.PriceUnit{domainmodel.Per1KPromptTokens, domainmodel.Per1KCompletionTokens}
	p := domainmodel.Pricing{}
	for i, m := range micro {
		p.Lines = append(p.Lines, domainmodel.PriceLine{Unit: units[i], Amount: domainmodel.MicroUSD(m), Currency: "USD"})
	}
	return p
}

func uintp(v uint) *uint { return &v }
func intp(v int) *int    { return &v }

type fakeResolver struct {
	resolved map[uint]offeringprice.Resolved
	err      error
	calls    int
}

func (f *fakeResolver) ResolveMany(_ context.Context, rows []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := map[uint]offeringprice.Resolved{}
	for _, pm := range rows {
		out[pm.ID] = f.resolved[pm.ID]
	}
	return out, nil
}

func sold(sellVersion uint, sell domainmodel.Pricing, costVersion uint, cost domainmodel.Pricing) offeringprice.Resolved {
	return offeringprice.Resolved{Sell: sell, SellPriced: true, SellVersionID: uintp(sellVersion),
		Cost: cost, CostPriced: true, CostVersionID: uintp(costVersion), CostSource: domainmodel.CostSourceLegacy}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]pricesource.Mode{
		"": pricesource.Legacy, "legacy": pricesource.Legacy, " Shadow ": pricesource.Shadow, "OFFERINGS": pricesource.Offerings,
	} {
		got, ok := pricesource.ParseMode(in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	got, ok := pricesource.ParseMode("offering")
	require.False(t, ok, "an unknown value is reported")
	require.Equal(t, pricesource.Legacy, got, "and runs as legacy: money never moves to a source nobody chose")
}

func TestANilOrResolverlessSourceIsLegacy(t *testing.T) {
	var s *pricesource.Source
	require.Equal(t, pricesource.Legacy, s.Mode())
	require.False(t, s.Authoritative())
	require.Equal(t, pricesource.Legacy, pricesource.New(pricesource.Offerings, nil).Mode())
	pricesource.Install(nil)
	require.Nil(t, pricesource.Current())
	require.Equal(t, pricesource.Legacy, pricesource.Current().Mode())
}

// TestOverlayNeverWritesTheSharedRows: the resolution cache shares rows
// across requests, so the overlay works on copies.
func TestOverlayNeverWritesTheSharedRows(t *testing.T) {
	legacy := price(1000, 2000)
	rows := []*domainmodel.ProviderModel{{ID: 1, Pricing: legacy}, {ID: 2, Pricing: legacy}}
	resolved := map[uint]offeringprice.Resolved{1: sold(7, price(3000, 15000), 9, price(2500, 12000))}

	out := pricesource.Overlay(rows, resolved, true)
	require.Len(t, out, 2)
	require.Equal(t, legacy, rows[0].Pricing, "the original row is untouched")
	require.Nil(t, rows[0].Offering)
	require.Equal(t, price(3000, 15000), out[0].Pricing, "authoritative: the copy is priced at its sell price")
	require.Equal(t, legacy, out[0].Offering.Legacy)
	require.Equal(t, uint(7), *out[0].Offering.SellVersionID)
	require.Equal(t, uint(9), *out[0].Offering.CostVersionID)
	require.Empty(t, out[1].Pricing.Lines, "an offering with no sell price is unpriced, never its legacy price")

	shadow := pricesource.Overlay(rows, resolved, false)
	require.Equal(t, legacy, shadow[0].Pricing, "shadow keeps the legacy price on the row")
	require.False(t, shadow[0].Offering.Authoritative)
	require.Equal(t, price(3000, 15000), shadow[0].Offering.Sell)
}

func TestLegacySelectsAsRoutingAlwaysDid(t *testing.T) {
	res := &fakeResolver{}
	s := pricesource.New(pricesource.Legacy, res)
	rows := []*domainmodel.ProviderModel{{ID: 1, Pricing: price(5000, 5000), RoutePosition: intp(1)}, {ID: 2, Pricing: price(1000, 1000), RoutePosition: intp(2)}}
	got, err := s.Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, uint(2), got.ID, "the cheapest line wins; positions are ignored")
	require.Nil(t, got.Offering)
	require.Zero(t, res.calls, "legacy reads no offering price")
}

// TestOfferingsRoutesByTheAdminsOrderAndPricesTheWinner is decision 3 of
// The admins' order, not the cheapest line, picks the offering, and
// the winner carries its sell price, its versions and the sell prices the
// hold must cover.
func TestOfferingsRoutesByTheAdminsOrderAndPricesTheWinner(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		1: sold(11, price(5000, 5000), 21, price(4000, 4000)),
		2: sold(12, price(1000, 1000), 22, price(900, 900)),
		3: {}, // unpriced: no hold entry
	}}
	s := pricesource.New(pricesource.Offerings, res)
	rows := []*domainmodel.ProviderModel{
		{ID: 1, Pricing: price(5000, 5000), RoutePosition: intp(1)},
		{ID: 2, Pricing: price(1000, 1000), RoutePosition: intp(2)},
		{ID: 3, RoutePosition: intp(3)},
	}
	ctx := routingcost.WithRequest(context.Background(), []byte(`{}`))
	got, err := s.Select(ctx, rows)
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID, "position 1 serves although position 2 is cheaper")
	require.Equal(t, price(5000, 5000), got.Pricing)
	require.True(t, got.Offering.Authoritative)
	require.Equal(t, uint(11), *got.Offering.SellVersionID)
	require.Equal(t, []domainmodel.OfferingHold{
		{OfferingID: 1, Sell: price(5000, 5000), SellPriced: true},
		{OfferingID: 2, Sell: price(1000, 1000), SellPriced: true},
	}, got.Offering.Holds, "every candidate, with its own price; the unpriced one is no candidate (D-6a1)")
	d := routingcost.FromContext(ctx)
	require.Equal(t, uint(1), d.Chosen)
	require.Equal(t, "route_order", d.Reason)
	require.Nil(t, rows[0].Offering, "the shared candidates are untouched")
}

func TestOfferingsRefusesARequestItCannotPrice(t *testing.T) {
	s := pricesource.New(pricesource.Offerings, &fakeResolver{err: errors.New("db down")})
	got, err := s.Select(context.Background(), []*domainmodel.ProviderModel{{ID: 1}})
	require.Error(t, err)
	require.Nil(t, got)
}

// TestShadowServesTheLegacyPickAndCountsTheRouteOrders: shadow changes
// nothing a request is served or charged at.
func TestShadowServesTheLegacyPickAndCountsTheRouteOrders(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		1: sold(11, price(9000, 9000), 21, price(4000, 4000)),
		2: sold(12, price(1000, 1000), 22, price(900, 900)),
	}}
	s := pricesource.New(pricesource.Shadow, res)
	stage := inferencemetrics.PriceStageRoute
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	rows := []*domainmodel.ProviderModel{
		{ID: 1, Pricing: price(5000, 5000), RoutePosition: intp(1)},
		{ID: 2, Pricing: price(1000, 1000), RoutePosition: intp(2)},
	}
	got, err := s.Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, uint(2), got.ID, "the legacy cheapest line serves")
	require.Equal(t, price(1000, 1000), got.Pricing, "at its legacy price")
	require.False(t, got.Offering.Authoritative)
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers),
		"the route order would have served offering 1")

	match := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch)
	rows[1].RoutePosition = intp(0)
	_, err = s.Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, match+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch))
}

func TestShadowFallsBackToLegacyWhenTheOfferingPricesCannotBeRead(t *testing.T) {
	s := pricesource.New(pricesource.Shadow, &fakeResolver{err: errors.New("db down")})
	errs := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultError)
	got, err := s.Select(context.Background(), []*domainmodel.ProviderModel{{ID: 1, Pricing: price(1, 1)}})
	require.NoError(t, err, "shadow never fails a request")
	require.Equal(t, uint(1), got.ID)
	require.Nil(t, got.Offering)
	require.Equal(t, errs+1, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultError))
}

// TestTiedOrMissingPositionsKeepTheLegacyWinner:
// where the admins' order does not decide (equal positions, or none), the
// offering legacy routing picks keeps serving, judged at the LEGACY prices
// even though PRICE_SOURCE=offerings has repriced every row at its sell
// price, and whatever order the candidates come in. The versioned prices
// here rank the rows the other way round, so a tie broken at them would
// move the traffic.
func TestTiedOrMissingPositionsKeepTheLegacyWinner(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		// Legacy: 1 is dearer than 2. Versioned: 1 is cheaper than 2.
		1: sold(11, price(500, 500), 21, price(400, 400)),
		2: sold(12, price(9000, 9000), 22, price(800, 800)),
	}}
	for name, positions := range map[string][2]*int{
		"equal positions":   {intp(1), intp(1)},
		"missing positions": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			rows := []*domainmodel.ProviderModel{
				{ID: 1, Pricing: price(5000, 5000), RoutePosition: positions[0]},
				{ID: 2, Pricing: price(1000, 1000), RoutePosition: positions[1]},
			}
			legacy, err := pricesource.New(pricesource.Legacy, res).Select(context.Background(), rows)
			require.NoError(t, err)
			require.Equal(t, uint(2), legacy.ID, "legacy routes to the cheaper legacy line")

			for _, order := range [][]*domainmodel.ProviderModel{rows, {rows[1], rows[0]}} {
				got, err := pricesource.New(pricesource.Offerings, res).Select(context.Background(), order)
				require.NoError(t, err)
				require.Equal(t, legacy.ID, got.ID, "offerings keeps the legacy winner, in any input order")
				require.Equal(t, price(9000, 9000), got.Pricing, "and charges its sell price")
			}

			match := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultMatch)
			shadow, err := pricesource.New(pricesource.Shadow, res).Select(context.Background(), rows)
			require.NoError(t, err)
			require.Equal(t, legacy.ID, shadow.ID)
			require.Equal(t, match+1, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultMatch),
				"shadow runs the same prospective selector, so it predicts no route change")
		})
	}
}

// TestShadowAndOfferingsPredictTheSameRoute: for every position layout,
// shadow counts a route change exactly when offerings serves a different
// offering than legacy (the same prospective selector).
func TestShadowAndOfferingsPredictTheSameRoute(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		1: sold(11, price(500, 500), 21, price(400, 400)),
		2: sold(12, price(9000, 9000), 22, price(800, 800)),
		3: sold(13, price(700, 700), 23, price(600, 600)),
	}}
	layouts := [][3]*int{
		{intp(1), intp(1), intp(1)}, {nil, nil, nil}, {intp(2), intp(1), nil}, {nil, intp(3), intp(3)}, {intp(1), nil, intp(1)},
	}
	for _, pos := range layouts {
		rows := []*domainmodel.ProviderModel{
			{ID: 1, Pricing: price(5000, 5000), RoutePosition: pos[0]},
			{ID: 2, Pricing: price(1000, 1000), RoutePosition: pos[1]},
			{ID: 3, Pricing: price(3000, 3000), RoutePosition: pos[2]},
		}
		legacy, err := pricesource.New(pricesource.Legacy, res).Select(context.Background(), rows)
		require.NoError(t, err)
		offered, err := pricesource.New(pricesource.Offerings, res).Select(context.Background(), rows)
		require.NoError(t, err)
		differs := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultDiffers)
		_, err = pricesource.New(pricesource.Shadow, res).Select(context.Background(), rows)
		require.NoError(t, err)
		predicted := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultDiffers) - differs
		want := 0.0
		if offered.ID != legacy.ID {
			want = 1
		}
		require.Equal(t, want, predicted, "layout %v: offerings serves %d, legacy %d", pos, offered.ID, legacy.ID)
	}
}

// ── D-6a1: under offerings an unpriced offering is not a routing candidate ──

// TestOfferingsSkipsAnUnpricedOfferingAndItsPricedSiblingServes: the
// offering the admins ordered first has no cost version (or a sell price
// that does not bill its dialect), so it is skipped, counted, and the next
// priced offering serves at its own price; the hold covers only priced
// candidates.
func TestOfferingsSkipsAnUnpricedOfferingAndItsPricedSiblingServes(t *testing.T) {
	promptOnly := price(5000)
	for name, first := range map[string]offeringprice.Resolved{
		"no cost version":          {Sell: price(5000, 5000), SellPriced: true, SellVersionID: uintp(11)},
		"no sell version":          {Cost: price(1, 1), CostPriced: true, CostVersionID: uintp(21)},
		"sell misses a text unit":  {Sell: promptOnly, SellPriced: true, SellVersionID: uintp(11), Cost: price(1, 1), CostPriced: true, CostVersionID: uintp(21)},
		"no versions at all (new)": {},
	} {
		t.Run(name, func(t *testing.T) {
			res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
				1: first,
				2: sold(12, price(1000, 1000), 22, price(900, 900)),
			}}
			rows := []*domainmodel.ProviderModel{
				{ID: 1, Pricing: price(5000, 5000), RoutePosition: intp(1)},
				{ID: 2, Pricing: price(1000, 1000), RoutePosition: intp(2)},
			}
			skipped := inferencemetrics.PriceUnpricedCandidates("offerings")
			got, err := pricesource.New(pricesource.Offerings, res).Select(context.Background(), rows)
			require.NoError(t, err)
			require.Equal(t, uint(2), got.ID, "the unpriced first position is skipped")
			require.Equal(t, price(1000, 1000), got.Pricing)
			require.Equal(t, []domainmodel.OfferingHold{{OfferingID: 2, Sell: price(1000, 1000), SellPriced: true}}, got.Offering.Holds)
			require.Equal(t, skipped+1, inferencemetrics.PriceUnpricedCandidates("offerings"))
		})
	}
}

// TestOfferingsWithNoPricedOfferingServesTheKeyUnpriced: a key none of
// whose offerings is priced is served as an unpriced model is: the route
// order's pick with no sell price and no hold, which admission refuses for
// a charged request (the standard unpriced refusal).
func TestOfferingsWithNoPricedOfferingServesTheKeyUnpriced(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		1: {Sell: price(5000, 5000), SellPriced: true, SellVersionID: uintp(11)},
	}}
	rows := []*domainmodel.ProviderModel{{ID: 1, Pricing: price(5000, 5000), RoutePosition: intp(1)}}
	got, err := pricesource.New(pricesource.Offerings, res).Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID)
	require.Empty(t, got.Pricing.Lines, "no sell price: admission's unpriced refusal")
	require.False(t, got.Offering.SellPriced)
	require.Nil(t, got.Offering.SellVersionID)
	require.Empty(t, got.Offering.Holds)
}

// TestShadowPredictsTheSkip: shadow serves the legacy pick but counts the
// route change offerings would make around an unpriced offering, and marks
// the legacy winner's offering side unpriced when offerings would not
// route to it.
func TestShadowPredictsTheSkip(t *testing.T) {
	res := &fakeResolver{resolved: map[uint]offeringprice.Resolved{
		1: {Sell: price(1000, 1000), SellPriced: true, SellVersionID: uintp(11)},
		2: sold(12, price(5000, 5000), 22, price(900, 900)),
	}}
	rows := []*domainmodel.ProviderModel{
		{ID: 1, Pricing: price(1000, 1000), RoutePosition: intp(1)},
		{ID: 2, Pricing: price(5000, 5000), RoutePosition: intp(2)},
	}
	differs := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultDiffers)
	skipped := inferencemetrics.PriceUnpricedCandidates("shadow")
	got, err := pricesource.New(pricesource.Shadow, res).Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, uint(1), got.ID, "legacy serves")
	require.Equal(t, price(1000, 1000), got.Pricing, "at its legacy price")
	require.False(t, got.Offering.SellPriced, "its offering side is unpriced: offerings would not route to it")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultDiffers))
	require.Equal(t, skipped+1, inferencemetrics.PriceUnpricedCandidates("shadow"))

	offered, err := pricesource.New(pricesource.Offerings, res).Select(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, uint(2), offered.ID, "what shadow predicted")
}
