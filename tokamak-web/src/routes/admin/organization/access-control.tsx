import { createFileRoute } from "@tanstack/react-router";
import { ComingSoon } from "@/components/admin/coming-soon";

// Access control is designed but not yet reachable from this application: the
// RBAC management UI lives in the separate tokamak-admin console on another
// origin. The org-scoped API (/v1/admin/rbac/*) is available — what is missing
// is the port of that interface into this console.
function OrgAccessControlRoute() {
  return (
    <ComingSoon
      title="Access control"
      description="Roles and permission assignments in this organization."
      detail="Roles and assignments are managed in the separate admin console for now. We are moving the organization-scoped part of it into this page."
    />
  );
}

export const Route = createFileRoute("/admin/organization/access-control")({
  component: OrgAccessControlRoute,
});
