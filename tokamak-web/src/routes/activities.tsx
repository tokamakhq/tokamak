import { createFileRoute } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { validateAnalyticsSearch } from "@/components/analytics/analytics-search";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { InsightsPage } from "@/components/insights/insights-page";

// Activities: the Insights sessions list on its own page — every coding
// session in range, newest activity first, each opening in the side panel.
// Same gate (org.usage_limits.manage + the organization's `insights`
// feature), same scopes and URL shape as /insights; see components/insights/insights-page.tsx.
export const Route = createFileRoute("/activities")({
  validateSearch: validateAnalyticsSearch,
  component: ActivitiesRoute,
});

function ActivitiesRoute() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return (
    <AppShell contentWidth="wide">
      <InsightsPage key={`${userId}:${orgId}`} rawSearch={Route.useSearch()} view="activities" />
    </AppShell>
  );
}
