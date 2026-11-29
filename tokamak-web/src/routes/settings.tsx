import { createFileRoute, Outlet, redirect } from "@tanstack/react-router";

import { AppShell } from "@/components/workspace/app-shell";
import { legacyMcpConsentForward } from "@/lib/mcp-consent-redirect";
import { useAuth } from "@/stores/auth-store";

// /settings now holds only organization pages that could not move: Billing &
// credits (its URL is the payment providers' return address), the caller's
// Budgets & limits and Workload efficiency with its run reports (linked from
// GitHub check runs). Each is a rail destination of its own under
// Organization. The person's own pages moved to /account and redirect there.
//
// The auth gate is a beforeLoad redirect rather than the old in-component
// effect: an effect renders the page once before bouncing, which flashed
// account settings at signed-out visitors.
function SettingsRoot() {
  return (
    <AppShell>
      <Outlet />
    </AppShell>
  );
}

export const Route = createFileRoute("/settings")({
  beforeLoad: ({ location }) => {
    // An old MCP consent link forwards before the login gate, so a
    // signed-out visitor signs in and returns to the consent page.
    const consent = legacyMcpConsentForward(location.pathname, location.searchStr);
    if (consent) throw redirect({ href: consent, replace: true });
    if (!useAuth.getState().isAuthenticated) {
      if (location.pathname === "/settings/integrations/mcp") {
        try { localStorage.setItem("auth-redirect", location.href); }
        catch { throw redirect({ to: "/login" as const }); }
      }
      throw redirect({ to: "/login" as const });
    }
  },
  component: SettingsRoot,
});
