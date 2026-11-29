import { useEffect } from "react";

import { ORG_FEATURE_DATA_CAPTURE, orgFeatureOn, useOrgFeatures, useOrgFeaturesStore } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";

// The gate every data-capture page shares, and the error text helper.

/**
 * What the active organization's capture surfaces may show the caller. Fails
 * closed: nothing is "on" until both the feature map and the permission
 * snapshot are in. The gateway re-authorizes every call (org.admin).
 */
export function useCaptureAccess() {
  return useOrgAdminFeatureAccess(ORG_FEATURE_DATA_CAPTURE);
}

/**
 * The same gate for any org.admin surface behind an organization feature the
 * platform operator switches (data capture, guardrails).
 */
export function useOrgAdminFeatureAccess(feature: string) {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const fetchOrganizations = useOrganizationStore((s) => s.fetchOrganizations);
  useEffect(() => {
    void fetchOrganizations();
  }, [fetchOrganizations]);
  const activeOrg = resolveActiveOrganization(organizations, activeOrganizationId);
  const orgId = activeOrg?.id;
  const features = useOrgFeatures(orgId);
  const loadFeatures = useOrgFeaturesStore((s) => s.load);
  useEffect(() => {
    if (orgId) void loadFeatures(orgId);
  }, [orgId, loadFeatures]);
  const isAdmin = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const rbacChecked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const rbacError = usePlatformRbacStore((s) => s.lastError);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const featuresKnown = features.features !== undefined;
  const rbacReady = rbacChecked && rbacError === null;
  return {
    orgId,
    orgName: activeOrg?.name,
    enabled: orgFeatureOn(features.features, feature),
    isAdmin,
    ready: rbacReady && (featuresKnown || Boolean(features.error)),
    featuresError: features.error,
    reloadFeatures: features.reload,
    rbacError,
    retryRbac: () => void loadPlatformAccess(true),
  };
}

export function errorMessage(err: unknown, fallback = "Something went wrong."): string {
  return err instanceof Error && err.message ? err.message : fallback;
}
