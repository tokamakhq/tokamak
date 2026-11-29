import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { OrgUsageLimits } from "@/components/admin/usage-limits/org-usage-limits";
import { ByokBudgetsCallout } from "@/components/providers/byok-surfaces";

// Budgets & limits — spend POLICY, the delegated-administrator target of the
// rail's Organization › Budgets & limits entry, while spend REPORTING lives
// under Analytics.
function OrgLimitsRoute() {
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Budgets & limits"
        description="Control usage for this organization, its teams, members and agents. Budgets do not purchase credit."
      />
      <ByokBudgetsCallout />
      <OrgUsageLimits embedded />
    </div>
  );
}

export const Route = createFileRoute("/admin/organization/limits")({
  component: OrgLimitsRoute,
});
