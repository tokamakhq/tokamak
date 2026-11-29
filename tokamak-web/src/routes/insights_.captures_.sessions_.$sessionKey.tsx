import { useCallback } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { CaptureSessionPage } from "@/components/capture/capture-session-page";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// /insights/captures/sessions/<session key>[?record=<execution id>] — one
// captured session: tiles, trajectory, labels; a step opens the record drawer.
export const Route = createFileRoute("/insights_/captures_/sessions_/$sessionKey")({
  validateSearch: (search: Record<string, unknown>): { record?: string } => (typeof search.record === "string" && search.record ? { record: search.record } : {}),
  component: CaptureSessionRoute,
});

function CaptureSessionRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const { sessionKey } = Route.useParams();
  const { record } = Route.useSearch();
  const navigate = useNavigate();
  const onRecord = useCallback(
    (id: string | undefined) => void navigate({ to: "/insights/captures/sessions/$sessionKey", params: { sessionKey }, search: id ? { record: id } : {}, replace: true }),
    [navigate, sessionKey],
  );
  return (
    <AppShell contentWidth="wide">
      <CaptureSessionPage key={`${userId}:${orgId}`} sessionKey={sessionKey} record={record} onRecord={onRecord} />
    </AppShell>
  );
}
