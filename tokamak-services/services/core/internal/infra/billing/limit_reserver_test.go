package billing

import (
	"context"
	"github.com/shopspring/decimal"
	"testing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/usagelimits"
)

type budgetCaptureRepository struct {
	usagelimits.Repository
	request usagelimits.CheckRequest
}

func (r *budgetCaptureRepository) CheckAndReserve(_ context.Context, req usagelimits.CheckRequest) (*usagelimits.CheckResult, error) {
	r.request = req
	return &usagelimits.CheckResult{Allowed: true}, nil
}
func TestLimitReserverCarriesTeamAndExactPricedCeiling(t *testing.T) {
	repo := &budgetCaptureRepository{}
	adapter := NewLimitReserver(usagelimits.NewService(repo))
	org, team := uint(7), uint(9)
	cost := decimal.RequireFromString("0.000000000123")
	_, err := adapter.Reserve(context.Background(), billingadmission.LimitReserveRequest{UserID: 4, OrganizationID: &org, TeamID: &team, EstimatedCostUSD: &cost, EstimatedInputToks: 10, EstimatedOutputToks: 20})
	if err != nil {
		t.Fatal(err)
	}
	if repo.request.Subject.TeamID == nil || *repo.request.Subject.TeamID != team || !repo.request.Amount.CostUSD.Equal(cost) || repo.request.Amount.TotalTokens != 30 {
		t.Fatalf("reservation lost attribution/precision: %+v", repo.request)
	}
}
