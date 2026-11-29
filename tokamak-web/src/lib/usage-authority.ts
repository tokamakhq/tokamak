import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";

// Usage authority is separate from directory visibility (design: "usage
// authority remains separate from directory visibility"). The organization
// usage analytics surface is gated on org.usage_limits.manage AT the active
// organization; billing administrators hold it too. The RBAC store stamps
// lastCheckedAt on failure as well, so a usable snapshot is one that ran and
// did not error — a failed one is unknown, never "member".
export function useOrgUsageAuthority(orgId: number | null | undefined) {
  const canViewOrgUsage = useOrgPermission(PlatformPermissions.OrgUsageLimits, orgId);
  const canAdminister = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const canViewDirectory = useOrgPermission(PlatformPermissions.OrgMembersView, orgId);
  const checked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const error = usePlatformRbacStore((s) => s.lastError);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  return {
    canViewOrgUsage,
    canAdminister,
    // Insights and Activities name people and what they worked on, so they
    // are an organization-administrator view (org.admin: owners and admins),
    // not a usage one — a billing administrator reads spend, not sessions.
    // The gateway requires the same permission on the session routes.
    canViewInsights: canAdminister,
    canViewDirectory,
    rbacReady: checked && error === null,
    rbacUnavailable: error !== null,
    retry: () => void loadPlatformAccess(true),
  };
}
