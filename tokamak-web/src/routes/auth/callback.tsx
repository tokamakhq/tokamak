import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { useAuth } from "@/stores/auth-store";
import {
  retrieveOAuthState,
  exchangeCodeForTokens,
  isAllowedExternalRedirect,
} from "@/lib/oauth";
import { bootstrapLogin, SSOLoginRefused } from "@/lib/post-login";
import {
  snapshotAndCleanOAuthCallback,
} from "@/lib/oauth-callback";

export const Route = createFileRoute("/auth/callback")({
  component: OAuthCallbackPage,
});

function OAuthCallbackPage() {
  const navigate = useNavigate();
  const loginWithOAuth = useAuth((state) => state.loginWithOAuth);
  const [error, setError] = useState<string | null>(null);
  const processingRef = useRef(false);

  useEffect(() => {
    if (processingRef.current) return;
    processingRef.current = true;

    const handleCallback = async () => {
      try {
        // Snapshot only what the exchange needs, then scrub the entire query
        // and fragment before validation, asynchronous work or error rendering.
        // Keep TanStack's history metadata; the one-shot ref protects StrictMode.
        const { code, state, hasProviderError } = snapshotAndCleanOAuthCallback(
          window.location,
          window.history,
        );

        if (hasProviderError) {
          throw new Error("Authentication failed");
        }

        // Validate required parameters
        if (!code || !state) {
          throw new Error("Missing authorization code or state parameter");
        }

        // Retrieve and validate stored OAuth state (PKCE code verifier + redirect URL)
        const oauthData = retrieveOAuthState(state);
        if (!oauthData) {
          throw new Error(
            "Invalid state parameter. Possible CSRF attack or expired session.",
          );
        }

        // Exchange authorization code for tokens with Keycloak
        const tokens = await exchangeCodeForTokens(
          code,
          oauthData.codeVerifier,
        );

        let bootstrapDestination = oauthData.redirectUrl;
        try {
          bootstrapDestination = localStorage.getItem("auth-redirect") || bootstrapDestination;
        } catch { /* ignore */ }
        await bootstrapLogin(tokens.access_token, { returnTo: bootstrapDestination });
        loginWithOAuth(tokens);

        // Handle redirect
        if (oauthData.redirectUrl && isAllowedExternalRedirect(oauthData.redirectUrl)) {
          const bearerToken = `Bearer ${tokens.access_token}`;
          const encodedToken = btoa(bearerToken);
          const target = new URL(oauthData.redirectUrl);
          target.searchParams.set("token", encodedToken);
          window.location.href = target.toString();
          return;
        }

        // Check for saved redirect from auth expiry, then OAuth state redirect, then fallback
        let finalRedirect = "/";
        try {
          const savedRedirect = localStorage.getItem("auth-redirect");
          if (savedRedirect && savedRedirect.startsWith("/")) {
            finalRedirect = savedRedirect;
            localStorage.removeItem("auth-redirect");
          } else if (oauthData.redirectUrl && oauthData.redirectUrl.startsWith("/")) {
            finalRedirect = oauthData.redirectUrl;
          }
        } catch { /* ignore */ }

        await navigate({ to: finalRedirect });
      } catch (err) {
        // Provider, fetch and bootstrap errors can contain credentials. Never
        // render or log their raw messages, even after the URL has been
        // cleaned. A single sign-on refusal carries fixed text of its own.
        setError(err instanceof SSOLoginRefused ? err.message : "Authentication failed. Please try signing in again.");

        setTimeout(async () => {
          await navigate({ to: "/" });
          }, err instanceof SSOLoginRefused ? 10000 : 3000);
      }
    };

    handleCallback();
  }, [loginWithOAuth, navigate]);

  if (error) {
    return (
      <div className="flex h-screen items-center justify-center">
        <div className="max-w-md rounded-lg border border-red-200 bg-red-50 p-6 text-center">
          <h1 className="mb-2 text-xl font-semibold text-red-900">
            Authentication Failed
          </h1>
          <p className="mb-4 text-sm text-red-700">{error}</p>
          <p className="text-xs text-red-600">Redirecting to home page...</p>
        </div>
      </div>
    );
  }

  return (
    <div className="flex h-screen items-center justify-center">
      <div className="text-center">
        <div className="mb-4 inline-block h-8 w-8 animate-spin rounded-full border-4 border-solid border-current border-r-transparent motion-reduce:animate-[spin_1.5s_linear_infinite]" />
        <p role="status" className="text-sm text-muted-foreground">Completing sign-in and setting up your organizations. This can take up to 90 seconds…</p>
      </div>
    </div>
  );
}
