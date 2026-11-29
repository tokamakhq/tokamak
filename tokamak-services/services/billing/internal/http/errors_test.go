package httpapi

import "testing"

// TestSplitRuleSeparatesTheClauseFromTheDetail pins that the envelope's `rule`
// field carries a rule ID and nothing else.
//
// The projection packs its verdicts either as a bare id ("AZ-8") or as an id
// plus a detail ("AZ-28: customer_charge exceeds ..."). Emitting the whole
// string into both `rule` and `message` — which is what this replaced — tells a
// reader the same thing twice and makes `rule` useless as an alert grouping key.
func TestSplitRuleSeparatesTheClauseFromTheDetail(t *testing.T) {
	cases := []struct {
		in         string
		rule, want string
	}{
		{"AZ-8", "AZ-8", ""},
		{"AZ-22d", "AZ-22d", ""},
		{"AZ-28: customer_charge exceeds the authorized ceiling", "AZ-28", "customer_charge exceeds the authorized ceiling"},
		{"LG-13b: the reversal provenance is inconsistent", "LG-13b", "the reversal provenance is inconsistent"},
		{"AT-37f", "AT-37f", ""},
		{"BS-11", "BS-11", ""},
		// Anything that is not a rule id stays whole in the detail. An empty
		// `rule` is better than a `rule` containing prose, because an alerting
		// rule grouping on it would then have one group per message.
		{"something went wrong", "", "something went wrong"},
		{"", "", ""},
		{"AZ", "", "AZ"},
		{"AZ-: no number", "", "AZ-: no number"},
	}
	for _, tc := range cases {
		rule, detail := splitRule(tc.in)
		if rule != tc.rule || detail != tc.want {
			t.Errorf("splitRule(%q) = (%q, %q), want (%q, %q)", tc.in, rule, detail, tc.rule, tc.want)
		}
	}
}
