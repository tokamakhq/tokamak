package usagelimits

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestModelSetMatching(t *testing.T) {
	opus := Policy{ModelPatterns: []string{"anthropic/claude-opus-*"}, ModelIDs: []string{"openai/gpt-6-sol"}}
	for model, want := range map[string]bool{
		"anthropic/claude-opus-5-5": true,
		"ANTHROPIC/claude-opus-4-8": true,
		"openai/gpt-6-sol":          true,
		"anthropic/claude-sonnet-5": false,
		"openai/gpt-6-sol-mini":     false,
		"":                          false,
	} {
		if got := opus.MatchesModel(model); got != want {
			t.Fatalf("MatchesModel(%q) = %v, want %v", model, got, want)
		}
	}
	if !(Policy{}).MatchesModel("anything") {
		t.Fatal("no filter matches all traffic")
	}
	legacy := "anthropic/claude-opus-5-5"
	if !(Policy{Model: &legacy}).MatchesModel("Anthropic/Claude-Opus-5-5") || (Policy{Model: &legacy}).MatchesModel("anthropic/claude-sonnet-5") {
		t.Fatal("legacy model equality")
	}
}

func TestModelSetNormalizationAndValidation(t *testing.T) {
	p := Policy{ModelIDs: []string{" OpenAI/GPT-6-Sol ", "openai/gpt-6-sol", ""}, ModelPatterns: []string{"Anthropic/Claude-Opus-*"}}
	NormalizeModelSet(&p)
	if len(p.ModelIDs) != 1 || p.ModelIDs[0] != "openai/gpt-6-sol" || p.ModelPatterns[0] != "anthropic/claude-opus-*" {
		t.Fatalf("normalized %v %v", p.ModelIDs, p.ModelPatterns)
	}
	for _, tt := range []struct {
		name     string
		ids      []string
		patterns []string
		ok       bool
	}{
		{"vendor pattern", nil, []string{"openai/*"}, true},
		{"pattern without star", nil, []string{"openai/"}, false},
		{"star in the middle", nil, []string{"anthropic/*-opus-*"}, false},
		{"too broad", nil, []string{"a*"}, false},
		{"star in an id", []string{"openai/*"}, nil, false},
		{"odd characters", []string{"openai/gpt 6"}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateModelSet(Policy{ModelIDs: tt.ids, ModelPatterns: tt.patterns})
			if (err == nil) != tt.ok {
				t.Fatalf("validateModelSet = %v, want ok=%v", err, tt.ok)
			}
		})
	}
	legacy := "x"
	if validateModelSet(Policy{ModelIDs: []string{"openai/gpt-6-sol"}, Model: &legacy}) == nil {
		t.Fatal("a model set and the legacy model on one budget must be refused")
	}
}

func TestModelFilterCoverage(t *testing.T) {
	all := Policy{}
	anthropic := Policy{ModelPatterns: []string{"anthropic/*"}}
	opus := Policy{ModelPatterns: []string{"anthropic/claude-opus-*"}}
	opus55 := Policy{ModelIDs: []string{"anthropic/claude-opus-5-5"}}
	sol := Policy{ModelIDs: []string{"openai/gpt-6-sol"}}
	for _, tt := range []struct {
		name            string
		ancestor, child Policy
		want            bool
	}{
		{"unfiltered ancestor covers anything", all, opus, true},
		{"vendor covers a line", anthropic, opus, true},
		{"line covers an id in it", opus, opus55, true},
		{"line does not cover the vendor", opus, anthropic, false},
		{"set does not cover another vendor", opus, sol, false},
		{"set does not cover all traffic", opus, all, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelFilterCovers(tt.ancestor, tt.child); got != tt.want {
				t.Fatalf("modelFilterCovers = %v, want %v", got, tt.want)
			}
		})
	}

	// Clamping follows coverage: an Opus team budget above an Anthropic org
	// budget of the same period is refused; above a GPT-only one it is not.
	org, team := uint(1), uint(2)
	hundred, twoHundred := decimal.NewFromInt(100), decimal.NewFromInt(200)
	parent := Policy{ID: 1, ScopeKind: ScopeOrganization, ScopeID: &org, Enabled: true, Allocation: AllocationShared, WindowKind: WindowCalendarMonth, LimitUSD: &hundred, ModelPatterns: []string{"anthropic/*"}}
	child := Policy{ID: 2, ScopeKind: ScopeTeam, ScopeID: &team, OrganizationID: &org, Enabled: true, Allocation: AllocationShared, WindowKind: WindowCalendarMonth, LimitUSD: &twoHundred, ModelPatterns: []string{"anthropic/claude-opus-*"}}
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 1 {
		t.Fatalf("covered child must clamp: %+v", got)
	}
	parent.ModelPatterns = []string{"openai/*"}
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 0 {
		t.Fatalf("disjoint sets are independent: %+v", got)
	}
}
