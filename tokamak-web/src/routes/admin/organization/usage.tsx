import { createFileRoute, redirect } from "@tanstack/react-router";

// Renamed three times: /usage -> /analytics -> /activity -> the Analytics
// page. Kept so the oldest bookmarks still land.
export const Route = createFileRoute("/admin/organization/usage")({
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org" }, replace: true });
  },
});
