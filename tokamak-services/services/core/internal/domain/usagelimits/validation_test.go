package usagelimits

import (
	"errors"
	"testing"

	"github.com/shopspring/decimal"
)

func validPlatformPolicy() Policy {
	limit := decimal.NewFromInt(100)
	return Policy{
		ScopeKind:       ScopePlatform,
		Allocation:      AllocationShared,
		WindowSeconds:   DefaultWindowSeconds,
		LimitUSD:        &limit,
		EnforcementMode: EnforcementObserve,
	}
}

func TestValidatePolicyAcceptsValidPolicy(t *testing.T) {
	if err := ValidatePolicy(validPlatformPolicy()); err != nil {
		t.Fatalf("expected valid policy, got %v", err)
	}
}

func TestValidatePolicyRejectsLimitUSDAtColumnCeiling(t *testing.T) {
	// limit_usd is numeric(12,6): six integer digits, so 10^6 overflows the
	// column. The pre-write check must catch it with a clean message instead
	// of letting the raw SQLSTATE 22003 error surface.
	for _, raw := range []string{"1000000", "2501000", "999999.9999995"} {
		policy := validPlatformPolicy()
		limit, _ := decimal.NewFromString(raw)
		policy.LimitUSD = &limit
		err := ValidatePolicy(policy)
		var validationErr *ValidationError
		if !errors.As(err, &validationErr) {
			t.Fatalf("limit_usd=%s: expected ValidationError, got %v", raw, err)
		}
	}
}

func TestValidatePolicyAcceptsLimitUSDJustBelowCeiling(t *testing.T) {
	policy := validPlatformPolicy()
	limit, _ := decimal.NewFromString("999999.999999")
	policy.LimitUSD = &limit
	if err := ValidatePolicy(policy); err != nil {
		t.Fatalf("expected 999999.999999 to fit numeric(12,6), got %v", err)
	}
}

func TestValidatePolicyRejectsOversizedWindow(t *testing.T) {
	policy := validPlatformPolicy()
	policy.WindowSeconds = MaxWindowSeconds + 1
	var validationErr *ValidationError
	if !errors.As(ValidatePolicy(policy), &validationErr) {
		t.Fatal("expected ValidationError for oversized window_seconds")
	}
}

func TestValidatePolicyExistingRulesAreTyped(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Policy)
	}{
		{"platform with scope_id", func(p *Policy) { id := uint(1); p.ScopeID = &id }},
		{"organization without scope_id", func(p *Policy) { p.ScopeKind = ScopeOrganization }},
		{"invalid scope_kind", func(p *Policy) { p.ScopeKind = "galaxy" }},
		{"invalid allocation", func(p *Policy) { p.Allocation = "split" }},
		{"invalid enforcement_mode", func(p *Policy) { p.EnforcementMode = "ban" }},
		{"non-positive window", func(p *Policy) { p.WindowSeconds = 0 }},
		{"no limits", func(p *Policy) { p.LimitUSD = nil }},
		{"negative limit_usd", func(p *Policy) {
			neg := decimal.NewFromInt(-1)
			p.LimitUSD = &neg
		}},
		{"negative limit_requests", func(p *Policy) {
			neg := int64(-1)
			p.LimitRequests = &neg
		}},
		{"negative limit_total_tokens", func(p *Policy) {
			neg := int64(-1)
			p.LimitTotalTokens = &neg
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := validPlatformPolicy()
			tc.mutate(&policy)
			err := ValidatePolicy(policy)
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("expected ValidationError, got %v", err)
			}
		})
	}
}
