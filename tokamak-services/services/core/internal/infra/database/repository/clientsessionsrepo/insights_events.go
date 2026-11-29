package clientsessionsrepo

import (
	"context"
	"database/sql"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/clientsessions"
)

// insightsEventsCustomPlan runs insightsEvents planned for this request's
// bounds. Once a connection caches the statement, PostgreSQL may switch to a
// generic plan that assumes a couple of events per session; on a large
// organization's data that plan was about three times slower. SET LOCAL confines the
// setting to one read-only transaction, so it never leaks to pooled
// connections or to other queries.
func (repository *Repository) insightsEventsCustomPlan(ctx context.Context, where string, arguments []interface{}, out *clientsessions.Insights) error {
	return repository.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL plan_cache_mode = force_custom_plan").Error; err != nil {
			return err
		}
		return (&Repository{db: tx}).insightsEvents(ctx, where, arguments, out)
	}, &sql.TxOptions{ReadOnly: true})
}

func (repository *Repository) insightsEvents(ctx context.Context, where string, arguments []interface{}, out *clientsessions.Insights) error {
	query := sessCTE(where) + `, event_counts AS (
 SELECT CASE WHEN ` + kindSQL("api_request") + ` THEN 'model'
             WHEN ` + kindSQL("tool_result") + ` THEN 'tool' ELSE 'reliability' END AS category,
        CASE WHEN ` + kindSQL("api_request") + ` THEN e.model
             WHEN ` + kindSQL("tool_result") + ` THEN e.attrs->>'tool_name'
             WHEN e.kind = 'unknown' THEN regexp_replace(e.name, '^.*[.]', '') ELSE e.kind END AS key,
        COUNT(*) AS count
 FROM sess session JOIN client_telemetry_events e
   ON e.organization_id = session.organization_id AND e.user_id = session.user_id
  AND e.session_id = session.session_id
  AND e.occurred_at >= session.started_at AND e.occurred_at <= session.last_seen_at
 WHERE e.signal IN ('logs','traces') AND (
 (` + kindSQL("api_request") + ` AND e.model <> '')
 OR (` + kindSQL("tool_result") + ` AND jsonb_exists(e.attrs, 'tool_name'))
 OR ` + kindSQL("api_error") + ` OR ` + kindSQL("api_retries_exhausted") + ` OR ` + kindSQL("api_refusal") + `
 OR ` + kindSQL("compaction") + ` OR ` + kindSQL("subagent_completed") + ` OR ` + kindSQL("skill_activated") + `)
 GROUP BY 1, 2
 ), ranked AS (
 SELECT category, key, count, ROW_NUMBER() OVER (PARTITION BY category ORDER BY count DESC, key) AS rank
 FROM event_counts)
 SELECT category, key, count FROM ranked WHERE category = 'reliability' OR rank <= 12
 ORDER BY category, count DESC, key`
	var rows []struct {
		Category string
		Key      string
		Count    int64
	}
	if err := repository.db.WithContext(ctx).Raw(query, arguments...).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		switch row.Category {
		case "model":
			out.ByModel = append(out.ByModel, clientsessions.KeyCount{Key: row.Key, Count: row.Count})
		case "tool":
			out.ByTool = append(out.ByTool, clientsessions.KeyCount{Key: row.Key, Count: row.Count})
		case "reliability":
			switch row.Key {
			case "api_error":
				out.Reliability.APIErrors += row.Count
			case "api_retries_exhausted":
				out.Reliability.RetriesExhausted += row.Count
			case "api_refusal":
				out.Reliability.Refusals += row.Count
			case "compaction":
				out.Reliability.Compactions += row.Count
			case "subagent_completed":
				out.Reliability.SubagentsCompleted += row.Count
			case "skill_activated":
				out.Reliability.SkillActivations += row.Count
			}
		}
	}
	return nil
}
