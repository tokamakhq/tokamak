import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { Loader2, ShieldAlert } from "lucide-react";
import { Button } from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";
import { retrieveOAuthState, exchangeCodeForTokens, exchangeGoogleCode, linkGoogleAccount, GoogleLinkError } from "@/lib/oauth";
import {
  snapshotAndCleanOAuthCallback,
} from "@/lib/oauth-callback";

// The console's OAuth landing page.
//
// This route exists because the console is served from its own origin and
// therefore needs its own callback: the customer app's callback completes the
// exchange against ITS origin, so a code delivered there can never establish a
// session here. It renders OUTSIDE SignInGate (see __root.tsx) — gating the
// page whose job is to finish signing in would deadlock.
//
// Once tokens are stored, SignInGate takes over and decides admin standing;
// this component deliberately does not, so there is exactly one place in the
// console that answers "is this caller an administrator".

export const Route = createFileRoute("/auth/callback")({
  component: OAuthCallbackPage,
});

function OAuthCallbackPage() {
  const navigate = useNavigate();
  const loginWithOAuth = useAuth((s) => s.loginWithOAuth);
  const [error, setError] = useState<string | null>(null);
  const [linkEmail, setLinkEmail] = useState<string | null>(null);
  const [linkError, setLinkError] = useState<string | null>(null);
  const [linking, setLinking] = useState(false);
  // An authorization code is single-use: a second exchange fails with
  // invalid_grant and would turn a good login into a failure screen. The ref
  // guards the double effect invocation StrictMode performs in development.
  const startedRef = useRef(false);

  const finish = useCallback(async (tokens: OAuthTokenResponse) => {
    loginWithOAuth(tokens);
    await navigate({ to: "/", replace: true });
  }, [loginWithOAuth, navigate]);

  useEffect(() => {
    if (startedRef.current) return;
    startedRef.current = true;

    void (async () => {
      try {
        const { code, state, hasProviderError } = snapshotAndCleanOAuthCallback(
          window.location,
          window.history,
        );

        if (hasProviderError) {
          throw new Error("Authentication failed");
        }
        if (!code || !state) {
          throw new Error("Missing authorization code or state parameter");
        }

        const oauthData = retrieveOAuthState(state);
        if (!oauthData) {
          throw new Error(
            "Invalid state parameter. Possible CSRF attack or expired session.",
          );
        }

        if (oauthData.directGoogle) {
          const result = await exchangeGoogleCode(code, state, oauthData.codeVerifier);
          if ("linkEmail" in result) {
            setLinkEmail(result.linkEmail);
            return;
          }
          await finish(result.tokens);
        } else {
          await finish(await exchangeCodeForTokens(code, oauthData.codeVerifier));
        }
      } catch {
        // Raw provider/fetch errors may echo a code, verifier or token.
        setError("Authentication failed. Please try signing in again.");
      }
    })();
  }, [finish]);

  async function submitLink(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (linking) return;
    const form = event.currentTarget;
    const password = new FormData(form).get("password");
    if (typeof password !== "string" || !password) return;
    form.reset();
    setLinkError(null);
    setLinking(true);
    try {
      const tokens = await linkGoogleAccount(password);
      setLinkEmail(null);
      try {
        await finish(tokens);
      } catch {
        setError("Sign-in could not finish. Return to sign-in and try again.");
      }
    } catch (err) {
      setLinkError(err instanceof GoogleLinkError ? err.message : "Google sign-in could not finish. Please try again.");
    } finally {
      setLinking(false);
    }
  }

  if (linkEmail) {
    return (
      <div className="flex h-dvh items-center justify-center bg-background px-6">
        <form className="w-full max-w-sm space-y-4" onSubmit={submitLink}>
          <h1 className="text-lg font-semibold">Link your Google account</h1>
          <p className="text-sm text-muted-foreground">Enter your existing Tokamak password for {linkEmail}.</p>
          <input type="hidden" name="username" autoComplete="username" value={linkEmail} />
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
      <div className="flex h-dvh items-center justify-center bg-background px-6">
        <div className="w-full max-w-sm text-center">
          <div className="mx-auto mb-5 flex size-11 items-center justify-center rounded-full bg-muted">
            <ShieldAlert className="size-5 text-muted-foreground" />
          </div>
          <h1 className="text-lg font-semibold">Sign-in failed</h1>
          <p role="alert" className="mt-2 text-sm text-destructive">
            {error}
          </p>
          <Button
            className="mt-6 w-full"
            onClick={() => {
              window.location.href = "/";
            }}
          >
            Try again
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="flex h-dvh items-center justify-center">
      <Loader2 className="size-5 animate-spin text-muted-foreground" />
    </div>
  );
}
