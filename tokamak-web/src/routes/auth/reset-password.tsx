import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useState, type FormEvent } from "react";
import { Button, Input, Label, toast } from "@tokamak/ui";
import { KeyRound } from "lucide-react";
import { AccountLinkShell } from "@/components/auth/account-link-shell";
import { useLinkToken } from "@/hooks/use-link-token";
import { bootstrapLogin } from "@/lib/post-login";
import { useAuth } from "@/stores/auth-store";
import {
  MIN_PASSWORD_LENGTH,
  PasswordAuthError,
  resetPassword,
} from "@/services/password-auth-service";

export const Route = createFileRoute("/auth/reset-password")({
  component: ResetPasswordPage,
});

type Outcome = "form" | "dead" | "updated";

const OTHER_SESSIONS_NOT_ENDED =
  "Your password was changed, but we could not sign out your other devices. Sign out of them yourself if you do not recognise them.";

/** Opened from the "Reset your password" message. */
function ResetPasswordPage() {
  const token = useLinkToken();
  const navigate = useNavigate();
  const loginWithOAuth = useAuth((s) => s.loginWithOAuth);
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [outcome, setOutcome] = useState<Outcome>(token ? "form" : "dead");
  const [sessionsEnded, setSessionsEnded] = useState(true);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!token) return;
    setError(null);
    if (password.length < MIN_PASSWORD_LENGTH) {
      setError(`Use at least ${MIN_PASSWORD_LENGTH} characters.`);
      return;
    }
    if (password !== confirm) {
      setError("The two passwords do not match.");
      return;
    }
    setBusy(true);
    try {
      const { session, sessionsEnded: ended } = await resetPassword(token, password);
      if (!session) {
        setSessionsEnded(ended);
        setOutcome("updated");
        setBusy(false);
        return;
      }
      await bootstrapLogin(session.access_token);
      loginWithOAuth(session);
      if (!ended) toast.warning(OTHER_SESSIONS_NOT_ENDED);
      navigate({ to: "/" });
    } catch (err) {
      if (err instanceof PasswordAuthError && err.code === "invalid_link") {
        setOutcome("dead");
      } else {
        setError(err instanceof Error ? err.message : "Could not update your password. Try again.");
      }
      setBusy(false);
    }
  };

  if (outcome === "dead") {
    return (
      <AccountLinkShell
        icon={<KeyRound className="size-6" aria-hidden="true" />}
        title="This link no longer works"
        description="Reset links work once and expire after 1 hour. Ask for a new one from the sign-in page."
      >
        <Button className="h-11 w-full" onClick={() => navigate({ to: "/login" })}>
          Go to sign in
        </Button>
      </AccountLinkShell>
    );
  }

  if (outcome === "updated") {
    return (
      <AccountLinkShell
        icon={<KeyRound className="size-6" aria-hidden="true" />}
        title="Password updated"
        description={
          sessionsEnded
            ? "Your new password is set and your other devices were signed out. Sign in to continue."
            : OTHER_SESSIONS_NOT_ENDED
        }
      >
        <Button className="h-11 w-full" onClick={() => navigate({ to: "/login" })}>
          Sign in
        </Button>
      </AccountLinkShell>
    );
  }

  return (
    <AccountLinkShell
      icon={<KeyRound className="size-6" aria-hidden="true" />}
      title="Choose a new password"
      description="Setting a new password signs out your other devices. A session already open can stay active for up to an hour, until its current access expires."
    >
      <form onSubmit={handleSubmit} className="flex flex-col gap-4">
        {error && (
          <div role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
            {error}
          </div>
        )}
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="reset-password">New password</Label>
          <Input
            id="reset-password"
            type="password"
            autoComplete="new-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            disabled={busy}
            aria-describedby="reset-password-hint"
            required
            autoFocus
          />
          <p id="reset-password-hint" className="text-xs text-muted-foreground">
            At least {MIN_PASSWORD_LENGTH} characters.
          </p>
        </div>
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="reset-password-confirm">Confirm new password</Label>
          <Input
            id="reset-password-confirm"
            type="password"
            autoComplete="new-password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
            disabled={busy}
            required
          />
        </div>
        <Button type="submit" className="h-11" disabled={busy || !password || !confirm}>
          {busy ? "Saving..." : "Set password and sign in"}
        </Button>
      </form>
    </AccountLinkShell>
  );
}
