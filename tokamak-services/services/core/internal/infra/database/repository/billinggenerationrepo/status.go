package billinggenerationrepo

import (
	"context"

	"tokamak/core/internal/domain/billinggeneration"
	"tokamak/core/internal/domain/tokenusage"
)

var _ tokenusage.BillingStatusResolver = (*PostgresRepository)(nil)

// BillingStatuses implements tokenusage.BillingStatusResolver: for each
// execution id that has a billing attempt, the same derived status
// GET /v1/generation publishes, from the same two tables and the same rule
// (billinggeneration.DeriveStatus). Ids with no attempt are absent — the
// caller reads absence as not_billed.
//
// One query per page, never one per row: the usage listing pages at up to
// 1000 rows and this is called on the hot path of the spend history.
func (r *PostgresRepository) BillingStatuses(ctx context.Context, executionIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(executionIDs))
	if r == nil || len(executionIDs) == 0 {
		return out, nil
	}
	type statusRow struct {
		ExecutionID   string `gorm:"column:execution_id"`
		State         string `gorm:"column:attempt_state"`
		AdmissionKind string `gorm:"column:admission_kind"`
		HasResolution bool   `gorm:"column:has_resolution"`
	}
	var rows []statusRow
	err := r.conn(ctx).WithContext(ctx).Raw(`
SELECT a.execution_id::text            AS execution_id,
       a.state                         AS attempt_state,
       a.admission_kind                AS admission_kind,
       (res.execution_id IS NOT NULL)  AS has_resolution
  FROM billing_attempts a
  LEFT JOIN billing_settlement_resolutions res
         ON res.execution_id = a.execution_id
 WHERE a.execution_id::text IN ?`, executionIDs).Scan(&rows).Error
	if err != nil {
		return nil, r.fail(ctx, "resolve billing statuses", err, "5c0d7a9e-2b41-4f6e-9d83-7a1c2e5b9f04")
	}
	for _, row := range rows {
		out[row.ExecutionID] = string(billinggeneration.DeriveStatus(true, row.State, row.AdmissionKind, row.HasResolution))
	}
	return out, nil
}
