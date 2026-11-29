import { createFileRoute } from "@tanstack/react-router";
import { OrganizationPeopleSettings } from "@/components/admin/organization-people-settings";

// Organization settings → People: member administration for the
// organization's owner and admins — roles, disable / re-enable, remove. A
// sibling of /admin/organization/settings, joined to it by the settings tabs.
// Anyone else deep-linking here gets the "only the owner or an admin" notice;
// core re-authorizes every write.
export const Route = createFileRoute("/admin/organization/people")({
  component: OrganizationPeopleSettings,
});
