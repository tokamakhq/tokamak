import { createFileRoute } from "@tanstack/react-router";
import { PeopleWorkspace } from "@/components/people/people-workspace";
import { validateSearchRecord } from "@/lib/search-record";

// Invitations are an administrator section of People; the page itself gates
// the controls on org.admin in the active organization.
export const Route = createFileRoute("/people/invitations")({
  validateSearch: validateSearchRecord,
  component: () => <PeopleWorkspace tab="invitations" />,
});
