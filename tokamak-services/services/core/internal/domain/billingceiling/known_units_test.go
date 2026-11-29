package billingceiling_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// The catalog checks (domainmodel.PricesRequiredUnits) and the ceiling read
// one set of priceable units: a text price that carries the required rates
// and one unit this build cannot price is unboundable here and not billable
// there, and the same price without that unit is both.
func TestCeiling_AgreesWithTheCatalogChecksOnUnknownUnits(t *testing.T) {
	required := []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000), line(domainmodel.Per1KCompletionTokens, 15000)}
	for name, tc := range map[string]struct {
		lines []domainmodel.PriceLine
		want  bool
	}{
		"required units":                    {required, true},
		"required units and an unknown one": {append(append([]domainmodel.PriceLine{}, required...), line("per_1k_future_tokens", 1)), false},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: tokenCatalog(tc.lines...),
			Units:   billingceiling.Units{InputTokens: 100, Requests: 1},
			Config:  noSafety(),
		})
		require.Equal(t, tc.want, q.Boundable(), "%s: ceiling boundable (%s)", name, q.Problem)
		require.Equal(t, tc.want, domainmodel.PricesRequiredUnits(domainmodel.ServedText, domainmodel.Pricing{Lines: tc.lines}), "%s: catalog checks", name)
	}
}

// A complete replacement rate with a negative line is refused by the ceiling,
// so the pause guard's billable check (AdmissionBillable) must not count it
// as billable either: both read domainmodel.PriceLineRefusal.
func TestCeiling_AgreesWithAdmissionBillableOnNegativeAmounts(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []domainmodel.PriceLine
		want  bool
	}{
		"complete rate":                {[]domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000), line(domainmodel.Per1KCompletionTokens, 15000)}, true},
		"complete rate, negative line": {[]domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000), line(domainmodel.Per1KCompletionTokens, -1)}, false},
		"complete rate, negative extra": {[]domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 3000), line(domainmodel.Per1KCompletionTokens, 15000), line(domainmodel.Per1KCacheReadTokens, -5),
		}, false},
	} {
		q := billingceiling.Compute(billingceiling.Input{
			Dialect: billingceiling.DialectOpenAIChat,
			Catalog: tokenCatalog(tc.lines...),
			Units:   billingceiling.Units{InputTokens: 100, Requests: 1},
			Config:  noSafety(),
		})
		require.Equal(t, tc.want, q.Boundable(), "%s: ceiling boundable (%s)", name, q.Problem)
		pm := &domainmodel.ProviderModel{ID: 1, ModelPublicID: "acme/m", ProviderOriginalModelID: "m", Active: true,
			Pricing: domainmodel.Pricing{Lines: tc.lines}}
		require.Equal(t, tc.want, domainmodel.AdmissionBillable(pm, []*domainmodel.ProviderModel{pm}), "%s: admission billable", name)
	}
}
