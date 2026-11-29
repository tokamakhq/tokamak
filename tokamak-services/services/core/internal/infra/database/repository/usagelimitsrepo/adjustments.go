package usagelimitsrepo

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/core/internal/domain/usagelimits"
)

// ExtendWindow raises one open window's USD allowance. It
// takes the same advisory lock admission takes before it reads a window, so an
// extension and a concurrent request serialise: the request sees either the
// old limit or the new one, never a half-applied row.
func (r *Repository) ExtendWindow(ctx context.Context, id int64, now time.Time, adjustment usagelimits.WindowAdjustment) (*usagelimits.Window, error) {
	var window usagelimits.Window
	err := r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&window, id).Error; err != nil {
			return err
		}
		var policy usagelimits.Policy
		if err := tx.First(&policy, window.PolicyID).Error; err != nil {
			return err
		}
		if err := lockWindowSubject(tx, policy, window.SubjectKey); err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&window, id).Error; err != nil {
			return err
		}
		if window.Status != "active" || window.WindowStart.After(now) || !window.WindowEnd.After(now) {
			return usagelimits.ErrWindowNotOpen
		}
		if err := usagelimits.ValidateExtension(policy, window.ExtraCostUSD, adjustment.AmountUSD); err != nil {
			return err
		}
		if err := tx.Model(&usagelimits.Window{}).Where("id = ?", window.ID).Updates(map[string]any{
			"extra_cost_usd": gorm.Expr("extra_cost_usd + ?", adjustment.AmountUSD),
			"updated_at":     now,
		}).Error; err != nil {
			return err
		}
		adjustment.PolicyID, adjustment.WindowID, adjustment.SubjectKey = window.PolicyID, window.ID, window.SubjectKey
		adjustment.Kind = usagelimits.AdjustmentExtend
		adjustment.CreatedAt = now
		if err := tx.Create(&adjustment).Error; err != nil {
			return err
		}
		return tx.First(&window, id).Error
	})
	if err != nil {
		return nil, err
	}
	return &window, nil
}

func (r *Repository) ListWindowAdjustments(ctx context.Context, policyID int64, limit int) ([]usagelimits.WindowAdjustment, error) {
	out := []usagelimits.WindowAdjustment{}
	err := r.conn(ctx).WithContext(ctx).Table("usage_limit_window_adjustments a").
		Select(`a.*, COALESCE(NULLIF(u.name, ''), NULLIF(split_part(COALESCE(NULLIF(u.username, ''), u.email, ''), '@', 1), ''), '') AS actor_name`).
		Joins("LEFT JOIN users u ON u.id = a.actor_user_id").
		Where("a.policy_id = ?", policyID).
		Order("a.created_at DESC, a.id DESC").Limit(limit).Find(&out).Error
	return out, err
}
