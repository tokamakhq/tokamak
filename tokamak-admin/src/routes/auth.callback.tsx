import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { Loader2, ShieldAlert } from "lucide-react";
import { Button } from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";
import { retrieveOAuthState, exchangeCodeForTokens } from "@/lib/oauth";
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
  // An authorization code is single-use: a second exchange fails with
  // invalid_grant and would turn a good login into a failure screen. The ref
  // guards the double effect invocation StrictMode performs in development.
  const startedRef = useRef(false);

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

        loginWithOAuth(await exchangeCodeForTokens(code, oauthData.codeVerifier));

        // Land on the console root and drop the code from the URL so it is not
        // left in history, or replayed by a refresh.
        await navigate({ to: "/", replace: true });
      } catch {
        // Raw provider/fetch errors may echo a code, verifier or token.
        setError("Authentication failed. Please try signing in again.");
      }
    })();
  }, [loginWithOAuth, navigate]);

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
