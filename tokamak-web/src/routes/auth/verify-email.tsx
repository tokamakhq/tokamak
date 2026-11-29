import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useState, type FormEvent } from "react";
import { Button, Input, Label } from "@tokamak/ui";
import { MailCheck } from "lucide-react";
import { AccountLinkShell } from "@/components/auth/account-link-shell";
import { useLinkToken } from "@/hooks/use-link-token";
import { bootstrapLogin } from "@/lib/post-login";
import { useAuth } from "@/stores/auth-store";
import { PasswordAuthError, verifyEmail } from "@/services/password-auth-service";

export const Route = createFileRoute("/auth/verify-email")({
  component: VerifyEmailPage,
});

/**
 * Opened from the "Confirm your email" message. Confirming needs the
 * account's password as well as the link: the link proves the inbox, the
 * password proves this person created the account, so nobody can register
 * someone else's address and have the owner confirm it for them.
 */
function VerifyEmailPage() {
  const token = useLinkToken();
  const navigate = useNavigate();
  const loginWithOAuth = useAuth((s) => s.loginWithOAuth);
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [linkDead, setLinkDead] = useState(!token);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!token) return;
    setBusy(true);
    setError(null);
    try {
      const session = await verifyEmail(token, password);
      await bootstrapLogin(session.access_token);
      loginWithOAuth(session);
      navigate({ to: "/" });
    } catch (err) {
      if (err instanceof PasswordAuthError && err.code === "invalid_link") {
        setLinkDead(true);
      } else {
        setError(err instanceof Error ? err.message : "Could not confirm your email. Try again.");
      }
      setBusy(false);
    }
  };

  if (linkDead) {
    return (
      <AccountLinkShell
        icon={<MailCheck className="size-6" aria-hidden="true" />}
        title="This link no longer works"
        description="Confirmation links expire after 24 hours and stop working if the account changes. Sign in and choose “Resend confirmation email” to get a new one."
      >
        <Button className="h-11 w-full" onClick={() => navigate({ to: "/login" })}>
          Go to sign in
        </Button>
      </AccountLinkShell>
    );
  }

  return (
    <AccountLinkShell
      icon={<MailCheck className="size-6" aria-hidden="true" />}
      title="Confirm your email"
      description="Enter the password you chose when you created your account to finish confirming your address."
    >
      <form onSubmit={handleSubmit} className="flex flex-col gap-4">
        {error && (
          <div role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
            {error}
          </div>
        )}
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="verify-password">Password</Label>
          <Input
            id="verify-password"
            type="password"
            autoComplete="current-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            disabled={busy}
            required
            autoFocus
          />
        </div>
        <Button type="submit" className="h-11" disabled={busy || !password}>
          {busy ? "Confirming..." : "Confirm and sign in"}
        </Button>
        <p className="text-center text-xs text-muted-foreground">
          Forgot it? Use “Forgot password?” on the sign-in page. Resetting your password also confirms your email.
        </p>
      </form>
    </AccountLinkShell>
  );
}
