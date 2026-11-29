package billingceiling_test

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

func floorInput(prompt, completion int64) billingceiling.Input {
	return billingceiling.Input{
		Dialect: billingceiling.DialectOpenAIChat,
		Catalog: billingceiling.Catalog{
			Lines: []domainmodel.PriceLine{
				{Unit: domainmodel.Per1KPromptTokens, Amount: domainmodel.MicroUSD(prompt), Currency: "USD"},
				{Unit: domainmodel.Per1KCompletionTokens, Amount: domainmodel.MicroUSD(completion), Currency: "USD"},
			},
			MaxCompletionTokens: 8192, ContextLength: 200000,
		},
		Units: billingceiling.Units{InputTokens: 1000, Requests: 1},
		// No margin, so the figures below are checkable by hand.
		Config: billingceiling.Config{InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin},
	}
}

// TestHoldFloorRaisesTheAmountButNotTheLines: the hold covers the dearest
// offering the router may pick, while the snapshot keeps the serving lines
// and hash the settlement rates at, and records the serving ceiling and the
// price versions.
func TestHoldFloorRaisesTheAmountButNotTheLines(t *testing.T) {
	plain := billingceiling.Compute(floorInput(3000, 15000))
	require.Equal(t, "0.06444", plain.Amount.String())

	in := floorInput(3000, 15000)
	in.HoldFloor = decimal.RequireFromString("0.12888")
	sv, cv := uint(7), uint(9)
	in.Ref = &billingceiling.PriceRef{OfferingID: 42, SellVersionID: &sv, CostVersionID: &cv}
	q := billingceiling.Compute(in)
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome)
	require.Equal(t, "0.12888", q.Amount.String())
	require.Equal(t, "0.06444", q.HoldRaisedFrom.String())
	require.Equal(t, plain.PricingVersion, q.PricingVersion, "the version is the content hash of the serving lines")

	var snap map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(q.Snapshot, &snap))
	require.JSONEq(t, `"0.128880000000"`, string(snap["amount"]))
	require.JSONEq(t, `"0.064440000000"`, string(snap["serving_amount"]))
	require.JSONEq(t, `{"offering_id":42,"sell_version_id":7,"cost_version_id":9}`, string(snap["price_ref"]))

	rated, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{PromptTokens: 1000, CompletionTokens: 1000, Requests: 1})
	require.NoError(t, err)
	require.Equal(t, "0.018", rated.String(), "settlement rates at the serving lines, not the hold")
}

func TestHoldFloorBelowTheServingCeilingChangesNothing(t *testing.T) {
	plain := billingceiling.Compute(floorInput(3000, 15000))
	in := floorInput(3000, 15000)
	in.HoldFloor = decimal.RequireFromString("0.01")
	q := billingceiling.Compute(in)
	require.Equal(t, plain.Amount.String(), q.Amount.String())
	require.True(t, q.HoldRaisedFrom.IsZero())
	require.Equal(t, string(plain.Snapshot), string(q.Snapshot), "a legacy snapshot is byte for byte unchanged")
}

// TestHoldFloorRaisesAFreeServingPrice: the hold is
// independent of the serving price, so a free serving offering with a
// priced sibling the router may pick holds the sibling's ceiling, while the
// snapshot keeps the serving (zero) lines, which settle at nothing.
func TestHoldFloorRaisesAFreeServingPrice(t *testing.T) {
	in := floorInput(0, 0)
	in.HoldFloor = decimal.RequireFromString("0.5")
	q := billingceiling.Compute(in)
	require.Equal(t, billingceiling.OutcomePriced, q.Outcome)
	require.Equal(t, "0.5", q.Amount.String())
	require.True(t, q.HoldRaised)

	var snap map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(q.Snapshot, &snap))
	require.JSONEq(t, `"0.000000000000"`, string(snap["serving_amount"]), "the free serving ceiling is recorded")
	rated, err := billingceiling.RateFromSnapshot(q.Snapshot, billingceiling.Observed{PromptTokens: 1000, CompletionTokens: 1000, Requests: 1})
	require.NoError(t, err)
	require.True(t, rated.IsZero(), "settlement rates at the serving price, zero")

	free := billingceiling.Compute(floorInput(0, 0))
	require.Equal(t, billingceiling.OutcomeFree, free.Outcome, "with no floor a free price stays free")
}
