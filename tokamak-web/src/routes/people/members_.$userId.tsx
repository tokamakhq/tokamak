import { createFileRoute } from "@tanstack/react-router";
import { MemberDetailPage } from "@/components/people/member-detail";
import { validateSearchRecord } from "@/lib/search-record";

// /people/members/$userId — one member. With ?team=<id> the view is the usage
// attributed to that TEAM for this member (the roster drill-in); without it,
// the member's usage across the organization.
export const Route = createFileRoute("/people/members_/$userId")({
  validateSearch: validateSearchRecord,
  component: MemberDetailPage,
});
