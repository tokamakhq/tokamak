import { createFileRoute } from "@tanstack/react-router";

import { validateAnalyticsSearch } from "@/components/analytics/analytics-search";
import { InsightsPage } from "@/components/insights/insights-page";
import { AppShell } from "@/components/workspace/app-shell";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

// Insights: the page, its gate and its URL shape are documented in
// components/insights/insights-page.tsx. It lives there so this route file
// exports only `Route` and its component can be code-split; /activities
// (activities.tsx) renders the same page.

export const Route = createFileRoute("/insights")({
  validateSearch: validateAnalyticsSearch,
  component: InsightsRoute,
});

function InsightsRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return (
    <AppShell contentWidth="wide">
      <InsightsPage key={`${userId}:${orgId}`} rawSearch={Route.useSearch()} />
    </AppShell>
  );
}
