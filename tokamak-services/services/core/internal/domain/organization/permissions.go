package organization

import (
	"context"
	"strings"
)

// Platform permission constants. These names mirror the RBAC catalog seeded
// by the auth service, which is the single RBAC store (R7). Only the router
// product's permissions are listed.
const (
	PermOrgView            = "platform.organization.view"
	PermMembersInvite      = "platform.members.invite"
	PermMembersView        = "platform.members.view"
	PermMembersManageRoles = "platform.members.manage_roles"

	PermAdminUsers     = "admin.users.manage"
	PermAdminInvites   = "admin.invites.manage"
	PermAdminWorkspace = "admin.workspace.manage"
	PermAdminModels    = "admin.models.manage"
	PermAdminSettings  = "admin.settings.manage"
	PermAdminFlags     = "admin.feature_flags.manage"

	// Billing Admin's vocabulary. org.usage_limits.manage is the gateway
	// policy on /v1/admin/active-org/usage, so it is a live capability, not a
	// reservation; the two billing strings are consumed by the billing train.
	PermOrgBillingView       = "org.billing.view"
	PermOrgBillingManage     = "org.billing.manage"
	PermOrgUsageLimitsManage = "org.usage_limits.manage"
)

// PermissionStore reads the platform permission catalog.
type PermissionStore interface {
	ListPermissionsForRole(ctx context.Context, organizationID uint, role Role) ([]string, error)
}

// MemberPermissionSet returns the static Member permission set — used as a
// fallback when an API key principal is forced to Member scope.
func MemberPermissionSet() []string {
	return []string{PermOrgView}
}

// NormalizePermissionName trims whitespace; permission names are case-sensitive.
func NormalizePermissionName(name string) string {
	return strings.TrimSpace(name)
}
