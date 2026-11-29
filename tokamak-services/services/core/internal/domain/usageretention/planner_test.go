package usageretention

import (
	"testing"
	"time"
)

func TestPartitionNameAndParseRoundTrip(t *testing.T) {
	ts := time.Date(2026, 8, 29, 15, 4, 5, 0, time.UTC)
	name := PartitionName(ts)
	if name != "token_usage_y2026m08" {
		t.Fatalf("name = %q", name)
	}
	m, ok := ParsePartitionMonth(name)
	if !ok || !m.Equal(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("parse = %v %v", m, ok)
	}

	for _, bad := range []string{
		DefaultPartition,
		"token_usage",
		"token_usage_y2026m13",
		"token_usage_y2026m1",
		"token_usage_y2026m08_old",
		"other_table_y2026m08",
	} {
		if _, ok := ParsePartitionMonth(bad); ok {
			t.Fatalf("%q must not parse", bad)
		}
	}
}

func TestUpcomingMonths(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	months := UpcomingMonths(now, 1)
	if len(months) != 2 {
		t.Fatalf("len = %d", len(months))
	}
	if PartitionName(months[0]) != "token_usage_y2026m12" || PartitionName(months[1]) != "token_usage_y2027m01" {
		t.Fatalf("months = %v", months)
	}
	if got := len(UpcomingMonths(now, -3)); got != 1 {
		t.Fatalf("negative ahead: len = %d", got)
	}
}

func TestDroppable(t *testing.T) {
	now := time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC)

	// Retention off: nothing droppable.
	if Droppable("token_usage_y2020m01", now, 0) {
		t.Fatal("retention off must never drop")
	}
	// The DEFAULT partition is never droppable.
	if Droppable(DefaultPartition, now, 30) {
		t.Fatal("default partition must never drop")
	}
	// A month wholly past the cutoff drops (June ends 2026-07-01;
	// cutoff at 30 days is 2026-07-30).
	if !Droppable("token_usage_y2026m06", now, 30) {
		t.Fatal("june must drop at 30d retention")
	}
	// July ends 2026-08-01, after the cutoff minus 30d? cutoff = 07-30;
	// month end 08-01 is after it — must be kept.
	if Droppable("token_usage_y2026m07", now, 30) {
		t.Fatal("july still holds in-window rows")
	}
	// The current month never drops.
	if Droppable("token_usage_y2026m08", now, 1) {
		t.Fatal("current month must never drop")
	}
	// Boundary: month end exactly equal to the cutoff drops (all rows
	// strictly older than the cutoff).
	cutoffNow := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 30)
	if !Droppable("token_usage_y2026m07", cutoffNow, 30) {
		t.Fatal("month ending exactly at the cutoff must drop")
	}
}
