package model_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// The golden values were produced by billingceiling.PricingVersionOf before the
// canonical-lines hash moved into domain/model. A pricing version is
// recorded on every billing attempt, so the move must not change one byte.
func TestPricingHashMatchesPricingVersionOf(t *testing.T) {
	lines := []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 15000, Currency: "USD"},
		{Unit: domainmodel.Per1KPromptTokens, Amount: 3000},
		{Unit: domainmodel.Per1KCacheReadTokens, Amount: 300, Currency: "USD"},
		{Unit: domainmodel.PerRequest, Amount: 7, Currency: "EUR"},
	}
	require.Equal(t, "e039447b6b90625e", domainmodel.PricingHash(lines))
	require.Equal(t, "pv1-e039447b6b90625e", billingceiling.PricingVersionOf(lines))

	require.Equal(t, "4f53cda18c2baa0c", domainmodel.PricingHash(nil))
	require.Equal(t, "pv1-4f53cda18c2baa0c", billingceiling.PricingVersionOf(nil))
	require.Equal(t, domainmodel.PricingHash(nil), domainmodel.PricingHash([]domainmodel.PriceLine{}))

	// Order and an omitted USD currency do not change the hash.
	reordered := []domainmodel.PriceLine{lines[3], lines[2], {Unit: domainmodel.Per1KPromptTokens, Amount: 3000, Currency: "USD"}, lines[0]}
	require.Equal(t, domainmodel.PricingHash(lines), domainmodel.PricingHash(reordered))
}
