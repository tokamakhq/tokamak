package clientsessions

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
	"tokamak/core/internal/domain/tokenusage"
)

type ActivityMember struct {
	Member
	Live            bool            `json:"live"`
	LastSeenAt      time.Time       `json:"last_seen_at"`
	Sessions        int64           `json:"sessions"`
	Prompts         int64           `json:"prompts"`
	APIRequests     int64           `json:"api_requests"`
	APIErrors       int64           `json:"api_errors"`
	ActiveSeconds   float64         `json:"active_seconds"`
	MeteredCostUSD  decimal.Decimal `json:"metered_cost_usd"`
	ReportedCostUSD decimal.Decimal `json:"reported_cost_usd"`
}

type MemberActivityPage struct {
	Period     tokenusage.Period `json:"period"`
	Members    []ActivityMember  `json:"members"`
	NextOffset *int              `json:"next_offset"`
	Sort       string            `json:"sort"`
	Warnings   []string          `json:"warnings"`
}

func (service *Service) MemberPage(ctx context.Context, query tokenusage.AnalyticsQuery, sortBy string, timezone, limit, offset int) (*MemberActivityPage, error) {
	now := service.now()
	query, err := ValidateQuery(query, now)
	if err != nil {
		return nil, err
	}
	if sortBy == "" {
		sortBy = "active"
	}
	if query.Scope.OrganizationID == nil || *query.Scope.OrganizationID == 0 || !MembersSort[sortBy] || limit < 1 || limit > 100 || offset < 0 || offset > 100000 || timezone < -840 || timezone > 840 {
		return nil, ErrFilter
	}
	rows, more, err := service.repo.MemberPage(ctx, query, ListOptions{Sort: sortBy, Limit: limit, Offset: offset}, now)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []ActivityMember{}
	}
	for index := range rows {
		rows[index].Live = !rows[index].LastSeenAt.Before(now.Add(-LiveWindow))
	}
	page := &MemberActivityPage{Period: tokenusage.Period{StartDate: query.StartDate, EndDate: query.EndDate}, Members: rows, Sort: sortBy, Warnings: append([]string{}, Warnings...)}
	if more && len(rows) > 0 {
		next := offset + len(rows)
		page.NextOffset = &next
	}
	return page, nil
}
