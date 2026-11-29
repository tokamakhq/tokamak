package usagelimits

import (
	"testing"

	"github.com/shopspring/decimal"
)

func strPtr(v string) *string { return &v }

func usdPtr(v string) *decimal.Decimal {
	d := decimal.RequireFromString(v)
	return &d
}

func i64Ptr(v int64) *int64 { return &v }

func uintPtr(v uint) *uint { return &v }

func policy(id int64, kind ScopeKind, mutate ...func(*Policy)) Policy {
	p := Policy{
		ID:              id,
		ScopeKind:       kind,
		Allocation:      AllocationShared,
		WindowSeconds:   DefaultWindowSeconds,
		Enabled:         true,
		EnforcementMode: EnforcementBlock,
	}
	if kind != ScopePlatform {
		p.ScopeID = uintPtr(1)
	}
	for _, m := range mutate {
		m(&p)
	}
	return p
}

func TestAncestorChain(t *testing.T) {
	cases := []struct {
		kind ScopeKind
		want []ScopeKind
	}{
		{ScopeUser, []ScopeKind{ScopeOrganization, ScopePlatform}},
		{ScopeOrganization, []ScopeKind{ScopePlatform}},
		{ScopePlatform, nil},
	}
	for _, tc := range cases {
		got := AncestorChain(tc.kind)
		if len(got) != len(tc.want) {
			t.Fatalf("AncestorChain(%s) = %v, want %v", tc.kind, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("AncestorChain(%s) = %v, want %v", tc.kind, got, tc.want)
			}
		}
	}
}

func TestIsComparableAncestorFilters(t *testing.T) {
	child := policy(10, ScopeOrganization, func(p *Policy) { p.Provider = strPtr("anthropic") })

	cases := []struct {
		name      string
		candidate Policy
		want      bool
	}{
		{"nil ancestor filter covers filtered child",
			policy(1, ScopePlatform), true},
		{"equal filter case-insensitive",
			policy(1, ScopePlatform, func(p *Policy) { p.Provider = strPtr("Anthropic") }), true},
		{"different provider not comparable",
			policy(1, ScopePlatform, func(p *Policy) { p.Provider = strPtr("openai") }), false},
		{"disabled ancestor not comparable",
			policy(1, ScopePlatform, func(p *Policy) { p.Enabled = false }), false},
		{"same scope kind is not an ancestor",
			policy(2, ScopeOrganization), false},
		{"user scope is not an ancestor of org",
			policy(2, ScopeUser), false},
	}
	for _, tc := range cases {
		if got := IsComparableAncestor(child, tc.candidate); got != tc.want {
			t.Fatalf("%s: IsComparableAncestor = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Child with nil filter is broader than a value-filtered ancestor: not comparable.
	broadChild := policy(10, ScopeOrganization)
	narrowAncestor := policy(1, ScopePlatform, func(p *Policy) { p.Provider = strPtr("anthropic") })
	if IsComparableAncestor(broadChild, narrowAncestor) {
		t.Fatal("value-filtered ancestor must not clamp an unfiltered child")
	}
}

func TestIsComparableAncestorAllocation(t *testing.T) {
	sharedAncestor := policy(1, ScopePlatform)
	perUserAncestor := policy(2, ScopePlatform, func(p *Policy) { p.Allocation = AllocationPerUser })

	sharedOrgChild := policy(10, ScopeOrganization)
	perUserOrgChild := policy(11, ScopeOrganization, func(p *Policy) { p.Allocation = AllocationPerUser })
	userChild := policy(12, ScopeUser)

	if !IsComparableAncestor(sharedOrgChild, sharedAncestor) {
		t.Fatal("shared ancestor pool must clamp a shared child")
	}
	if !IsComparableAncestor(perUserOrgChild, sharedAncestor) {
		t.Fatal("shared ancestor pool must clamp a per-user child")
	}
	if !IsComparableAncestor(userChild, perUserAncestor) {
		t.Fatal("per-user ancestor must clamp a user-scope child")
	}
	if !IsComparableAncestor(perUserOrgChild, perUserAncestor) {
		t.Fatal("per-user ancestor must clamp a per-user child")
	}
	if IsComparableAncestor(sharedOrgChild, perUserAncestor) {
		t.Fatal("per-user ancestor must not clamp a shared pool child")
	}
}

func TestValidateAgainstAncestorsSameWindow(t *testing.T) {
	parent := policy(1, ScopePlatform, func(p *Policy) {
		p.LimitUSD = usdPtr("50")
		p.LimitRequests = i64Ptr(100)
	})
	child := policy(10, ScopeOrganization, func(p *Policy) {
		p.LimitUSD = usdPtr("80")
		p.LimitRequests = i64Ptr(100)
		p.LimitTotalTokens = i64Ptr(1_000_000) // parent has no token limit -> never clamped
	})

	violations := ValidateAgainstAncestors(child, []Policy{parent})
	if len(violations) != 1 {
		t.Fatalf("expected exactly the USD violation, got %+v", violations)
	}
	v := violations[0]
	if v.Dimension != DimensionUSD || v.ParentPolicyID != 1 || v.ParentScopeKind != ScopePlatform {
		t.Fatalf("unexpected violation %+v", v)
	}
	if v.WindowsDiffer {
		t.Fatal("same windows must compare raw limits, not rates")
	}
	if !v.RequestedLimit.Equal(decimal.RequireFromString("80")) || !v.ParentLimit.Equal(decimal.RequireFromString("50")) {
		t.Fatalf("unexpected limits in violation %+v", v)
	}
}

func TestValidateAgainstAncestorsEqualLimitAllowed(t *testing.T) {
	parent := policy(1, ScopePlatform, func(p *Policy) { p.LimitUSD = usdPtr("50") })
	child := policy(10, ScopeOrganization, func(p *Policy) { p.LimitUSD = usdPtr("50") })
	if violations := ValidateAgainstAncestors(child, []Policy{parent}); len(violations) != 0 {
		t.Fatalf("child equal to parent must be allowed, got %+v", violations)
	}
}

func TestValidateAgainstAncestorsRateNormalized(t *testing.T) {
	// Parent: $48 per 24h => $2/h. Child: $3 per 1h => exceeds by rate.
	parent := policy(1, ScopePlatform, func(p *Policy) {
		p.LimitUSD = usdPtr("48")
		p.WindowSeconds = 24 * 3600
	})
	child := policy(10, ScopeUser, func(p *Policy) {
		p.LimitUSD = usdPtr("3")
		p.WindowSeconds = 3600
	})
	violations := ValidateAgainstAncestors(child, []Policy{parent})
	if len(violations) != 1 || !violations[0].WindowsDiffer {
		t.Fatalf("expected one rate-based violation with WindowsDiffer, got %+v", violations)
	}

	// $2 per 1h matches the parent rate exactly: allowed.
	child.LimitUSD = usdPtr("2")
	if violations := ValidateAgainstAncestors(child, []Policy{parent}); len(violations) != 0 {
		t.Fatalf("rate-equal child must be allowed, got %+v", violations)
	}
}

func TestValidateAgainstAncestorsReportsEveryOffendingLevel(t *testing.T) {
	platform := policy(1, ScopePlatform, func(p *Policy) { p.LimitUSD = usdPtr("50") })
	org := policy(2, ScopeOrganization, func(p *Policy) { p.LimitUSD = usdPtr("100") })
	child := policy(10, ScopeUser, func(p *Policy) { p.LimitUSD = usdPtr("80") })

	// Org ($100) allows the child but platform ($50) does not — under
	// min-wins the child's $80 would be dead config, so it is rejected.
	violations := ValidateAgainstAncestors(child, []Policy{platform, org})
	if len(violations) != 1 || violations[0].ParentPolicyID != 1 {
		t.Fatalf("expected the platform violation only, got %+v", violations)
	}
}

func TestValidateAgainstAncestorsIgnoresSelf(t *testing.T) {
	child := policy(10, ScopeOrganization, func(p *Policy) { p.LimitUSD = usdPtr("80") })
	if violations := ValidateAgainstAncestors(child, []Policy{child}); len(violations) != 0 {
		t.Fatalf("a policy must not clamp itself, got %+v", violations)
	}
}

func TestValidateDescendantsAttachesPolicyIDs(t *testing.T) {
	parent := policy(1, ScopeOrganization, func(p *Policy) { p.LimitUSD = usdPtr("10") })
	okChild := policy(20, ScopeUser, func(p *Policy) { p.LimitUSD = usdPtr("5") })
	overChild := policy(21, ScopeUser, func(p *Policy) { p.LimitUSD = usdPtr("25") })
	disabledOver := policy(22, ScopeUser, func(p *Policy) {
		p.LimitUSD = usdPtr("99")
		p.Enabled = false
	})

	violations := ValidateDescendants(parent, []Policy{okChild, overChild, disabledOver})
	if len(violations) != 1 {
		t.Fatalf("expected one violation, got %+v", violations)
	}
	if violations[0].PolicyID != 21 {
		t.Fatalf("violation must carry the descendant policy id, got %+v", violations[0])
	}
}

func TestResolveEffectivePicksMinRatePerDimension(t *testing.T) {
	platform := policy(1, ScopePlatform, func(p *Policy) {
		p.LimitUSD = usdPtr("100")
		p.LimitRequests = i64Ptr(50)
	})
	org := policy(2, ScopeOrganization, func(p *Policy) {
		p.LimitUSD = usdPtr("25")
		p.LimitTotalTokens = i64Ptr(2_000_000)
	})

	groups := ResolveEffective([]Policy{platform, org})
	if len(groups) != 1 {
		t.Fatalf("expected one unfiltered group, got %+v", groups)
	}
	dims := map[LimitDimension]EffectiveDimension{}
	for _, d := range groups[0].Dimensions {
		dims[d.Dimension] = d
	}
	if d := dims[DimensionUSD]; d.SourcePolicyID != 2 || !d.Limit.Equal(decimal.RequireFromString("25")) {
		t.Fatalf("USD must come from the org policy, got %+v", d)
	}
	if d := dims[DimensionRequests]; d.SourcePolicyID != 1 {
		t.Fatalf("requests must come from the platform policy, got %+v", d)
	}
	if d := dims[DimensionTotalTokens]; d.SourcePolicyID != 2 {
		t.Fatalf("tokens must come from the org policy, got %+v", d)
	}
}

func TestResolveEffectiveTieGoesToMostSpecificScope(t *testing.T) {
	platform := policy(1, ScopePlatform, func(p *Policy) { p.LimitUSD = usdPtr("25") })
	user := policy(2, ScopeUser, func(p *Policy) { p.LimitUSD = usdPtr("25") })

	groups := ResolveEffective([]Policy{platform, user})
	if len(groups) != 1 || len(groups[0].Dimensions) != 1 {
		t.Fatalf("unexpected groups %+v", groups)
	}
	if groups[0].Dimensions[0].SourceScopeKind != ScopeUser {
		t.Fatalf("tie must resolve to the most specific scope, got %+v", groups[0].Dimensions[0])
	}
}

func TestResolveEffectiveFilterGroups(t *testing.T) {
	unfiltered := policy(1, ScopePlatform, func(p *Policy) { p.LimitUSD = usdPtr("100") })
	anthropic := policy(2, ScopeOrganization, func(p *Policy) {
		p.Provider = strPtr("anthropic")
		p.LimitUSD = usdPtr("10")
	})
	disabled := policy(3, ScopeOrganization, func(p *Policy) {
		p.LimitUSD = usdPtr("1")
		p.Enabled = false
	})

	groups := ResolveEffective([]Policy{unfiltered, anthropic, disabled})
	if len(groups) != 2 {
		t.Fatalf("expected the unfiltered and anthropic groups, got %+v", groups)
	}
	var anthropicGroup *EffectiveLimitGroup
	var openGroup *EffectiveLimitGroup
	for i := range groups {
		if groups[i].Provider != nil {
			anthropicGroup = &groups[i]
		} else {
			openGroup = &groups[i]
		}
	}
	if anthropicGroup == nil || openGroup == nil {
		t.Fatalf("missing expected groups: %+v", groups)
	}
	// The anthropic group is constrained by both its own policy and the
	// broader unfiltered platform policy; min is the anthropic one.
	if anthropicGroup.Dimensions[0].SourcePolicyID != 2 {
		t.Fatalf("anthropic group must bind to the anthropic policy, got %+v", anthropicGroup.Dimensions[0])
	}
	// The unfiltered group must not be constrained by the narrower policy.
	if openGroup.Dimensions[0].SourcePolicyID != 1 {
		t.Fatalf("open group must bind to the platform policy, got %+v", openGroup.Dimensions[0])
	}
}

func TestApplyPatchClearsAndSets(t *testing.T) {
	p := policy(1, ScopeOrganization, func(p *Policy) {
		p.LimitUSD = usdPtr("10")
		p.Provider = strPtr("anthropic")
	})

	var clearedUSD *decimal.Decimal
	newRequests := i64Ptr(7)
	enabled := false
	ApplyPatch(&p, PolicyPatch{
		LimitUSD:      &clearedUSD,
		LimitRequests: &newRequests,
		Enabled:       &enabled,
	})

	if p.LimitUSD != nil {
		t.Fatal("LimitUSD must be cleared by a double-pointer nil")
	}
	if p.LimitRequests == nil || *p.LimitRequests != 7 {
		t.Fatalf("LimitRequests must be set, got %v", p.LimitRequests)
	}
	if p.Enabled {
		t.Fatal("Enabled must be patched to false")
	}
	if p.Provider == nil || *p.Provider != "anthropic" {
		t.Fatal("untouched fields must remain")
	}
}
