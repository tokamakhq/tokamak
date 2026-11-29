import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { MyApplicationConsent } from "@/components/admin/applications-settings";

// Account → Connected applications: a member's own consent that an enabled
// application (example-app) may act for them in the active organization.
// Not permission-gated: the consent is the person's.
function AccountApplicationsRoute() {
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Connected applications"
        description="Choose which applications may read Tokamak as you in this organization, and withdraw that at any time."
      />
      <MyApplicationConsent />
    </div>
  );
}

export const Route = createFileRoute("/account/applications")({
  component: AccountApplicationsRoute,
});
