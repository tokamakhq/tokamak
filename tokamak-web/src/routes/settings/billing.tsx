import { createFileRoute, Link, redirect } from "@tanstack/react-router";
import { Button, PageHeader } from "@tokamak/ui";
import { BillingTab } from "@/components/billing/billing-tab";
import { ByokBillingSection } from "@/components/providers/byok-surfaces";
import {
  billingCopy,
  isPersonalOrganization,
} from "@/components/billing/billing-account-presenters";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import {
  PlatformPermissions,
  useOrgPermission,
} from "@/stores/platform-rbac-store";

function SettingsBillingRoute() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore(
    (s) => s.activeOrganizationId,
  );
  const activeOrg = resolveActiveOrganization(
    organizations,
    activeOrganizationId,
  );
  const canSeeOrgUsage = useOrgPermission(
    PlatformPermissions.OrgUsageLimits,
    activeOrganizationId,
  );
  const copy = billingCopy(isPersonalOrganization(activeOrg));
  return (
    <div className="min-w-0 space-y-6">
      <PageHeader
        as="h1"
        title="Billing & credits"
        description={`${activeOrg?.name ?? "Loading account"} · ${copy.pageDescription}`}
        actions={
          <Button variant="outline" asChild>
            <Link
              to="/analytics"
              search={{
                scope: canSeeOrgUsage ? "org" : "me",
                ...(activeOrganizationId ? { org: activeOrganizationId } : {}),
              }}
            >
              View usage & spending
            </Link>
          </Button>
        }
      />
      <BillingTab />
      {/* Bring your own key: renders only where the organization has it on. */}
      <ByokBillingSection key={activeOrganizationId ?? 0} />
      <details className="border-t pt-4 text-sm text-muted-foreground">
        <summary className="cursor-pointer">How billing works</summary>
        <div className="mt-3 space-y-2">
          <p>
            Adding prepaid credit funds this account. Any processing fee and tax
            are shown before you pay. Auto top-up is optional.
          </p>
          <p>
            Usage budgets control request admission; they do not add credit.
            Reported usage costs and settled wallet charges can differ while
            requests finish.
          </p>
          <Link
            className="underline underline-offset-2"
            to="/analytics"
            search={{
              scope: canSeeOrgUsage ? "org" : "me",
              ...(activeOrganizationId ? { org: activeOrganizationId } : {}),
            }}
          >
            View usage & spending
          </Link>
          {canSeeOrgUsage && (
            <Link
              className="ml-4 underline underline-offset-2"
              to="/admin/organization/limits"
            >
              Budgets & limits
            </Link>
          )}
        </div>
      </details>
    </div>
  );
}

export const Route = createFileRoute("/settings/billing")({
  validateSearch: (search: Record<string, unknown>) => search,
  beforeLoad: ({ search }) => {
    // Payment return parameters keep priority over an old Spend bookmark.
    if (search.tab === "spend" && !search.deposit && !search.setup) {
      const carried: Record<string, string | number> = { scope: "me" };
      for (const name of [
        "range",
        "start",
        "end",
        "model",
        "provider",
        "key",
        "org",
      ]) {
        const value = search[name];
        if (typeof value === "string" || typeof value === "number")
          carried[name] = value;
      }
      throw redirect({ to: "/analytics", search: carried, replace: true });
    }
  },
  component: SettingsBillingRoute,
});
