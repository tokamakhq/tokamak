package creditgate

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingsettle"
	domainmodel "tokamak/core/internal/domain/model"
)

// The Images dialect's ceiling bounds per_image and per_request only, so the
// settlement must rate those lines only: a catalog row that also carries token
// lines would otherwise settle every request with a usage block above its own
// ceiling. The token figures still reach the settler's record (analytics).
func TestRate_ImagesDialectIgnoresTokenLines(t *testing.T) {
	lines := []domainmodel.PriceLine{
		{Unit: domainmodel.PerImage, Amount: domainmodel.MicroUSD(40_000), Currency: "USD"},
		{Unit: domainmodel.PerRequest, Amount: domainmodel.MicroUSD(1_000), Currency: "USD"},
		{Unit: domainmodel.Per1KPromptTokens, Amount: domainmodel.MicroUSD(5_000), Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: domainmodel.MicroUSD(40_000), Currency: "USD"},
	}
	quote := billingceiling.Compute(billingceiling.Input{
		Dialect: billingceiling.DialectImages,
		Catalog: billingceiling.Catalog{Lines: lines},
		Units:   billingceiling.Units{InputTokens: 31, Images: 2, Requests: 1},
		Config:  billingceiling.Config{InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin},
	})
	require.Equal(t, billingceiling.OutcomePriced, quote.Outcome)
	require.NotEmpty(t, quote.Snapshot)

	g := &Gate{log: zerolog.Nop()}
	outcome := SettleOutcome{
		Outcome: billingsettle.OutcomeProviderSuccess, UsageKnown: true,
		PromptTokens: 31, CompletionTokens: 4160, Images: 2,
	}

	images := g.rate(Ticket{Quote: quote, dialect: billingceiling.DialectImages}, outcome)
	require.True(t, images.RatedActualKnown)
	// 2 × $0.04 + $0.001, and not a cent for the 4,191 tokens.
	require.True(t, images.RatedActual.Equal(decimal.RequireFromString("0.081")),
		"rated %s, want the per-image lines alone", images.RatedActual)
	require.True(t, images.RatedActual.LessThanOrEqual(quote.Amount), "the rating must not exceed the ceiling")
	require.Equal(t, 31, images.PromptTokens)
	require.Equal(t, 4160, images.CompletionTokens)
	require.Equal(t, int64(2), images.Images)

	// The same snapshot rated as a token dialect charges the tokens: the
	// exclusion is the dialect's, not a property of the lines.
	tokens := g.rate(Ticket{Quote: quote, dialect: billingceiling.DialectPassthrough}, outcome)
	require.True(t, tokens.RatedActual.GreaterThan(images.RatedActual))
}
