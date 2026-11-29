import { createFileRoute } from "@tanstack/react-router";
import { TeamDetailPage } from "@/components/people/team-detail";
import { validateSearchRecord } from "@/lib/search-record";

// /people/teams/$teamId — one team: its roster and the usage attributed to
// it. The trailing underscore keeps it a sibling of /people/teams rather than
// a child rendered inside the teams table.
export const Route = createFileRoute("/people/teams_/$teamId")({
  validateSearch: validateSearchRecord,
  component: TeamDetailPage,
});
