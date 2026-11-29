// The person page is a SIBLING of /people, not a child: the directory route
// renders a full page rather than an outlet, so nesting would draw the list
// above the detail. The trailing underscore is TanStack Router's opt-out from
// that nesting while keeping the /people/:userId path.
import { createFileRoute } from "@tanstack/react-router";
import { PersonPage } from "@/components/admin/people/person-page";

export const Route = createFileRoute("/people_/$userId")({
  component: PersonRoute,
});

function PersonRoute() {
  const { userId } = Route.useParams();
  return <PersonPage userId={userId} />;
}
