import { createFileRoute } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { CaptureExportsPage } from "@/components/capture/capture-exports-page";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// /insights/captures/exports — the organization's training-dataset export
// jobs and their files (org.admin, `data_capture` on).
export const Route = createFileRoute("/insights_/captures_/exports")({
  component: CaptureExportsRoute,
});

function CaptureExportsRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return (
    <AppShell contentWidth="wide">
      <CaptureExportsPage key={`${userId}:${orgId}`} />
    </AppShell>
  );
}
