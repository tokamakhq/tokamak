import { createFileRoute, Outlet } from "@tanstack/react-router";
import { requireCustomerRouteBeforeLoad } from "@/lib/admin-route-guard";

// Layout route for /admin/organization/* (the Organization Admin area). The
// /admin shell renders the OrganizationAdminLayout sidebar for these paths, so
// this route only carries the org guard and an Outlet for its children.
export const Route = createFileRoute("/admin/organization")({
  beforeLoad: requireCustomerRouteBeforeLoad,
  component: () => <Outlet />,
});
