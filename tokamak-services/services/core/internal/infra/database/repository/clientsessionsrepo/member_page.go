package clientsessionsrepo

import (
	"context"
	"time"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

func (repository *Repository) MemberPage(ctx context.Context, query tokenusage.AnalyticsQuery, options clientsessions.ListOptions, now time.Time) ([]clientsessions.ActivityMember, bool, error) {
	if query.Scope.OrganizationID == nil || *query.Scope.OrganizationID == 0 || options.Limit < 1 || options.Limit > 100 || options.Offset < 0 || options.Offset > 100000 {
		return nil, false, clientsessions.ErrFilter
	}
	orders := map[string]string{"active": "activity.active_seconds", "cost": "activity.metered_cost_usd", "prompts": "activity.prompts", "last_seen": "activity.last_seen_at", "errors": "activity.api_errors", "sessions": "activity.sessions"}
	order, valid := orders[options.Sort]
	if !valid {
		return nil, false, clientsessions.ErrFilter
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(query.Scope, "s")
	base := append([]interface{}{query.StartDate, query.EndDate}, args...)
	var rows []clientsessions.ActivityMember
	err := repository.db.WithContext(ctx).Raw(sessCTE(where)+`
 SELECT activity.*, COALESCE(u.name, '') AS name, COALESCE(u.email, '') AS email
 FROM (SELECT user_id, MAX(last_seen_at) AS last_seen_at, COUNT(*) AS sessions,
       SUM(prompts) AS prompts, SUM(api_requests) AS api_requests, SUM(api_errors) AS api_errors,
       SUM(active_seconds) AS active_seconds, SUM(metered_cost_usd) AS metered_cost_usd,
       SUM(reported_cost_usd) AS reported_cost_usd
       FROM sess GROUP BY user_id) activity
 JOIN users u ON u.id = activity.user_id
 ORDER BY `+order+` DESC, activity.user_id LIMIT ? OFFSET ?`, append(base, options.Limit+1, options.Offset)...).Scan(&rows).Error
	if err != nil {
		return nil, false, repoError(ctx, err)
	}
	more := len(rows) > options.Limit
	if more {
		rows = rows[:options.Limit]
	}
	for index := range rows {
		rows[index].LastSeenAt = rows[index].LastSeenAt.UTC()
	}
	return rows, more, nil
}
