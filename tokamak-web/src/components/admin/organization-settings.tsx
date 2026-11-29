import { GitHubEconomics } from "./github-economics";
import { PageHeader } from "@tokamak/ui";

import { useState } from "react";
import { SSOSection } from "@/components/admin/sso-section";
import { VerifiedDomainsSection } from "@/components/admin/verified-domains-section";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";

// OrganizationSettings backs the Organization > General page, which is also
// the application's home. It manages the active org's verified email domains
// and their auto-join (/v1/admin/active-org/domains) and single sign-on, both
// keyed on the active org so a switch remounts them with no stale state.
// Data capture is its sibling page (/admin/organization/data-capture), reached
// from the tabs under the header.
export function OrganizationSettings() {
  const organizationKey = useOrganizationStore(
    (state) => String(resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id ?? ""),
  );
  const [domainsVersion, setDomainsVersion] = useState(0);
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Organization settings"
        description="Manage member enrollment, integrations and how this organization connects AI clients."
      />
      <OrganizationSettingsTabs active="general" />
      <VerifiedDomainsSection key={`domains-${organizationKey}`} onChanged={() => setDomainsVersion((v) => v + 1)} />
      <SSOSection key={`sso-${organizationKey}`} domainsVersion={domainsVersion} />
      <GitHubEconomics />
    </div>
  );
}
