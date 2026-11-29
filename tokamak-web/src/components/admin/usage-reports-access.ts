import { useEffect } from "react";

import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";

/**
 * Who may use the Reports tab of the active organization. Fails closed:
 * nothing is shown until the permission snapshot is in. Whether the
 * organization's `usage_reports` feature is on comes from the report listing
 * itself, and the gateway re-authorizes every call (org.admin).
 */
export function useReportsAccess() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const fetchOrganizations = useOrganizationStore((s) => s.fetchOrganizations);
  useEffect(() => {
    void fetchOrganizations();
  }, [fetchOrganizations]);
  const activeOrg = resolveActiveOrganization(organizations, activeOrganizationId);
  const orgId = activeOrg?.id;
  const isAdmin = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const rbacChecked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const rbacError = usePlatformRbacStore((s) => s.lastError);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  return {
    orgId,
    orgName: activeOrg?.name,
    isAdmin,
    ready: rbacChecked && rbacError === null,
    rbacError,
    retryRbac: () => void loadPlatformAccess(true),
  };
}
