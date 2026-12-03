import type { ReactNode } from "react";
import { PageHeader } from "@tokamak/ui";
import { useBillingAvailability } from "@/stores/deployment-store";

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
