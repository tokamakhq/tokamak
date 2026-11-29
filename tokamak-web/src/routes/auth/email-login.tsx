import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { Button } from "@tokamak/ui";
import { LogIn } from "lucide-react";
import { AccountLinkShell } from "@/components/auth/account-link-shell";
import { useEmailLoginLink } from "@/hooks/use-email-login-link";
import { bootstrapLogin } from "@/lib/post-login";
import { useAuth } from "@/stores/auth-store";
import { PasswordAuthError, verifyEmailLink } from "@/services/password-auth-service";

export const Route = createFileRoute("/auth/email-login")({
  component: EmailLoginPage,
});

/**
 * Opened from the "Your Tokamak sign-in code" email. Signing in waits for a
 * click: mail security scanners fetch (and sometimes render) every link in a
 * message, and a page that redeemed the link on load would let them spend it
 * before the person ever saw it.
 */
function EmailLoginPage() {
  const link = useEmailLoginLink();
  const navigate = useNavigate();
  const loginWithOAuth = useAuth((s) => s.loginWithOAuth);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [dead, setDead] = useState(!link);

  const signIn = async () => {
    if (!link) return;
    setBusy(true);
    setError(null);
    try {
      const session = await verifyEmailLink(link.challengeId, link.secret);
      await bootstrapLogin(session.access_token);
      loginWithOAuth(session);
      navigate({ to: "/" });
    } catch (err) {
      if (err instanceof PasswordAuthError && err.code === "invalid_code") {
        setDead(true);
      } else {
        setError(err instanceof Error ? err.message : "Could not sign you in. Try again.");
      }
      setBusy(false);
    }
  };

  if (dead) {
    return (
      <AccountLinkShell
        icon={<LogIn className="size-6" aria-hidden="true" />}
        title="This link no longer works"
        description="Sign-in links work once and expire after 10 minutes, and asking for a new code cancels older ones. Ask for a new code from the sign-in page."
      >
        <Button className="h-11 w-full" onClick={() => navigate({ to: "/login" })}>
          Go to sign in
        </Button>
      </AccountLinkShell>
    );
  }

  return (
    <AccountLinkShell
      icon={<LogIn className="size-6" aria-hidden="true" />}
      title="Sign in to Tokamak"
      description="Continue to sign in on this device with the link from your email."
    >
      <div className="flex flex-col gap-4">
        {error && (
          <div role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
            {error}
          </div>
        )}
        <Button className="h-11" disabled={busy} onClick={() => void signIn()} autoFocus>
          {busy ? "Signing in..." : "Sign in"}
        </Button>
        <p className="text-center text-xs text-muted-foreground">
          Started on another device? Type the 6-digit code from the email there instead.
        </p>
      </div>
    </AccountLinkShell>
  );
}
