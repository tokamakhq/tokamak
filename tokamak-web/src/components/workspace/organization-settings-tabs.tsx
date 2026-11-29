import { useEffect } from "react";

import { LinkTabs } from "@/components/capture/capture-ui";
import { visibleSettingsTabs } from "@/components/workspace/nav-model";
import { useOrgFeatures, useOrgFeaturesStore } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission } from "@/stores/platform-rbac-store";

/**
 * The General | People | MCP | … | Guardrails tabs under every Organization
 * settings page. A feature-gated tab (Guardrails) shows only once the active
 * organization's resolved feature map says ON; People only for the owner and
 * admins of the active organization (org.admin there).
 */
export function OrganizationSettingsTabs({ active }: { active: string }) {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const orgId = resolveActiveOrganization(organizations, activeOrganizationId)?.id;
  const { features } = useOrgFeatures(orgId);
  const canManagePeople = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const load = useOrgFeaturesStore((s) => s.load);
  useEffect(() => {
    if (orgId) void load(orgId);
  }, [orgId, load]);
  return <LinkTabs tabs={visibleSettingsTabs(features, { canManagePeople })} active={active} label="Organization settings sections" />;
}
