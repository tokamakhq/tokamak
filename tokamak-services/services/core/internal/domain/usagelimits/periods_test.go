package usagelimits

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func days(n int) *int { return &n }

func TestPeriodBoundsInZone(t *testing.T) {
	for _, tt := range []struct {
		name       string
		policy     Policy
		now        string
		start, end string
	}{
		{"month in HCM before local midnight", Policy{WindowKind: WindowCalendarMonth, TimeZone: "Asia/Ho_Chi_Minh"}, "2026-09-30T16:59:59Z", "2026-09-01T00:00:00+07:00", "2026-10-01T00:00:00+07:00"},
		{"month in HCM after local midnight", Policy{WindowKind: WindowCalendarMonth, TimeZone: "Asia/Ho_Chi_Minh"}, "2026-09-30T17:00:00Z", "2026-10-01T00:00:00+07:00", "2026-11-01T00:00:00+07:00"},
		{"week starts on Monday", Policy{WindowKind: WindowCalendarWeek, TimeZone: "Asia/Ho_Chi_Minh"}, "2026-09-27T10:00:00Z", "2026-09-21T00:00:00+07:00", "2026-09-28T00:00:00+07:00"},
		{"week on the Monday itself", Policy{WindowKind: WindowCalendarWeek, TimeZone: "Asia/Ho_Chi_Minh"}, "2026-09-27T17:00:00Z", "2026-09-28T00:00:00+07:00", "2026-10-05T00:00:00+07:00"},
		{"quarter", Policy{WindowKind: WindowCalendarQuarter, TimeZone: "UTC"}, "2026-08-15T00:00:00Z", "2026-07-01T00:00:00Z", "2026-10-01T00:00:00Z"},
		{"year", Policy{WindowKind: WindowCalendarYear, TimeZone: "UTC"}, "2026-12-31T23:59:59Z", "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z"},
		// 2026-11-01 is the US fall-back day: the week containing it is 169 h long.
		{"week across DST in New York", Policy{WindowKind: WindowCalendarWeek, TimeZone: "America/New_York"}, "2026-11-02T12:00:00Z", "2026-11-02T00:00:00-05:00", "2026-11-09T00:00:00-05:00"},
		{"quarter across DST in New York", Policy{WindowKind: WindowCalendarQuarter, TimeZone: "America/New_York"}, "2026-11-02T12:00:00Z", "2026-10-01T00:00:00-04:00", "2027-01-01T00:00:00-05:00"},
		{"rolling bucket is the local day", Policy{WindowKind: WindowRolling, RollingDays: days(7), TimeZone: "Asia/Ho_Chi_Minh"}, "2026-09-27T18:30:00Z", "2026-09-28T00:00:00+07:00", "2026-09-29T00:00:00+07:00"},
		{"rolling bucket on a 25-hour day", Policy{WindowKind: WindowRolling, RollingDays: days(7), TimeZone: "America/New_York"}, "2026-11-01T12:00:00Z", "2026-11-01T00:00:00-04:00", "2026-11-02T00:00:00-05:00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start, end := PeriodBounds(tt.policy, mustTime(t, tt.now))
			if !start.Equal(mustTime(t, tt.start)) || !end.Equal(mustTime(t, tt.end)) {
				t.Fatalf("bounds %s / %s, want %s / %s", start, end, tt.start, tt.end)
			}
		})
	}
}

func TestDateRangeBoundsAndActivity(t *testing.T) {
	starts, ends := mustTime(t, "2026-10-01T00:00:00+07:00"), mustTime(t, "2027-01-01T00:00:00+07:00")
	policy := Policy{WindowKind: WindowDateRange, StartsAt: &starts, EndsAt: &ends}
	start, end := PeriodBounds(policy, mustTime(t, "2026-11-15T00:00:00Z"))
	if !start.Equal(starts) || !end.Equal(ends) {
		t.Fatalf("bounds %s / %s", start, end)
	}
	for now, want := range map[string]bool{
		"2026-09-30T16:59:59Z": false,
		"2026-09-30T17:00:00Z": true,
		"2026-12-31T16:59:59Z": true,
		"2026-12-31T17:00:00Z": false,
	} {
		if got := policy.ActiveAt(mustTime(t, now)); got != want {
			t.Fatalf("ActiveAt(%s) = %v, want %v", now, got, want)
		}
	}
	if !(Policy{WindowKind: WindowCalendarMonth}).ActiveAt(time.Now()) {
		t.Fatal("renewing kinds are always active")
	}
}

func TestRollingSummaryReleasesTheOldestLocalDay(t *testing.T) {
	policy := Policy{ID: 9, WindowKind: WindowRolling, RollingDays: days(7), TimeZone: "Asia/Ho_Chi_Minh"}
	loc, _ := time.LoadLocation("Asia/Ho_Chi_Minh")
	bucket := func(day int, used string, reserved string, status string) Window {
		start := time.Date(2026, 9, day, 0, 0, 0, 0, loc)
		return Window{PolicyID: 9, SubjectKey: SharedSubjectKey, WindowStart: start, WindowEnd: start.AddDate(0, 0, 1),
			UsedCostUSD: decimal.RequireFromString(used), ReservedCostUSD: decimal.RequireFromString(reserved), UsedRequests: 1, Status: status}
	}
	buckets := []Window{
		bucket(14, "500", "0", "active"), // outside the range on the 21st
		bucket(15, "140", "0", "active"), // the oldest counted day
		bucket(16, "200", "0", "active"),
		bucket(18, "100", "0", "reset"), // reset by an administrator
		bucket(21, "80", "14.2", "active"),
	}
	now := time.Date(2026, 9, 21, 15, 0, 0, 0, loc)
	got := SummarizeRolling(policy, buckets, now)
	if !got.Used.CostUSD.Equal(decimal.NewFromInt(420)) || got.Used.Requests != 3 {
		t.Fatalf("used %s over %d requests", got.Used.CostUSD, got.Used.Requests)
	}
	if !got.Reserved.CostUSD.Equal(decimal.RequireFromString("14.2")) {
		t.Fatalf("reserved %s", got.Reserved.CostUSD)
	}
	if !got.PeriodStart.Equal(time.Date(2026, 9, 15, 0, 0, 0, 0, loc)) || !got.PeriodEnd.Equal(time.Date(2026, 9, 22, 0, 0, 0, 0, loc)) {
		t.Fatalf("period %s → %s", got.PeriodStart, got.PeriodEnd)
	}
	if got.NextReleaseUSD == nil || !got.NextReleaseUSD.Equal(decimal.NewFromInt(140)) {
		t.Fatalf("next release %v", got.NextReleaseUSD)
	}
	// One local minute past midnight the 15th leaves the range.
	next := SummarizeRolling(policy, buckets, time.Date(2026, 9, 22, 0, 1, 0, 0, loc))
	if !next.Used.CostUSD.Equal(decimal.NewFromInt(280)) {
		t.Fatalf("after release used %s", next.Used.CostUSD)
	}
}

func TestValidatePeriodFields(t *testing.T) {
	limit := decimal.NewFromInt(10)
	base := func() Policy {
		org := uint(1)
		return Policy{ScopeKind: ScopeOrganization, ScopeID: &org, Allocation: AllocationShared, EnforcementMode: EnforcementBlock, WindowSeconds: DefaultWindowSeconds, LimitUSD: &limit}
	}
	starts, ends := time.Now(), time.Now().Add(time.Hour)
	for _, tt := range []struct {
		name   string
		mutate func(*Policy)
		ok     bool
	}{
		{"rolling needs days", func(p *Policy) { p.WindowKind = WindowRolling }, false},
		{"rolling 7 days", func(p *Policy) { p.WindowKind = WindowRolling; p.RollingDays = days(7) }, true},
		{"rolling too long", func(p *Policy) { p.WindowKind = WindowRolling; p.RollingDays = days(91) }, false},
		{"days on a month", func(p *Policy) { p.WindowKind = WindowCalendarMonth; p.RollingDays = days(7) }, false},
		{"range needs both ends", func(p *Policy) { p.WindowKind = WindowDateRange; p.StartsAt = &starts }, false},
		{"range backwards", func(p *Policy) { p.WindowKind = WindowDateRange; p.StartsAt = &ends; p.EndsAt = &starts }, false},
		{"range", func(p *Policy) { p.WindowKind = WindowDateRange; p.StartsAt = &starts; p.EndsAt = &ends }, true},
		{"range fields on a week", func(p *Policy) { p.WindowKind = WindowCalendarWeek; p.StartsAt = &starts; p.EndsAt = &ends }, false},
		{"zone", func(p *Policy) { p.WindowKind = WindowCalendarWeek; p.TimeZone = "Asia/Ho_Chi_Minh" }, true},
		{"bad zone", func(p *Policy) { p.WindowKind = WindowCalendarWeek; p.TimeZone = "Mars/Olympus" }, false},
		{"server local zone", func(p *Policy) { p.TimeZone = "Local" }, false},
		{"unknown kind", func(p *Policy) { p.WindowKind = "fortnight" }, false},
		{"per-member team allowance", func(p *Policy) {
			team := uint(3)
			p.ScopeKind, p.ScopeID, p.OrganizationID, p.Allocation = ScopeTeam, &team, p.ScopeID, AllocationPerUser
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := base()
			tt.mutate(&p)
			if err := ValidatePolicy(p); (err == nil) != tt.ok {
				t.Fatalf("ValidatePolicy = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestComparableAncestorNeedsTheSamePeriod(t *testing.T) {
	org, team := uint(1), uint(2)
	hundred, twoHundred := decimal.NewFromInt(100), decimal.NewFromInt(200)
	parent := Policy{ID: 1, ScopeKind: ScopeOrganization, ScopeID: &org, Enabled: true, Allocation: AllocationShared, WindowKind: WindowRolling, RollingDays: days(7), TimeZone: "UTC", LimitUSD: &hundred}
	child := Policy{ID: 2, ScopeKind: ScopeTeam, ScopeID: &team, OrganizationID: &org, Enabled: true, Allocation: AllocationShared, WindowKind: WindowRolling, RollingDays: days(7), TimeZone: "UTC", LimitUSD: &twoHundred}
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 1 {
		t.Fatalf("same rolling period must clamp: %+v", got)
	}
	child.RollingDays = days(30)
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 0 {
		t.Fatalf("7 and 30 rolling days are independent: %+v", got)
	}
	child.RollingDays = days(7)
	child.TimeZone = "Asia/Ho_Chi_Minh"
	if got := ValidateAgainstAncestors(child, []Policy{parent}); len(got) != 0 {
		t.Fatalf("different zones are independent: %+v", got)
	}
}
