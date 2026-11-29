import { useCallback, useLayoutEffect, useMemo } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";
import {
  AnalyticsWorkspace,
  type AnalyticsViewState,
  invalidateAnalytics,
  parseViewState,
  serializeViewState,
} from "@tokamak/analytics";

import { platformAnalyticsSource } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";

// Platform usage analytics: the shared @tokamak/analytics workspace at the
// platform level. Every control lives in the URL so a drilled-in view (one
// organization, one model, a member) is a link an operator can hand over.
//
// Replaces the AdminUsage overview (preset buttons, two summary cards, the
// by-organization table, three trend charts and the statistics strip): the
// same figures are here as the KPI tiles, the split-by-organization series and
// the Organizations breakdown, plus the reliability figures the old page never
// had. It stops at cross-organization aggregates — no member list, no raw
// requests — because that is where the Platform -> Organization wall stops
// platform standing; the legacy internal-email /v1/usage/* surface stays
// registered for the CLI while this page reads the RBAC-gated
// /v1/admin/analytics family.

// Numbers stay numbers so the router writes `org=1` rather than the
// JSON-quoted `org=%221%22` it uses to preserve a string's type; the view
// state parser accepts both.
type AnalyticsSearch = Record<string, string | number>;

function validateSearch(search: Record<string, unknown>): AnalyticsSearch {
  const out: AnalyticsSearch = {};
  for (const [k, v] of Object.entries(search)) {
    if (typeof v === "string" && v.trim() !== "") out[k] = v;
    else if (typeof v === "number" && Number.isFinite(v)) out[k] = v;
  }
  return out;
}

function PlatformAnalyticsPage() {
  const search = Route.useSearch();
  const navigate = useNavigate({ from: "/usage" });
  const state = useMemo(() => parseViewState(search), [search]);
  const userId = useAuth((s) => s.user?.id ?? "anonymous");
  const source = useMemo(() => platformAnalyticsSource({ userId }), [userId]);
  // A different principal on the same SPA (sign-out, sign-in) must not see
  // the previous operator's cached answers.
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [userId]);

  const onStateChange = useCallback(
    (patch: Partial<AnalyticsViewState>) => {
      const next: AnalyticsViewState = { ...state, ...patch, filters: patch.filters ?? state.filters };
      const search: AnalyticsSearch = {};
      for (const [k, v] of Object.entries(serializeViewState(next))) search[k] = /^\d+$/.test(v) ? Number(v) : v;
      void navigate({ to: "/usage", search, replace: true });
    },
    [state, navigate],
  );

  return (
    <div className="space-y-6">
      <PageHeader
        title="Usage analytics"
        description="Requests, tokens, spend, latency and outcomes across every organization. Drill into an organization, a model or a member from any breakdown."
      />
      <AnalyticsWorkspace source={source} state={state} onStateChange={onStateChange} />
    </div>
  );
}

export const Route = createFileRoute("/usage")({
  validateSearch,
  component: PlatformAnalyticsPage,
});
