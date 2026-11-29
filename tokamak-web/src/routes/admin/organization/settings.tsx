import { createFileRoute } from "@tanstack/react-router";
import { OrganizationSettings } from "@/components/admin/organization-settings";

// Organization settings — the organization's own configuration, the Settings
// destination of the rail's Organization group.
function OrganizationSettingsRoute() {
  return <OrganizationSettings />;
}

export const Route = createFileRoute("/admin/organization/settings")({
  component: OrganizationSettingsRoute,
});
