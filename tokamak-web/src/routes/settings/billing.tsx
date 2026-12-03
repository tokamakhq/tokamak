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
import { useBillingAvailability, useBillingProbeFailed, useDeploymentStore } from "@/stores/deployment-store";

/**
 * The deployment decides first: on a deployment without the billing service
 * (Tokamak Lite) nothing here may request `/v1/billing/*`, so the billing
 * page mounts only once the server has said billing exists.
 */
function SettingsBillingRoute() {
  const billing = useBillingAvailability();
  const probeFailed = useBillingProbeFailed();
  const retry = useDeploymentStore((s) => s.loadCapabilities);
  if (billing === null && probeFailed) {
    // The deployment could not be asked whether it has billing: keep the
    // billing page unmounted (no billing request) and offer a retry.
    return (
      <div role="alert" className="space-y-2 text-sm" data-testid="billing-probe-failed">
        <p className="text-muted-foreground">
          Could not confirm whether this deployment includes billing. Retrying shortly.
        </p>
        <Button type="button" variant="outline" size="sm" onClick={() => void retry()}>
          Retry now
        </Button>
      </div>
    );
  }
  if (billing === null) {
    return (
      <p role="status" className="text-sm text-muted-foreground">
        Loading…
      </p>
    );
  }
  if (!billing) return <BillingNotAvailable />;
  return <SettingsBillingPage />;
}

/** Shown where the deployment has no billing: usage is still metered and priced. */
function BillingNotAvailable() {
  const activeOrganizationId = useOrganizationStore(
    (s) => s.activeOrganizationId,
  );
  const canSeeOrgUsage = useOrgPermission(
    PlatformPermissions.OrgUsageLimits,
    activeOrganizationId,
  );
  return (
    <div className="min-w-0 space-y-6" data-testid="billing-not-available">
      <PageHeader
        as="h1"
        title="Billing is not available"
        description="This deployment does not include billing. Usage is still metered, and its cost is shown in Analytics."
        actions={
          <Button variant="outline" asChild>
            <Link
              to="/analytics"
              search={{
                scope: canSeeOrgUsage ? "org" : "me",
                ...(activeOrganizationId ? { org: activeOrganizationId } : {}),
              }}
            >
              View usage & cost
            </Link>
          </Button>
        }
      />
    </div>
  );
}

function SettingsBillingPage() {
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
