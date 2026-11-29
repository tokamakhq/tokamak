import type { ReactNode } from "react";
import { EmptyState, ErrorBanner } from "@tokamak/analytics";

import { useGuardrailAccess, type GuardrailAccess } from "./guardrail-data";

export type { GuardrailAccess };

/**
 * Guardrail pages render only for an owner or administrator of the active
 * organization whose `guardrails` feature the platform operator switched on;
 * every other state says why. The gateway re-authorizes every call.
 */
export function GuardrailGate({ children }: { children: (access: GuardrailAccess) => ReactNode }) {
  const access = useGuardrailAccess();
  if (access.rbacError) return <ErrorBanner message="Could not load your permissions." onRetry={access.retryRbac} />;
  if (access.featuresError) return <ErrorBanner message="Could not check whether guardrails are on for this organization." onRetry={access.reloadFeatures} />;
  if (!access.ready || !access.orgId) return <p role="status" className="text-sm text-muted-foreground">Checking access…</p>;
  if (!access.isAdmin) return <EmptyState title="Guardrails are managed by administrators" description="This organization's owners and administrators choose which content policies screen its requests." />;
  if (!access.enabled) {
    return (
      <EmptyState
        title="Your platform operator turns guardrails on"
        description="Guardrails screen what your members and keys send to models, and flag, mask, cloak or block PII and secrets. They are off for this organization until a platform administrator switches them on; requests are forwarded unchanged meanwhile."
      />
    );
  }
  return <>{children({ ...access, orgId: access.orgId })}</>;
}
