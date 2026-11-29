import { createFileRoute, redirect } from "@tanstack/react-router";

// Teams moved to the People destination, where they are the default tab.
// The create-team hash the palette used is preserved on the new path.
export const Route = createFileRoute("/admin/organization/teams")({
  beforeLoad: ({ location }) => {
    throw redirect({ to: "/people/teams", hash: location.hash || undefined, replace: true });
  },
});
