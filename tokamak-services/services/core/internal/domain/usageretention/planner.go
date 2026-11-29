// Package usageretention holds the pure planning math for token_usage's
// monthly partitions: canonical partition names, which
// upcoming months need partitions, and which existing partitions a
// retention window allows dropping. Everything here is side-effect free —
// the infra job (jobs.UsagePartitionJob) executes the plan.
package usageretention

import (
	"fmt"
	"time"
)

const (
	// PartitionPrefix matches the schema's naming scheme: token_usage_y2026m08.
	PartitionPrefix = "token_usage_y"
	// DefaultPartition is the catch-all created by the schema. It is never
	// dropped: it is the safety net for rows outside every monthly range.
	DefaultPartition = "token_usage_default"
)

// MonthStart returns the first instant of t's UTC month.
func MonthStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// PartitionName returns the canonical partition name for the month holding t.
func PartitionName(t time.Time) string {
	m := MonthStart(t)
	return fmt.Sprintf("%s%04dm%02d", PartitionPrefix, m.Year(), int(m.Month()))
}

// UpcomingMonths lists the month starts the maintainer must keep partitions
// for: the current month plus `ahead` future months. ahead < 0 is treated
// as 0.
func UpcomingMonths(now time.Time, ahead int) []time.Time {
	if ahead < 0 {
		ahead = 0
	}
	months := make([]time.Time, 0, ahead+1)
	m := MonthStart(now)
	for i := 0; i <= ahead; i++ {
		months = append(months, m.AddDate(0, i, 0))
	}
	return months
}

// ParsePartitionMonth inverts PartitionName. ok is false for the DEFAULT
// partition and any name outside the scheme.
func ParsePartitionMonth(name string) (time.Time, bool) {
	var year, month int
	if _, err := fmt.Sscanf(name, PartitionPrefix+"%4dm%2d", &year, &month); err != nil {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || year < 2000 || year > 9999 {
		return time.Time{}, false
	}
	m := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	// Reject names that don't round-trip (e.g. trailing garbage Sscanf
	// tolerated).
	if PartitionName(m) != name {
		return time.Time{}, false
	}
	return m, true
}

// Droppable reports whether the named partition holds only rows older than
// the retention window: its entire month range must end on or before the
// cutoff. retentionDays <= 0 means retention is off and nothing is
// droppable; the DEFAULT partition and foreign names never are.
func Droppable(name string, now time.Time, retentionDays int) bool {
	if retentionDays <= 0 {
		return false
	}
	m, ok := ParsePartitionMonth(name)
	if !ok {
		return false
	}
	monthEnd := m.AddDate(0, 1, 0)
	cutoff := now.UTC().AddDate(0, 0, -retentionDays)
	return !monthEnd.After(cutoff)
}
