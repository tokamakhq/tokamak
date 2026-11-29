import { createFileRoute, redirect } from "@tanstack/react-router";

// Activity was the one org-scoped usage surface. It is now the Organization
// scope of the Analytics page, which adds team / member / key breakdowns,
// reliability and the request listing on top of what this rendered. Kept as
// a redirect so the bookmark still lands.
export const Route = createFileRoute("/admin/organization/activity")({
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org" }, replace: true });
  },
});
