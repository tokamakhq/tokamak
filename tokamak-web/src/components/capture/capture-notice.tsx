import { useEffect } from "react";
import { Link } from "@tanstack/react-router";
import { DatabaseZap } from "lucide-react";

import { CAPTURED_DATA_HREF } from "@/components/workspace/nav-model";
import { ORG_FEATURE_DATA_CAPTURE, orgFeatureOn, useOrgFeatures, useOrgFeaturesStore } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";

// Account → Preferences: the member-facing notice that the active
// organization records what is sent through Tokamak. Every member sees it
// (no permission needed; /v1/me/org-features is the member's own read), the
// same notice `tokamak launch` prints. No silent capture.
export function CaptureNotice() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const features = useOrgFeatures(org?.id);
  const load = useOrgFeaturesStore((s) => s.load);
  useEffect(() => {
    if (org?.id) void load(org.id);
  }, [org?.id, load]);
  if (!orgFeatureOn(features.features, ORG_FEATURE_DATA_CAPTURE)) return null;
  return (
    <section className="rounded-xl border border-warning/30 bg-warning/5 p-4" aria-label="Data capture notice" data-testid="capture-notice">
      <h2 className="flex items-center gap-2 text-base font-semibold">
        <DatabaseZap className="size-4 text-warning" aria-hidden />
        Data capture
      </h2>
      <p className="mt-1 text-sm text-muted-foreground">
        {org?.name ?? "This organization"} records requests and responses sent through Tokamak, including prompts, tool calls and model answers, for search and training by its administrators. You can opt out of a launch with <code className="font-mono text-foreground">tokamak launch --no-capture</code> (if your organization allows it) or keep only metadata with <code className="font-mono text-foreground">--capture=metadata</code>.
      </p>
      <p className="mt-2 text-sm">
        <Link to={CAPTURED_DATA_HREF} className="font-medium text-primary hover:underline">See what was recorded from your requests →</Link>
      </p>
    </section>
  );
}
