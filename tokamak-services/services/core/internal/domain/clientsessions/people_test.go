package clientsessions

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

func TestPreviousWindowStaysInsideRetention(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	q := tokenusage.AnalyticsQuery{StartDate: now.Add(-7 * 24 * time.Hour), EndDate: now}
	prev, ok := previousWindow(q, now)
	if !ok || !prev.EndDate.Equal(q.StartDate) || !prev.StartDate.Equal(now.Add(-14*24*time.Hour)) {
		t.Fatalf("previous window: %v %v %v", ok, prev.StartDate, prev.EndDate)
	}
	wide := tokenusage.AnalyticsQuery{StartDate: now.Add(-60 * 24 * time.Hour), EndDate: now}
	if _, ok := previousWindow(wide, now); ok {
		t.Fatal("a previous window before retention was offered")
	}
}

func TestBucketsAreFixedAndComplete(t *testing.T) {
	for secs, want := range map[float64]string{0: "<1m", 59: "<1m", 60: "1–5m", 299: "1–5m", 1800: "30m–2h", 7199: "30m–2h", 7200: "2–8h", 99999: ">8h"} {
		if got := BucketLength(secs); got != want {
			t.Fatalf("BucketLength(%v) = %q, want %q", secs, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0", 1: "1–2", 2: "1–2", 3: "3–5", 10: "6–10", 11: "11–30", 31: ">30"} {
		if got := BucketPrompts(n); got != want {
			t.Fatalf("BucketPrompts(%d) = %q, want %q", n, got, want)
		}
	}
	out := CompleteBuckets(map[string]int64{"1–5m": 3}, LengthLabels())
	if len(out) != len(LengthBuckets) || out[1] != (Bucket{Label: "1–5m", Sessions: 3}) || out[0].Sessions != 0 {
		t.Fatalf("complete buckets: %+v", out)
	}
}

func TestSortMemberStatsOrders(t *testing.T) {
	rows := []MemberStats{
		{Member: Member{UserID: 1, Name: "b"}, ActiveSeconds: 10, Prompts: 5, AttributedCostUSD: decimal.NewFromInt(1), APIErrors: 0, LastSeenAt: time.Unix(10, 0)},
		{Member: Member{UserID: 2, Name: "a"}, ActiveSeconds: 10, Prompts: 9, AttributedCostUSD: decimal.NewFromInt(3), APIErrors: 2, LastSeenAt: time.Unix(5, 0)},
		{Member: Member{UserID: 3, Name: "c"}, ActiveSeconds: 50, Prompts: 1, AttributedCostUSD: decimal.NewFromInt(2), APIErrors: 1, LastSeenAt: time.Unix(20, 0)},
	}
	first := func(sortBy string) uint {
		cp := append([]MemberStats(nil), rows...)
		sortMemberStats(cp, sortBy)
		return cp[0].UserID
	}
	if first("active") != 3 || first("cost") != 2 || first("prompts") != 2 || first("errors") != 2 || first("last_seen") != 3 {
		t.Fatalf("orders: active=%d cost=%d prompts=%d errors=%d last_seen=%d", first("active"), first("cost"), first("prompts"), first("errors"), first("last_seen"))
	}
	// Ties on active time fall back to the name.
	cp := append([]MemberStats(nil), rows[:2]...)
	sortMemberStats(cp, "active")
	if cp[0].UserID != 2 {
		t.Fatalf("tie-break by name failed: %d", cp[0].UserID)
	}
}

func TestLocalDaysAndFillSeriesAlignToTheCallerCalendar(t *testing.T) {
	// UTC+7: 2026-09-17T20:00Z is already the 18th locally.
	start := time.Date(2026, 9, 15, 20, 0, 0, 0, time.UTC)
	end := time.Date(2026, 9, 17, 20, 0, 0, 0, time.UTC)
	days := localDays(start, end, 420)
	if len(days) != 3 || days[0] != "2026-09-16" || days[2] != "2026-09-18" {
		t.Fatalf("local days = %v", days)
	}
	filled := fillSeries([]SeriesPoint{{Date: "2026-09-17", Sessions: 2}}, days)
	if len(filled) != 3 || filled[1].Sessions != 2 || filled[0].Sessions != 0 || filled[2].Date != "2026-09-18" {
		t.Fatalf("fill = %+v", filled)
	}
	if got := padDaily([]float64{1}, 3); len(got) != 3 || got[0] != 1 {
		t.Fatalf("pad = %v", got)
	}
}
