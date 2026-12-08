import {
  createRootRoute,
  Outlet,
  useLocation,
  useRouter,
} from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { Dialog, DialogContent } from "@tokamak/ui";
import { OrganizationSetup, OrganizationWelcome } from "@/components/organization-welcome";
import { bootstrapLogin, bootstrapWarning, hasCompletedBootstrap, isExcludedBootstrap, adoptBootstrap, recallBootstrap, rememberBootstrap } from "@/lib/post-login";
import { LoginForm } from "@/components/form/login";
import { InviteRequestForm } from "@/components/form/invite-request";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { ImpersonationBanner } from "@/components/impersonation-banner";
import { ThemeProvider } from "@/components/themes/theme-provider";
import { Toaster } from "@tokamak/ui";
import {
  URL_PARAM,
  URL_PARAM_VALUE,
} from "@/constants";
import { isAllowedExternalRedirect, previewLogin } from "@/lib/oauth";
import { isPlatformAdminPath } from "@/lib/admin-route-guard";
import { loginReturnTarget } from "@/lib/mcp-consent-redirect";
import { userManagementService } from "@/services/admin-service";
import { getAuthConfig } from "@/services/auth-config-service";
import { Button } from "@tokamak/ui";
import {
  LogOut,
  Shield,
} from "lucide-react";

// Access denied component for unauthorized users
function AccessDenied({ onLogout, onRetry }: { onLogout: () => void; onRetry: () => void }) {
  return (
    <div className="min-h-screen flex items-center justify-center bg-background">
      <div className="text-center max-w-md p-8">
        <div className="rounded-full bg-destructive/10 p-4 w-20 h-20 mx-auto mb-6 flex items-center justify-center">
          <Shield className="w-10 h-10 text-destructive" />
        </div>
        <h1 className="text-2xl font-bold mb-2">Could not load your account</h1>
        <p className="text-muted-foreground mb-6">
          Your session could not be verified. Retry, or sign in again if your session has expired.
        </p>
        <Button onClick={onRetry} className="mr-2">Retry</Button>
        <Button onClick={onLogout} variant="outline" className="gap-2">
          <LogOut className="w-4 h-4" />
          Sign Out
        </Button>
      </div>
    </div>
  );
}

function RootLayout() {
  const location = useLocation();
  const router = useRouter();
  const accessToken = useAuth((state) => state.accessToken);
  const isAuthenticated = useAuth((state) => state.isAuthenticated);
  const user = useAuth((state) => state.user);
  const logout = useAuth((state) => state.logout);
  const loginWithOAuth = useAuth((state) => state.loginWithOAuth);
  const [accessResult, setAccessResult] = useState<{ identity: string; token: string; allowed: boolean } | null>(null);
  const [accessRetry, setAccessRetry] = useState(0);
  const accessIdentity = String(user?.id ?? "");
  const hasAccess = accessResult?.identity === accessIdentity && accessResult.token === accessToken ? accessResult.allowed : null;
  const [authMode, setAuthMode] = useState<"oauth" | "preview_local" | null>(null);
  // Preview bootstrap is a three-state machine, not a boolean, because the
  // login redirect below has to distinguish "still trying" from "gave up".
  // A ref alone could not: it is written synchronously, so the redirect
  // effect in the same pass saw "attempted" and bounced to /login before the
  // session it was waiting for ever arrived.
  const [previewBootstrap, setPreviewBootstrap] = useState<
    "idle" | "pending" | "failed"
  >("idle");
  const previewBootstrapStartedRef = useRef(false);
  const [repairPending, setRepairPending] = useState<string | null>(null);
  const [repairError, setRepairError] = useState<{ token: string; message: string } | null>(null);
  const repairRun = useRef(0);
  // The deployment's sign-in configuration only matters to a signed-out
  // visitor (preview self-login, the login redirect) and to the login modal.
  // A signed-in cold load skips both requests; signing out flips the flag and
  // loads it then. getAuthConfig caches, so re-running is free.
  const needsAuthConfig = !isAuthenticated
    || new URLSearchParams(location.searchStr).get(URL_PARAM.MODAL) === URL_PARAM_VALUE.LOGIN;
  useEffect(() => {
    if (!needsAuthConfig) return;
    let cancelled = false;

    void getAuthConfig()
      .then((cfg) => {
        if (!cancelled) {
          setAuthMode(cfg.auth_mode);
        }
      })
      .catch(() => {
        if (!cancelled) {
          setAuthMode("oauth");
        }
      });

    return () => {
      cancelled = true;
    };
  }, [needsAuthConfig]);

  useEffect(() => {
    if (authMode !== "preview_local") {
      return;
    }
    if (isAuthenticated || previewBootstrapStartedRef.current) {
      return;
    }

    previewBootstrapStartedRef.current = true;
    setPreviewBootstrap("pending");
    void previewLogin()
      .then(async (tokens) => {
        await bootstrapLogin(tokens.access_token, { returnTo: window.location.pathname + window.location.search });
        loginWithOAuth(tokens);
        setPreviewBootstrap("idle");
      })
      .catch(() => {
        previewBootstrapStartedRef.current = false;
        setPreviewBootstrap("failed");
      });
  }, [authMode, isAuthenticated, loginWithOAuth]);

  // RiCheckLine if path requires authentication
  const isProtectedPath = (path: string) => {
    if (path === "/login") {
      return false;
    }

    // Public paths that don't require any authentication
    const publicPrefixes = ["/auth", "/docs"];
    if (publicPrefixes.some((prefix) => path.startsWith(prefix))) {
      return false;
    }

    // The homepage renders its own LandingPage for unauthenticated visitors
    // (and the app home for signed-in users), so "/" is public — it must not
    // bounce visitors to /login.
    if (path === "/") {
      return false;
    }

    const protectedPrefixes = [
      "/account",
      "/analytics",
      "/agents",
      "/dashboard",
      "/admin",
      "/cli",
      "/invites",
      "/leaderboard",
      // The MCP consent page (/mcp/authorize): a signed-out visitor signs in
      // and returns with the OAuth query intact.
      "/mcp",
      "/people",
      "/settings",
      "/usage",
      "/organizations",
    ];

    return protectedPrefixes.some((prefix) => path.startsWith(prefix));
  };

  // Which paths render an org-scoped surface that assumes an active
  // organization exists. This deliberately diverges from isProtectedPath at
  // "/": the homepage is PUBLIC for the login guard (unauthenticated visitors
  // get the marketing landing page and must not be bounced to /login), but for
  // an authenticated user it renders the org-scoped customer home. A brand-new
  // account with zero organizations (e.g. straight after "Continue with
  // Google", which defaults its post-auth redirect to "/") must therefore
  // still be routed to onboarding rather than stranded on an infinite
  // "Loading your workspace…".
  const requiresActiveOrganization = (path: string) => {
    if (path === "/") {
      return true;
    }
    return isProtectedPath(path);
  };

  const redirectToLogin = () => {
    const redirectUrl = loginReturnTarget(window.location.href);
    const params = new URLSearchParams();
    params.set(URL_PARAM.REDIRECT, redirectUrl);
    router.navigate({ to: `/login?${params.toString()}` });
  };

  // A successful server identity read admits the customer shell. Employer
  // email domains and the retired invited_users role are not tenant authority;
  // every org/team action remains authorized at its own backend boundary.
  useEffect(() => {
    if (!isAuthenticated || !accessToken || !accessIdentity) return;
    let cancelled = false;
    void userManagementService.getMe().then(() => {
      if (!cancelled) setAccessResult({ identity: accessIdentity, token: accessToken, allowed: true });
    }).catch(() => {
      if (!cancelled) setAccessResult({ identity: accessIdentity, token: accessToken, allowed: false });
    });
    return () => { cancelled = true; };
  }, [isAuthenticated, accessIdentity, accessToken, accessRetry]);

  // Redirect unauthenticated users to login for protected pages
  useEffect(() => {
    if (!isProtectedPath(location.pathname)) {
      return;
    }

    if (authMode === null) {
      return;
    }

    if (!isAuthenticated) {
      // Preview deployments mint the session themselves. Falling through to
      // /login while that is still in flight would race it — and win, since
      // the bootstrap needs a round trip. Only give up once it has actually
      // failed.
      if (authMode === "preview_local" && previewBootstrap !== "failed") {
        return;
      }
      redirectToLogin();
    }
  }, [authMode, isAuthenticated, location.pathname, previewBootstrap]);

  const organizations = useOrganizationStore((state) => state.organizations);
  const organizationsLoaded = useOrganizationStore(
    (state) => state.organizationsLoaded,
  );
  const organizationsError = useOrganizationStore((state) => state.lastError);
  const fetchOrganizations = useOrganizationStore(
    (state) => state.fetchOrganizations,
  );

  useEffect(() => {
    if (!isAuthenticated || hasAccess !== true || !accessToken) return;
    const controller = new AbortController();
    const run = ++repairRun.current;
    const unsubscribe = useAuth.subscribe((state) => {
      if (!state.isAuthenticated || state.accessToken !== accessToken || String(state.user?.id ?? "") !== accessIdentity) controller.abort();
    });
    const current = () => !controller.signal.aborted
      && useAuth.getState().accessToken === accessToken
      && String(useAuth.getState().user?.id ?? "") === accessIdentity;
    setRepairPending(accessToken);
    setRepairError(null);
    void (async () => {
      await fetchOrganizations(false, controller.signal);
      if (!current()) return;
      const organizationState = useOrganizationStore.getState();
      // A bootstrap this identity finished within the memory window (another
      // tab, the previous load, the token this one refreshed) stands in for
      // running it again, as long as the memberships it left are still there
      // or its answer was "not eligible". Zero organizations otherwise, a
      // failed read or an explicit retry still run the full sequence, so a
      // brand-new account is provisioned exactly as before.
      if (accessRetry === 0 && !hasCompletedBootstrap(accessToken) && organizationState.organizationsLoaded) {
        const recalled = recallBootstrap(accessIdentity);
        if (recalled && (organizationState.organizations.length > 0 || recalled.excluded)) adoptBootstrap(accessToken, recalled);
      }
      if (hasCompletedBootstrap(accessToken) && accessRetry === 0) {
        // When the sign-in flow ran it for this token, keep that for later loads.
        rememberBootstrap(accessIdentity, accessToken);
        const warning = bootstrapWarning(accessToken);
        if (warning) setRepairError({ token: accessToken, message: warning });
        return;
      }
      const result = await bootstrapLogin(accessToken, {
        signal: controller.signal,
        returnTo: window.location.pathname + window.location.search,
        previousOrganizationId: organizationState.organizationsLoaded ? organizationState.activeOrganizationId : undefined,
        // The list fetched just above is the "before" state; re-reading it
        // first would only repeat the same request.
        ...(organizationState.organizationsLoaded && organizationState.lastError === null
          ? { knownOrganizations: organizationState.organizations, workspaceOnly: organizationState.workspaceOnly }
          : {}),
      });
      if (!current()) return;
      rememberBootstrap(accessIdentity, accessToken);
      setRepairError(result.warning ? { token: accessToken, message: result.warning } : null);
      if (result.activeOrganizationChanged) window.location.reload();
      else if (result.organizations) useOrganizationStore.getState().adoptOrganizations(result.organizations);
      else await fetchOrganizations(true, controller.signal);
    })().catch((error: unknown) => {
      if (current()) setRepairError({ token: accessToken, message: error instanceof Error ? error.message : "Account setup is unavailable." });
    }).finally(() => {
      if (current() && repairRun.current === run) setRepairPending(null);
    });
    return () => { unsubscribe(); controller.abort(); };
  }, [isAuthenticated, hasAccess, fetchOrganizations, accessToken, accessIdentity, accessRetry]);

  const setupBypass = isPlatformAdminPath(location.pathname)
    || location.pathname.startsWith("/invites/")
    || location.pathname === "/organizations/create";
  const needsSetup = isAuthenticated && hasAccess === true && (organizationsLoaded || organizationsError !== null)
    && organizations.length === 0 && !setupBypass && requiresActiveOrganization(location.pathname);

  // RiCheckLine if modals should be shown via search params
  const searchParams = new URLSearchParams(location.searchStr);
  const isLoginRoute = location.pathname === "/login";
  const suppressLoginModal = authMode === "preview_local";

  const isLoginModal = !suppressLoginModal && (
    !isLoginRoute && searchParams.get(URL_PARAM.MODAL) === URL_PARAM_VALUE.LOGIN
  );
  const isInviteRequestModal =
    searchParams.get(URL_PARAM.MODAL) === URL_PARAM_VALUE.INVITE_REQUEST;
  const handleCloseModal = (redirectUrl?: string) => {
    // Case 1: External redirect (e.g., http://localhost:29999 from install script)
    if (redirectUrl && isAllowedExternalRedirect(redirectUrl)) {
      const bearerToken = `Bearer ${accessToken}`;
      const encodedToken = btoa(bearerToken);
      const target = new URL(redirectUrl);
      target.searchParams.set("token", encodedToken);
      window.location.href = target.toString();
      return;
    }

    // Case 2: Internal redirect path (e.g., /dashboard)
    if (redirectUrl && redirectUrl.startsWith("/")) {
      router.navigate({ to: redirectUrl });
      return;
    }

    // Case 3: Modal login (/?modal=login) - close modal and go to homepage
    // Or /login route without redirect - go to homepage
    if (location.pathname === "/login") {
      router.navigate({ to: "/" });
      return;
    }

    // Case 4: Modal was opened on another page - just close modal, stay on current page
    const url = new URL(window.location.href);
    url.searchParams.delete(URL_PARAM.MODAL);
    url.searchParams.delete(URL_PARAM.REDIRECT);
    router.navigate({ to: url.pathname + url.search });
  };

  // Handle logout
  const handleLogout = async () => {
    await logout();
    router.navigate({ to: "/" });
  };

  // Show access denied if user is authenticated but doesn't have access
  const showAccessDenied = isAuthenticated && hasAccess === false;
  const retryAccountSetup = () => {
    setRepairError(null);
    setAccessRetry((value) => value + 1);
  };

  return (
    <ThemeProvider forcedTheme={location.pathname === "/" && !isAuthenticated ? "light" : undefined}>
        {/* Impersonation Banner */}
        <ImpersonationBanner />
        {hasAccess === true && repairError?.token === accessToken && <div role="alert" className="flex flex-wrap items-center gap-3 border-b p-4">
          <span>{repairError.message}</span>
          {!needsSetup && <Button variant="outline" onClick={retryAccountSetup} disabled={repairPending === accessToken}>Retry account setup</Button>}
        </div>}

        {/* Show access denied screen if user doesn't have access */}
        {showAccessDenied ? (
          <AccessDenied onLogout={handleLogout} onRetry={() => setAccessRetry((n) => n + 1)} />
        ) : (
          /* Main content - always rendered */
          <div data-testid="root-main-content">
            {needsSetup ? <OrganizationSetup key={accessIdentity} initialPending={repairPending === accessToken} excluded={accessToken !== null && isExcludedBootstrap(accessToken)} onRetry={retryAccountSetup} /> : <Outlet />}
          </div>
        )}

        {isAuthenticated && hasAccess === true && !setupBypass && !location.pathname.startsWith("/auth") && location.pathname !== "/login" && <OrganizationWelcome key={accessIdentity} />}

        {/* Login Modal */}
        <Dialog
          open={isLoginModal}
          onOpenChange={(open: boolean) => !open && handleCloseModal()}
        >
          <DialogContent>
            <LoginForm onSuccess={handleCloseModal} />
          </DialogContent>
        </Dialog>

        {/* Invite Request Modal */}
        <Dialog
          open={isInviteRequestModal}
          onOpenChange={(open: boolean) => !open && handleCloseModal()}
        >
          <DialogContent>
            <InviteRequestForm onSuccess={handleCloseModal} />
          </DialogContent>
        </Dialog>

        {/* Toast Notifications */}
        <Toaster richColors position="top-center" />
    </ThemeProvider>
  );
}

export const Route = createRootRoute({
  component: RootLayout,
});
