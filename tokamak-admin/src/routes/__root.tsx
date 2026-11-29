import { createRootRoute, Outlet, useRouterState } from "@tanstack/react-router";
import { ThemeProvider, Toaster } from "@tokamak/ui";

import { AdminShell } from "@/components/admin-shell";
import { SignInGate } from "@/components/sign-in-gate";
import { ImpersonationBanner } from "@/components/impersonation-banner";
import { ROUTE } from "@/constants";

// The console renders nothing until SignInGate has an authenticated principal
// who holds platform-admin standing. There is no anonymous shell and no
// partially-rendered admin UI: a caller who is not a platform administrator
// never sees an administrative surface at all.
function RootLayout() {
  const isOAuthCallback = useRouterState({
    select: (s) => s.location.pathname === ROUTE.AUTH_CALLBACK,
  });

  // The one exception to the rule above, and it is not a weakening of it: the
  // OAuth callback is by definition pre-authentication — it is the request
  // that establishes the session. Rendering it inside the gate would deadlock,
  // because the gate would show a Sign in button on the very page whose job is
  // to finish signing in, and the code would expire unredeemed. The callback
  // renders no admin surface and grants no standing; it only stores tokens,
  // after which the gate below runs its admin check as normal.
  if (isOAuthCallback) {
    return (
      <ThemeProvider storageKey="tokamak-admin-theme">
        <Outlet />
      </ThemeProvider>
    );
  }

  // The theme provider wraps the gate too: the sign-in screen is the first
  // thing an operator sees and must follow their OS theme like the rest.
  return (
    <ThemeProvider storageKey="tokamak-admin-theme">
      <SignInGate>
        <ImpersonationBanner />
        <AdminShell>
          <Outlet />
        </AdminShell>
        <Toaster richColors position="top-center" />
      </SignInGate>
    </ThemeProvider>
  );
}

export const Route = createRootRoute({
  component: RootLayout,
});
