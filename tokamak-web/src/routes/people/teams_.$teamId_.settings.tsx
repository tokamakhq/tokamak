import { createFileRoute } from "@tanstack/react-router";
import { TeamSettingsPage } from "@/components/people/team-settings";
import { requireOrgAdminBeforeLoad } from "@/lib/admin-route-guard";
import { validateSearchRecord } from "@/lib/search-record";

// /people/teams/$teamId/settings — rename, retype, move, ownership, archive,
// delete, and the organization's team kinds. Structure writes need org.admin,
// the same gate team creation has always had.
export const Route = createFileRoute("/people/teams_/$teamId_/settings")({
  beforeLoad: requireOrgAdminBeforeLoad,
  validateSearch: validateSearchRecord,
  component: TeamSettingsPage,
});
