import { createFileRoute } from "@tanstack/react-router";
import { BudgetDetailPage } from "@/components/admin/usage-limits/budget-detail";
import { requireOrgPermissionBeforeLoad } from "@/lib/admin-route-guard";
import { PlatformPermissions } from "@/stores/platform-rbac-store";

// /admin/organization/limits/$policyId — one budget: its current period, spend
// by member and model, and its alert log. The trailing underscore keeps it a
// sibling of the budgets list rather than a child rendered inside it.
export const Route = createFileRoute("/admin/organization/limits_/$policyId")({
  // The same permission as the budgets list: this page shows per-member spend.
  beforeLoad: ({ location }) => requireOrgPermissionBeforeLoad(PlatformPermissions.OrgUsageLimits, location),
  component: BudgetDetailRoute,
});

function BudgetDetailRoute() {
  const { policyId } = Route.useParams();
  return <BudgetDetailPage policyId={Number(policyId)} />;
}
