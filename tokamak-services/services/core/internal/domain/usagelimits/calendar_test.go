package usagelimits

import (
	"github.com/shopspring/decimal"
	"testing"
	"time"
)

func TestCalendarBoundsUTC(t *testing.T) {
	for _, tt := range []struct{ now, start, end string }{
		{"2024-02-29T20:00:00Z", "2024-02-01T00:00:00Z", "2024-03-01T00:00:00Z"},
		{"2025-02-28T23:59:59Z", "2025-02-01T00:00:00Z", "2025-03-01T00:00:00Z"},
		{"2025-12-31T23:59:59Z", "2025-12-01T00:00:00Z", "2026-01-01T00:00:00Z"},
		{"2026-03-01T06:59:59+07:00", "2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z"},
		{"2026-03-01T07:00:00+07:00", "2026-03-01T00:00:00Z", "2026-04-01T00:00:00Z"},
	} {
		t.Run(tt.now, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tt.now)
			start, end := PeriodBounds(Policy{WindowKind: WindowCalendarMonth}, now)
			if start.Format(time.RFC3339) != tt.start || end.Format(time.RFC3339) != tt.end {
				t.Fatalf("bounds %s / %s", start, end)
			}
		})
	}
	now := time.Date(2026, 2, 20, 12, 30, 0, 0, time.UTC)
	start, end := PeriodBounds(Policy{WindowSeconds: 30 * 86400}, now)
	if !start.Equal(now) || !end.Equal(now.Add(30*24*time.Hour)) {
		t.Fatal("fixed duration changed")
	}
}

func TestCalendarHierarchyDoesNotInventMonthlyRate(t *testing.T) {
	org, user := uint(1), uint(2)
	hundred, twoHundred := decimal.NewFromInt(100), decimal.NewFromInt(200)
	parent := Policy{ID: 1, ScopeKind: ScopeOrganization, ScopeID: &org, Enabled: true, Allocation: AllocationShared, WindowKind: WindowCalendarMonth, WindowSeconds: 18000, LimitUSD: &hundred}
	child := Policy{ID: 2, ScopeKind: ScopeUser, ScopeID: &user, Enabled: true, Allocation: AllocationShared, WindowKind: WindowCalendarMonth, WindowSeconds: 86400, LimitUSD: &twoHundred}
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 1 || got[0].WindowsDiffer {
		t.Fatalf("monthly comparison: %+v", got)
	}
	child.WindowKind = WindowFixed
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 0 {
		t.Fatal("calendar converted into fixed duration")
	}
	groups := ResolveEffective([]Policy{parent, child})
	if len(groups) != 2 {
		t.Fatalf("independent periods lost: %+v", groups)
	}
}

func TestEffectiveKeepsTrackingAndSharedAllocationDistinct(t *testing.T) {
	amount := decimal.NewFromInt(10)
	base := Policy{ID: 1, ScopeKind: ScopeOrganization, Enabled: true, Allocation: AllocationShared, EnforcementMode: EnforcementObserve, LimitUSD: &amount, WindowSeconds: 86400}
	blocked := base
	blocked.ID = 2
	blocked.EnforcementMode = EnforcementBlock
	perMember := blocked
	perMember.ID = 3
	perMember.Allocation = AllocationPerUser
	if groups := ResolveEffective([]Policy{base, blocked, perMember}); len(groups) != 3 {
		t.Fatalf("different consequences collapsed: %+v", groups)
	}
}
