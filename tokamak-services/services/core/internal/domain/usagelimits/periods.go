package usagelimits

import (
	"strings"
	"time"

	"github.com/shopspring/decimal"

	// Budgets name IANA zones, and the runtime image is not guaranteed to ship
	// a zoneinfo database; without one LoadLocation would refuse every zone but
	// UTC and a valid "Asia/Ho_Chi_Minh" would read as a client error.
	_ "time/tzdata"
)

// Period kinds added with the calendar-period budgets. The calendar
// kinds and the rolling buckets follow the policy's TimeZone; fixed windows
// and date ranges are absolute instants.
const (
	WindowCalendarWeek    WindowKind = "calendar_week"
	WindowCalendarQuarter WindowKind = "calendar_quarter"
	WindowCalendarYear    WindowKind = "calendar_year"
	// WindowRolling caps the trailing RollingDays days. Usage is kept as one
	// window row per local calendar day (a bucket); a check sums the buckets
	// inside the trailing range, so the oldest day's spend is released at
	// local midnight rather than recomputed from raw usage.
	WindowRolling WindowKind = "rolling"
	// WindowDateRange is one window over [StartsAt, EndsAt). The policy matches
	// no request outside that range and never renews.
	WindowDateRange WindowKind = "date_range"
)

// MaxRollingDays bounds the trailing range, and with it the number of bucket
// rows one check sums.
const MaxRollingDays = 90

// DefaultTimeZone keeps every earlier-schema calendar policy on its UTC bounds.
const DefaultTimeZone = "UTC"

// IsCalendarKind reports the kinds whose bounds are calendar boundaries in the
// policy's zone. A calendar period has no fixed length, so it is compared
// against a parent only when both use the same kind in the same zone.
func IsCalendarKind(kind WindowKind) bool {
	switch kind {
	case WindowCalendarMonth, WindowCalendarWeek, WindowCalendarQuarter, WindowCalendarYear:
		return true
	default:
		// values not listed above need no handling here
	}
	return false
}

// IsZoned reports whether the policy's TimeZone moves its bounds.
func IsZoned(kind WindowKind) bool {
	return IsCalendarKind(kind) || kind == WindowRolling
}

// Location is the policy's zone. An empty or unknown name is UTC: writes
// validate the zone, so an unknown one can only be a row written by hand, and
// UTC is the earlier-schema behaviour.
func (p Policy) Location() *time.Location {
	name := strings.TrimSpace(p.TimeZone)
	if name == "" || name == DefaultTimeZone {
		return time.UTC
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

// PeriodBounds returns the bounds of the window a request at now opens. For a
// rolling policy that is the local day's bucket, not the trailing range; see
// RollingRangeStart. Existing windows retain their bounds when a policy
// changes; the new period takes effect when the next window opens.
func PeriodBounds(policy Policy, now time.Time) (time.Time, time.Time) {
	kind := NormalizedWindowKind(policy.WindowKind)
	switch kind {
	case WindowDateRange:
		if policy.StartsAt != nil && policy.EndsAt != nil {
			return *policy.StartsAt, *policy.EndsAt
		}
	case WindowRolling:
		start := localDayStart(now, policy.Location())
		return start, start.AddDate(0, 0, 1)
	default:
		// values not listed above need no handling here
	}
	if IsCalendarKind(kind) {
		local := now.In(policy.Location())
		var start time.Time
		switch kind {
		case WindowCalendarWeek:
			// Weeks start on Monday (ISO 8601).
			offset := (int(local.Weekday()) + 6) % 7
			start = time.Date(local.Year(), local.Month(), local.Day()-offset, 0, 0, 0, 0, local.Location())
			return start, start.AddDate(0, 0, 7)
		case WindowCalendarQuarter:
			month := time.Month((int(local.Month())-1)/3*3 + 1)
			start = time.Date(local.Year(), month, 1, 0, 0, 0, 0, local.Location())
			return start, start.AddDate(0, 3, 0)
		case WindowCalendarYear:
			start = time.Date(local.Year(), time.January, 1, 0, 0, 0, 0, local.Location())
			return start, start.AddDate(1, 0, 0)
		default:
			start = time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, local.Location())
			return start, start.AddDate(0, 1, 0)
		}
	}
	return now, now.Add(time.Duration(policy.WindowSeconds) * time.Second)
}

// RollingRangeStart is the start of the oldest bucket a rolling check at now
// counts: local midnight RollingDays-1 days before today, so "7 days" means
// today plus the six days before it.
func RollingRangeStart(policy Policy, now time.Time) time.Time {
	days := 1
	if policy.RollingDays != nil && *policy.RollingDays > 0 {
		days = *policy.RollingDays
	}
	return localDayStart(now, policy.Location()).AddDate(0, 0, -(days - 1))
}

// ActiveAt reports whether a date-range policy covers now. Every other kind is
// always active; its windows renew.
func (p Policy) ActiveAt(now time.Time) bool {
	if NormalizedWindowKind(p.WindowKind) != WindowDateRange {
		return true
	}
	if p.StartsAt == nil || p.EndsAt == nil {
		return false
	}
	return !now.Before(*p.StartsAt) && now.Before(*p.EndsAt)
}

// localDayStart is midnight of now's day in loc. AddDate on a local midnight
// stays on local midnights across DST changes, so a 23 h or 25 h day is still
// exactly one bucket.
func localDayStart(now time.Time, loc *time.Location) time.Time {
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
}

// samePeriod reports whether two policies of the same kind count usage over
// the same stretch of time, which is what makes one a comparable ancestor of
// the other.
func samePeriod(a, b Policy) bool {
	kind := NormalizedWindowKind(a.WindowKind)
	if kind != NormalizedWindowKind(b.WindowKind) {
		return false
	}
	if IsZoned(kind) && a.Location().String() != b.Location().String() {
		return false
	}
	switch kind {
	case WindowRolling:
		return a.RollingDays != nil && b.RollingDays != nil && *a.RollingDays == *b.RollingDays
	case WindowDateRange:
		return a.StartsAt != nil && b.StartsAt != nil && a.EndsAt != nil && b.EndsAt != nil &&
			a.StartsAt.Equal(*b.StartsAt) && a.EndsAt.Equal(*b.EndsAt)
	default:
		// values not listed above need no handling here
	}
	return true
}

// RollingSummary is a rolling policy's state at one instant.
type RollingSummary struct {
	Used     Amount
	Reserved Amount
	// PeriodStart is the oldest counted bucket's start; PeriodEnd is the next
	// local midnight, when that bucket leaves the range.
	PeriodStart time.Time
	PeriodEnd   time.Time
	// NextReleaseUSD is the settled spend PeriodEnd releases.
	NextReleaseUSD *decimal.Decimal
}

// SummarizeRolling sums the buckets inside the trailing range at now. Buckets
// outside it are ignored, so callers may pass a wider set.
func SummarizeRolling(policy Policy, buckets []Window, now time.Time) RollingSummary {
	start := RollingRangeStart(policy, now)
	out := RollingSummary{
		Used:        Amount{CostUSD: decimal.Zero},
		Reserved:    Amount{CostUSD: decimal.Zero},
		PeriodStart: start,
		PeriodEnd:   localDayStart(now, policy.Location()).AddDate(0, 0, 1),
	}
	release := decimal.Zero
	for _, bucket := range buckets {
		if bucket.Status != "active" || bucket.WindowStart.Before(start) || bucket.WindowStart.After(now) {
			continue
		}
		out.Used.Requests += bucket.UsedRequests
		out.Used.TotalTokens += bucket.UsedTotalTokens
		out.Used.CostUSD = out.Used.CostUSD.Add(bucket.UsedCostUSD)
		out.Reserved.Requests += bucket.ReservedRequests
		out.Reserved.TotalTokens += bucket.ReservedTotalTokens
		out.Reserved.CostUSD = out.Reserved.CostUSD.Add(bucket.ReservedCostUSD)
		if bucket.WindowStart.Equal(start) {
			release = release.Add(bucket.UsedCostUSD)
		}
	}
	out.NextReleaseUSD = &release
	return out
}
