package pricing

import (
	"context"
	"errors"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

// TestRowOverlayRepricesTheCatalogAndTheEstimate: with PRICE_SOURCE=offerings
// the admission catalog (LookupCatalog) and the analytics estimate
// (LookupWithBasis) read the rows' sell prices through the overlay, not
// provider_models.pricing.
func TestRowOverlayRepricesTheCatalogAndTheEstimate(t *testing.T) {
	stub := &stubLookup{rows: map[string][]*domainmodel.ProviderModel{
		"m": {activeRow("m", line(domainmodel.Per1KPromptTokens, 1000), line(domainmodel.Per1KCompletionTokens, 2000))},
	}}
	src := NewDBSource(stub, 0)
	cat, ok, err := src.LookupCatalog("m")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1000, promptOf(cat), "no overlay: the legacy price")

	sell := domainmodel.Pricing{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000), line(domainmodel.Per1KCompletionTokens, 15000)}}
	src.SetRowOverlay(func(_ context.Context, rows []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
		out := make([]*domainmodel.ProviderModel, 0, len(rows))
		for _, pm := range rows {
			cp := *pm
			cp.Pricing = sell
			out = append(out, &cp)
		}
		return out, nil
	})
	cat, ok, err = src.LookupCatalog("m")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 3000, promptOf(cat), "setting the overlay drops the cached legacy catalog")
	rate, found, basis := src.LookupWithBasis("m")
	require.True(t, found)
	require.Equal(t, "catalog_estimate", basis)
	require.True(t, rate.PromptPrice.Equal(decimal.RequireFromString("0.000003")), rate.PromptPrice.String())

	src.SetRowOverlay(func(context.Context, []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
		return nil, errors.New("versions unreadable")
	})
	_, _, err = src.LookupCatalog("m")
	require.Error(t, err, "an overlay that cannot read the versions is a read failure (503), never an unpriced 422")

	src.SetRowOverlay(nil)
	cat, _, err = src.LookupCatalog("m")
	require.NoError(t, err)
	require.EqualValues(t, 1000, promptOf(cat), "removing the overlay restores the legacy price")
}

func promptOf(c Catalog) domainmodel.MicroUSD {
	for _, l := range c.Lines {
		if l.Unit == domainmodel.Per1KPromptTokens {
			return l.Amount
		}
	}
	return -1
}
