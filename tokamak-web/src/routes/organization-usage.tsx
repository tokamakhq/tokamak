import { createFileRoute, redirect } from "@tanstack/react-router";

// Folded into the Analytics page as its Organization scope, which renders the
// same dashboard and picks the same role-appropriate usage surface.
export const Route = createFileRoute("/organization-usage")({
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org" }, replace: true });
  },
});
