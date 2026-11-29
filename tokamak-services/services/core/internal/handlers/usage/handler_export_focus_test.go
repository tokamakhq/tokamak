package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

// exportRepo is the stub repo with one exportable day so the handler has rows
// to shape; everything else keeps the stub's answers.
type exportRepo struct{ stubTokenUsageRepo }

func (exportRepo) GetDailyExportRows(context.Context, tokenusage.AnalyticsQuery, int) ([]tokenusage.DailyExportRow, error) {
	return []tokenusage.DailyExportRow{{
		Day:              time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC),
		OrganizationID:   1,
		TeamID:           0,
		APIKeyID:         tokenusage.UnattributedKeySentinel,
		Model:            "tokamak-1-preview",
		Provider:         "Tokamak-1-Preview",
		PromptTokens:     700,
		CompletionTokens: 300,
		TotalTokens:      1000,
		RequestCount:     4,
		EstimatedCostUSD: decimal.RequireFromString("0.0125"),
	}}, nil
}

func exportRequest(t *testing.T, target string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	return c, rec
}

func TestAnalyticsExportFocus_CSVIsAnAttachmentWithTheSpecHeader(t *testing.T) {
	h := NewUsageHandler(tokenusage.NewService(exportRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, nil, nil, nil)
	c, rec := exportRequest(t, "/?start_date=2026-09-01&end_date=2026-09-30")
	h.AnalyticsExportFocus(h.PlatformAnalyticsSurface())(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/csv") {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="tokamak-focus-2026-09-01_2026-09-30.csv"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("X-Focus-Version"); got != "1.2" {
		t.Errorf("X-Focus-Version = %q", got)
	}
	lines := strings.Split(strings.TrimRight(rec.Body.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected header + 1 row, got %d lines:\n%s", len(lines), rec.Body.String())
	}
	if !strings.HasPrefix(lines[0], "BillingAccountId,BillingAccountName,") {
		t.Errorf("header: %s", lines[0])
	}
	// The org directory resolves the account name; the sentinel key stays out
	// of the tags; the sole cost column value is the price charged.
	if !strings.Contains(lines[1], "org_test,Test Org,Organization,") {
		t.Errorf("account columns: %s", lines[1])
	}
	if strings.Contains(lines[1], tokenusage.UnattributedKeySentinel) {
		t.Errorf("sentinel key must not be exported: %s", lines[1])
	}
	if !strings.Contains(lines[1], ",0.0125,") {
		t.Errorf("BilledCost missing: %s", lines[1])
	}
}

func TestAnalyticsExportFocus_JSONCarriesRowsAndPeriod(t *testing.T) {
	h := NewUsageHandler(tokenusage.NewService(exportRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, nil, nil, nil)
	c, rec := exportRequest(t, "/?start_date=2026-09-01&end_date=2026-09-30&format=json")
	h.AnalyticsExportFocus(h.PlatformAnalyticsSurface())(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Rows      []map[string]any `json:"rows"`
		Count     int              `json:"count"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("json: %v", err)
	}
	if body.Count != 1 || len(body.Rows) != 1 || body.Truncated {
		t.Fatalf("count=%d rows=%d truncated=%v", body.Count, len(body.Rows), body.Truncated)
	}
	if body.Rows[0]["ChargePeriodStart"] != "2026-09-04T00:00:00Z" || body.Rows[0]["BilledCost"] != "0.0125" {
		t.Errorf("row = %v", body.Rows[0])
	}
}

func TestAnalyticsExportFocus_RejectsUnknownFormat(t *testing.T) {
	h := NewUsageHandler(tokenusage.NewService(exportRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, nil, nil, nil)
	c, rec := exportRequest(t, "/?start_date=2026-09-01&end_date=2026-09-30&format=xlsx")
	h.AnalyticsExportFocus(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}
