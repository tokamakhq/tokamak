import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useEffect, useMemo, useRef, useState } from "react";
import { useAuth } from "@/stores/auth-store";
import { URL_PARAM, URL_PARAM_VALUE, ROUTE } from "@/constants";
import { buildIdpAuthUrl, isAllowedExternalRedirect } from "@/lib/oauth";
import { getAuthConfig, loginMethodsOf, type LoginMethod } from "@/services/auth-config-service";
import { soleIdentityProvider } from "@/hooks/use-login-methods";
import { LoginForm } from "@/components/form/login";

export const Route = createFileRoute("/login")({
  component: LoginRoute,
});

function LoginRoute() {
  const navigate = useNavigate();
  const isAuthenticated = useAuth((state) => state.isAuthenticated);
  const accessToken = useAuth((state) => state.accessToken);
  // Prevents double OAuth redirect in React Strict Mode (effect fires twice in dev)
  const hasInitiatedOAuthRef = useRef(false);
  // null = not resolved yet. The IdP redirect below must not fire until this
  // is known: getAuthConfig() is async, so an "is it preview?" boolean alone
  // still reads false on the first render and loses the race it was meant to
  // prevent.
  const [authMode, setAuthMode] = useState<string | null>(null);
  const [methods, setMethods] = useState<LoginMethod[]>(["google"]);

  useEffect(() => {
    let cancelled = false;
    getAuthConfig()
      .then((cfg) => {
        if (cancelled) return;
        setMethods(loginMethodsOf(cfg));
        setAuthMode(cfg.auth_mode || "oauth");
      })
      .catch(() => {
        if (!cancelled) setAuthMode("oauth");
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const loginType = useMemo(
    () => new URL(window.location.href).searchParams.get("type"),
    [],
  );
  const redirectUrl = useMemo(
    () => new URL(window.location.href).searchParams.get(URL_PARAM.REDIRECT),
    [],
  );

  useEffect(() => {
    // CLI login: auto-redirect to PKCE OAuth when not authenticated — but
    // only when one identity provider is the deployment's sole sign-in
    // option. With a choice to make (several providers, or the password
    // form) the login dialog renders instead and returns to the CLI callback.
    // Skipped under preview_local: the root layout bootstraps a sandbox
    // session itself, and firing the IdP redirect here would win the race and
    // strand the user at an identity provider the local stack does not use.
    const soleProvider = soleIdentityProvider(methods);
    if (
      loginType === URL_PARAM_VALUE.CLI &&
      !isAuthenticated &&
      authMode !== null &&
      authMode !== "preview_local" &&
      soleProvider !== null &&
      !hasInitiatedOAuthRef.current
    ) {
      hasInitiatedOAuthRef.current = true;
      buildIdpAuthUrl(soleProvider, ROUTE.AUTH_CLI_CALLBACK)
        .then((authUrl) => {
          window.location.href = authUrl;
        })
        .catch(() => {
          hasInitiatedOAuthRef.current = false;
        });
      return;
    }

    if (!isAuthenticated) {
      return;
    }

    // CLI login: redirect to cli-callback page to show the token
    if (loginType === URL_PARAM_VALUE.CLI) {
      navigate({ to: ROUTE.AUTH_CLI_CALLBACK });
      return;
    }

    // Handle external redirect (e.g., http://localhost:19999)
    if (redirectUrl && isAllowedExternalRedirect(redirectUrl)) {
      if (!accessToken) {
        return;
      }
      const bearerToken = `Bearer ${accessToken}`;
      const encodedToken = btoa(bearerToken);
      const target = new URL(redirectUrl);
      target.searchParams.set("token", encodedToken);
      window.location.href = target.toString();
      return;
    }

    // Handle internal redirect (e.g., /dashboard)
    if (redirectUrl && redirectUrl.startsWith("/")) {
      navigate({ to: redirectUrl });
      return;
    }

    navigate({ to: "/" });
  }, [accessToken, isAuthenticated, navigate, loginType, redirectUrl, authMode, methods]);

  if (isAuthenticated || authMode === "preview_local") return null;

  return (
    <main className="min-h-dvh bg-background text-foreground flex items-center justify-center p-4 sm:p-8">
      <section className="w-full max-w-md rounded-2xl border bg-card p-6 sm:p-8 shadow-sm">
        <LoginForm presentation="inline" />
      </section>
    </main>
  );
}
