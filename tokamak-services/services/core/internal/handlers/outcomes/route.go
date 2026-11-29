package outcomes

import (
	"net/http"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route mounts the outcome reporting surface on /v1.
type Route struct {
	handler *Handler
	auth    contract.AuthGate
	rbacMW  *middlewares.RBACMiddlewares
}

// NewRoute wires the route.
func NewRoute(handler *Handler, auth contract.AuthGate, rbacMW *middlewares.RBACMiddlewares) *Route {
	return &Route{handler: handler, auth: auth, rbacMW: rbacMW}
}

// RegisterRouter separates report and verification authority at the active organization.
func (r *Route) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeOrg,
		ScopeSource:     contract.ScopeStatic,
	}
	mw := r.auth.RequireAuth()
	reportPolicy := policy
	reportPolicy.AuthzKind = contract.AuthzPermission
	reportPolicy.TargetAuthzKind = contract.AuthzPermission
	reportPolicy.Permission = rbac.PermOrgOutcomesReport
	gate := r.rbacMW.RequireOrgPermission(rbac.PermOrgOutcomesReport, func(c *gin.Context) uint {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		return uint(ar.Principal.OrgID) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	})

	reg.Register(http.MethodPost, "/outcomes", reportPolicy, r.handler.Record, mw, gate)
	reg.Register(http.MethodGet, "/outcomes", policy, r.handler.List, mw)
	verifyPolicy := reportPolicy
	verifyPolicy.Permission = rbac.PermOrgOutcomesVerify
	verifyGate := r.rbacMW.RequireOrgPermission(rbac.PermOrgOutcomesVerify, func(c *gin.Context) uint {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		return uint(ar.Principal.OrgID) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	})
	reg.Register(http.MethodPost, "/outcomes/:outcomeId/verify", verifyPolicy, r.handler.Verify, mw, verifyGate)
	reg.Register(http.MethodPost, "/workload-runs", reportPolicy, r.handler.BeginRun, mw, gate)
	reg.Register(http.MethodGet, "/workload-runs/:runId", policy, r.handler.ReadRun, mw)
	reg.Register(http.MethodPost, "/workload-runs/:runId/end", reportPolicy, r.handler.EndRun, mw, gate)
	githubPolicy := verifyPolicy
	githubPolicy.Permission = rbac.PermOrgAdmin
	githubGate := r.rbacMW.RequireOrgPermission(rbac.PermOrgAdmin, func(c *gin.Context) uint {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		return uint(ar.Principal.OrgID) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	})
	reg.Register(http.MethodPost, "/integrations/github", githubPolicy, r.handler.MapGitHub, mw, githubGate)
	reg.Register(http.MethodGet, "/integrations/github", githubPolicy, r.handler.GitHubMappings, mw, githubGate)
	reg.Register(http.MethodGet, "/integrations/github/evidence", githubPolicy, r.handler.GitHubEvidence, mw, githubGate)

	reg.Register(http.MethodPost, "/workload-experiments", reportPolicy, r.handler.CreateExperiment, mw, gate)
	reg.Register(http.MethodGet, "/workload-experiments/:experimentId", policy, r.handler.Compare, mw)
	reg.Register(http.MethodPost, "/workload-experiments/:experimentId/promote", verifyPolicy, r.handler.Promote, mw, verifyGate)

}
