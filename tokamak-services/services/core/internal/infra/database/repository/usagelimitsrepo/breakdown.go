package usagelimitsrepo

import (
	"context"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/usagelimits"
)

// SpendRows walks the policy's windows in the period to their finalized
// reservations, and each reservation to the usage row that carried it
// (token_usage.usage_limit_reservation_group_id). The spend is the
// reservation's actual cost — the figure the budget counted — and one usage
// row names the member and model, so a group with several rows is not counted
// twice.
func (r *Repository) SpendRows(ctx context.Context, policy usagelimits.Policy, since, now time.Time, userID *string) ([]usagelimits.SpendRow, error) {
	windows := `w.policy_id = ? AND w.status = 'active' AND w.window_start >= ? AND w.window_start <= ?`
	args := []any{policy.ID, since, now}
	if usagelimits.NormalizedWindowKind(policy.WindowKind) != usagelimits.WindowRolling {
		// Every other kind has one current window per subject: the one open now.
		windows = `w.policy_id = ? AND w.status = 'active' AND w.window_start <= ? AND w.window_end > ?`
		args = []any{policy.ID, now, now}
	}
	userFilter := ""
	if userID != nil {
		userFilter = " AND tu.user_id = ?"
		args = append(args, *userID)
	}
	var rows []usagelimits.SpendRow
	err := r.conn(ctx).WithContext(ctx).Raw(`
		SELECT tu.user_id, `+memberNameSQL+` AS name, tu.model,
		       CASE WHEN u.auth_provider = 'service_account' THEN 'agent' ELSE '' END AS principal_kind,
		       count(*) AS requests, COALESCE(sum(r.actual_cost_usd), 0) AS spend_usd
		  FROM usage_limit_windows w
		  JOIN usage_limit_reservations r ON r.window_id = w.id AND r.status = 'finalized'
		  JOIN LATERAL (SELECT t.user_id, t.model FROM token_usage t
		                 WHERE t.usage_limit_reservation_group_id = r.group_id
		                 ORDER BY t.id LIMIT 1) tu ON true
		  LEFT JOIN users u ON u.id::text = tu.user_id
		 WHERE `+windows+userFilter+`
		 GROUP BY 1, 2, 3, 4`, args...).Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget spend", "7e2f4c19-0a3b-4d58-9c61-b2e8f5a0d347")
	}
	return rows, nil
}

// memberNameSQL is memberDisplayNameSQL's name expression for a LEFT JOINed u.
const memberNameSQL = `COALESCE(NULLIF(u.name, ''), NULLIF(split_part(COALESCE(NULLIF(u.username, ''), u.email, ''), '@', 1), ''), 'Member ' || tu.user_id)`
