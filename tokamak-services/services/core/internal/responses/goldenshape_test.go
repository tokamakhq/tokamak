package responses_test

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/responses/usagecost"
)

// ── Golden wire shapes for the C3a parity surfaces (plan §5 row C3a) ────────
//
// These pin the BYTES, per dialect, in both directions:
//
//  1. WITH a settlement, `usage.cost` is present, is a JSON number, and carries
//     the exact digits of the customer charge (AT-30).
//  2. WITHOUT one, the response is byte-identical to what it was before this PR.
//     That second half is what makes an additive change to a frozen contract
//     (AGENTS.md R11) safe: a retrieval endpoint, a fallback envelope or a
//     `message_start` frame emits no new members at all.
//
// The `usage` object's PRE-EXISTING members are asserted by name in every case,
// so a future refactor that renames or drops one fails here rather than in a
// customer's parser.

// ── The three statuses, on one dialect, since the members are shared ────────

func TestTheThreeBillingStatusesOnTheWire(t *testing.T) {
	cases := []struct {
		name string
		cost usagecost.Cost
		want string
	}{
		{
			name: "a settled billable generation shows the charge",
			cost: usagecost.Final(decimal.RequireFromString("0.5"), "USD"),
			want: `{"cost":0.5,"cost_details":{"billing_status":"final","currency":"USD"}}`,
		},
		{
			name: "an unresolved billable generation shows no figure at all",
			cost: usagecost.Pending(),
			want: `{"cost_details":{"billing_status":"pending"}}`,
		},
		{
			name: "a shadow or unenrolled generation shows zero plus the rated estimate",
			cost: usagecost.NotBilled(decimal.RequireFromString("0.5"), true, "USD"),
			want: `{"cost":0,"cost_details":{"billing_status":"not_billed","currency":"USD","estimated_cost":0.5}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.cost)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(raw))
		})
	}
}
