package rbac

// Permission constants for the names that appear in route gates, middleware
// checks, and handler-side permission lookups. The values match the catalog
// seeded by the auth service — tokamak-auth is the single RBAC store (R7), and
// this file only mirrors the names Go code references. Keep it in sync with
// new RequirePermission()/Can() call sites.
//
// The catalog covers the router product: organization membership and admin,
// platform membership, and the admin capabilities behind /v1/admin/*. There
// are no project, automation, agent-pool or MCP permission families.
//
// The team scope and its permissions are live in auth's catalog — this file simply has no
// team.* constants because no Go code in core references one yet. Absence
// here is "not referenced", NOT "not in the catalog"; do not read it as
// licence to prune the team rows from auth.
const (
	PermOrgOutcomesReport = "org.outcomes.report"
	PermOrgOutcomesVerify = "org.outcomes.verify"
	// Org scope.
	PermOrgAdmin             = "org.admin"
	PermOrgMembersInvite     = "org.members.invite"
	PermOrgMembersView       = "org.members.view"
	PermOrgTransferOwnership = "org.transfer_ownership"

	// Org scope — admin-resource management (granted to the org Owner/Admin
	// roles). The gateway gates the corresponding /v1/admin/* surfaces on
	// these so an org's own admins manage that org's resources.
	PermOrgModelsManage = "org.models.manage"
	// Bring your own key: the organization's own
	// provider keys. Internal model prices use PermOrgModelsManage.
	PermOrgProvidersManage = "org.providers.manage"
	// Agents on service accounts:
	// create and manage every agent of the organization, organization-owned
	// ones included. Granted to Owner and Admin; a team's own owners and
	// admins manage that team's agents through team.admin. Enforced in auth's
	// /auth/service-accounts handlers.
	PermOrgAgentsManage = "org.agents.manage"
	// Billing reads; the BYOK usage split is one.
	PermOrgBillingView = "org.billing.view"

	// Usage-limit delegation (seeded in the schema). Org
	// Owners/Admins manage usage-limit policies for their org and its members
	// via /v1/admin/active-org/usage-limits/*.
	PermOrgUsageLimitsManage = "org.usage_limits.manage"

	// Platform scope (single-org installs / system-admin capabilities).
	PermPlatformMembersInvite      = "platform.members.invite"
	PermPlatformMembersManageRoles = "platform.members.manage_roles"
	PermPlatformMembersView        = "platform.members.view"
	PermPlatformOrganizationView   = "platform.organization.view"

	// Admin capabilities (formerly is_admin gates, now permission-driven).
	PermAdminFeatureFlagsManage = "admin.feature_flags.manage"
	PermAdminInvitesManage      = "admin.invites.manage"
	PermAdminModelsManage       = "admin.models.manage"
	PermAdminSettingsManage     = "admin.settings.manage"
	PermAdminUsersManage        = "admin.users.manage"
	PermAdminWorkspaceManage    = "admin.workspace.manage"
)
