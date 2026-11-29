import { createFileRoute, redirect } from "@tanstack/react-router";

// The cross-org platform usage pages are gone from this application. They
// answered "across every organization", which is the Platform side of the
// Platform -> Organization wall, and the same AdminUsage view already ships in
// the tokamak-admin console at its own origin.
//
// What is left here is per-organization only: Activity, scoped to the caller's
// active org. The per-provider breakdown those pages had is now rendered by
// ScopedUsageDashboard, so nothing an org admin could see was lost.

export const Route = createFileRoute("/leaderboard/")({
  // Same destination as /usage/leaderboard: the ranked members tab, not the
  // overview, so an old leaderboard bookmark still lands on a leaderboard.
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org", tab: "leaderboard", metric: "cost", sort: "cost", by: "user" }, replace: true });
  },
});
