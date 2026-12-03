package admin

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"tokamak/contract"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/rbac"
	authhandler "tokamak/core/internal/gateway/auth"
	adminconfighandler "tokamak/core/internal/handlers/adminconfig"
	adminhandler "tokamak/core/internal/handlers/adminusers"
	archivehandler "tokamak/core/internal/handlers/archive"
	billingadminhandler "tokamak/core/internal/handlers/billingadmin"
	billingopshandler "tokamak/core/internal/handlers/billingops"
	"tokamak/core/internal/handlers/captureadmin"
	claudepooladmin "tokamak/core/internal/handlers/claudepooladmin"
	"tokamak/core/internal/handlers/guardrailadmin"
	"tokamak/core/internal/handlers/modelrouteradmin"
	adminmodel "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/orgcredentials"
	"tokamak/core/internal/handlers/orgdomains"
	"tokamak/core/internal/handlers/orgsso"
	platformstatushandler "tokamak/core/internal/handlers/platformstatus"
	teamshandler "tokamak/core/internal/handlers/teams"
	"tokamak/core/internal/handlers/usage"
	"tokamak/core/internal/handlers/usagereports"
	middleware "tokamak/core/internal/middleware"
)

// AdminRoute aggregates all admin sub-routes
type AdminRoute struct {
	adminModelRoute      *adminmodel.AdminModelRoute
	adminProviderRoute   *adminmodel.AdminProviderRoute
	userHandler          *adminhandler.AdminUserHandler
	personHandler        *adminhandler.PersonHandler
	groupHandler         *adminhandler.AdminGroupHandler
	organizationHandler  *adminhandler.AdminOrganizationHandler
	featureFlagHandler   *adminhandler.FeatureFlagHandler
	impersonateHandler   *adminhandler.ImpersonateHandler
	orgInviteHandler     *adminhandler.OrgInviteHandler
	teamsHandler         *teamshandler.Handler
	usageHandler         *usage.UsageHandler
	inviteHandler        *adminhandler.InviteHandler
	archiveHandler       *archivehandler.ArchiveHandler
	adminConfigHandler   *adminconfighandler.Handler
	domainMappingHandler *adminhandler.Handler
	claudePoolHandler    *claudepooladmin.Handler
	modelRouterHandler   *modelrouteradmin.Handler
	byokHandler          *orgcredentials.Handler
	captureHandler       *captureadmin.Handler
	usageReportsHandler  *usagereports.Handler
	guardrailHandler     *guardrailadmin.Handler
	orgDomainsHandler    *orgdomains.Handler
	orgSSOHandler        *orgsso.Handler
	statusHandler        *platformstatushandler.Handler
	rbacMW               *middleware.RBACMiddlewares
	billingOpsHandler    *billingopshandler.Handler
	billingAdminHandler  *billingadminhandler.Handler
	emailLookup          middleware.UserEmailLookup
	authHandler          *authhandler.AuthHandler
	db                   *gorm.DB
	grantsReassigner     GrantsReassigner // optional; nil skips auth-side grant moves on merge
}

// GrantsReassigner moves a user's auth-side RBAC grants onto another user —
// the authorization half of the legacy user merge. Implemented by the auth
// RBAC admin client; tests pass nil.
type GrantsReassigner interface {
	ReassignPrincipalGrants(ctx context.Context, fromUserID, toUserID uint) (int64, error)
}

// SetGrantsReassigner wires the auth-side grant mover onto the route
// (setter to keep the Wire constructor churn-free).
func (r *AdminRoute) SetGrantsReassigner(g GrantsReassigner) {
	if r != nil {
		r.grantsReassigner = g
	}
}

// NewAdminRoute creates a new AdminRoute
func NewAdminRoute(
	cfg *config.Config,
	adminModelRoute *adminmodel.AdminModelRoute,
	adminProviderRoute *adminmodel.AdminProviderRoute,
	userHandler *adminhandler.AdminUserHandler,
	personHandler *adminhandler.PersonHandler,
	groupHandler *adminhandler.AdminGroupHandler,
	organizationHandler *adminhandler.AdminOrganizationHandler,
	featureFlagHandler *adminhandler.FeatureFlagHandler,
	impersonateHandler *adminhandler.ImpersonateHandler,
	orgInviteHandler *adminhandler.OrgInviteHandler,
	teamsHandler *teamshandler.Handler,
	usageHandler *usage.UsageHandler,
	inviteHandler *adminhandler.InviteHandler,
	archiveHandler *archivehandler.ArchiveHandler,
	adminConfigHandler *adminconfighandler.Handler,
	domainMappingHandler *adminhandler.Handler,
	claudePoolHandler *claudepooladmin.Handler,
	modelRouterHandler *modelrouteradmin.Handler,
	byokHandler *orgcredentials.Handler,
	captureHandler *captureadmin.Handler,
	usageReportsHandler *usagereports.Handler,
	guardrailHandler *guardrailadmin.Handler,
	orgDomainsHandler *orgdomains.Handler,
	orgSSOHandler *orgsso.Handler,
	statusHandler *platformstatushandler.Handler,
	rbacMW *middleware.RBACMiddlewares,
	billingOpsHandler *billingopshandler.Handler,
	billingAdminHandler *billingadminhandler.Handler,
	authHandler *authhandler.AuthHandler,
	emailLookup middleware.UserEmailLookup,
	db *gorm.DB,
) *AdminRoute {
	return &AdminRoute{
		adminModelRoute:      adminModelRoute,
		adminProviderRoute:   adminProviderRoute,
		userHandler:          userHandler,
		personHandler:        personHandler,
		groupHandler:         groupHandler,
		organizationHandler:  organizationHandler,
		orgInviteHandler:     orgInviteHandler,
		featureFlagHandler:   featureFlagHandler,
		impersonateHandler:   impersonateHandler,
		teamsHandler:         teamsHandler,
		usageHandler:         usageHandler,
		inviteHandler:        inviteHandler,
		archiveHandler:       archiveHandler,
		adminConfigHandler:   adminConfigHandler,
		domainMappingHandler: domainMappingHandler,
		claudePoolHandler:    claudePoolHandler,
		modelRouterHandler:   modelRouterHandler,
		byokHandler:          byokHandler,
		captureHandler:       captureHandler,
		usageReportsHandler:  usageReportsHandler,
		guardrailHandler:     guardrailHandler,
		orgDomainsHandler:    orgDomainsHandler,
		orgSSOHandler:        orgSSOHandler,
		statusHandler:        statusHandler,
		rbacMW:               rbacMW,
		billingOpsHandler:    billingOpsHandler,
		billingAdminHandler:  billingAdminHandler,
		authHandler:          authHandler,
		emailLookup:          emailLookup,
		db:                   db,
	}
}

// RegisterRouter registers admin routes under /admin prefix.
//
// Plan §4.1 puts user/group/org/invite/sessions/audit/domain-mappings on
// the gateway side; everything else under /v1/admin/* is core. Both
// service classifications are recorded against the same path space —
// the manifest entries call this out so the eventual binary split
// knows which routes go where.
//
// Authorization: the group itself runs middleware.RequireAdmin which
// gates admin access. Manifest records AuthzAuthOnly for the standard
// admin tree; the AuthzInternalEmail subtree (/v1/admin/usage/*) is
// already migrated separately via UsageRoute.RegisterAdminRouter and
// is left out of this method per the existing structure.
//
// Path-param renames are NOT performed here. The admin tree is the
// largest single source of `:id` and snake_case `_id` params; renames
// are tracked in legacy_param_grandfather.txt and depend on coordinated
// updates to the matching handlers. New routes from now on must use
// scoped camelCase per plan §8.
func (r *AdminRoute) RegisterRouter(router gin.IRouter) {
	adminGroup := router.Group("/admin")
	adminGroup.Use(middleware.RequireAdmin(), middleware.RateLimitMiddleware(100))

	// Two registrars for the same group — one ServiceGateway (auth/identity
	// surface), one ServiceCore (business state) — so the manifest reflects
	// future ownership accurately.
	gw := contract.NewRegistrar(adminGroup, nil, contract.ServiceGateway, nil)
	core := contract.NewRegistrar(adminGroup, nil, contract.ServiceCore, nil)

	authPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopePlatform,
		ScopeSource:     contract.ScopeStatic,
	}
	authMW := r.authHandler.RequireAuth()

	// Self-serve organization create + list — any authenticated user, no
	// RequireAdmin. Mounted at the v1 root (NOT /admin) so it stays clearly
	// distinct from the platform-admin-only /admin/organizations family
	// above: this lets an ordinary user create their own org (landing as its
	// owner, see organization.Service.CreateOrganizationForUser) and see the
	// orgs they already belong to (their switcher list).
	selfServeOrgGroup := router.Group("/organizations")
	selfServeOrgGroup.Use(middleware.RateLimitMiddleware(100))
	selfServeOrg := contract.NewRegistrar(selfServeOrgGroup, nil, contract.ServiceCore, nil)
	selfServeOrgPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	selfServeOrg.Register(http.MethodGet, "", selfServeOrgPolicy, r.organizationHandler.ListOrganizationsSelfServe, authMW)
	selfServeOrg.Register(http.MethodPost, "", selfServeOrgPolicy, r.organizationHandler.CreateOrganizationSelfServe, authMW)

	// Invitation redemption. Auth-only and NOT org-scoped, deliberately: the
	// recipient is by definition not yet a member of the organization, so any
	// org-scoped gate would refuse the very people these routes exist for. The
	// authorization is the single-use token plus the recipient's own address,
	// which auth verifies before burning it.
	if r.orgInviteHandler != nil {
		inviteGroup := router.Group("/invites")
		inviteGroup.Use(middleware.RateLimitMiddleware(100))
		inviteReg := contract.NewRegistrar(inviteGroup, nil, contract.ServiceCore, nil)
		inviteReg.Register(http.MethodGet, "/:token", selfServeOrgPolicy, r.orgInviteHandler.PreviewInvite, authMW)
		inviteReg.Register(http.MethodPost, "/:token/accept", selfServeOrgPolicy, r.orgInviteHandler.AcceptInvite, authMW)
	}
	// Org-scoped admin resources (usage limits, teams, members, settings)
	// mount on a sibling /admin group WITHOUT the platform RequireAdmin gate.
	// The gateway already authorizes these on the org.<area>.manage permission
	// at org scope (Phase A), and core trusts the gateway's authz (plan §4.6)
	// — so an organization's own admins can manage that org's resources, not
	// just platform admins. Platform-only admin surfaces below keep
	// RequireAdmin as defense in depth. Model/Provider/Exposed-Model
	// management were moved back OUT of this group — the schema's
	// per-org scoping for them never shipped; they're platform-wide.
	orgAdminGroup := router.Group("/admin")
	orgAdminGroup.Use(middleware.RateLimitMiddleware(100))
	coreOrg := contract.NewRegistrar(orgAdminGroup, nil, contract.ServiceCore, nil)
	orgPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeOrg,
		ScopeSource:     contract.ScopeStatic,
	}

	// Model + provider + exposed-model management are platform-wide, so they
	// mount on adminGroup (RequireAdmin-gated) rather than orgAdminGroup.
	r.adminModelRoute.RegisterRouter(adminGroup)
	r.adminProviderRoute.RegisterRouter(adminGroup)
	// tokamak/auto routing policies: catalog configuration, so the same
	// authority as the rest of /v1/admin/models — the TYPED permission,
	// checked here as well as by the gateway's /v1/admin/models row (R7).
	if r.modelRouterHandler != nil {
		routerPolicy := contract.RoutePolicy{
			AuthzKind:       contract.AuthzPermission,
			TargetAuthzKind: contract.AuthzPermission,
			ScopeKind:       contract.ScopePlatform,
			ScopeSource:     contract.ScopeStatic,
			Permission:      rbac.PermAdminModelsManage,
		}
		r.modelRouterHandler.RegisterRouter(core, routerPolicy,
			authMW, r.rbacMW.LoadAccessIntoContext(), r.rbacMW.RequirePermission(rbac.PermAdminModelsManage))
	}

	// Organization Admin — member & settings management for the caller's ACTIVE
	// org. Gated by the gateway on org.admin at org scope (mirrors /v1/admin/rbac),
	// so an org admin manages only their own org. Distinct from the singleton
	// /organization/* (gateway, platform-admin) routes below. The new prefix is
	// /active-org to avoid any overlap with /organization and /organizations.
	// Usage-limit policy delegation — gateway gates these on
	// org.usage_limits.manage at org scope; handlers
	// re-check that every touched policy targets the active org, one of
	// its teams, or one of its members, and apply hierarchy clamping.
	budgetPolicy := orgPolicy
	budgetPolicy.AuthzKind = contract.AuthzPermission
	budgetPolicy.Permission = rbac.PermOrgUsageLimitsManage
	budgetAdmin := r.rbacMW.RequireOrgPermission(rbac.PermOrgUsageLimitsManage, func(c *gin.Context) uint {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok || ar.Principal.OrgID <= 0 {
			return 0
		}
		return uint(ar.Principal.OrgID)
	})
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/workspace", budgetPolicy, r.usageHandler.GetOrgBudgetWorkspace, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/webhook", budgetPolicy, r.usageHandler.BudgetWebhook, budgetAdmin)
	coreOrg.Register(http.MethodPut, "/active-org/usage-limits/webhook", budgetPolicy, r.usageHandler.BudgetWebhook, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/policies", budgetPolicy, r.usageHandler.ListOrgUsageLimitPolicies, budgetAdmin)
	coreOrg.Register(http.MethodPost, "/active-org/usage-limits/policies", budgetPolicy, r.usageHandler.CreateOrgUsageLimitPolicy, budgetAdmin)
	coreOrg.Register(http.MethodPatch, "/active-org/usage-limits/policies/:policyId", budgetPolicy, r.usageHandler.UpdateOrgUsageLimitPolicy, budgetAdmin)
	coreOrg.Register(http.MethodDelete, "/active-org/usage-limits/policies/:policyId", budgetPolicy, r.usageHandler.DeleteOrgUsageLimitPolicy, budgetAdmin)
	coreOrg.Register(http.MethodPost, "/active-org/usage-limits/windows/:windowId/reset", budgetPolicy, r.usageHandler.ResetOrgUsageLimitWindow, budgetAdmin)
	coreOrg.Register(http.MethodPost, "/active-org/usage-limits/windows/:windowId/extend", budgetPolicy, r.usageHandler.ExtendOrgUsageLimitWindow, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/effective", budgetPolicy, r.usageHandler.GetOrgEffectiveUsageLimits, budgetAdmin)
	coreOrg.Register(http.MethodPut, "/active-org/usage-limits/settings", budgetPolicy, r.usageHandler.UpdateOrgBudgetSettings, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/policies/:policyId/events", budgetPolicy, r.usageHandler.ListOrgBudgetEvents, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/policies/:policyId/breakdown", budgetPolicy, r.usageHandler.GetOrgBudgetBreakdown, budgetAdmin)
	coreOrg.Register(http.MethodGet, "/active-org/usage-limits/policies/:policyId/adjustments", budgetPolicy, r.usageHandler.ListOrgBudgetAdjustments, budgetAdmin)

	// Bring your own key (domain/orgcredential). Provider keys are
	// third-party secrets: the TYPED org.providers.manage permission, checked
	// here as well as by the gateway row, which also requires a management-class
	// credential. Internal prices use org.models.manage; the usage split is a
	// billing read (org.billing.view).
	if r.byokHandler != nil {
		activeOrg := func(c *gin.Context) uint {
			ar, ok := contract.AuthorizedRequestFromContext(c)
			if !ok || ar.Principal.OrgID <= 0 {
				return 0
			}
			return uint(ar.Principal.OrgID)
		}
		keysPolicy := orgPolicy
		keysPolicy.AuthzKind = contract.AuthzPermission
		keysPolicy.Permission = rbac.PermOrgProvidersManage
		keysMW := r.rbacMW.RequireOrgPermission(rbac.PermOrgProvidersManage, activeOrg)
		pricesPolicy := orgPolicy
		pricesPolicy.AuthzKind = contract.AuthzPermission
		pricesPolicy.Permission = rbac.PermOrgModelsManage
		pricesMW := r.rbacMW.RequireOrgPermission(rbac.PermOrgModelsManage, activeOrg)
		usagePolicy := orgPolicy
		usagePolicy.AuthzKind = contract.AuthzPermission
		usagePolicy.Permission = rbac.PermOrgBillingView
		usageMW := r.rbacMW.RequireOrgPermission(rbac.PermOrgBillingView, activeOrg)
		b := r.byokHandler
		coreOrg.Register(http.MethodGet, "/active-org/provider-credentials", keysPolicy, b.List, keysMW)
		coreOrg.Register(http.MethodPost, "/active-org/provider-credentials", keysPolicy, b.Create, keysMW)
		coreOrg.Register(http.MethodPost, "/active-org/provider-credentials/discover", keysPolicy, b.Discover, keysMW)
		coreOrg.Register(http.MethodGet, "/active-org/provider-credentials/settings", keysPolicy, b.GetSettings, keysMW)
		coreOrg.Register(http.MethodPut, "/active-org/provider-credentials/settings", keysPolicy, b.UpdateSettings, keysMW)
		coreOrg.Register(http.MethodGet, "/active-org/provider-credentials/:credId", keysPolicy, b.Get, keysMW)
		coreOrg.Register(http.MethodPatch, "/active-org/provider-credentials/:credId", keysPolicy, b.Update, keysMW)
		coreOrg.Register(http.MethodDelete, "/active-org/provider-credentials/:credId", keysPolicy, b.Delete, keysMW)
		coreOrg.Register(http.MethodPost, "/active-org/provider-credentials/:credId/rotate", keysPolicy, b.Rotate, keysMW)
		coreOrg.Register(http.MethodPost, "/active-org/provider-credentials/:credId/test", keysPolicy, b.Test, keysMW)
		coreOrg.Register(http.MethodPut, "/active-org/provider-credentials/:credId/models", keysPolicy, b.ReplaceModels, keysMW)
		coreOrg.Register(http.MethodGet, "/active-org/byok-templates", keysPolicy, b.Templates, keysMW)
		coreOrg.Register(http.MethodGet, "/active-org/model-prices", pricesPolicy, b.Prices, pricesMW)
		coreOrg.Register(http.MethodPut, "/active-org/model-prices", pricesPolicy, b.SetPrice, pricesMW)
		coreOrg.Register(http.MethodDelete, "/active-org/model-prices", pricesPolicy, b.ClearPrice, pricesMW)
		coreOrg.Register(http.MethodGet, "/active-org/model-prices/preview", pricesPolicy, b.PreviewPrice, pricesMW)
		coreOrg.Register(http.MethodPost, "/active-org/model-prices/bulk-discount", pricesPolicy, b.BulkDiscount, pricesMW)
		coreOrg.Register(http.MethodGet, "/active-org/byok/usage", usagePolicy, b.Usage, usageMW)
		budgetPolicy := orgPolicy
		budgetPolicy.AuthzKind = contract.AuthzPermission
		budgetPolicy.Permission = rbac.PermOrgUsageLimitsManage
		coreOrg.Register(http.MethodGet, "/active-org/byok/budget-usage", budgetPolicy, b.BudgetSplit,
			r.rbacMW.RequireOrgPermission(rbac.PermOrgUsageLimitsManage, activeOrg))

		// Any member of the active org may see which models its keys serve.
		me := contract.NewRegistrar(router.Group("/me"), nil, contract.ServiceCore, nil)
		me.Register(http.MethodGet, "/org-provider-models", contract.RoutePolicy{
			AuthzKind:       contract.AuthzAuthOnly,
			TargetAuthzKind: contract.AuthzAuthOnly,
			ScopeKind:       contract.ScopeNone,
			ScopeSource:     contract.ScopeNotApplicable,
		}, b.MemberModels, authMW)
	}

	// Org usage analytics — same gateway gate as the usage-limit routes
	// (the /v1/admin/active-org/usage prefix covers both).
	coreOrg.Register(http.MethodGet, "/active-org/usage", orgPolicy, r.usageHandler.GetOrgUsage)
	coreOrg.Register(http.MethodGet, "/active-org/usage/trends/daily", orgPolicy, r.usageHandler.GetOrgUsageTrends)
	coreOrg.Register(http.MethodGet, "/active-org/usage/members", orgPolicy, r.usageHandler.GetOrgUsageMembers)
	// Usage analytics (A10) for the active org — same gateway gate, with
	// team / member / key drilldowns as conjuncts on the active org. See
	// handlers/usage/handler_analytics.go for the family.
	usage.RegisterAnalyticsSurface(coreOrg, "/active-org/usage/analytics", orgPolicy, r.usageHandler, r.usageHandler.OrgAdminAnalyticsSurface())

	// People reads require org.members.view; writes require org.admin.
	// Every team lookup also checks containment in the caller's active org.
	// Team roles do not authorize organization-wide team management.
	peopleReadPolicy := orgPolicy
	peopleReadPolicy.AuthzKind = contract.AuthzPermission
	peopleReadPolicy.Permission = rbac.PermOrgMembersView
	peopleRead := r.rbacMW.RequireOrgPermission(rbac.PermOrgMembersView, func(c *gin.Context) uint {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok || ar.Principal.OrgID <= 0 {
			return 0
		}
		return uint(ar.Principal.OrgID)
	})
	coreOrg.Register(http.MethodGet, "/active-org/teams", peopleReadPolicy, r.teamsHandler.ListTeams, peopleRead)
	coreOrg.Register(http.MethodPost, "/active-org/teams", orgPolicy, r.teamsHandler.CreateTeam)
	coreOrg.Register(http.MethodPatch, "/active-org/teams/:teamId", orgPolicy, r.teamsHandler.UpdateTeam)
	coreOrg.Register(http.MethodDelete, "/active-org/teams/:teamId", orgPolicy, r.teamsHandler.DeleteTeam)
	coreOrg.Register(http.MethodGet, "/active-org/teams/:teamId/members", peopleReadPolicy, r.teamsHandler.ListTeamMembers, peopleRead)
	coreOrg.Register(http.MethodPut, "/active-org/teams/:teamId/members/:userId", orgPolicy, r.teamsHandler.UpsertTeamMember)
	coreOrg.Register(http.MethodDelete, "/active-org/teams/:teamId/members/:userId", orgPolicy, r.teamsHandler.RemoveTeamMember)
	coreOrg.Register(http.MethodPost, "/active-org/teams/:teamId/transfer-ownership", orgPolicy, r.teamsHandler.TransferTeamOwnership)
	// Structure: move / archive / delete-impact per team, and the
	// table-driven kinds. Reads sit behind org.members.view like the other
	// People reads (the gateway's GET /teams/ prefix and an explicit
	// /team-kinds row); every write falls under the /v1/admin/active-org
	// org.admin prefix.
	coreOrg.Register(http.MethodPost, "/active-org/teams/:teamId/move", orgPolicy, r.teamsHandler.MoveTeam)
	coreOrg.Register(http.MethodPost, "/active-org/teams/:teamId/archive", orgPolicy, r.teamsHandler.ArchiveTeam)
	coreOrg.Register(http.MethodPost, "/active-org/teams/:teamId/unarchive", orgPolicy, r.teamsHandler.UnarchiveTeam)
	coreOrg.Register(http.MethodGet, "/active-org/teams/:teamId/delete-impact", peopleReadPolicy, r.teamsHandler.DeleteImpact, peopleRead)
	coreOrg.Register(http.MethodGet, "/active-org/team-kinds", peopleReadPolicy, r.teamsHandler.ListKinds, peopleRead)
	coreOrg.Register(http.MethodPost, "/active-org/team-kinds", orgPolicy, r.teamsHandler.CreateKind)
	coreOrg.Register(http.MethodPatch, "/active-org/team-kinds/:kindId", orgPolicy, r.teamsHandler.UpdateKind)
	coreOrg.Register(http.MethodDelete, "/active-org/team-kinds/:kindId", orgPolicy, r.teamsHandler.ArchiveKind)

	coreOrg.Register(http.MethodGet, "/active-org/members", peopleReadPolicy, r.organizationHandler.ListActiveOrgMembers, peopleRead)
	// The members the roster hides because auth suspended the account. Who is
	// suspended is an administrator's business, so this read is org.admin: the
	// gateway's /v1/admin/active-org prefix row, re-checked here.
	suspendedMembersPolicy := orgPolicy
	suspendedMembersPolicy.AuthzKind = contract.AuthzPermission
	suspendedMembersPolicy.Permission = rbac.PermOrgAdmin
	orgAdminRead := r.rbacMW.RequireOrgPermission(rbac.PermOrgAdmin, func(c *gin.Context) uint {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok || ar.Principal.OrgID <= 0 {
			return 0
		}
		return uint(ar.Principal.OrgID)
	})
	coreOrg.Register(http.MethodGet, "/active-org/members/suspended", suspendedMembersPolicy, r.organizationHandler.ListActiveOrgSuspendedMembers, orgAdminRead)
	coreOrg.Register(http.MethodPut, "/active-org/members/:user_id", orgPolicy, r.organizationHandler.UpsertActiveOrgMember)
	coreOrg.Register(http.MethodDelete, "/active-org/members/:user_id", orgPolicy, r.organizationHandler.RemoveActiveOrgMember)
	// People settings: per-organization disable / re-enable. org.admin
	// like the other member writes (the gateway's /v1/admin/active-org prefix
	// row); who may act on whom is decided in the organization domain
	// (authorizeMemberMutation), not here.
	coreOrg.Register(http.MethodPost, "/active-org/members/:user_id/disable", orgPolicy, r.organizationHandler.DisableActiveOrgMember)
	coreOrg.Register(http.MethodPost, "/active-org/members/:user_id/enable", orgPolicy, r.organizationHandler.EnableActiveOrgMember)
	coreOrg.Register(http.MethodGet, "/active-org/settings", orgPolicy, r.organizationHandler.GetActiveOrgSettings)
	coreOrg.Register(http.MethodPut, "/active-org/settings", orgPolicy, r.organizationHandler.UpdateActiveOrgSettings)
	coreOrg.Register(http.MethodPost, "/active-org/backfill", orgPolicy, r.organizationHandler.BackfillActiveOrgMembers)

	// Data capture controls (domain/capture). What an organization records and
	// where it goes is an administrator's decision: org.admin, the gateway's
	// capture rows (management key class) re-checked here. The feature switch
	// itself stays on the platform console.
	if r.captureHandler != nil {
		capturePolicy := orgPolicy
		capturePolicy.AuthzKind = contract.AuthzPermission
		capturePolicy.Permission = rbac.PermOrgAdmin
		ch := r.captureHandler
		coreOrg.Register(http.MethodGet, "/active-org/capture-settings", capturePolicy, ch.GetSettings, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/capture-settings", capturePolicy, ch.UpdateSettings, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/capture-destination", capturePolicy, ch.SetDestination, orgAdminRead)
		coreOrg.Register(http.MethodDelete, "/active-org/capture-destination", capturePolicy, ch.DeleteDestination, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/capture-destination/verify", capturePolicy, ch.VerifyDestination, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/captures/dead-letters/retry", capturePolicy, ch.RetryDeadLetters, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/captures/purge", capturePolicy, ch.Purge, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures", capturePolicy, ch.List, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/facets", capturePolicy, ch.Facets, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/sessions", capturePolicy, ch.Sessions, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/sessions/:sessionKey", capturePolicy, ch.Session, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/captures/sessions/:sessionKey/labels", capturePolicy, ch.SetLabels, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/captures/exports", capturePolicy, ch.CreateExport, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/exports", capturePolicy, ch.Exports, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/exports/preview", capturePolicy, ch.PreviewExport, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/exports/:exportId", capturePolicy, ch.Export, orgAdminRead)
		// Served downloads for a store that cannot presign (local disk): the
		// file name may hold "/" (data/part-00000.jsonl.gz), so it is a
		// catch-all; the handler serves only a name the export lists.
		coreOrg.Register(http.MethodGet, "/active-org/captures/exports/:exportId/files/*fileName", capturePolicy, ch.ExportFile, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/records/:executionId", capturePolicy, ch.Detail, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/captures/records/:executionId/raw", capturePolicy, ch.RecordRaw, orgAdminRead)

		// A member's own data (/v1/me/captures/*): any member of the active
		// organization, no RBAC permission — the subject is the caller, the
		// organization their own (the gateway pins it static and admits
		// management-class keys only), and the handler and service re-check
		// the key class, the principal kind and the live membership. Whether
		// members may export at all is the organization's member_self_export.
		selfGroup := router.Group("/me/captures")
		selfGroup.Use(middleware.RateLimitMiddleware(100))
		self := contract.NewRegistrar(selfGroup, nil, contract.ServiceCore, nil)
		selfPolicy := orgPolicy
		self.Register(http.MethodGet, "/summary", selfPolicy, ch.SelfSummary, authMW)
		self.Register(http.MethodGet, "/exports", selfPolicy, ch.SelfExports, authMW)
		self.Register(http.MethodPost, "/exports", selfPolicy, ch.SelfCreateExport, authMW)
		self.Register(http.MethodGet, "/exports/preview", selfPolicy, ch.SelfPreviewExport, authMW)
		self.Register(http.MethodGet, "/exports/:exportId", selfPolicy, ch.SelfExport, authMW)
		self.Register(http.MethodGet, "/exports/:exportId/files/*fileName", selfPolicy, ch.SelfExportFile, authMW)
	}

	// Monthly usage reports (domain/usagereport). They name every
	// member's spend and, with Insights on, their coding sessions, so they are
	// an organization-administrator surface: org.admin, re-checked here (R7),
	// and a management-class key at the gateway. The /usage-report prefix row
	// in gatewayRoutePolicies keeps them off /usage's org.usage_limits.manage.
	// The feature switch is checked in the handler so the listing can say it
	// is off rather than fail.
	if r.usageReportsHandler != nil {
		reportPolicy := orgPolicy
		reportPolicy.AuthzKind = contract.AuthzPermission
		reportPolicy.Permission = rbac.PermOrgAdmin
		uh := r.usageReportsHandler
		coreOrg.Register(http.MethodGet, "/active-org/usage-reports", reportPolicy, uh.List, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/usage-reports", reportPolicy, uh.Create, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/usage-reports/:reportId", reportPolicy, uh.Get, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/usage-reports/:reportId/report.html", reportPolicy, uh.HTML, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/usage-reports/:reportId/report.zip", reportPolicy, uh.Zip, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/usage-report-settings", reportPolicy, uh.GetSettings, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/usage-report-settings", reportPolicy, uh.UpdateSettings, orgAdminRead)
	}

	// Verified domains (domain/orgdomain): proof of control by DNS
	// TXT before email auto-join trusts a domain. org.admin, re-checked here
	// (R7); the gateway's /v1/admin/active-org row gates the same.
	if r.orgDomainsHandler != nil {
		domainPolicy := orgPolicy
		domainPolicy.AuthzKind = contract.AuthzPermission
		domainPolicy.Permission = rbac.PermOrgAdmin
		dh := r.orgDomainsHandler
		coreOrg.Register(http.MethodGet, "/active-org/domains", domainPolicy, dh.List, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/domains", domainPolicy, dh.Add, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/domains/:domainId/verify", domainPolicy, dh.Verify, orgAdminRead)
		coreOrg.Register(http.MethodPatch, "/active-org/domains/:domainId", domainPolicy, dh.Update, orgAdminRead)
		coreOrg.Register(http.MethodDelete, "/active-org/domains/:domainId", domainPolicy, dh.Remove, orgAdminRead)
		// Enterprise SSO (auth domain/sso): the organization's own OIDC or
		// SAML provider, limited to its verified domains.
		if r.orgSSOHandler != nil {
			sh := r.orgSSOHandler
			coreOrg.Register(http.MethodGet, "/active-org/sso", domainPolicy, sh.Get, orgAdminRead)
			coreOrg.Register(http.MethodPut, "/active-org/sso", domainPolicy, sh.Put, orgAdminRead)
			coreOrg.Register(http.MethodDelete, "/active-org/sso", domainPolicy, sh.Delete, orgAdminRead)
		}
	}

	// Guardrails (domain/guardrail): an organization's own content
	// policies, key bindings, settings and matches. org.admin, re-checked here
	// (R7), management-class at the gateway. The feature switch is checked in
	// the handler so the overview can say it is off rather than fail.
	if r.guardrailHandler != nil {
		grPolicy := orgPolicy
		grPolicy.AuthzKind = contract.AuthzPermission
		grPolicy.Permission = rbac.PermOrgAdmin
		gh := r.guardrailHandler
		coreOrg.Register(http.MethodGet, "/active-org/guardrails", grPolicy, gh.Overview, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrails", grPolicy, gh.Create, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/meta", grPolicy, gh.Meta, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrails/test", grPolicy, gh.Test, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/bindings", grPolicy, gh.Bindings, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/guardrails/bindings/:apiKeyId", grPolicy, gh.Bind, orgAdminRead)
		coreOrg.Register(http.MethodDelete, "/active-org/guardrails/bindings/:apiKeyId", grPolicy, gh.Unbind, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/events", grPolicy, gh.Events, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/events/stats", grPolicy, gh.Stats, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/events/export", grPolicy, gh.Export, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrails/events/:eventId/false-positive", grPolicy, gh.MarkFalsePositive, orgAdminRead)
		coreOrg.Register(http.MethodDelete, "/active-org/guardrails/events/:eventId/false-positive", grPolicy, gh.UnmarkFalsePositive, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/:policyId", grPolicy, gh.Get, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/guardrails/:policyId", grPolicy, gh.Update, orgAdminRead)
		coreOrg.Register(http.MethodDelete, "/active-org/guardrails/:policyId", grPolicy, gh.Delete, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrails/:policyId/default", grPolicy, gh.SetDefault, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrails/:policyId/history", grPolicy, gh.History, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrails/:policyId/revert", grPolicy, gh.Revert, orgAdminRead)
		coreOrg.Register(http.MethodGet, "/active-org/guardrail-settings", grPolicy, gh.GetSettings, orgAdminRead)
		coreOrg.Register(http.MethodPut, "/active-org/guardrail-settings", grPolicy, gh.UpdateSettings, orgAdminRead)
		coreOrg.Register(http.MethodPost, "/active-org/guardrail-settings/rotate-cloak-key", grPolicy, gh.RotateCloakKey, orgAdminRead)
	}

	// Organization invitations — an org's own front door. Same group, so the
	// gateway's /v1/admin/active-org policy (org.admin at org scope) applies
	// unchanged: a platform admin does NOT satisfy it, and an org admin
	// invites only into the org they administer.
	if r.orgInviteHandler != nil {
		invitePolicy := orgPolicy
		invitePolicy.AuthzKind = contract.AuthzPermission
		invitePolicy.Permission = rbac.PermOrgAdmin
		inviteAdmin := r.rbacMW.RequireOrgPermission(rbac.PermOrgAdmin, func(c *gin.Context) uint {
			ar, ok := contract.AuthorizedRequestFromContext(c)
			if !ok || ar.Principal.OrgID <= 0 {
				return 0
			}
			return uint(ar.Principal.OrgID)
		})
		coreOrg.Register(http.MethodGet, "/active-org/invites", invitePolicy, r.orgInviteHandler.ListOrgInvites, inviteAdmin)
		coreOrg.Register(http.MethodPost, "/active-org/invites", invitePolicy, r.orgInviteHandler.CreateOrgInvite, inviteAdmin)
		coreOrg.Register(http.MethodDelete, "/active-org/invites/:invite_id", invitePolicy, r.orgInviteHandler.RevokeOrgInvite, inviteAdmin)
		coreOrg.Register(http.MethodPatch, "/active-org/invites/:invite_id/teams", invitePolicy, r.orgInviteHandler.UpdateOrgInviteTeams, inviteAdmin)
		coreOrg.Register(http.MethodPost, "/active-org/invites/:invite_id/deliver", invitePolicy, r.orgInviteHandler.DeliverOrgInvite, inviteAdmin)
	}

	// User management (gateway — plan §4.1)
	//
	// The list and the by-id read moved to personHandler: the same contract
	// (limit/offset/search/ids, every field the old DTO carried) plus the
	// directory columns — organization, derived status, logins, keys, metered
	// usage and recent failures — and `enabled`, which the old handler
	// accepted and silently ignored. GET /users/:id used to answer 501.
	gw.Register(http.MethodGet, "/users", authPolicy, r.personHandler.ListUsers)
	gw.Register(http.MethodPost, "/users", authPolicy, r.userHandler.CreateUser)
	gw.Register(http.MethodGet, "/users/:id", authPolicy, r.personHandler.GetUser)
	gw.Register(http.MethodPatch, "/users/:id", authPolicy, r.userHandler.UpdateUser)
	gw.Register(http.MethodDelete, "/users/:id", authPolicy, r.userHandler.DeleteUser)
	gw.Register(http.MethodPost, "/users/:id/activate", authPolicy, r.userHandler.ActivateUser)
	gw.Register(http.MethodPost, "/users/:id/deactivate", authPolicy, r.userHandler.DeactivateUser)
	gw.Register(http.MethodPost, "/users/:id/roles/:role", authPolicy, r.userHandler.AssignRole)
	gw.Register(http.MethodDelete, "/users/:id/roles/:role", authPolicy, r.userHandler.RemoveRole)
	gw.Register(http.MethodPost, "/users/impersonate", authPolicy, r.impersonateHandler.Impersonate)

	// Per-person detail reads. Keys and credential leases are auth's facts,
	// forwarded through core so the console needs exactly one audience; usage,
	// activity and login history are core's own.
	gw.Register(http.MethodGet, "/users/:id/api-keys", authPolicy, r.personHandler.ListUserAPIKeys)
	gw.Register(http.MethodGet, "/users/:id/sessions", authPolicy, r.personHandler.ListUserSessions)
	gw.Register(http.MethodPost, "/users/:id/sessions/revoke", authPolicy, r.personHandler.RevokeUserSessions)
	core.Register(http.MethodGet, "/users/:id/usage", authPolicy, r.personHandler.GetUserUsage)
	core.Register(http.MethodGet, "/users/:id/activity", authPolicy, r.personHandler.GetUserActivity)

	// The header strip. Under /directory rather than /users/stats so a static
	// segment never has to compete with the :id wildcard beside it.
	core.Register(http.MethodGet, "/directory/stats", authPolicy, r.personHandler.DirectoryStats)

	// People filters: the Platform role filter's choices (auth's
	// catalog, gateway /v1/admin/directory row: admin.users.manage) and an
	// organization's team names for the Team filter (gateway
	// /v1/admin/organizations row: admin.workspace.manage, like the rest of
	// the :id family). Names only — no roster, no usage.
	core.Register(http.MethodGet, "/directory/platform-roles", authPolicy, r.personHandler.ListPlatformRoles)
	core.Register(http.MethodGet, "/organizations/:id/teams", authPolicy, r.personHandler.ListOrganizationTeams)

	// The reader for core's admin audit log. The table has been written since
	// the schema — impersonations, suspensions, role changes, platform
	// settings, Claude-pool actions — and until now nothing could read it.
	core.Register(http.MethodGet, "/audit", authPolicy, r.personHandler.ListAudit)

	// The singleton /admin/organization/* family is GONE. It was platform-scoped
	// (ScopePlatform) yet read and wrote one organization's internals — the
	// exact shape the Platform -> Organization wall retires. Every one of its
	// six routes had an org-scoped twin under /admin/active-org/*, which is now
	// the only way in: it authorizes org.admin at the CALLER'S active org, so a
	// platform operator reaches an org's members and settings by impersonating
	// its owner, not by holding a platform grant.

	// Multi-org platform management (gateway, platform-admin only). Plural
	// /organizations is distinct from the singleton /organization above.
	gw.Register(http.MethodGet, "/organizations", authPolicy, r.organizationHandler.ListOrganizations)
	gw.Register(http.MethodPost, "/organizations", authPolicy, r.organizationHandler.CreateOrganization)
	gw.Register(http.MethodPatch, "/organizations/:id", authPolicy, r.organizationHandler.UpdateOrganization)
	gw.Register(http.MethodPost, "/organizations/:id/archive", authPolicy, r.organizationHandler.ArchiveOrganization)
	gw.Register(http.MethodPost, "/organizations/:id/unarchive", authPolicy, r.organizationHandler.UnarchiveOrganization)
	gw.Register(http.MethodPost, "/organizations/:id/admins", authPolicy, r.organizationHandler.AddOrganizationAdmin)
	// Owner assignment / transfer / recovery. Platform-scoped like the rest of
	// this family: under the hard-wall an org's own admins cannot hand the org
	// to somebody else, and an ORPHANED org has no admin left to ask.
	gw.Register(http.MethodPost, "/organizations/:id/owner", authPolicy, r.organizationHandler.SetOrganizationOwner)
	// The door through the wall: a platform operator reaches an org's
	// internals by becoming its owner, audited, and only while
	// ADMIN_IMPERSONATION_ENABLED is set. Nothing else on the platform side
	// carries org-scope authority any more.
	gw.Register(http.MethodPost, "/organizations/:id/impersonate-owner", authPolicy, r.impersonateHandler.ImpersonateOrganizationOwner)
	// Per-org feature flags (platform-admin). :id matches the existing
	// /organizations/:id family — gin forbids a second param name at the
	// same path position, so the scoped-camelCase rule can't apply here
	// until the whole family is renamed.
	gw.Register(http.MethodGet, "/organizations/:id/features", authPolicy, r.organizationHandler.GetOrganizationFeatures)
	gw.Register(http.MethodPatch, "/organizations/:id/features", authPolicy, r.organizationHandler.UpdateOrganizationFeatures)
	gw.Register(http.MethodGet, "/organizations/:id/internal-model", authPolicy, r.organizationHandler.GetOrganizationInternalModel)
	gw.Register(http.MethodPatch, "/organizations/:id/internal-model", authPolicy, r.organizationHandler.UpdateOrganizationInternalModel)
	// Claude Pool (domain/claudepool): per-org on/off + policy, and the
	// credentials only admins may register. These write third-party secrets, so
	// unlike the surrounding :id family they carry the TYPED permission (R7):
	// admin.workspace.manage at platform scope, enforced here by the RBAC
	// middleware as well as by the gateway row. The handler answers 404 for
	// everything but reads while TOKAMAK_CLAUDE_POOL_ENABLED is off.
	poolPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzPermission,
		TargetAuthzKind: contract.AuthzPermission,
		ScopeKind:       contract.ScopePlatform,
		ScopeSource:     contract.ScopeStatic,
		Permission:      rbac.PermAdminWorkspaceManage,
	}
	poolMW := []gin.HandlerFunc{authMW, r.rbacMW.LoadAccessIntoContext(), r.rbacMW.RequirePermission(rbac.PermAdminWorkspaceManage)}
	core.Register(http.MethodGet, "/organizations/:id/claude-pool", poolPolicy, r.claudePoolHandler.GetSettings, poolMW...)
	core.Register(http.MethodPut, "/organizations/:id/claude-pool", poolPolicy, r.claudePoolHandler.UpdateSettings, poolMW...)
	core.Register(http.MethodGet, "/organizations/:id/claude-pool/summary", poolPolicy, r.claudePoolHandler.Summary, poolMW...)
	core.Register(http.MethodGet, "/organizations/:id/claude-pool/credentials", poolPolicy, r.claudePoolHandler.ListCredentials, poolMW...)
	core.Register(http.MethodPost, "/organizations/:id/claude-pool/credentials", poolPolicy, r.claudePoolHandler.AddCredential, poolMW...)
	core.Register(http.MethodPost, "/organizations/:id/claude-pool/credentials/:credentialId/pause", poolPolicy, r.claudePoolHandler.SetCredentialStatus("pause"), poolMW...)
	core.Register(http.MethodPost, "/organizations/:id/claude-pool/credentials/:credentialId/resume", poolPolicy, r.claudePoolHandler.SetCredentialStatus("resume"), poolMW...)
	core.Register(http.MethodPost, "/organizations/:id/claude-pool/credentials/:credentialId/revoke", poolPolicy, r.claudePoolHandler.SetCredentialStatus("revoke"), poolMW...)
	// Bring your own key, platform side: the per-org fee, fallback switch and
	// allowed kinds, and key METADATA (never a secret). Same typed gate as the
	// pool above.
	if r.byokHandler != nil {
		core.Register(http.MethodGet, "/organizations/:id/byok", poolPolicy, r.byokHandler.PlatformGet, poolMW...)
		core.Register(http.MethodPut, "/organizations/:id/byok", poolPolicy, r.byokHandler.PlatformUpdate, poolMW...)
		core.Register(http.MethodDelete, "/organizations/:id/byok/credentials/:credId", poolPolicy, r.byokHandler.PlatformDelete, poolMW...)
		core.Register(http.MethodGet, "/byok/organizations", poolPolicy, r.byokHandler.PlatformOrganizations, poolMW...)
	}
	// Data capture, platform side: settings, destination kind and counts —
	// never a record body. Same typed gate as the pool above.
	if r.captureHandler != nil {
		core.Register(http.MethodGet, "/organizations/:id/capture", poolPolicy, r.captureHandler.PlatformGet, poolMW...)
		core.Register(http.MethodPut, "/organizations/:id/capture-settings", poolPolicy, r.captureHandler.PlatformUpdateSettings, poolMW...)
	}

	// Guardrails, platform side: a content-free summary per organization and
	// across organizations, and the platform-wide enforcement switch (an
	// incident lever over the router, not tenant authority). Rule definitions
	// and matched content are never served here. Same typed gate as the pool.
	if r.guardrailHandler != nil {
		core.Register(http.MethodGet, "/organizations/:id/guardrails", poolPolicy, r.guardrailHandler.PlatformOrgSummary, poolMW...)
		core.Register(http.MethodGet, "/guardrails/organizations", poolPolicy, r.guardrailHandler.PlatformOverview, poolMW...)
		core.Register(http.MethodGet, "/guardrails/platform", poolPolicy, r.guardrailHandler.GetPlatform, poolMW...)
		core.Register(http.MethodPut, "/guardrails/platform", poolPolicy, r.guardrailHandler.UpdatePlatform, poolMW...)
	}

	// Group management (gateway)
	gw.Register(http.MethodGet, "/groups", authPolicy, r.groupHandler.ListGroups)
	gw.Register(http.MethodPost, "/groups", authPolicy, r.groupHandler.CreateGroup)
	gw.Register(http.MethodGet, "/groups/:id", authPolicy, r.groupHandler.GetGroup)
	gw.Register(http.MethodPatch, "/groups/:id", authPolicy, r.groupHandler.UpdateGroup)
	gw.Register(http.MethodDelete, "/groups/:id", authPolicy, r.groupHandler.DeleteGroup)
	gw.Register(http.MethodGet, "/groups/:id/members", authPolicy, r.groupHandler.GetGroupMembers)
	gw.Register(http.MethodPost, "/users/:id/groups/:groupId", authPolicy, r.groupHandler.AddUserToGroup)
	gw.Register(http.MethodDelete, "/users/:id/groups/:groupId", authPolicy, r.groupHandler.RemoveUserFromGroup)
	gw.Register(http.MethodGet, "/groups/:id/feature-flags", authPolicy, r.groupHandler.GetGroupFeatureFlags)
	gw.Register(http.MethodPatch, "/groups/:id/feature-flags", authPolicy, r.groupHandler.SetGroupFeatureFlags)
	gw.Register(http.MethodPost, "/groups/:id/feature-flags/:flagKey", authPolicy, r.groupHandler.EnableGroupFeatureFlag)
	gw.Register(http.MethodDelete, "/groups/:id/feature-flags/:flagKey", authPolicy, r.groupHandler.DisableGroupFeatureFlag)

	// Feature flag definitions (core)
	core.Register(http.MethodGet, "/feature-flags", authPolicy, r.featureFlagHandler.ListFeatureFlags)
	core.Register(http.MethodPost, "/feature-flags", authPolicy, r.featureFlagHandler.CreateFeatureFlag)
	core.Register(http.MethodPatch, "/feature-flags/:id", authPolicy, r.featureFlagHandler.UpdateFeatureFlag)
	core.Register(http.MethodDelete, "/feature-flags/:id", authPolicy, r.featureFlagHandler.DeleteFeatureFlag)

	// Invite management (gateway)
	gw.Register(http.MethodGet, "/invites", authPolicy, r.inviteHandler.ListInvites)
	gw.Register(http.MethodGet, "/invites/pending-count", authPolicy, r.inviteHandler.CountPending)
	gw.Register(http.MethodGet, "/invites/:id", authPolicy, r.inviteHandler.GetInvite)
	gw.Register(http.MethodPost, "/invites/:id/approve", authPolicy, r.inviteHandler.ApproveInvite)
	gw.Register(http.MethodPost, "/invites/:id/reject", authPolicy, r.inviteHandler.RejectInvite)
	gw.Register(http.MethodDelete, "/invites/:id", authPolicy, r.inviteHandler.DeleteInvite)

	// Platform settings (admin config). Unlike the general admin surface these
	// carry the TYPED permission admin.settings.manage (R7) — its first and
	// only enforcement site — mirrored by a dedicated gateway route row.
	// Writes are hot-or-restart classed: hot settings publish a new
	// config.Runtime() snapshot online, restart settings apply at next boot.
	settingsPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzPermission,
		TargetAuthzKind: contract.AuthzPermission,
		ScopeKind:       contract.ScopePlatform,
		ScopeSource:     contract.ScopeStatic,
		Permission:      rbac.PermAdminSettingsManage,
	}
	settingsMW := []gin.HandlerFunc{authMW, r.rbacMW.LoadAccessIntoContext(), r.rbacMW.RequirePermission(rbac.PermAdminSettingsManage)}
	core.Register(http.MethodGet, "/config", settingsPolicy, r.adminConfigHandler.ListConfigs, settingsMW...)
	core.Register(http.MethodGet, "/config/environment", settingsPolicy, r.adminConfigHandler.Environment, settingsMW...)
	// Deployment status: every feature's enabled / configured / working
	// state, built from the same environment reports plus live probes. Same
	// permission as the environment view it summarises.
	if r.statusHandler != nil {
		core.Register(http.MethodGet, "/status", settingsPolicy, r.statusHandler.Admin, settingsMW...)
	}
	core.Register(http.MethodPost, "/config/reload-env", settingsPolicy, r.adminConfigHandler.ReloadFromEnv, settingsMW...)
	core.Register(http.MethodPatch, "/config/:settingKey", settingsPolicy, r.adminConfigHandler.UpdateConfig, settingsMW...)
	core.Register(http.MethodDelete, "/config/:settingKey/override", settingsPolicy, r.adminConfigHandler.ResetConfig, settingsMW...)
	// Admission limits get a TYPED surface of their own rather than only the
	// generic /config string path: they are a safety control, and hand-editing
	// their JSON in a textarea is how a misplaced brace removes rate limiting.
	// Same permission, same override store, same audit record — only the shape
	// differs.
	core.Register(http.MethodGet, "/traffic-policy", settingsPolicy, r.adminConfigHandler.GetTrafficPolicy, settingsMW...)
	core.Register(http.MethodPut, "/traffic-policy", settingsPolicy, r.adminConfigHandler.UpdateTrafficPolicy, settingsMW...)
	core.Register(http.MethodDelete, "/traffic-policy/override", settingsPolicy, r.adminConfigHandler.ResetTrafficPolicy, settingsMW...)
	// How people sign in: provider buttons here, email sign-in switches in the
	// auth service. A typed surface for the same reason as traffic limits —
	// the settings live in two services and a safe save has to touch both.
	core.Register(http.MethodGet, "/sign-in-methods", settingsPolicy, r.adminConfigHandler.GetSignInMethods, settingsMW...)
	core.Register(http.MethodPut, "/sign-in-methods", settingsPolicy, r.adminConfigHandler.UpdateSignInMethods, settingsMW...)
	core.Register(http.MethodDelete, "/sign-in-methods/override", settingsPolicy, r.adminConfigHandler.ResetSignInMethods, settingsMW...)
	// Audio (speech and the Realtime API): thirteen settings edited as one
	// form and validated whole, so a save is never half-applied.
	core.Register(http.MethodGet, "/audio-settings", settingsPolicy, r.adminConfigHandler.GetAudioSettings, settingsMW...)
	core.Register(http.MethodPut, "/audio-settings", settingsPolicy, r.adminConfigHandler.UpdateAudioSettings, settingsMW...)
	core.Register(http.MethodDelete, "/audio-settings/override", settingsPolicy, r.adminConfigHandler.ResetAudioSettings, settingsMW...)
	// Domain mapping management (gateway — plan §4.1)
	gw.Register(http.MethodGet, "/domain-mappings", authPolicy, r.domainMappingHandler.ListMappings)
	gw.Register(http.MethodPost, "/domain-mappings", authPolicy, r.domainMappingHandler.CreateMapping)
	gw.Register(http.MethodDelete, "/domain-mappings/:id", authPolicy, r.domainMappingHandler.DeleteMapping)

	// Platform usage analytics (A10): cross-organization aggregates for
	// platform operators. RequireAdmin on this group plus the gateway's
	// /v1/admin/analytics -> admin.workspace.manage entry gate it; the
	// organization_id filter narrows to one tenant's aggregates, which is the
	// read-only directory view platform standing keeps under the wall. This
	// is the RBAC-gated successor of the internal-email /v1/usage surface.
	usage.RegisterAnalyticsSurface(core, "/analytics", authPolicy, r.usageHandler, r.usageHandler.PlatformAnalyticsSurface())

	// Usage limit policy management (core)
	core.Register(http.MethodGet, "/usage-limits/policies", authPolicy, r.usageHandler.ListUsageLimitPolicies)
	core.Register(http.MethodPost, "/usage-limits/policies", authPolicy, r.usageHandler.CreateUsageLimitPolicy)
	core.Register(http.MethodPatch, "/usage-limits/policies/:id", authPolicy, r.usageHandler.UpdateUsageLimitPolicy)
	core.Register(http.MethodDelete, "/usage-limits/policies/:id", authPolicy, r.usageHandler.DeleteUsageLimitPolicy)
	core.Register(http.MethodPost, "/usage-limits/windows/:id/reset", authPolicy, r.usageHandler.ResetUsageLimitWindow)
	core.Register(http.MethodGet, "/usage-limits/effective", authPolicy, r.usageHandler.GetEffectiveUsageLimits)

	// Settlement repair (core, PR C2).
	//
	// This is the ONLY way back from the charge outbox's dead-letter queue, and
	// without it the DLQ is a hole with an alert on it: every parked envelope is a
	// customer's hold standing on the billing side with no mechanism to send the
	// resolution that would release it.
	//
	// It is mounted under /admin — RequireAdmin, rate limited — because it moves
	// money, and every call writes an audit row naming the verified principal in the
	// same transaction as the change (see handlers/billingops).
	settlements := core.Group("/billing/settlements")
	settlements.Register(http.MethodGet, "/:execution_id", authPolicy, r.billingOpsHandler.Get)
	settlements.Register(http.MethodPost, "/:execution_id/repair", authPolicy, r.billingOpsHandler.Repair)

	// Billing's operator surface, relayed. Billing's /internal/v1/ops/* sits
	// behind a service token the gateway cannot mint, so this is the only way an
	// administrator reaches it from a browser. Reads pass the query through;
	// every mutation requires a reason and names the verified administrator as
	// billing's on_behalf_of (handlers/billingadmin). Same policy as the
	// settlement verbs above: RequireAdmin, rate limited, platform scope.
	billingOps := core.Group("/billing/ops")
	billingOps.Register(http.MethodGet, "/report", authPolicy, r.billingAdminHandler.Report)
	billingOps.Register(http.MethodGet, "/wallets", authPolicy, r.billingAdminHandler.Wallets)
	billingOps.Register(http.MethodGet, "/wallets/:subject", authPolicy, r.billingAdminHandler.Wallet)
	billingOps.Register(http.MethodGet, "/wallets/:subject/freeze-holds", authPolicy, r.billingAdminHandler.FreezeHolds)
	billingOps.Register(http.MethodPost, "/wallets/:subject/activation", authPolicy, r.billingAdminHandler.WalletActivation)
	billingOps.Register(http.MethodPost, "/wallets/:subject/freeze-override", authPolicy, r.billingAdminHandler.FreezeOverride)
	billingOps.Register(http.MethodGet, "/fee-schedules", authPolicy, r.billingAdminHandler.FeeSchedules)
	billingOps.Register(http.MethodGet, "/deposits", authPolicy, r.billingAdminHandler.Deposits)
	billingOps.Register(http.MethodPost, "/deposits/:id/close", authPolicy, r.billingAdminHandler.DepositClose)
	billingOps.Register(http.MethodPost, "/deposits/:id/reconcile", authPolicy, r.billingAdminHandler.DepositReconcile)
	billingOps.Register(http.MethodPost, "/deposits/:id/refund", authPolicy, r.billingAdminHandler.DepositRefund)
	billingOps.Register(http.MethodGet, "/inbox", authPolicy, r.billingAdminHandler.Inbox)
	billingOps.Register(http.MethodPost, "/inbox/:id/replay", authPolicy, r.billingAdminHandler.InboxReplay)
	billingOps.Register(http.MethodGet, "/refund-orders", authPolicy, r.billingAdminHandler.RefundOrders)
	billingOps.Register(http.MethodGet, "/disputes", authPolicy, r.billingAdminHandler.Disputes)
	billingOps.Register(http.MethodPost, "/disputes/:id/close", authPolicy, r.billingAdminHandler.DisputeClose)

	// Request/response archives (core)
	archives := core.Group("/archives")
	archives.Register(http.MethodGet, "", authPolicy, r.archiveHandler.List)
	archives.Register(http.MethodGet, "/:request_id", authPolicy, r.archiveHandler.Get)
	archives.Register(http.MethodGet, "/:request_id/payload", authPolicy, r.archiveHandler.GetPayloadURL)

	// Usage analytics — restricted to internal email domains (not admin-only).
	// Plan §4.2 marks this AuthzInternalEmail. Mounted at /v1/usage (off the
	// /admin group) so the org-wide usage dashboard is reachable by any
	// internal user, not just platform admins. RequireAdmin does NOT apply;
	// RequireInternalEmail is the gate.
	usageGroup := router.Group("/usage")
	usageGroup.Use(middleware.EnrichPrincipalEmail(r.emailLookup), middleware.RequireInternalEmail(), middleware.RateLimitMiddleware(100))
	usageReg := contract.NewRegistrar(usageGroup, nil, contract.ServiceCore, nil)
	usagePolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzInternalEmail,
		TargetAuthzKind: contract.AuthzInternalEmail,
		ScopeKind:       contract.ScopePlatform,
		ScopeSource:     contract.ScopeStatic,
	}
	usageReg.Register(http.MethodGet, "", usagePolicy, r.usageHandler.GetPlatformUsage)
	usageReg.Register(http.MethodGet, "/by-organization", usagePolicy, r.usageHandler.GetPlatformUsageByOrganization)
	usageReg.Register(http.MethodGet, "/organizations/:orgId", usagePolicy, r.usageHandler.GetOrganizationUsageByID)
	usageReg.Register(http.MethodGet, "/organizations/:orgId/trends/daily", usagePolicy, r.usageHandler.GetOrganizationUsageTrendsByID)
	usageReg.Register(http.MethodGet, "/organizations/:orgId/members", usagePolicy, r.usageHandler.GetOrganizationUsageMembersByID)
	usageReg.Register(http.MethodGet, "/stats", usagePolicy, r.usageHandler.GetPlatformStats)
	usageReg.Register(http.MethodGet, "/statistics", usagePolicy, r.usageHandler.GetPlatformStatistics)
	usageReg.Register(http.MethodGet, "/trends/daily", usagePolicy, r.usageHandler.GetPlatformDailyTrends)
	usageReg.Register(http.MethodGet, "/leaderboard", usagePolicy, r.usageHandler.GetLeaderboard)
	usageReg.Register(http.MethodGet, "/users", usagePolicy, r.usageHandler.GetAllUsersUsage)
	usageReg.Register(http.MethodGet, "/users/:userId", usagePolicy, r.usageHandler.GetAdminUserUsage)
	usageReg.Register(http.MethodGet, "/users/:userId/enhanced", usagePolicy, r.usageHandler.GetAdminUserUsageEnhanced)

}

// usageRoutesSunset is the RFC-1123 Sunset header for the deprecated
// /v1/admin/usage/* and /v1/admin/pm/usage/* aliases. ≥ 6 months out
// per R11 (today 2026-05-29).
const usageRoutesSunset = "Tue, 01 Dec 2026 00:00:00 GMT"

// redirectDeprecatedUsage 308-redirects the old admin-gated usage paths to
// their new internal-gated homes: /v1/admin/usage/* → /v1/usage/* and
// /v1/admin/pm/usage/* → /v1/usage/pm/*. 308 preserves method + body; the
// param value rides along in the path so the prefix swap is name-agnostic.
func redirectDeprecatedUsage(c *gin.Context) {
	p := c.Request.URL.Path
	var target string
	if strings.Contains(p, "/admin/pm/usage") {
		target = strings.Replace(p, "/admin/pm/usage", "/usage/pm", 1)
	} else {
		target = strings.Replace(p, "/admin/usage", "/usage", 1)
	}
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}
	c.Header("Deprecation", "true")
	c.Header("Sunset", usageRoutesSunset)
	c.Header("Link", `</v1/usage>; rel="successor-version"`)
	c.Redirect(http.StatusPermanentRedirect, target)
}

// RegisterPublicRouter mounts the deprecated /v1/admin/usage/* and
// /v1/admin/pm/usage/* 308-redirects on the public router. They run before
// auth so a stale client (admin or not) still learns the new path; the
// redirect itself leaks nothing — the new targets keep the internal-email
// gate. Plan §4.2 / R11.
func (r *AdminRoute) RegisterPublicRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	deprecatedPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzNone,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	reg.Register(http.MethodGet, "/admin/usage", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/stats", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/statistics", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/trends/daily", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/leaderboard", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/users", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/users/:userId", deprecatedPolicy, redirectDeprecatedUsage)
	reg.Register(http.MethodGet, "/admin/usage/users/:userId/enhanced", deprecatedPolicy, redirectDeprecatedUsage)

	// GET /v1/status is the redacted component summary a status site polls.
	// Anonymous by design; the snapshot behind it is cached for 30s so
	// callers cannot drive probe traffic, and the rate limit bounds the rest.
	if r.statusHandler != nil {
		reg.Register(http.MethodGet, "/status", deprecatedPolicy, r.statusHandler.Public, middleware.RateLimitMiddleware(300))
	}
}
