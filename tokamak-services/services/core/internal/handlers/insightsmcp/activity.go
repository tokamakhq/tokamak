package insightsmcp

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/trace"
	"tokamak/contract"
	"tokamak/contract/mcpobserve"
	"tokamak/core/internal/domain/mcpactivity"
	"tokamak/core/internal/domain/rbac"
	middleware "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

func (route *Route) StartActivityCleanup(ctx context.Context) { route.activity.StartCleanup(ctx) }

func (route *Route) recordActivity(c *gin.Context, parent context.Context, started time.Time, panicked bool) {
	identity := mcpobserve.FromContext(c.Request.Context()).Snapshot()
	if route.activity == nil || identity.ActorID <= 0 || identity.OrganizationID <= 0 {
		return
	}
	status, outcome := c.Writer.Status(), identity.Outcome
	if outcome == "" {
		outcome = mcpobserve.HTTPOutcome(status)
	}
	if parent.Err() != nil {
		status, outcome = 499, "cancelled"
	}
	if panicked {
		status, outcome = 500, "panic"
	}
	traceID := ""
	if span := trace.SpanContextFromContext(c.Request.Context()); span.IsValid() {
		traceID = span.TraceID().String()
	}
	route.activity.Record(parent, mcpactivity.Record{OrganizationID: identity.OrganizationID, ActorID: identity.ActorID, CreatedAt: time.Now().UTC(),
		RequestID: identity.RequestID, GrantID: identity.GrantID, TraceID: traceID, HTTPMethod: mcpobserve.HTTPMethod(c.Request.Method),
		HTTPStatus: status, MCPMethod: mcpobserve.Method(identity.Method), Tool: mcpobserve.Tool(identity.Tool), Outcome: mcpobserve.Outcome(outcome), DurationMS: time.Since(started).Milliseconds()})
}

func (route *Route) registerActivity(reg *contract.Registrar, policy contract.RoutePolicy) {
	if route.auth == nil || route.rbacMW == nil {
		return
	}
	auth := route.auth.RequireAuth()
	reg.Register(http.MethodGet, "/me/mcp-activity", policy, route.readActivity(false), auth)
	admin := policy
	admin.AuthzKind, admin.TargetAuthzKind, admin.Permission = contract.AuthzPermission, contract.AuthzPermission, rbac.PermOrgAdmin
	gate := route.rbacMW.RequireOrgPermission(rbac.PermOrgAdmin, func(c *gin.Context) uint {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		if ar.Principal.OrgID <= 0 {
			return 0
		}
		return uint(ar.Principal.OrgID)
	})
	reg.Register(http.MethodGet, "/admin/active-org/mcp-activity", admin, route.readActivity(true), auth, gate)
}

func (route *Route) readActivity(organization bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok || ar.Principal.Type != contract.PrincipalUser || ar.Principal.ID <= 0 || ar.Principal.OrgID <= 0 || ar.Principal.MCPGrant != nil || ar.Principal.ServiceAccountID != "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "account_organization_required"})
			return
		}
		orgID := ar.Principal.OrgID
		if organization {
			snapshot, _ := middleware.SnapshotFromContext(c)
			delegated := ar.Permission == rbac.PermOrgAdmin && ar.Scope.Kind == contract.ScopeOrg && ar.Scope.ID == orgID
			if !delegated && !middleware.SnapshotCanOrgPermission(snapshot, uint(orgID), rbac.PermOrgAdmin) {
				c.JSON(http.StatusForbidden, gin.H{"error": "organization_permission_required"})
				return
			}
		}
		for name, values := range c.Request.URL.Query() {
			if len(values) != 1 || (name != "hours" && name != "outcome" && name != "cursor" && name != "organization_id") {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_activity_query"})
				return
			}
		}
		if expected := c.Query("organization_id"); expected != "" && expected != strconv.FormatInt(orgID, 10) {
			c.JSON(http.StatusConflict, gin.H{"error": "organization_changed"})
			return
		}
		hours := 24
		if value := c.Query("hours"); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil || (parsed != 24 && parsed != 168 && parsed != 720) {
				c.JSON(400, gin.H{"error": "invalid_period"})
				return
			}
			hours = parsed
		}
		before := int64(0)
		if value := c.Query("cursor"); value != "" {
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed <= 0 {
				c.JSON(400, gin.H{"error": "invalid_cursor"})
				return
			}
			before = parsed
		}
		outcome := c.Query("outcome")
		if !mcpactivity.ValidOutcome(outcome) {
			c.JSON(400, gin.H{"error": "invalid_outcome"})
			return
		}
		if route.activity == nil {
			c.JSON(503, gin.H{"error": "activity_unavailable"})
			return
		}
		actor := ar.Principal.ID
		if organization {
			actor = 0
		}
		page, err := route.activity.Read(c.Request.Context(), mcpactivity.Query{OrganizationID: orgID, ActorID: actor, Since: time.Now().UTC().Add(-time.Duration(hours) * time.Hour), BeforeID: before, Outcome: outcome, Limit: 25})
		if err != nil {
			responses.HandleError(c, err, "Could not load MCP activity")
			return
		}
		c.JSON(http.StatusOK, page)
	}
}
