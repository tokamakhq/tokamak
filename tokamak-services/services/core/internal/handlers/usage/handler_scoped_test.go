package usage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/tokenusage"
)

// stubTokenUsageRepo is a no-op tokenusage.Repository whose scoped/org
// aggregation methods return small canned results so the scoped handlers can
// run their full success path without a database.
type stubTokenUsageRepo struct{}

func (stubTokenUsageRepo) Create(context.Context, *tokenusage.TokenUsage) error { return nil }

func (stubTokenUsageRepo) CreateBatchWithRollups(_ context.Context, usages []*tokenusage.TokenUsage) (int64, error) {
	return int64(len(usages)), nil
}

func (stubTokenUsageRepo) GetGenerationByRequestID(context.Context, string, string) (*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (stubTokenUsageRepo) GetActivityPoints(context.Context, tokenusage.ActivityFilter) ([]tokenusage.ActivityPoint, error) {
	return nil, nil
}

func (stubTokenUsageRepo) ListUserRequests(context.Context, tokenusage.RequestFilter) ([]*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (stubTokenUsageRepo) GetUserKeyUsage(context.Context, string, time.Time, time.Time) ([]tokenusage.KeyUsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUserKeyTotals(context.Context, string, string, time.Time, time.Time) (tokenusage.KeyUsageSummary, error) {
	return tokenusage.KeyUsageSummary{}, nil
}
func (stubTokenUsageRepo) GetByID(context.Context, int64) (*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (stubTokenUsageRepo) CreateForSettlement(context.Context, *tokenusage.TokenUsage) error {
	return nil
}
func (stubTokenUsageRepo) GetUserUsage(context.Context, string, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetDailyAggregates(context.Context, tokenusage.UsageFilter) ([]tokenusage.DailyAggregate, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetTopUsers(context.Context, time.Time, time.Time, int, string) ([]tokenusage.UserUsage, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetTotalUsage(context.Context, time.Time, time.Time, string) (*tokenusage.UsageSummary, error) {
	return &tokenusage.UsageSummary{}, nil
}
func (stubTokenUsageRepo) GetUsageByModel(context.Context, time.Time, time.Time, string) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUsageByProvider(context.Context, time.Time, time.Time, string) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetActivityBuckets(context.Context, string, time.Time, time.Time) ([]tokenusage.ActivityBucket, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetAllUsersUsage(context.Context, time.Time, time.Time, int, int) ([]tokenusage.UserUsageDetail, int64, error) {
	return nil, 0, nil
}
func (stubTokenUsageRepo) GetUserUsageDetail(context.Context, string, time.Time, time.Time) (*tokenusage.UserUsageDetail, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUsageStatistics(context.Context, time.Time, time.Time) (*tokenusage.UsageStatistics, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUsageStatisticsWithGranularity(context.Context, time.Time, time.Time, tokenusage.Granularity) (*tokenusage.UsageStatistics, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetPlatformDailyTrends(context.Context, time.Time, time.Time, string) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetPlatformTrendsWithGranularity(context.Context, time.Time, time.Time, tokenusage.Granularity, string) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetLeaderboard(context.Context, tokenusage.LeaderboardFilter) ([]tokenusage.LeaderboardEntry, int64, error) {
	return nil, 0, nil
}
func (stubTokenUsageRepo) GetUserDailyUsageForLeaderboard(context.Context, []string, time.Time, time.Time) (map[string][]tokenusage.UserDailyUsage, error) {
	return map[string][]tokenusage.UserDailyUsage{}, nil
}
func (stubTokenUsageRepo) GetPlatformStats(context.Context, time.Time, time.Time, bool) (*tokenusage.PlatformStats, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUserEnhancedDetails(context.Context, string, time.Time, time.Time, bool) (*tokenusage.UserUsageDetailEnhanced, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetUsageByOrganization(context.Context, time.Time, time.Time) ([]tokenusage.OrgUsageSummary, error) {
	return []tokenusage.OrgUsageSummary{{OrganizationID: 1, OrganizationName: "Tokamak", TotalTokens: 100}}, nil
}
func (stubTokenUsageRepo) GetScopedTotalUsage(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) (*tokenusage.UsageSummary, error) {
	return &tokenusage.UsageSummary{TotalTokens: 100}, nil
}
func (stubTokenUsageRepo) GetScopedUsageByModel(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetScopedUsageByProvider(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetScopedTrends(context.Context, tokenusage.ScopeFilter, time.Time, time.Time, tokenusage.Granularity) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetScopedMemberUsage(context.Context, tokenusage.ScopeFilter, time.Time, time.Time, int, int) ([]tokenusage.UserUsageDetail, int64, error) {
	return nil, 0, nil
}
func (stubTokenUsageRepo) GetAnalyticsTotals(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsTotals, error) {
	return tokenusage.AnalyticsTotals{RequestCount: 3, TotalTokens: 300}, nil
}
func (stubTokenUsageRepo) GetAnalyticsGroupedSeries(context.Context, tokenusage.AnalyticsQuery, tokenusage.ActivityGranularity, tokenusage.BreakdownDimension, int) ([]tokenusage.GroupedSeriesPoint, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetAnalyticsBreakdown(context.Context, tokenusage.AnalyticsQuery, tokenusage.BreakdownDimension, tokenusage.BreakdownSort, int, int) ([]tokenusage.BreakdownRow, int64, error) {
	return []tokenusage.BreakdownRow{{Key: "vendor/alpha", TotalTokens: 300, RequestCount: 3}}, 1, nil
}
func (stubTokenUsageRepo) GetAnalyticsReliability(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsReliability, error) {
	return tokenusage.AnalyticsReliability{RequestCount: 4, ErrorCount: 1}, nil
}
func (stubTokenUsageRepo) GetAnalyticsCostToServe(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	return tokenusage.AnalyticsCostToServe{}, nil
}
func (stubTokenUsageRepo) GetDailyExportRows(context.Context, tokenusage.AnalyticsQuery, int) ([]tokenusage.DailyExportRow, error) {
	return nil, nil
}
func (stubTokenUsageRepo) GetAnalyticsReliabilitySeries(context.Context, tokenusage.AnalyticsQuery, tokenusage.ActivityGranularity) ([]tokenusage.ReliabilityPoint, error) {
	return nil, nil
}

// stubOrgDirectory returns a configurable default org (or an error).
type stubOrgDirectory struct {
	defaultID uint
	err       error
	// byPublic maps an `org_…` id to the internal id it resolves to.
	byPublic map[string]uint
	// features holds the member-usage-transparency switch per org id; an
	// absent org has it off, exactly like a real organization that never set it.
	features map[uint]bool
}

func (s stubOrgDirectory) GetOrganizationByPublicID(_ context.Context, publicID string) (*organization.Organization, error) {
	if s.err != nil {
		return nil, s.err
	}
	id, ok := s.byPublic[publicID]
	if !ok {
		return nil, nil
	}
	return &organization.Organization{ID: id, PublicID: publicID}, nil
}

func (s stubOrgDirectory) GetOrganizationByID(_ context.Context, id uint) (*organization.Organization, error) {
	return &organization.Organization{ID: id, PublicID: "org_test", Name: "Test Org"}, nil
}

func (s stubOrgDirectory) GetDefaultOrganization(context.Context) (*organization.Organization, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &organization.Organization{ID: s.defaultID, IsDefault: true}, nil
}

// FeatureEnabled answers from the stub's per-org feature map; an org absent
// from it has the feature at its default, which for the member usage opt-in
// is off.
func (s stubOrgDirectory) FeatureEnabled(_ context.Context, orgID uint, key string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	if key != organization.FeatureMemberUsageTransparency {
		return true, nil
	}
	return s.features[orgID], nil
}

func newScopedTestHandler(dir OrgDirectory) *UsageHandler {
	return NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, dir, nil, nil, nil, nil, nil, nil)
}

// testContext builds a gin context with an http.Request so handlers can read
// query params and c.Request.Context(); orgID > 0 stamps an active org.
func testContext(orgID uint, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Params = params
	if orgID > 0 {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{OrgID: int64(orgID)},
		})
	}
	return c, rec
}

func TestRequirePathOrgRejectsInvalidAndZero(t *testing.T) {
	h := newScopedTestHandler(nil)
	for _, tc := range []struct{ name, orgID string }{
		{"non-numeric", "abc"},
		{"zero", "0"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := testContext(0, gin.Params{{Key: "orgId", Value: tc.orgID}})
			h.GetOrganizationUsageByID(c)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for orgId=%q, got %d", tc.orgID, rec.Code)
			}
		})
	}
}

// TestRequirePathOrgAcceptsThePublicID pins the form callers actually hold.
// Every organization listing returns `public_id`, the admin console displays
// and searches on it, and this route used to answer 400 "invalid orgId" to
// exactly that value.
func TestRequirePathOrgAcceptsThePublicID(t *testing.T) {
	dir := stubOrgDirectory{byPublic: map[string]uint{"org_4a1f9c62d8b04e17": 4}}
	h := newScopedTestHandler(dir)

	t.Run("known public id resolves", func(t *testing.T) {
		c, rec := testContext(0, gin.Params{{Key: "orgId", Value: "org_4a1f9c62d8b04e17"}})
		h.GetOrganizationUsageByID(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for a known public id, got %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("unknown public id is 404, not 400", func(t *testing.T) {
		c, rec := testContext(0, gin.Params{{Key: "orgId", Value: "org_0000000000000000"}})
		h.GetOrganizationUsageByID(c)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for an unknown public id, got %d", rec.Code)
		}
	})
	t.Run("numeric id still works", func(t *testing.T) {
		c, rec := testContext(0, gin.Params{{Key: "orgId", Value: "4"}})
		h.GetOrganizationUsageByID(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for a numeric id, got %d", rec.Code)
		}
	})
	t.Run("directory failure is a 500 with no leak", func(t *testing.T) {
		hErr := newScopedTestHandler(stubOrgDirectory{err: errors.New("db down")})
		c, rec := testContext(0, gin.Params{{Key: "orgId", Value: "org_4a1f9c62d8b04e17"}})
		hErr.GetOrganizationUsageByID(c)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d", rec.Code)
		}
		if body := rec.Body.String(); strings.Contains(body, "db down") {
			t.Fatalf("the resolver's error must not reach the client: %s", body)
		}
	})
	t.Run("no resolver wired is a 503, not a malformed id", func(t *testing.T) {
		hNil := newScopedTestHandler(nil)
		c, rec := testContext(0, gin.Params{{Key: "orgId", Value: "org_4a1f9c62d8b04e17"}})
		hNil.GetOrganizationUsageByID(c)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", rec.Code)
		}
	})
}

func TestOrganizationUsageByIDVariantsSucceed(t *testing.T) {
	h := newScopedTestHandler(nil)
	params := gin.Params{{Key: "orgId", Value: "4"}}
	for _, tc := range []struct {
		name string
		fn   func(*gin.Context)
	}{
		{"usage", h.GetOrganizationUsageByID},
		{"trends", h.GetOrganizationUsageTrendsByID},
		{"members", h.GetOrganizationUsageMembersByID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := testContext(0, params)
			tc.fn(c)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPlatformUsageByOrganizationSucceeds(t *testing.T) {
	h := newScopedTestHandler(nil)
	c, rec := testContext(0, nil)
	h.GetPlatformUsageByOrganization(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestActiveOrgMemberUsageAllowsOptedInOrg: an organization with member usage
// transparency switched on answers every member variant — whether or not it
// is the platform default organization.
func TestActiveOrgMemberUsageAllowsOptedInOrg(t *testing.T) {
	h := newScopedTestHandler(stubOrgDirectory{defaultID: 1, features: map[uint]bool{1: true, 7: true}})
	for _, tc := range []struct {
		name string
		fn   func(*gin.Context)
	}{
		{"usage", h.GetActiveOrgMemberUsage},
		{"trends", h.GetActiveOrgMemberUsageTrends},
		{"members", h.GetActiveOrgMemberUsageMembers},
	} {
		for _, orgID := range []uint{1, 7} {
			t.Run(fmt.Sprintf("%s/org-%d", tc.name, orgID), func(t *testing.T) {
				c, rec := testContext(orgID, nil)
				tc.fn(c)
				if rec.Code != http.StatusOK {
					t.Fatalf("expected 200 for a member of an opted-in org, got %d (%s)", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

func TestActiveOrgMemberUsageGate(t *testing.T) {
	t.Run("an organization that has not opted in is forbidden", func(t *testing.T) {
		h := newScopedTestHandler(stubOrgDirectory{defaultID: 1, features: map[uint]bool{1: true}})
		c, rec := testContext(7, nil) // org 7 never switched the feature on
		h.GetActiveOrgMemberUsage(c)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for an org without the opt-in, got %d", rec.Code)
		}
	})

	t.Run("the default organization is no exception", func(t *testing.T) {
		// Being the platform default org used to open this surface by itself;
		// it no longer does — the switch is the only key.
		h := newScopedTestHandler(stubOrgDirectory{defaultID: 1})
		for _, fn := range []func(*gin.Context){h.GetActiveOrgMemberUsage, h.GetActiveOrgMemberUsageTrends, h.GetActiveOrgMemberUsageMembers} {
			c, rec := testContext(1, nil)
			fn(c)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for the default org without the opt-in, got %d (%s)", rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("no active org is forbidden", func(t *testing.T) {
		h := newScopedTestHandler(stubOrgDirectory{defaultID: 1})
		c, rec := testContext(0, nil) // no AuthorizedRequest -> no active org
		h.GetActiveOrgMemberUsage(c)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 without active org, got %d", rec.Code)
		}
	})

	t.Run("nil org directory is forbidden", func(t *testing.T) {
		h := newScopedTestHandler(nil)
		c, rec := testContext(1, nil)
		h.GetActiveOrgMemberUsage(c)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 without org directory, got %d", rec.Code)
		}
	})

	t.Run("directory error is 500", func(t *testing.T) {
		h := newScopedTestHandler(stubOrgDirectory{err: errors.New("db down")})
		c, rec := testContext(1, nil)
		h.GetActiveOrgMemberUsage(c)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on directory error, got %d", rec.Code)
		}
	})
}
