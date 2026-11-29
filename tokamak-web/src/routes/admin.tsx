import { createFileRoute, Outlet } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { requireCustomerRouteBeforeLoad } from "@/lib/admin-route-guard";

// Parent layout route for /admin/*, which is exactly one area: the
// Organization surface, scoped to the caller's active organization.
//
// Platform administration is not here. It lives in its own console
// (tokamak-admin) since the Platform -> Organization wall made platform
// standing insufficient for org-scoped work.
//
// The frame is the shared AppShell — the same rail, navbar and palette every
// signed-in route renders — so crossing between /admin and /settings keeps the
// sidebar state and the page chrome.
function AdminRoot() {
  return (
    <AppShell>
      <Outlet />
    </AppShell>
  );
}

export const Route = createFileRoute("/admin")({
  beforeLoad: requireCustomerRouteBeforeLoad,
  component: AdminRoot,
});
