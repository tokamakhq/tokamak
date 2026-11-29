import type { ReactNode } from "react";
import { EmptyState, ErrorBanner } from "@tokamak/analytics";

import { useCaptureAccess } from "./capture-access";

type Access = ReturnType<typeof useCaptureAccess>;

/**
 * The Insights-side capture pages render only for an organization
 * administrator of an organization whose `data_capture` feature is on; every
 * other state says why, the way Insights does for its own switch.
 */
export function CaptureGate({ children }: { children: (access: Access) => ReactNode }) {
  const access = useCaptureAccess();
  if (access.rbacError) return <ErrorBanner message="Could not load your permissions, so captured data is unavailable until they are." onRetry={access.retryRbac} />;
  if (access.featuresError) return <ErrorBanner message="Could not check whether data capture is on for this organization." onRetry={access.reloadFeatures} />;
  if (!access.ready) return <p role="status" className="text-sm text-muted-foreground">Checking access…</p>;
  if (!access.isAdmin) return <EmptyState title="Captured data is an administrator view" description="Recorded requests and responses are available to this organization's owners and administrators." />;
  if (!access.enabled) return <EmptyState title="Data capture is off for this organization" description="A platform administrator enables it under the organization's features in the platform console; the organization's administrators then choose what is recorded in Settings → Data capture." />;
  return <>{children(access)}</>;
}
