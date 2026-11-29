import { createFileRoute, redirect } from "@tanstack/react-router";

import { AnalyticsPage } from "@/components/analytics/analytics-page";
import { validateAnalyticsSearch } from "@/components/analytics/analytics-search";
import { AppShell } from "@/components/workspace/app-shell";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// The page lives in components/analytics/analytics-page.tsx so this route file
// exports only `Route` and its component can be code-split; the members route
// (analytics_.members.$memberId.tsx) renders the same page.

function AnalyticsRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return (
    <AppShell contentWidth="wide">
      <AnalyticsPage key={`${userId}:${orgId}`} rawSearch={Route.useSearch()} />
    </AppShell>
  );
}

export const Route = createFileRoute("/analytics")({
  validateSearch: validateAnalyticsSearch,
  beforeLoad: () => {
    if (!useAuth.getState().isAuthenticated) {
      throw redirect({ to: "/login" as const });
    }
  },
  component: AnalyticsRoute,
});
