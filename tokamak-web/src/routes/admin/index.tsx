import { createFileRoute, redirect } from "@tanstack/react-router";

// /admin landing. There is exactly one area behind it — the Organization
// console — because platform administration lives in its own console at
// another origin.
//
// No admin-status check either: the parent /admin route's
// requireOrgAdminBeforeLoad has already decided admission by the time this
// runs, so re-deriving it would only add a round trip.
export const Route = createFileRoute("/admin/")({
  beforeLoad: async () => {
    throw redirect({ to: "/admin/organization/overview" });
  },
});
