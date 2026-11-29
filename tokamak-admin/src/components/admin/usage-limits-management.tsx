import { useMemo } from "react";
import { platformUsageLimitService } from "@/services/usage-limits-service";
import { UsageLimitsWorkspace } from "./usage-limits/usage-limits-workspace";
import { platformScopeTargetLoader } from "./usage-limits/shared";

// Platform-admin usage-limit management (/admin/platform/usage-limits).
// The shared workspace + per-surface service/loader live under
// ./usage-limits/; this file keeps the original import path for the route.

export function UsageLimitsManagement() {
  // No caller organization to seed the scope picker with: a platform operator
  // has no active org in this console, and under the Platform -> Organization
  // wall would have no standing in it anyway. Every organization is chosen
  // explicitly from the picker.
  const loadScopeTargets = useMemo(() => platformScopeTargetLoader(undefined), []);

  return (
    <UsageLimitsWorkspace
      title="Usage Limits"
      description="Five-hour windows across platform, org, and user scopes — child limits are clamped by their parents"
      service={platformUsageLimitService}
      loadScopeTargets={loadScopeTargets}
    />
  );
}
