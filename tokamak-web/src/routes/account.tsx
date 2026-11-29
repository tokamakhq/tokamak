import { createFileRoute, Outlet, redirect } from "@tanstack/react-router";

import { AccountNav } from "@/components/account/account-nav";
import { AppShell } from "@/components/workspace/app-shell";
import { useAuth } from "@/stores/auth-store";

// The Account area: the signed-in person's own pages — profile, API keys,
// preferences — opened from the account menu at the foot of the rail. None of
// them belongs to the active organization, which is why they are not under
// the rail's Organization group and their breadcrumb starts at Account.
function AccountRoot() {
  return (
    <AppShell>
      <div className="space-y-6">
        <AccountNav />
        <Outlet />
      </div>
    </AppShell>
  );
}

export const Route = createFileRoute("/account")({
  beforeLoad: () => {
    if (!useAuth.getState().isAuthenticated) {
      throw redirect({ to: "/login" as const });
    }
  },
  component: AccountRoot,
});
