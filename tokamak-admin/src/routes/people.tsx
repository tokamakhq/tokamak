import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { PeopleDirectory } from "@/components/admin/people/people-directory";
import { validatePeopleSearch, type PeopleSearch } from "@/lib/people-filters";

// Every People filter lives in the URL: ?org=org_…&team=team_…&
// subteams=true&org_role=owner,admin&platform_role=admin plus the search box,
// quick filters, sort, window and page. A filtered view is therefore a link
// an operator can share, and it survives a reload. validatePeopleSearch drops
// anything it does not recognise.
function PeopleRoute() {
  const search = Route.useSearch();
  const navigate = useNavigate({ from: "/people" });
  return (
    <PeopleDirectory
      search={search}
      onSearchChange={(next: PeopleSearch) => void navigate({ to: "/people", search: next, replace: true })}
    />
  );
}

export const Route = createFileRoute("/people")({
  validateSearch: validatePeopleSearch,
  component: PeopleRoute,
});
