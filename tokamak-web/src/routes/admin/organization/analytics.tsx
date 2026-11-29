import { createFileRoute, redirect } from "@tanstack/react-router";

// The org-scoped analytics live on the top-level Analytics page now, next to
// the personal and team scopes, so one page answers every level.
export const Route = createFileRoute("/admin/organization/analytics")({
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org" }, replace: true });
  },
});
