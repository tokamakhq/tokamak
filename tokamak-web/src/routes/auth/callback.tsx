import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { Button } from "@tokamak/ui";
import { useAuth } from "@/stores/auth-store";
import {
  retrieveOAuthState,
  exchangeCodeForTokens,
  exchangeGoogleCode,
  linkGoogleAccount,
  GoogleLinkError,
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
  const [link, setLink] = useState<{ email: string; redirectUrl?: string } | null>(null);
  const [linkError, setLinkError] = useState<string | null>(null);
  const [linking, setLinking] = useState(false);
  const processingRef = useRef(false);

  const finish = useCallback(async (tokens: OAuthTokenResponse, redirectUrl?: string) => {
    let bootstrapDestination = redirectUrl;
    try {
      bootstrapDestination = localStorage.getItem("auth-redirect") || bootstrapDestination;
    } catch { /* ignore */ }
    await bootstrapLogin(tokens.access_token, { returnTo: bootstrapDestination });
    loginWithOAuth(tokens);

    if (redirectUrl && isAllowedExternalRedirect(redirectUrl)) {
      const target = new URL(redirectUrl);
      target.searchParams.set("token", btoa(`Bearer ${tokens.access_token}`));
      window.location.href = target.toString();
      return;
    }

    let finalRedirect = "/";
    try {
      const savedRedirect = localStorage.getItem("auth-redirect");
      if (savedRedirect && savedRedirect.startsWith("/")) {
        finalRedirect = savedRedirect;
        localStorage.removeItem("auth-redirect");
      } else if (redirectUrl && redirectUrl.startsWith("/")) {
        finalRedirect = redirectUrl;
      }
    } catch { /* ignore */ }
    await navigate({ to: finalRedirect });
  }, [loginWithOAuth, navigate]);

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

        if (oauthData.directGoogle) {
          const result = await exchangeGoogleCode(code, state, oauthData.codeVerifier);
          if ("linkEmail" in result) {
            setLink({ email: result.linkEmail, redirectUrl: oauthData.redirectUrl });
            return;
          }
          await finish(result.tokens, oauthData.redirectUrl);
        } else {
          await finish(await exchangeCodeForTokens(code, oauthData.codeVerifier), oauthData.redirectUrl);
        }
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
  }, [finish, navigate]);

  async function submitLink(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!link || linking) return;
    const form = event.currentTarget;
    const password = new FormData(form).get("password");
    if (typeof password !== "string" || !password) return;
    form.reset();
    setLinkError(null);
    setLinking(true);
    try {
      const tokens = await linkGoogleAccount(password);
      try {
        await finish(tokens, link.redirectUrl);
      } catch (err) {
        setError(err instanceof SSOLoginRefused ? err.message : "Sign-in could not finish. Return to sign-in and try again.");
        void navigate({ to: "/" });
      }
      setLink(null);
    } catch (err) {
      setLinkError(err instanceof GoogleLinkError ? err.message : "Google sign-in could not finish. Please try again.");
    } finally {
      setLinking(false);
    }
  }

  if (link) {
    return (
      <div className="flex h-dvh items-center justify-center bg-background px-6">
        <form className="w-full max-w-sm space-y-4" onSubmit={submitLink}>
          <h1 className="text-lg font-semibold">Link your Google account</h1>
          <p className="text-sm text-muted-foreground">Enter your existing Tokamak password for {link.email}.</p>
          <input type="hidden" name="username" autoComplete="username" value={link.email} />
          <label className="block text-sm">
            Password
            <input className="mt-1 w-full rounded-md border bg-background px-3 py-2" name="password" type="password" autoComplete="current-password" required />
          </label>
          {linkError && <p role="alert" className="text-sm text-destructive">{linkError}</p>}
          <Button type="submit" className="w-full" disabled={linking}>{linking ? "Linking…" : "Link and sign in"}</Button>
          <a className="block text-center text-sm underline" href="/">Return to sign-in</a>
        </form>
      </div>
    );
  }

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
