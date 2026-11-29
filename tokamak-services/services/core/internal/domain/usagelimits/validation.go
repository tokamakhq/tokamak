package usagelimits

import (
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// ErrPolicyNotFound is returned by write paths when the target policy does
// not exist, so handlers can shape it as 404.
var ErrPolicyNotFound = errors.New("usage limit policy not found")

// ValidationError marks client-input policy errors so handlers can return
// 400 with the message, while unexpected persistence errors stay opaque.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func NewValidationError(format string, args ...any) *ValidationError {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// MaxLimitUSDExclusive mirrors the numeric(12,6) limit_usd column: six
// integer digits, so any value >= 10^6 overflows at INSERT time.
var MaxLimitUSDExclusive = decimal.New(1, 6)

// limitUSDScale is the fractional-digit capacity of numeric(12,6); more
// digits than this also raises SQLSTATE 22003 at INSERT time.
const limitUSDScale = 6

// MaxWindowSeconds caps policy windows at one year — far beyond any real
// metering window, comfortably below the integer column ceiling.
const MaxWindowSeconds = 366 * 24 * 60 * 60

// MaxPolicyNameLength mirrors usage_limit_policies.name.
const MaxPolicyNameLength = 120

// ValidatePolicy checks the exact policy snapshot about to be persisted.
// Every rejection is a *ValidationError.
func ValidatePolicy(policy Policy) error {
	switch policy.ScopeKind {
	case ScopePlatform:
		if policy.ScopeID != nil {
			return NewValidationError("platform policies must not include scope_id")
		}
	case ScopeOrganization, ScopeUser, ScopeTeam, ScopeAgent:
		if policy.ScopeID == nil || *policy.ScopeID == 0 {
			return NewValidationError("non-platform policies require scope_id")
		}
	default:
		return NewValidationError("invalid scope_kind")
	}
	if policy.OrganizationID != nil && (*policy.OrganizationID == 0 || (policy.ScopeKind != ScopeUser && policy.ScopeKind != ScopeTeam && policy.ScopeKind != ScopeAgent)) {
		return NewValidationError("organization_id is only valid for organization-bound member, team or agent budgets")
	}
	if policy.ScopeKind == ScopeTeam && policy.OrganizationID == nil {
		return NewValidationError("team budgets require organization_id")
	}
	if policy.ScopeKind == ScopeAgent && policy.OrganizationID == nil {
		return NewValidationError("agent budgets require organization_id")
	}
	// A team budget is one shared pool by default. per_user gives every member
	// whose key is attributed to the team their own allowance of the same size
	// ("each member of Robot Control may spend $50 a week"), keyed on the
	// request's user exactly like an organization per_user budget. A team
	// service-account key has no human user: its requests carry user 0, so all
	// of the team's service-account traffic shares the one `user:0` allowance
	// (the workspace labels it "Service-account allocation"), as it already
	// does under an organization per_user budget.
	if policy.Allocation != AllocationShared && policy.Allocation != AllocationPerUser && policy.Allocation != AllocationPerTag {
		return NewValidationError("invalid allocation")
	}
	if err := validateTagFields(policy); err != nil {
		return err
	}
	if policy.EnforcementMode != EnforcementObserve && policy.EnforcementMode != EnforcementBlock {
		return NewValidationError("invalid enforcement_mode")
	}
	if err := validatePeriod(policy); err != nil {
		return err
	}
	if err := validateModelSet(policy); err != nil {
		return err
	}
	if err := validateAlertThresholds(policy); err != nil {
		return err
	}
	if policy.Name != nil && len([]rune(*policy.Name)) > MaxPolicyNameLength {
		return NewValidationError("name must be at most %d characters", MaxPolicyNameLength)
	}
	if policy.WindowSeconds <= 0 {
		return NewValidationError("window_seconds must be positive")
	}
	if policy.WindowSeconds > MaxWindowSeconds {
		return NewValidationError("window_seconds must be at most %d (one year)", MaxWindowSeconds)
	}
	if policy.LimitUSD == nil && policy.LimitRequests == nil && policy.LimitTotalTokens == nil {
		return NewValidationError("at least one limit is required")
	}
	if policy.LimitUSD != nil {
		if policy.LimitUSD.IsNegative() {
			return NewValidationError("limit_usd must be non-negative")
		}
		if policy.LimitUSD.GreaterThanOrEqual(MaxLimitUSDExclusive) {
			return NewValidationError("limit_usd must be less than %s", MaxLimitUSDExclusive.String())
		}
		// Exponent() reflects how the decimal was constructed, not its
		// canonical form — "0.000000" carries exponent -6 and 0 carries 0;
		// both fit. The strict `<` only rejects values declaring more
		// fractional digits than the column stores (e.g. 0.0000001).
		if policy.LimitUSD.Exponent() < -limitUSDScale {
			return NewValidationError("limit_usd supports at most %d decimal places", limitUSDScale)
		}
	}
	if policy.LimitRequests != nil && *policy.LimitRequests < 0 {
		return NewValidationError("limit_requests must be non-negative")
	}
	if policy.LimitTotalTokens != nil && *policy.LimitTotalTokens < 0 {
		return NewValidationError("limit_total_tokens must be non-negative")
	}
	return nil
}

// validatePeriod checks the kind and the fields that belong to it. Each extra
// field is required by exactly one kind and refused on every other, so a row
// can never carry a stale rolling_days or range that a later kind change would
// silently resurrect.
func validatePeriod(policy Policy) error {
	kind := NormalizedWindowKind(policy.WindowKind)
	switch kind {
	case WindowFixed, WindowCalendarMonth, WindowCalendarWeek, WindowCalendarQuarter, WindowCalendarYear, WindowRolling, WindowDateRange:
	default:
		return NewValidationError("invalid window_kind")
	}
	if kind == WindowRolling {
		if policy.RollingDays == nil || *policy.RollingDays < 1 || *policy.RollingDays > MaxRollingDays {
			return NewValidationError("rolling budgets require rolling_days between 1 and %d", MaxRollingDays)
		}
	} else if policy.RollingDays != nil {
		return NewValidationError("rolling_days is only valid for rolling budgets")
	}
	if kind == WindowDateRange {
		if policy.StartsAt == nil || policy.EndsAt == nil {
			return NewValidationError("date_range budgets require starts_at and ends_at")
		}
		if !policy.EndsAt.After(*policy.StartsAt) {
			return NewValidationError("ends_at must be after starts_at")
		}
	} else if policy.StartsAt != nil || policy.EndsAt != nil {
		return NewValidationError("starts_at and ends_at are only valid for date_range budgets")
	}
	return ValidateTimeZone(policy.TimeZone)
}

// ValidateTimeZone accepts an IANA zone name. "Local" is refused: it means the
// server's zone, which is not something a customer chose.
func ValidateTimeZone(name string) error {
	if name == "" || name == DefaultTimeZone {
		return nil
	}
	if len(name) > 64 || name == "Local" {
		return NewValidationError("invalid time_zone")
	}
	if _, err := time.LoadLocation(name); err != nil {
		return NewValidationError("invalid time_zone %q", name)
	}
	return nil
}
