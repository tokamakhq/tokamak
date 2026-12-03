import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { Loader2, ShieldAlert } from "lucide-react";
import { BrandLogo, Button, Input, Label } from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";
import { useAdminStore } from "@/stores/admin-store";
import {
  getAuthConfig,
  loginMethodsOf,
  type IdentityProvider,
  type LoginMethod,
} from "@/services/auth-config-service";
import { usePasswordEmail, type PasswordEmailProbe } from "@/lib/password-email-probe";
import { buildIdpAuthUrl, previewLogin } from "@/lib/oauth";
import { PasswordAuthError, passwordLogin, startEmailCode, verifyEmailCode } from "@/services/password-auth-service";

const PROVIDER_LABEL: Record<IdentityProvider, string> = {
  google: "Continue with Google",
  microsoft: "Continue with Microsoft",
};

/** What the signed-out gate offers, resolved from /v1/auth-config. */
type SignInOptions =
  | { kind: "loading" }
  | { kind: "preview" }
  | { kind: "methods"; methods: LoginMethod[] };

type Gate = "checking" | "anonymous" | "refused" | "admitted";

// SignInGate is the console's entire authorization story on the client.
//
// It differs from the customer app's guard in one way that matters: there is no
// partially-admitted state. The customer app signs everyone in and then decides
// which sections to show; here, a caller who is not a platform administrator is
// signed OUT and shown a refusal — they never hold a session against this
// origin at all. That keeps the console's local storage, its cached tokens and
// its bundle out of the hands of ordinary users, which is the point of serving
// it from a separate origin in the first place.
//
// The backend remains the boundary: every /v1/admin/* call is authorized
// server-side regardless of what this component decides.
export function SignInGate({ children }: { children: ReactNode }) {
  const [gate, setGate] = useState<Gate>("checking");
  const [error, setError] = useState<string | null>(null);
  const isAuthenticated = useAuth((s) => s.isAuthenticated);
  const isImpersonating = useAuth((s) => s.isImpersonating);
  const logout = useAuth((s) => s.logout);
  const loginWithOAuth = useAuth((s) => s.loginWithOAuth);
  const [options, setOptions] = useState<SignInOptions>({ kind: "loading" });
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [setupRequired, setSetupRequired] = useState(false);
  const [code, setCode] = useState("");
  const [challengeId, setChallengeId] = useState<string | null>(null);

  // Sign-in mirrors the customer app: the deployment's configured options
  // (identity-provider redirects and/or Tokamak's own email and password
  // form), and the local preview-login when core reports preview_local
  // (sandbox stacks have no identity provider). The admin check below is the
  // same either way.
  async function sendCode() {
    setError(null);
    setBusy(true);
    try {
      const challenge = await startEmailCode(email.trim());
      setChallengeId(challenge.challenge_id);
      setCode("");
      setPassword("");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not send the code");
    } finally {
      setBusy(false);
    }
  }

  async function codeSignIn(e: FormEvent) {
    e.preventDefault();
    if (!challengeId) return;
    setError(null);
    setBusy(true);
    try {
      loginWithOAuth(await verifyEmailCode(challengeId, code));
      setChallengeId(null);
      setCode("");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Sign-in failed");
      // An account with an authenticator, or a pending setup step, has to
      // sign in through the identity provider's own page.
      setSetupRequired(
        err instanceof PasswordAuthError &&
          (err.code === "account_setup_required" || err.code === "second_factor_required"),
      );
    } finally {
      setBusy(false);
    }
  }

  // The sign-in options are only drawn while nobody is admitted. A signed-in
  // cold load skips the two configuration requests; a refusal or a sign-out
  // flips this and loads them then (getAuthConfig caches, so it is read once).
  const needsOptions = !isAuthenticated || gate === "anonymous" || gate === "refused";
  useEffect(() => {
    if (!needsOptions) return;
    let cancelled = false;
    getAuthConfig()
      .then((cfg) => {
        if (cancelled) return;
        setOptions(cfg.auth_mode === "preview_local"
          ? { kind: "preview" }
          : { kind: "methods", methods: loginMethodsOf(cfg) });
      })
      .catch(() => {
        if (!cancelled) setOptions({ kind: "methods", methods: ["google"] });
      });
    return () => {
      cancelled = true;
    };
  }, [needsOptions]);

  // Whether password email works, read apart from the cached auth config
  // whenever the sign-in options are needed. The reset pointer shows only for
  // a confirmed yes; a failed read offers a Retry that asks again.
  const { probe: emailProbe, retry: retryEmailProbe } = usePasswordEmail(needsOptions);

  async function previewSignIn() {
    setError(null);
    try {
      loginWithOAuth(await previewLogin());
    } catch (e) {
      setError(e instanceof Error ? e.message : "Sign-in failed");
    }
  }

  async function providerSignIn(provider: IdentityProvider | null) {
    setError(null);
    setBusy(true);
    try {
      window.location.href = await buildIdpAuthUrl(provider, undefined);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Sign-in failed");
      setBusy(false);
    }
  }

  async function passwordSignIn(e: FormEvent) {
    e.preventDefault();
    setError(null);
    setSetupRequired(false);
    setBusy(true);
    try {
      loginWithOAuth(await passwordLogin(email.trim(), password));
      setPassword("");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Sign-in failed");
      setSetupRequired(
        err instanceof PasswordAuthError &&
          (err.code === "account_setup_required" || err.code === "second_factor_required"),
      );
    } finally {
      setBusy(false);
    }
  }

  useEffect(() => {
    let cancelled = false;

    async function decide() {
      if (!isAuthenticated) {
        // Keep a refusal on screen: signing the refused caller out is itself
        // what flips isAuthenticated and re-runs this effect.
        if (!cancelled) setGate((prev) => (prev === "refused" ? "refused" : "anonymous"));
        return;
      }
      // While impersonating, the session token belongs to the organization's
      // owner, who is deliberately NOT a platform administrator — that is the
      // whole point of the door. Re-deriving admin standing from it asks the
      // wrong identity's question, and because the answer is correctly "no",
      // the branch below would sign the OPERATOR out of their own console and
      // tell them they are not an administrator while they demonstrably are.
      //
      // The operator was admitted before they impersonated, and the banner is
      // how they come back. The backend is unaffected either way: every
      // /v1/admin/* call is still authorized server-side against whichever
      // identity the token actually carries.
      if (isImpersonating) {
        if (!cancelled) setGate("admitted");
        return;
      }
      try {
        // force=true: never admit on a cached answer. A revoked administrator
        // must not keep the console for the life of a TTL.
        const isAdmin = await useAdminStore.getState().checkAdminStatus(true);
        if (cancelled) return;
        if (isAdmin) {
          setGate("admitted");
          return;
        }
        // Not an administrator: end the session rather than leaving a valid
        // token sitting on this origin. The refusal is recorded FIRST, because
        // logout() flips isAuthenticated, which cancels this run before a
        // later setGate could land, and the re-run would show a plain sign-in
        // page with no explanation.
        setGate("refused");
        await logout();
      } catch (e) {
        if (cancelled) return;
        setError(e instanceof Error ? e.message : "Could not verify your access");
        setGate("anonymous");
      }
    }

    void decide();
    return () => {
      cancelled = true;
    };
  }, [isAuthenticated, isImpersonating, logout]);

  if (gate === "admitted") return <>{children}</>;

  if (gate === "checking") {
    return (
      <div className="flex h-dvh items-center justify-center">
        <Loader2 className="size-5 animate-spin text-muted-foreground" />
      </div>
    );
  }

  return (
    <div className="flex h-dvh items-center justify-center bg-background px-6">
      <div className="w-full max-w-sm text-center">
        <div className="mb-6 flex justify-center">
          <BrandLogo size="lg" product="Admin" />
        </div>
        <div className="mx-auto mb-4 flex size-11 items-center justify-center rounded-full bg-muted">
          <ShieldAlert className="size-5 text-muted-foreground" />
        </div>
        <h1 className="text-lg font-semibold">Platform Administrator</h1>

        {gate === "refused" ? (
          <>
            <p className="mt-2 text-sm text-muted-foreground">
              That account is not a platform administrator. You have been signed
              out of this console.
            </p>
            <p className="mt-4 text-sm text-muted-foreground">
              If you administer an organization, use the main application
              instead.
            </p>
          </>
        ) : (
          <>
            <p className="mt-2 text-sm text-muted-foreground">
              Sign in with a platform administrator account.
            </p>
            {error && (
              <p role="alert" className="mt-3 text-sm text-destructive">
                {error}
              </p>
            )}
          </>
        )}

        <SignInChoices
          options={options}
          emailProbe={emailProbe}
          onRetryEmailProbe={retryEmailProbe}
          refused={gate === "refused"}
          busy={busy}
          email={email}
          password={password}
          setupRequired={setupRequired}
          onEmail={setEmail}
          onPassword={setPassword}
          onPreview={() => void previewSignIn()}
          onProvider={(p) => void providerSignIn(p)}
          onPasswordSubmit={passwordSignIn}
          code={code}
          challengeId={challengeId}
          onCode={setCode}
          onSendCode={() => void sendCode()}
          onCodeSubmit={codeSignIn}
          onCancelCode={() => {
            setChallengeId(null);
            setCode("");
            setError(null);
          }}
        />
      </div>
    </div>
  );
}

function SignInChoices({
  options,
  refused,
  busy,
  email,
  password,
  setupRequired,
  onEmail,
  onPassword,
  onPreview,
  onProvider,
  onPasswordSubmit,
  code,
  challengeId,
  onCode,
  onSendCode,
  onCodeSubmit,
  onCancelCode,
  emailProbe,
  onRetryEmailProbe,
}: {
  options: SignInOptions;
  refused: boolean;
  busy: boolean;
  email: string;
  password: string;
  setupRequired: boolean;
  onEmail: (v: string) => void;
  onPassword: (v: string) => void;
  onPreview: () => void;
  onProvider: (p: IdentityProvider | null) => void;
  onPasswordSubmit: (e: FormEvent) => void;
  code: string;
  challengeId: string | null;
  onCode: (v: string) => void;
  onSendCode: () => void;
  onCodeSubmit: (e: FormEvent) => void;
  onCancelCode: () => void;
  emailProbe: PasswordEmailProbe;
  onRetryEmailProbe: () => void;
}) {
  if (options.kind === "loading") {
    return (
      <div className="mt-6 flex justify-center">
        <Loader2 className="size-5 animate-spin text-muted-foreground" />
      </div>
    );
  }
  if (options.kind === "preview") {
    return (
      <Button className="mt-6 w-full" onClick={onPreview}>
        {refused ? "Sign in as someone else" : "Sign in"}
      </Button>
    );
  }
  const providers = options.methods.filter((m): m is IdentityProvider => m === "google" || m === "microsoft");
  const passwordEnabled = options.methods.includes("password");
  const codeEnabled = options.methods.includes("email_code");
  if (challengeId) {
    return (
      <form onSubmit={onCodeSubmit} className="mt-6 flex flex-col gap-3 text-left">
        <p className="text-sm text-muted-foreground">
          We sent a 6-digit code to {email.trim()}. It expires in 10 minutes.
        </p>
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="admin-code">Sign-in code</Label>
          <Input
            id="admin-code"
            inputMode="numeric"
            autoComplete="one-time-code"
            maxLength={7}
            value={code}
            onChange={(e) => onCode(e.target.value)}
            disabled={busy}
            className="text-center font-mono text-lg tracking-[0.3em]"
            autoFocus
            required
          />
        </div>
        {setupRequired && (
          <Button type="button" variant="outline" className="w-full" disabled={busy} onClick={() => onProvider(null)}>
            Continue to secure sign-in
          </Button>
        )}
        <Button type="submit" className="w-full" disabled={busy || code.replace(/\D/g, "").length !== 6}>
          {busy ? "Signing in..." : "Sign in"}
        </Button>
        <div className="flex justify-between text-sm">
          <button type="button" className="text-muted-foreground hover:text-foreground" onClick={onCancelCode}>
            Use a different email
          </button>
          <button type="button" className="font-medium text-primary hover:underline" disabled={busy} onClick={onSendCode}>
            Send a new code
          </button>
        </div>
      </form>
    );
  }
  return (
    <div className="mt-6 flex flex-col gap-3 text-left">
      {setupRequired && (
        <Button variant="outline" className="w-full" disabled={busy} onClick={() => onProvider(null)}>
          Continue to secure sign-in
        </Button>
      )}
      {providers.map((provider) => (
        <Button
          key={provider}
          variant="outline"
          className="w-full"
          disabled={busy}
          onClick={() => onProvider(provider)}
        >
          {PROVIDER_LABEL[provider]}
        </Button>
      ))}
      {providers.length > 0 && (passwordEnabled || codeEnabled) && (
        <div className="flex items-center gap-3 text-xs uppercase text-muted-foreground" aria-hidden="true">
          <span className="h-px flex-1 bg-border" />
          or
          <span className="h-px flex-1 bg-border" />
        </div>
      )}
      {passwordEnabled && (
        <form onSubmit={onPasswordSubmit} className="flex flex-col gap-3">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="admin-email">Email</Label>
            <Input
              id="admin-email"
              type="email"
              autoComplete="email"
              value={email}
              onChange={(e) => onEmail(e.target.value)}
              disabled={busy}
              required
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="admin-password">Password</Label>
            <Input
              id="admin-password"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => onPassword(e.target.value)}
              disabled={busy}
              required
            />
          </div>
          <Button type="submit" className="w-full" disabled={busy || !email || !password}>
            {busy ? "Signing in..." : refused ? "Sign in as someone else" : "Sign in"}
          </Button>
          {codeEnabled && (
            <Button type="button" variant="outline" className="w-full" disabled={busy || !email} onClick={onSendCode}>
              Email me a sign-in code
            </Button>
          )}
          {/* Without password email (no SMTP, e.g. Tokamak Lite) there is no
              self-service reset to point at; an administrator resets it. */}
          {emailProbe.status === "ready" && emailProbe.email && (
            <p className="text-center text-xs text-muted-foreground">
              Forgot your password? Reset it from the main application&apos;s sign-in page.
            </p>
          )}
          {emailProbe.status === "failed" && (
            <p className="text-center text-xs text-muted-foreground">
              <button type="button" onClick={onRetryEmailProbe} className="font-medium text-primary hover:underline">
                Retry
              </button>{" "}
              loading account options.
            </p>
          )}
        </form>
      )}
      {!passwordEnabled && codeEnabled && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            onSendCode();
          }}
          className="flex flex-col gap-3"
        >
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="admin-email">Email</Label>
            <Input
              id="admin-email"
              type="email"
              autoComplete="email"
              value={email}
              onChange={(e) => onEmail(e.target.value)}
              disabled={busy}
              required
            />
          </div>
          <Button type="submit" className="w-full" disabled={busy || !email}>
            {busy ? "Sending..." : "Email me a sign-in code"}
          </Button>
        </form>
      )}
    </div>
  );
}
