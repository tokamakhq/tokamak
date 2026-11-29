import { createFileRoute, Outlet } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { requirePeopleBeforeLoad } from "@/lib/admin-route-guard";

// People — teams first, then members and (for administrators) invitations.
// The directory is member-readable (org.members.view); usage columns and
// administration are gated inside the page against the active organization.
function PeopleRoot() {
  return (
    <AppShell contentWidth="wide">
      <Outlet />
    </AppShell>
  );
}

export const Route = createFileRoute("/people")({
  beforeLoad: requirePeopleBeforeLoad,
  component: PeopleRoot,
});
