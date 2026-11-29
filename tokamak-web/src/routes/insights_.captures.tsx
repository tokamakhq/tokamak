import { useCallback, useMemo } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { CapturesPage } from "@/components/capture/captures-page";
import { searchAsStrings, tidySearch, validateSearchRecord, type SearchRecord } from "@/lib/search-record";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// /insights/captures — Insights → Captured data: every recorded request of the
// active organization (org.admin, `data_capture` on). Filters and the open
// record live in the URL; see components/capture/captures-page.tsx.
export const Route = createFileRoute("/insights_/captures")({
  validateSearch: (search: Record<string, unknown>): SearchRecord => validateSearchRecord(search),
  component: CapturesRoute,
});

function CapturesRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const raw = Route.useSearch();
  const search = useMemo(() => searchAsStrings(raw), [raw]);
  const navigate = useNavigate();
  const onSearch = useCallback(
    (patch: Record<string, string | undefined>) => {
      const merged: Record<string, string> = {};
      for (const [k, v] of Object.entries({ ...search, ...patch })) if (v !== undefined && v !== "") merged[k] = v;
      // Record ids and tag lists stay strings; tidySearch only numbers digit-only values.
      void navigate({ to: "/insights/captures", search: tidySearch(merged), replace: true });
    },
    [navigate, search],
  );
  return (
    <AppShell contentWidth="wide">
      <CapturesPage key={`${userId}:${orgId}`} search={search} onSearch={onSearch} />
    </AppShell>
  );
}
