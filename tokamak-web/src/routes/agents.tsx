import { createFileRoute, Outlet, redirect } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { useAuth } from "@/stores/auth-store";

// Agents — the organization's own agents (service accounts) and,
// on a second tab, usage grouped by the agent each person assigned to a
// personal key. Every signed-in member may open it; creating and changing
// agents needs org.agents.manage and figures need usage authority, both
// decided inside the page against the active organization.
function AgentsRoot() {
  return (
    <AppShell contentWidth="wide">
      <Outlet />
    </AppShell>
  );
}

export const Route = createFileRoute("/agents")({
  beforeLoad: () => {
    if (!useAuth.getState().isAuthenticated) {
      throw redirect({ to: "/login" as const });
    }
  },
  component: AgentsRoot,
});
