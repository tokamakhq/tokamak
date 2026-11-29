import { createFileRoute, redirect } from "@tanstack/react-router";

// Renamed to /settings in the final console design.
export const Route = createFileRoute("/admin/organization/general")({
  beforeLoad: () => {
    throw redirect({ to: "/admin/organization/settings", replace: true });
  },
});
