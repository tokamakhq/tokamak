import { createFileRoute } from "@tanstack/react-router";
import { PeopleWorkspace } from "@/components/people/people-workspace";
import { validateSearchRecord } from "@/lib/search-record";

export const Route = createFileRoute("/people/members")({
  validateSearch: validateSearchRecord,
  component: () => <PeopleWorkspace tab="members" />,
});
