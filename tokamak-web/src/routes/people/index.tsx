import { createFileRoute, redirect } from "@tanstack/react-router";

// Teams is the default People tab (design: "Teams first and selected by default").
export const Route = createFileRoute("/people/")({
  beforeLoad: ({ search }) => {
    throw redirect({ to: "/people/teams", search: search as Record<string, string | number>, replace: true });
  },
});
