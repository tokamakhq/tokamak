package usage

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

type fakeRoutingReader struct {
	q    tokenusage.AnalyticsQuery
	g    routinginsights.Granularity
	opts routinginsights.Options
	err  error
}

func (f *fakeRoutingReader) Report(_ context.Context, q tokenusage.AnalyticsQuery, g routinginsights.Granularity, opts routinginsights.Options) (*routinginsights.Report, error) {
	f.q, f.g, f.opts = q, g, opts
	if f.err != nil {
		return nil, f.err
	}
	return &routinginsights.Report{Granularity: g}, nil
}

func routingHandler(r RoutingReader) *UsageHandler {
	return NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, nil, nil, r)
}

func TestRoutingReport_UsesTheSurfacesScope(t *testing.T) {
	f := &fakeRoutingReader{}
	h := routingHandler(f)
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=6&granularity=hour")
	h.AnalyticsRouting(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.q.Scope.OrganizationID == nil || *f.q.Scope.OrganizationID != 6 || f.g != routinginsights.GranularityHour {
		t.Fatalf("scope or granularity lost: %d %+v %q %s", w.Code, f.q, f.g, w.Body.String())
	}
	if f.opts.RecentCorrections {
		t.Fatal("the platform level names no request: aggregates only")
	}

	c, w = analyticsContext("/v1/usage/me/analytics/routing", 9, 0, nil)
	h.AnalyticsRouting(h.MeAnalyticsSurface())(c)
	if w.Code != http.StatusOK || !f.opts.RecentCorrections {
		t.Fatalf("a surface with a request listing lists the corrections too: %d %+v", w.Code, f.opts)
	}

	c, w = valueRequest("/")
	h.AnalyticsRouting(h.MeAnalyticsSurface())(c)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous personal scope accepted: %d", w.Code)
	}
}

func TestRoutingReport_Refusals(t *testing.T) {
	h := routingHandler(&fakeRoutingReader{})
	c, w := valueRequest("/?granularity=minute")
	h.AnalyticsRouting(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("granularity=minute: %d", w.Code)
	}

	h = routingHandler(&fakeRoutingReader{err: routinginsights.ErrWindow})
	c, w = valueRequest("/?start_date=2026-01-01&end_date=2026-09-30")
	h.AnalyticsRouting(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("window error: %d", w.Code)
	}

	h = routingHandler(&fakeRoutingReader{err: errors.New("db down")})
	c, w = valueRequest("/")
	h.AnalyticsRouting(h.PlatformAnalyticsSurface())(c)
	if w.Code < 500 {
		t.Fatalf("a read failure must not look like success: %d", w.Code)
	}

	h = routingHandler(nil)
	c, w = valueRequest("/")
	h.AnalyticsRouting(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no reader: %d", w.Code)
	}
}

func TestParseRouteFilter(t *testing.T) {
	for target, want := range map[string]tokenusage.RouteFilter{
		"/":                                {},
		"/?routed=true":                    {Routed: true},
		"/?route_tier=fast":                {Tier: "fast"},
		"/?route_reason=classifier_failed": {Reason: "classifier_failed"},
	} {
		c, w := valueRequest(target)
		got, ok := parseRouteFilter(c)
		if !ok || got != want {
			t.Fatalf("%s: got %+v ok=%v (%s)", target, got, ok, w.Body.String())
		}
	}
	for _, bad := range []string{"/?routed=yes", "/?route_reason=because", "/?route_tier=" + strings.Repeat("t", 40)} {
		c, w := valueRequest(bad)
		if _, ok := parseRouteFilter(c); ok || w.Code != http.StatusBadRequest {
			t.Fatalf("%s accepted: %d", bad, w.Code)
		}
	}
}
