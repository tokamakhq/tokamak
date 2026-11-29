package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/tokenusage"
)

type fakeValueReader struct {
	got tokenusage.AnalyticsQuery
}

func (f *fakeValueReader) Value(_ context.Context, q tokenusage.AnalyticsQuery) (*outcome.ValueReport, error) {
	f.got = q
	return &outcome.ValueReport{
		Spend:    tokenusage.AnalyticsTotals{EstimatedCostUSD: decimal.RequireFromString("100")},
		Outcomes: outcome.ValueTotals{Count: 4},
		ByKind:   []outcome.GroupRow{}, ByWorkloadClass: []outcome.GroupRow{}, Recent: []outcome.Outcome{}, Metrics: map[string]float64{},
	}, nil
}

func valueRequest(target string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	return c, rec
}

func TestAnalyticsValue_ServesTheSurfaceScope(t *testing.T) {
	reader := &fakeValueReader{}
	h := NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, reader, nil, nil, nil, nil)
	c, rec := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=6")
	h.AnalyticsValue(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if reader.got.Scope.OrganizationID == nil || *reader.got.Scope.OrganizationID != 6 {
		t.Errorf("the surface's filters must reach the reader: %+v", reader.got.Scope)
	}
	var body struct {
		Outcomes struct {
			Count int64 `json:"count"`
		} `json:"outcomes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Outcomes.Count != 4 {
		t.Errorf("body: %v %s", err, rec.Body.String())
	}
}

func TestAnalyticsValue_WithoutAReaderIs503NotAPanic(t *testing.T) {
	h := NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, nil, nil, nil)
	c, rec := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30")
	h.AnalyticsValue(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}

// The value route is part of the family: the surface's own window rules apply
// before the reader is consulted.
func TestAnalyticsValue_BadWindowIs400(t *testing.T) {
	reader := &fakeValueReader{}
	h := NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, reader, nil, nil, nil, nil)
	c, rec := valueRequest("/?start_date=2026-09-30&end_date=2026-09-01")
	h.AnalyticsValue(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if !reader.got.StartDate.IsZero() {
		t.Errorf("reader must not be consulted for a refused window")
	}
}
