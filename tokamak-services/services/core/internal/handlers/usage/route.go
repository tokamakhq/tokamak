package usage

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/tokenusage"
	middlewares "tokamak/core/internal/middleware"
)

// UsageRoute handles usage-related routes
type UsageRoute struct {
	handler     *UsageHandler
	authHandler contract.AuthGate
	rbacMW      *middlewares.RBACMiddlewares
}

// NewUsageRoute creates a new UsageRoute.
//
// The BillingStatusWired marker is not used; it is consumed here so Wire keeps
// the provider that attaches the settlement lookup to the usage service, which
// is what makes /v1/usage/me/requests carry billing_status.
func NewUsageRoute(handler *UsageHandler, authHandler contract.AuthGate, rbacMW *middlewares.RBACMiddlewares, _ tokenusage.BillingStatusWired) *UsageRoute {
	return &UsageRoute{
		handler:     handler,
		authHandler: authHandler,
		rbacMW:      rbacMW,
	}
}

// RegisterRouter registers usage routes on the given router.
//
// Plan §4.2 puts /v1/usage/* on the core side.
func (r *UsageRoute) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router.Group("/usage"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	mw := r.authHandler.RequireAuth()

	// User's own usage — requires app-user auth to resolve internal user ID.
	reg.Register(http.MethodGet, "/me", policy, r.handler.GetMyUsage, mw)
	reg.Register(http.MethodGet, "/me/daily", policy, r.handler.GetMyDailyUsage, mw)
	// v2 activity supersedes the legacy shape additively: same route, same
	// buckets, plus estimated_cost_usd and model/provider/granularity params.
	reg.Register(http.MethodGet, "/me/activity", policy, r.handler.GetMyActivityV2, mw)
	// Usage API v2 (analytics A6): recent generations + per-key aggregates.
	reg.Register(http.MethodGet, "/me/requests", policy, r.handler.ListMyRequests, mw)
	reg.Register(http.MethodGet, "/me/keys", policy, r.handler.GetMyKeyUsage, mw)
	reg.Register(http.MethodGet, "/me/keys/:apiKeyId", policy, r.handler.GetMyKeyDetail, mw)
	reg.Register(http.MethodGet, "/limits/current", policy, r.handler.GetCurrentUsageLimitStatus, mw)
	reg.Register(http.MethodGet, "/limits/mine", policy, r.handler.GetMyBudgets, mw)

	// Usage analytics (A10): the same family at every scope level, see
	// handler_analytics.go. The caller's own view, their teams (roster-gated
	// in the handler), and the member view of an organization that opted in to
	// member usage transparency (feature-gated in the handler). The org-admin
	// and platform mounts live in admin_route.go behind the gateway's
	// permission gates.
	registerAnalyticsSurface(reg, "/me/analytics", policy, r.handler, r.handler.MeAnalyticsSurface(), mw)
	registerMeInsights(reg, "/me/analytics", policy, r.handler, r.handler.MeInsightsSurface(), mw)
	reg.Register(http.MethodGet, "/me/teams", policy, r.handler.GetMyTeams, mw)
	registerAnalyticsSurface(reg, "/teams/:teamId/analytics", policy, r.handler, r.handler.TeamAnalyticsSurface(), mw)
	registerAnalyticsSurface(reg, "/active-org/analytics", policy, r.handler, r.handler.OrgMemberAnalyticsSurface(), mw)

	// Active-org usage for ordinary members — the handler answers only for an
	// organization with member_usage_transparency resolving on (the default;
	// an organization opts out explicitly). An organization that has opted out
	// stays admin-only on the gateway-gated /v1/admin/active-org/usage*
	// surface.
	reg.Register(http.MethodGet, "/active-org", policy, r.handler.GetActiveOrgMemberUsage, mw)
	reg.Register(http.MethodGet, "/active-org/trends/daily", policy, r.handler.GetActiveOrgMemberUsageTrends, mw)
	reg.Register(http.MethodGet, "/active-org/members", policy, r.handler.GetActiveOrgMemberUsageMembers, mw)

	// /v1/generation IS NOT REGISTERED HERE ANY MORE, and core could not boot
	// while it was.
	//
	// Two features arrived at the same public path independently: analytics A6
	// registered it through this handler, and billing C3a added a dedicated
	// handlers/generation package that serves the singular read AND the plural
	// /v1/generations as one surface. Both merged. gin does not tolerate a second
	// registration of a path — it panics at mountRoutes, so core failed to start
	// at all rather than serving one of them:
	//
	//   panic: handlers are already registered for path '/v1/generation'
	//
	// handlers/generation owns it: it is the plan §4.6 parity read, it answers
	// with the attempt, its settlement and its usage row, and the plural belongs
	// with it. GetGeneration below is deliberately KEPT rather than deleted — the
	// analytics view it renders is still the better answer for some callers, and
	// re-pointing a route is a smaller decision than rewriting a handler.
}

// The platform-admin usage surface (/v1/usage, /statistics, /trends/daily,
// /leaderboard, /users/*, /by-organization, /pm/*) is NOT registered here —
// it mounts in bootstrap admin_route.go on the internal-email-gated
// /usage group. A RegisterAdminRouter method that duplicated a stale subset
// of those routes lived here unused until 2026-06; add platform usage
// routes in admin_route.go.

// registerMeInsights mounts the caller's OWN Insights reads next to the me
// analytics family: their sessions, one session's detail, timeline and
// generated summary, their activity summary and heat map, and their day
// digest. The surface pins the scope to the caller (MeInsightsSurface), so
// this is the Home page's "your day so far" and never a colleague's row. The
// member listing, the series and the advanced insights stay admin-only: a
// member has no roster to list. Regenerate is not mounted, but a read is
// not cache-only either: Service.Digest refreshes stale day texts and the
// period text on read, bounded by DigestMinAge and DayMinAge, so a member
// opening Home can cost one model call per digest window per ten minutes.
// The client caches the digest for five minutes on top; if that spend ever
// matters, a cache-only read for this surface is the place to add it.
func registerMeInsights(reg *contract.Registrar, prefix string, policy contract.RoutePolicy, h *UsageHandler, s analyticsSurface, mw ...gin.HandlerFunc) {
	reg.Register(http.MethodGet, prefix+"/activity/summary", policy, h.SessionsSummary(s), mw...)
	reg.Register(http.MethodGet, prefix+"/activity/heatmap", policy, h.SessionsHeatmap(s), mw...)
	reg.Register(http.MethodGet, prefix+"/activity/digest", policy, h.ActivityDigest(s), mw...)
	reg.Register(http.MethodGet, prefix+"/sessions", policy, h.SessionsList(s), mw...)
	reg.Register(http.MethodGet, prefix+"/sessions/:sessionId", policy, h.SessionDetail(s), mw...)
	reg.Register(http.MethodGet, prefix+"/sessions/:sessionId/timeline", policy, h.SessionTimeline(s), mw...)
	reg.Register(http.MethodGet, prefix+"/sessions/:sessionId/summary", policy, h.SessionSummaryDetail(s), mw...)
}

// registerAnalyticsSurface mounts the analytics family under prefix for one
// surface. The raw request listing is registered only where the surface
// exposes it, so a member view has no such route rather than a refusing one.
func registerAnalyticsSurface(reg *contract.Registrar, prefix string, policy contract.RoutePolicy, h *UsageHandler, s analyticsSurface, mw ...gin.HandlerFunc) {
	reg.Register(http.MethodGet, prefix+"/summary", policy, h.AnalyticsSummary(s), mw...)
	reg.Register(http.MethodGet, prefix+"/series", policy, h.AnalyticsSeries(s), mw...)
	reg.Register(http.MethodGet, prefix+"/breakdown", policy, h.AnalyticsBreakdown(s), mw...)
	reg.Register(http.MethodGet, prefix+"/reliability", policy, h.AnalyticsReliability(s), mw...)
	reg.Register(http.MethodGet, prefix+"/reliability/series", policy, h.AnalyticsReliabilitySeries(s), mw...)
	// The value view: this scope's spend against the outcomes reported in it.
	reg.Register(http.MethodGet, prefix+"/value", policy, h.AnalyticsValue(s), mw...)
	reg.Register(http.MethodGet, prefix+"/tools", policy, h.AnalyticsTools(s), mw...)
	// The tokamak/auto routing report: aggregates of the routing record, so it
	// mounts wherever the aggregates do.
	reg.Register(http.MethodGet, prefix+"/routing", policy, h.AnalyticsRouting(s), mw...)
	reg.Register(http.MethodGet, prefix+"/export/focus", policy, h.AnalyticsExportFocus(s), mw...)
	if s.requests {
		reg.Register(http.MethodGet, prefix+"/requests", policy, h.AnalyticsRequests(s), mw...)
	}
	if s.costToServe {
		reg.Register(http.MethodGet, prefix+"/cost-to-serve", policy, h.AnalyticsCostToServe(s), mw...)
	}
	// Insights: client sessions reconstructed from nonbilling telemetry
	// (handler_sessions.go). Mounted on the organization-admin surface (the
	// gateway's org.usage_limits.manage gate) and, aggregates only, on the
	// platform surface; the member-facing surfaces carry none of it. The
	// handlers additionally refuse an organization whose FeatureInsights is off.
	if s.insights {
		reg.Register(http.MethodGet, prefix+"/activity/summary", policy, h.SessionsSummary(s), mw...)
		reg.Register(http.MethodGet, prefix+"/activity/heatmap", policy, h.SessionsHeatmap(s), mw...)
	}
	if s.insights && s.sessions {
		reg.Register(http.MethodGet, prefix+"/sessions", policy, h.SessionsList(s), mw...)
		reg.Register(http.MethodGet, prefix+"/sessions/:sessionId", policy, h.SessionDetail(s), mw...)
		reg.Register(http.MethodGet, prefix+"/sessions/:sessionId/timeline", policy, h.SessionTimeline(s), mw...)
		// The People table, the daily trend and the Advanced insights name
		// members, so they mount only where the surface has that dimension.
		reg.Register(http.MethodGet, prefix+"/activity/members", policy, h.SessionsMembers(s), mw...)
		reg.Register(http.MethodGet, prefix+"/activity/series", policy, h.SessionsSeries(s), mw...)
		reg.Register(http.MethodGet, prefix+"/activity/insights", policy, h.SessionsInsights(s), mw...)
		// Generated text (handler_insights.go): behind the organization's
		// insights_prompt_summaries switch and a configured model.
		reg.Register(http.MethodGet, prefix+"/sessions/:sessionId/summary", policy, h.SessionSummaryDetail(s), mw...)
		reg.Register(http.MethodGet, prefix+"/activity/digest", policy, h.ActivityDigest(s), mw...)
		reg.Register(http.MethodPost, prefix+"/activity/digest/regenerate", policy, h.ActivityDigestRegenerate(s), mw...)
	}
}

// RegisterAnalyticsSurface is registerAnalyticsSurface for callers outside
// this package (the admin route tree mounts the org-admin and platform
// levels).
func RegisterAnalyticsSurface(reg *contract.Registrar, prefix string, policy contract.RoutePolicy, h *UsageHandler, s analyticsSurface, mw ...gin.HandlerFunc) {
	registerAnalyticsSurface(reg, prefix, policy, h, s, mw...)
}
