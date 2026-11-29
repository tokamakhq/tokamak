package outcomerepo

import (
	"context"
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"tokamak/core/internal/domain/outcome"
)

func (r *Repository) Verify(ctx context.Context, a outcome.Actor, id int64, v outcome.Verification) (outcome.Outcome, error) {
	var o outcome.Outcome
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND organization_id=?", id, a.OrganizationID).First(&o).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return conflict(ctx, "outcome unavailable in this organization")
			}
			return err
		}
		if o.Revision != v.ExpectedRevision {
			return conflict(ctx, "outcome revision changed")
		}
		o.Revision++
		o.AcceptanceStatus = v.Status
		o.RubricVersion = v.RubricVersion
		if err := tx.Model(&o).Updates(map[string]any{"revision": o.Revision, "acceptance_status": v.Status, "rubric_version": v.RubricVersion}).Error; err != nil {
			return err
		}
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO outcome_revisions(outcome_id,revision,actor,reason,payload) VALUES(?,?,?,?,?::jsonb)`, o.ID, o.Revision, a.Namespace(), v.Reason, string(body)).Error
	})
	return o, err
}
