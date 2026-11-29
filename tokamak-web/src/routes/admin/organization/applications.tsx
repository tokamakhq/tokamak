import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";
import { ApplicationsSettings } from "@/components/admin/applications-settings";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";

// Organization settings → Applications: connected applications that sign
// people in with their Tokamak account. Open to every member:
// an admin enables applications and issues directory tokens, and each member
// decides whether an enabled application may act for them.
function ApplicationsRoute() {
  return (
    <div className="space-y-6">
      <PageHeader as="h1" title="Organization settings" description="Applications that use Tokamak for sign-in and organization membership." />
      <OrganizationSettingsTabs active="applications" />
      <ApplicationsSettings />
    </div>
  );
}

export const Route = createFileRoute("/admin/organization/applications")({
  component: ApplicationsRoute,
});
