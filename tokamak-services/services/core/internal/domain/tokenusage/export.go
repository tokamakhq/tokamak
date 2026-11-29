package tokenusage

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
)

// DailyExportRow is one aggregated line of the daily rollups for an export:
// (day, organization, team, api key, model, provider) with its sums. Zero ids
// mean "unattributed" (the rollups' sentinel), which the FOCUS builder names.
type DailyExportRow struct {
	Day              time.Time       `gorm:"column:usage_date"`
	OrganizationID   int64           `gorm:"column:organization_id"`
	TeamID           int64           `gorm:"column:team_id"`
	APIKeyID         string          `gorm:"column:api_key_id"`
	Model            string          `gorm:"column:model"`
	Provider         string          `gorm:"column:provider"`
	PromptTokens     int64           `gorm:"column:total_prompt_tokens"`
	CompletionTokens int64           `gorm:"column:total_completion_tokens"`
	TotalTokens      int64           `gorm:"column:total_tokens"`
	RequestCount     int64           `gorm:"column:request_count"`
	EstimatedCostUSD decimal.Decimal `gorm:"column:estimated_cost_usd"`
}

// maxExportRows bounds one export response. A year of a busy organization at
// (day × team × key × model) granularity stays well under it; a caller that
// hits the ceiling narrows the window.
const MaxExportRows = 100000

// GetDailyExportRows reads the aggregated lines for the scope and window.
func (s *Service) GetDailyExportRows(ctx context.Context, q AnalyticsQuery) ([]DailyExportRow, error) {
	return s.repo.GetDailyExportRows(ctx, q, MaxExportRows)
}
