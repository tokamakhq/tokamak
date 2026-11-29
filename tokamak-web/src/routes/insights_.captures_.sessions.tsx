import { useCallback, useMemo } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { CaptureSessionsPage } from "@/components/capture/capture-sessions-page";
import { searchAsStrings, tidySearch, validateSearchRecord, type SearchRecord } from "@/lib/search-record";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// /insights/captures/sessions — captured requests grouped into sessions, with
// their labels (org.admin, `data_capture` on). A sibling file of
// insights_.captures.tsx because that route is a page, not a layout.
export const Route = createFileRoute("/insights_/captures_/sessions")({
  validateSearch: (search: Record<string, unknown>): SearchRecord => validateSearchRecord(search),
  component: CaptureSessionsRoute,
});

function CaptureSessionsRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const raw = Route.useSearch();
  const search = useMemo(() => searchAsStrings(raw), [raw]);
  const navigate = useNavigate();
  const onSearch = useCallback(
    (patch: Record<string, string | undefined>) => {
      const merged: Record<string, string> = {};
      for (const [k, v] of Object.entries({ ...search, ...patch })) if (v !== undefined && v !== "") merged[k] = v;
      void navigate({ to: "/insights/captures/sessions", search: tidySearch(merged), replace: true });
    },
    [navigate, search],
  );
  return (
    <AppShell contentWidth="wide">
      <CaptureSessionsPage key={`${userId}:${orgId}`} search={search} onSearch={onSearch} />
    </AppShell>
  );
}
