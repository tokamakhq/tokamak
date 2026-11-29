package usagecost_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/responses/usagecost"
)

// TestTheZeroValueRendersNothing is the compatibility guarantee the whole design
// rests on: a dialect struct that embeds Cost but is built by a code path with no
// settlement — a retrieval endpoint, a `message_start` frame, a fallback envelope
// — must serialize to exactly the bytes it did before this field existed.
func TestTheZeroValueRendersNothing(t *testing.T) {
	type usage struct {
		PromptTokens int `json:"prompt_tokens"`
		usagecost.Cost
	}
	out, err := json.Marshal(usage{PromptTokens: 7})
	require.NoError(t, err)
	require.JSONEq(t, `{"prompt_tokens":7}`, string(out))
}

// TestAFinalChargeRendersTheExactDigits is AT-30 plus the reason the amount is a
// json.Number: the customer charge is numeric(24,12) and a float64 cannot hold
// twelve fraction digits on a value of this size without rounding.
func TestAFinalChargeRendersTheExactDigits(t *testing.T) {
	charge := decimal.RequireFromString("0.000123456789")
	out, err := json.Marshal(usagecost.Final(charge, "USD"))
	require.NoError(t, err)
	require.JSONEq(t,
		`{"cost":0.000123456789,"cost_details":{"billing_status":"final","currency":"USD"}}`,
		string(out))

	// The digits survive as digits, not as a rounded float. Marshalling through
	// float64 would have produced 0.00012345678899999999… or 0.000123456789 by
	// luck; the point is that nothing here can round at all.
	require.Contains(t, string(out), "0.000123456789")
	require.NotContains(t, string(out), `"0.000123456789"`,
		"the amount must be a JSON number token, not a string: every OpenRouter-parity "+
			"client parses usage.cost as a number")
}

// TestALargeChargeStillRendersExactly guards the boundary a float64 loses first —
// a value needing more than 17 significant digits.
func TestALargeChargeStillRendersExactly(t *testing.T) {
	charge := decimal.RequireFromString("1234.567890123456")
	out, err := json.Marshal(usagecost.Final(charge, "usd"))
	require.NoError(t, err)
	require.Contains(t, string(out), "1234.567890123456")
	require.Contains(t, string(out), `"currency":"USD"`, "the unit is normalized upward")
}

// TestPendingPublishesNoAmount is the second half of the design note: an
// undecided charge is not a charge of zero, and rendering one would tell the
// customer they were charged nothing for a generation the finalizer is about to
// settle.
func TestPendingPublishesNoAmount(t *testing.T) {
	out, err := json.Marshal(usagecost.Pending())
	require.NoError(t, err)
	require.JSONEq(t, `{"cost_details":{"billing_status":"pending"}}`, string(out))
	require.NotContains(t, string(out), `"cost"`+":",
		"a pending settlement has no figure to publish")
}

// TestNotBilledSeparatesTheChargeFromTheRatedEstimate is the SHADOW/unenrolled
// semantics. The charge really is zero and always will be (AT-4), so it is
// published as zero; the rated figure is what the generation would have cost, and
// it travels under its own name so nothing can read it as a debit.
func TestNotBilledSeparatesTheChargeFromTheRatedEstimate(t *testing.T) {
	out, err := json.Marshal(usagecost.NotBilled(decimal.RequireFromString("0.25"), true, "USD"))
	require.NoError(t, err)
	require.JSONEq(t,
		`{"cost":0,"cost_details":{"billing_status":"not_billed","currency":"USD","estimated_cost":0.25}}`,
		string(out))
}

// TestAnUnknownRatedFigureIsOmittedRatherThanZeroed keeps "we never priced it"
// distinct from "it priced to nothing" — the AT-28l distinction, applied to the
// public surface.
func TestAnUnknownRatedFigureIsOmittedRatherThanZeroed(t *testing.T) {
	out, err := json.Marshal(usagecost.NotBilled(decimal.Zero, false, ""))
	require.NoError(t, err)
	require.JSONEq(t,
		`{"cost":0,"cost_details":{"billing_status":"not_billed","currency":"USD"}}`,
		string(out))
	require.NotContains(t, string(out), "estimated_cost")
}

// TestEveryRenderableDecimalMarshalsAsAValidNumber is the one hazard json.Number
// carries: an INVALID literal is a marshal ERROR, which would fail the entire
// response for a generation that already happened. The guard exists so that
// cannot happen, and this asserts it over the range money actually reaches —
// including the values a naive renderer would emit in exponent form.
func TestEveryRenderableDecimalMarshalsAsAValidNumber(t *testing.T) {
	cases := []string{
		"0",
		"-1.5",
		"0.000000000001",
		"0.000123456789",
		"9223372036854775807",
		"1234567890123456789012.123456789012",
		decimal.New(1, 12).String(),  // 1e12 written out
		decimal.New(1, -12).String(), // 1e-12 written out
	}
	for _, raw := range cases {
		d := decimal.RequireFromString(raw)
		got := usagecost.Amount(d)
		require.NotEqual(t, json.Number(""), got,
			"decimal %q must be renderable; the guard rejecting it would silently drop a charge", raw)
		require.NotContains(t, strings.ToLower(string(got)), "e",
			"decimal.String() must not produce exponent notation, which the guard refuses")

		out, err := json.Marshal(struct {
			N json.Number `json:"n"`
		}{N: got})
		require.NoError(t, err, "decimal %q produced a literal encoding/json refuses", raw)
		require.Equal(t, `{"n":`+raw+`}`, string(out))
	}
}

// The guard's own grammar is asserted from inside the package — see
// guard_internal_test.go. It cannot be driven from out here, because the only
// door into it takes a decimal.Decimal and today's decimal library cannot
// produce the literals the guard exists to refuse. That is the point: the guard
// is defence against a future String(), not against today's one.

// TestMembersReturnsNilWhenThereIsNothingToSay is what the two byte-forwarding SSE
// paths branch on: nil means "leave the provider's frame exactly as it arrived".
func TestMembersReturnsNilWhenThereIsNothingToSay(t *testing.T) {
	require.Nil(t, usagecost.Cost{}.Members())

	usage := map[string]json.RawMessage{"output_tokens": json.RawMessage("12")}
	require.False(t, usagecost.Cost{}.MergeInto(usage))
	require.Len(t, usage, 1, "nothing to say means nothing changed")
}

// TestMergeIntoAddsWithoutRemoving is the property that makes merging safe on a
// frozen wire contract: members this build has never heard of survive.
func TestMergeIntoAddsWithoutRemoving(t *testing.T) {
	usage := map[string]json.RawMessage{
		"output_tokens":       json.RawMessage("12"),
		"some_future_member":  json.RawMessage(`{"kept":true}`),
		"server_tool_use":     json.RawMessage(`{"web_search_requests":2}`),
		"cache_creation":      json.RawMessage(`{"ephemeral_5m_input_tokens":3}`),
		"cache_read_input_tk": json.RawMessage("0"),
	}
	require.True(t, usagecost.Final(decimal.RequireFromString("1.5"), "USD").MergeInto(usage))

	require.Equal(t, json.RawMessage("12"), usage["output_tokens"])
	require.Equal(t, json.RawMessage(`{"kept":true}`), usage["some_future_member"])
	require.Equal(t, json.RawMessage(`{"web_search_requests":2}`), usage["server_tool_use"])
	require.Equal(t, json.Number("1.5"), numberOf(t, usage["cost"]))
	require.Contains(t, string(usage["cost_details"]), `"billing_status":"final"`)
}

func numberOf(t *testing.T, raw json.RawMessage) json.Number {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	require.NoError(t, dec.Decode(&v))
	n, ok := v.(json.Number)
	require.True(t, ok, "usage.cost must decode as a number, got %T", v)
	return n
}
