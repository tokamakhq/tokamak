declare const TOKAMAK_API_BASE_URL: string;

/** A sign-in option the login form can render. */
export type LoginMethod = "password" | "email_code" | "google" | "microsoft";

/** The Keycloak-brokered identity providers; each alias matches its name. */
export type IdentityProvider = Exclude<LoginMethod, "password" | "email_code">;

export interface AuthConfig {
  auth_mode: "oauth" | "preview_local";
  auth_url: string;
  auth_realm: string;
  auth_client_id: string;
  oauth_redirect_uri: string;
  /** Sign-in options in display order. Absent on older backends. */
  login_methods?: LoginMethod[];
  google_direct?: boolean;
  /** Whether new accounts may sign themselves up (password form or emailed code). */
  self_signup?: boolean;
  /**
   * Whether this deployment ships the billing service. False on Tokamak Lite,
   * where the gateway mounts no `/v1/billing/*`. Absent on older backends,
   * which always shipped it, so absent reads as true (billingEnabledOf).
   */
  billing_enabled?: boolean;
}

/**
 * Whether the deployment serves billing. Only an explicit `false` turns it
 * off: a backend that predates the field always had billing, and an unread
 * config is not evidence that billing is gone. This is a deployment fact, not
 * a permission: org.billing.* still decides who may see it.
 */
export function billingEnabledOf(cfg: Pick<AuthConfig, "billing_enabled"> | null | undefined): boolean {
  return cfg?.billing_enabled !== false;
}

const KNOWN_LOGIN_METHODS: readonly LoginMethod[] = ["password", "email_code", "google", "microsoft"];

/**
 * The sign-in options to render, in order. A backend that predates
 * `login_methods` gets the historical Google-only page; unknown names from a
 * newer backend are ignored rather than rendered as broken buttons. An empty
 * list is a real answer ("show no provider buttons"), not a missing one.
 */
export function loginMethodsOf(cfg: Pick<AuthConfig, "login_methods"> | null | undefined): LoginMethod[] {
  const raw = cfg?.login_methods;
  if (!Array.isArray(raw)) return ["google"];
  return Array.from(new Set(raw.filter((m): m is LoginMethod => KNOWN_LOGIN_METHODS.includes(m))));
}

/** What tokamak-auth says is on right now (GET /auth/signin-methods). */
export interface SignInMethodsState {
  password: boolean;
  email_code: boolean;
  google_direct?: boolean;
  self_signup: boolean;
}

/**
 * Combines the two sources into the list the page draws. Core owns the
 * identity-provider buttons (Google, Microsoft); tokamak-auth owns the methods
 * it serves itself and whether new people may sign up, and it is the one that
 * enforces them, so its answer decides. When it cannot be reached the
 * provider buttons alone are drawn, which is also what a backend without the
 * endpoint gets.
 */
export function mergeLoginMethods(
  coreMethods: unknown,
  signIn: SignInMethodsState | null,
): LoginMethod[] {
  const providers = Array.isArray(coreMethods)
    ? coreMethods.filter((m): m is IdentityProvider => m === "google" || m === "microsoft")
    : (["google"] as IdentityProvider[]);
  const out: LoginMethod[] = [];
  if (signIn?.password) out.push("password");
  if (signIn?.email_code) out.push("email_code");
  if (signIn?.google_direct) out.push("google");
  return Array.from(new Set([...out, ...providers]));
}

/** The identity-provider buttons among the configured methods. */
export function identityProvidersOf(methods: LoginMethod[]): IdentityProvider[] {
  return methods.filter((m): m is IdentityProvider => m === "google" || m === "microsoft");
}

let cached: AuthConfig | null = null;
let inflight: Promise<AuthConfig> | null = null;

/**
 * Cap on the config probe. `fetch` has no default timeout, so without this a
 * wedged gateway leaves the promise pending forever and every caller awaiting
 * it hangs with no error to act on — observed on dev, where this endpoint has
 * taken 8-15s and occasionally stopped responding altogether while the
 * backend served it in ~0.3s. Ten seconds is far above the healthy latency
 * and still fails fast enough for the caller to show something.
 */
const AUTH_CONFIG_TIMEOUT_MS = 10_000;

/**
 * Reads which Tokamak-served methods are on. Null on any failure: the sign-in
 * page then draws the provider buttons alone instead of failing to render.
 */
async function fetchSignInMethods(): Promise<SignInMethodsState | null> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), AUTH_CONFIG_TIMEOUT_MS);
  try {
    const res = await fetch(`${TOKAMAK_API_BASE_URL}auth/signin-methods`, { signal: controller.signal });
    if (!res.ok) return null;
    const body = (await res.json()) as Partial<SignInMethodsState>;
    return {
      password: body.password === true,
      email_code: body.email_code === true,
      ...(body.google_direct === true && { google_direct: true }),
      self_signup: body.self_signup === true,
    };
  } catch {
    return null;
  } finally {
    clearTimeout(timer);
  }
}

/**
 * Whether the password flow can send email (reset links, sign-up
 * verification), from GET /auth/password/capabilities:
 *  - true / false: the server answered (false on a deployment without SMTP);
 *  - true also for a backend without the endpoint (404/405), which predates
 *    the capability and always had email;
 *  - null: the read failed (network, timeout, other status, malformed body).
 *    That is not an answer: it is not cached, so a later read (the sign-in form's Retry, or its next mount) asks
 *    again, and until then the caller hides email-dependent affordances.
 * It is read independently of the cached auth config, so a transient failure
 * here never sticks for the page session.
 */
let passwordEmailCached: boolean | null = null;
let passwordEmailInflight: Promise<boolean | null> | null = null;

export function getPasswordEmail(): Promise<boolean | null> {
  if (passwordEmailCached !== null) return Promise.resolve(passwordEmailCached);
  if (passwordEmailInflight) return passwordEmailInflight;
  passwordEmailInflight = fetchPasswordEmail()
    .then((v) => {
      if (v !== null) passwordEmailCached = v;
      return v;
    })
    .finally(() => {
      passwordEmailInflight = null;
    });
  return passwordEmailInflight;
}

/** For tests: forget a confirmed password-email answer. */
export function resetPasswordEmailCache(): void {
  passwordEmailCached = null;
  passwordEmailInflight = null;
}

async function fetchPasswordEmail(): Promise<boolean | null> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), AUTH_CONFIG_TIMEOUT_MS);
  try {
    const res = await fetch(`${TOKAMAK_API_BASE_URL}auth/password/capabilities`, { signal: controller.signal });
    if (res.status === 404 || res.status === 405) return true;
    if (!res.ok) return null;
    const body = (await res.json()) as { email?: unknown };
    return typeof body.email === "boolean" ? body.email : null;
  } catch {
    return null;
  } finally {
    clearTimeout(timer);
  }
}

export async function getAuthConfig(): Promise<AuthConfig> {
  if (cached) return cached;
  if (inflight) return inflight;

  // AbortSignal.timeout is not available in every target browser, so drive
  // the controller manually and always clear the timer.
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), AUTH_CONFIG_TIMEOUT_MS);

  const signInPromise = fetchSignInMethods();
  inflight = fetch(`${TOKAMAK_API_BASE_URL}v1/auth-config`, {
    signal: controller.signal,
  })
    .catch((err: unknown) => {
      if (err instanceof DOMException && err.name === "AbortError") {
        throw new Error(
          `Auth config request timed out after ${AUTH_CONFIG_TIMEOUT_MS}ms`,
        );
      }
      throw err;
    })
    .then(async (res) => {
      if (!res.ok) {
        throw new Error(`Failed to fetch auth config: ${res.status}`);
      }
      const data: AuthConfig = await res.json();
      const signIn = await signInPromise;
      data.login_methods = mergeLoginMethods(data.login_methods, signIn);
      if (signIn?.google_direct) data.google_direct = true;
      data.self_signup = signIn?.self_signup ?? false;
      // Allow local dev to override the redirect URI from the env var
      const localRedirectUri = import.meta.env.VITE_OAUTH_REDIRECT_URI;
      if (localRedirectUri) {
        data.oauth_redirect_uri = localRedirectUri;
      }
      cached = data;
      return data;
    })
    .finally(() => {
      clearTimeout(timer);
      inflight = null;
    });

  return inflight;
}
