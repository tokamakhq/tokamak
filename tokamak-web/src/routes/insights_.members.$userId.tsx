import { createFileRoute } from "@tanstack/react-router";
import { InsightsMemberPage } from "@/components/insights/insights-member-page";
import { validateAnalyticsSearch } from "@/components/analytics/analytics-search";

// /insights/members/$userId — one member's Insights: their sessions, what they
// worked on (summaries, when the organization opted in), their rhythm.
// Administrator view, through the org-admin surface pinned to the member.
export const Route = createFileRoute("/insights_/members/$userId")({
  validateSearch: validateAnalyticsSearch,
  component: InsightsMemberPage,
});
