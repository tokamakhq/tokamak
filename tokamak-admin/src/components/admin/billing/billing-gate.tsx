import type { ReactNode } from "react";
import { Button, PageHeader } from "@tokamak/ui";
import { useBillingAvailability, useBillingProbeFailed, useDeploymentStore } from "@/stores/deployment-store";

// The deployment decides before any Billing page mounts: on a deployment
// without the billing service (Tokamak Lite, `billing_enabled: false`) no
// page here may call the billing ops relay, so each one renders only once the
// server has said billing exists.

export function BillingNotAvailable() {
  return (
    <div className="space-y-4" data-testid="billing-not-available">
      <PageHeader
        title="Billing is not available"
        description="This deployment does not include the billing service, so there are no wallets, deposits, refunds or fee schedules to operate. Usage is still metered and priced; see Usage analytics."
      />
    </div>
  );
}

export function BillingGate({ children }: { children: ReactNode }) {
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
  return <>{children}</>;
}

/** Wraps a Billing route's page in the deployment gate. */
export function withBillingGate(Page: () => ReactNode): () => ReactNode {
  function GatedBillingPage() {
    return (
      <BillingGate>
        <Page />
      </BillingGate>
    );
  }
  return GatedBillingPage;
}
