package usagelimitsrepo

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/core/internal/domain/usagelimits"
)

// NotificationKindBudgetThreshold is the outbox kind a threshold crossing
// enqueues.
const NotificationKindBudgetThreshold = "budget.threshold"

// emitThresholdEventsTx records every alert threshold the just-finalized
// reservations carried their budgets across, and enqueues one notification per
// new event. before is the settled usage without this settlement: after minus
// actual. The unique key makes a concurrent or replayed settlement a no-op.
func emitThresholdEventsTx(tx *gorm.DB, reservations []usagelimits.Reservation, actual usagelimits.Amount, now time.Time) error {
	for _, reservation := range reservations {
		var policy usagelimits.Policy
		if err := tx.First(&policy, reservation.PolicyID).Error; err != nil {
			return err
		}
		// A per-tag allowance belongs to one of an agent's own end users, of
		// which there may be thousands; nobody here can act on one of them
		// running low, so only the agent's pooled budgets alert.
		if len(policy.AlertThresholds) == 0 || policy.Allocation == usagelimits.AllocationPerTag {
			continue
		}
		var window usagelimits.Window
		if err := tx.First(&window, reservation.WindowID).Error; err != nil {
			return err
		}
		policy = usagelimits.WithWindowExtra(policy, window)
		after := windowUsed(window)
		periodStart, periodEnd := window.WindowStart, window.WindowEnd
		if usagelimits.NormalizedWindowKind(policy.WindowKind) == usagelimits.WindowRolling {
			at := now
			if at.Before(window.WindowStart) {
				at = window.WindowStart
			}
			buckets, err := rollingBuckets(tx, policy, window.SubjectKey, at)
			if err != nil {
				return err
			}
			summary := usagelimits.SummarizeRolling(policy, buckets, at)
			after = summary.Used
			// One alert per threshold per local day: the day's bucket, not the
			// sliding range start, is the period that keys it.
			periodStart, _ = usagelimits.PeriodBounds(policy, at)
			periodEnd = summary.PeriodEnd
		}
		before := usagelimits.Amount{
			Requests:    after.Requests - actual.Requests,
			TotalTokens: after.TotalTokens - actual.TotalTokens,
			CostUSD:     after.CostUSD.Sub(actual.CostUSD),
		}
		for _, crossing := range usagelimits.CrossedThresholds(policy, before, after) {
			event := usagelimits.Event{
				PolicyID:       policy.ID,
				OrganizationID: policyOrganization(policy),
				SubjectKey:     window.SubjectKey,
				PeriodStart:    periodStart,
				PeriodEnd:      periodEnd,
				Kind:           usagelimits.EventKindThreshold,
				Threshold:      crossing.Threshold,
				Dimension:      crossing.Dimension,
				Used:           crossing.Used,
				Limit:          crossing.Limit,
				OccurredAt:     now,
			}
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&event)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				continue
			}
			if err := tx.Exec(`INSERT INTO notification_outbox (kind, organization_id, budget_event_id) VALUES (?, ?, ?)`,
				NotificationKindBudgetThreshold, event.OrganizationID, event.ID).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// policyOrganization is the organization a budget belongs to; nil for a
// platform policy or a legacy global member policy.
func policyOrganization(policy usagelimits.Policy) *uint {
	if policy.ScopeKind == usagelimits.ScopeOrganization {
		return policy.ScopeID
	}
	return policy.OrganizationID
}
