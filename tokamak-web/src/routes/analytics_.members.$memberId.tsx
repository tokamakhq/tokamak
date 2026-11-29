import { createFileRoute, redirect } from "@tanstack/react-router";
import { AnalyticsPage } from "@/components/analytics/analytics-page";
import { validateAnalyticsSearch } from "@/components/analytics/analytics-search";
import { AppShell } from "@/components/workspace/app-shell";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

function MemberUsageRoute() {
  const { memberId } = Route.useParams();
  const search = Route.useSearch();
  const userId = useAuth((state) => state.user?.id);
  const orgId = useOrganizationStore((state) => state.activeOrganizationId);
  return <AppShell contentWidth="wide"><AnalyticsPage key={`${userId}:${orgId}:${memberId}`} rawSearch={search} memberId={memberId} /></AppShell>;
}

export const Route = createFileRoute("/analytics_/members/$memberId")({
  validateSearch: validateAnalyticsSearch,
  beforeLoad: () => { if (!useAuth.getState().isAuthenticated) throw redirect({ to: "/login" }); },
  component: MemberUsageRoute,
});
