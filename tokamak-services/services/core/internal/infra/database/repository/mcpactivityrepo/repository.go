package mcpactivityrepo

import (
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/mcpactivity"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) *Repository { return &Repository{db: db} }

func (r *Repository) Append(ctx context.Context, record mcpactivity.Record) error {
	err := r.db.WithContext(ctx).Exec(`INSERT INTO mcp_access_history
 (organization_id, actor_id, created_at, request_id, grant_id, trace_id, http_method, http_status, mcp_method, tool, outcome, duration_ms)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, record.OrganizationID, record.ActorID, record.CreatedAt, record.RequestID, record.GrantID, record.TraceID, record.HTTPMethod, record.HTTPStatus, record.MCPMethod, record.Tool, record.Outcome, record.DurationMS).Error
	if err == nil {
		return nil
	}
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "append MCP activity", "d52d4fc6-321e-4dd3-aa32-448f2e700141")
}

func (r *Repository) Read(ctx context.Context, query mcpactivity.Query) (mcpactivity.Page, error) {
	page := mcpactivity.Page{Records: []mcpactivity.Record{}}
	where, args := "organization_id = ? AND created_at >= ?", []any{query.OrganizationID, query.Since}
	if query.ActorID > 0 {
		where += " AND actor_id = ?"
		args = append(args, query.ActorID)
	}
	if query.Outcome != "" {
		where += " AND outcome = ?"
		args = append(args, query.Outcome)
	}
	err := r.db.WithContext(ctx).Raw(`SELECT COUNT(*) AS requests,
 COUNT(*) FILTER (WHERE outcome = 'success') AS successful,
 COUNT(*) FILTER (WHERE outcome IN ('denied','rate_limited')) AS denied,
 COUNT(*) FILTER (WHERE outcome IN ('error','timeout','panic')) AS failed,
 COALESCE(AVG(duration_ms),0) AS average_duration_ms,
 COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms),0) AS p95_duration_ms
 FROM mcp_access_history WHERE `+where, args...).Scan(&page.Summary).Error
	if err != nil {
		return page, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "summarize MCP activity", "211f81d6-82f8-4944-a89d-8b5163810141")
	}
	if query.BeforeID > 0 {
		where += " AND id < ?"
		args = append(args, query.BeforeID)
	}
	args = append(args, query.Limit+1)
	err = r.db.WithContext(ctx).Raw(`SELECT id, actor_id, created_at, request_id, grant_id, trace_id, http_method, http_status, mcp_method, tool, outcome, duration_ms
 FROM mcp_access_history WHERE `+where+` ORDER BY id DESC LIMIT ?`, args...).Scan(&page.Records).Error
	if err != nil {
		return page, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "list MCP activity", "49ec2e23-f81b-4b8f-90a8-a74707440141")
	}
	if len(page.Records) > query.Limit {
		page.Records = page.Records[:query.Limit]
		page.NextCursor = strconv.FormatInt(page.Records[len(page.Records)-1].ID, 10)
	}
	return page, nil
}

func (r *Repository) Cleanup(ctx context.Context, before time.Time) error {
	err := r.db.WithContext(ctx).Exec(`DELETE FROM mcp_access_history WHERE id IN
 (SELECT id FROM mcp_access_history WHERE created_at < ? ORDER BY created_at, id LIMIT 10000 FOR UPDATE SKIP LOCKED)`, before).Error
	if err == nil {
		return nil
	}
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "expire MCP activity", "a4d1b0f3-8f47-41c0-81fb-945fc29c0141")
}
