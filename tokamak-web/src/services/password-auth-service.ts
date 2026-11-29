/**
 * Client for Tokamak's own email-and-password sign-in, served by
 * tokamak-auth under /auth/password/* (reached through the gateway).
 *
 * Keycloak stays the credential store: a successful sign-in returns the same
 * OIDC token pair the redirect flow produces, so the auth store saves and
 * refreshes it exactly the same way.
 */

declare const TOKAMAK_API_BASE_URL: string;

/** Stable refusal codes the backend returns. */
export type PasswordAuthErrorCode =
  | "invalid_credentials"
  | "email_not_verified"
  | "account_setup_required"
  | "identity_provider_unavailable"
  | "invalid_link"
  | "invalid_email"
  | "invalid_name"
  | "weak_password"
  | "signup_disabled"
  | "email_unavailable"
  | "password_login_disabled"
  | "rate_limited"
  | "invalid_request"
  | "second_factor_required"
  | "invalid_code"
  | "email_code_disabled"
  | "sso_required"
  | "sso_unavailable"
  | "network_error"
  | "internal_error";

export class PasswordAuthError extends Error {
  readonly code: PasswordAuthErrorCode;
  readonly status: number;

  constructor(code: PasswordAuthErrorCode, message: string, status: number) {
    super(message);
    this.name = "PasswordAuthError";
    this.code = code;
    this.status = status;
  }
}

/** A session, plus the outcome for the link routes. */
export interface PasswordSession extends OAuthTokenResponse {
  refresh_expires_in?: number;
  scope?: string;
  status?: string;
  /** From a password reset: whether the account's other sessions were really
   * ended. False means at least one kind could not be. */
  sessions_ended?: boolean;
}

const FALLBACK_MESSAGES: Partial<Record<PasswordAuthErrorCode, string>> = {
  network_error: "Could not reach Tokamak. Check your connection and try again.",
  internal_error: "Something went wrong. Try again.",
};

async function post<T>(path: string, body: unknown): Promise<{ status: number; data: T }> {
  let response: Response;
  try {
    response = await fetch(`${TOKAMAK_API_BASE_URL}auth/${path}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      // The gateway's auth mount answers cross-origin with credentials; no
      // cookie is needed or set by these routes.
      credentials: "omit",
    });
  } catch {
    throw new PasswordAuthError("network_error", FALLBACK_MESSAGES.network_error!, 0);
  }

  let data: unknown = null;
  try {
    data = await response.json();
  } catch {
    data = null;
  }

  if (!response.ok) {
    const record = (data ?? {}) as { code?: string; error?: string };
    const code = (record.code as PasswordAuthErrorCode | undefined) ??
      (response.status >= 500 ? "identity_provider_unavailable" : "internal_error");
    const message = record.error || FALLBACK_MESSAGES[code] || FALLBACK_MESSAGES.internal_error!;
    throw new PasswordAuthError(code, message, response.status);
  }
  return { status: response.status, data: data as T };
}

export async function passwordLogin(email: string, password: string): Promise<PasswordSession> {
  return (await post<PasswordSession>("password/login", { email, password })).data;
}

export async function registerWithPassword(input: {
  email: string;
  password: string;
  name: string;
}): Promise<void> {
  await post("password/register", input);
}

export async function resendVerificationEmail(email: string): Promise<void> {
  await post("password/verify-email/resend", { email });
}

export async function requestPasswordReset(email: string): Promise<void> {
  await post("password/forgot", { email });
}

/** Confirms the address and signs in. The account's password is required. */
export async function verifyEmail(token: string, password: string): Promise<PasswordSession> {
  return (await post<PasswordSession>("password/verify-email", { token, password })).data;
}

/** What a reset returns. */
export interface ResetOutcome {
  /** A session when the account could be signed in straight away, or null
   * when it has a pending step the hosted sign-in must complete. */
  session: PasswordSession | null;
  /** Whether the other sessions were really ended. A backend that does not
   * say is taken to have ended them, as it always did. */
  sessionsEnded: boolean;
}

/** Sets a new password from a reset link. */
export async function resetPassword(token: string, password: string): Promise<ResetOutcome> {
  const { data } = await post<PasswordSession>("password/reset", { token, password });
  return {
    session: data?.access_token ? data : null,
    sessionsEnded: data?.sessions_ended !== false,
  };
}

/**
 * Reads the signed token from the URL fragment (`#token=...`). Emailed links
 * put it there so it never reaches a server log or Referer header.
 */
export function readLinkToken(hash: string = window.location.hash): string | null {
  const params = new URLSearchParams(hash.replace(/^#/, ""));
  const token = params.get("token");
  return token && token.trim() ? token.trim() : null;
}

/** Minimum length the backend enforces; shown as a hint before submitting. */
export const MIN_PASSWORD_LENGTH = 10;

// ── Sign-in by emailed code ─────────────────────────────────────────────

/** What a code request returns: send the id back with the code. */
export interface EmailCodeChallenge {
  challenge_id: string;
  expires_in: number;
}

/**
 * Asks tokamak-auth to email a one-time code and link. The answer is the same
 * whether or not the address has an account.
 */
export async function startEmailCode(email: string): Promise<EmailCodeChallenge> {
  return (await post<EmailCodeChallenge>("email-code/start", { email })).data;
}

/** Redeems the typed code for a session. */
export async function verifyEmailCode(challengeId: string, code: string): Promise<PasswordSession> {
  return (await post<PasswordSession>("email-code/verify", { challenge_id: challengeId, code })).data;
}

/** Redeems the emailed link for a session. */
export async function verifyEmailLink(challengeId: string, linkSecret: string): Promise<PasswordSession> {
  return (await post<PasswordSession>("email-code/verify", { challenge_id: challengeId, link_secret: linkSecret })).data;
}

/** Reads `#c=<challenge>&s=<secret>` from an emailed sign-in link. */
export function readEmailLoginLink(hash: string = window.location.hash): { challengeId: string; secret: string } | null {
  const params = new URLSearchParams(hash.replace(/^#/, ""));
  const challengeId = params.get("c")?.trim();
  const secret = params.get("s")?.trim();
  return challengeId && secret ? { challengeId, secret } : null;
}

/** Where a work email signs in when its organization uses single sign-on. */
export interface SSODiscovery {
  sso: boolean;
  /** The Keycloak alias to pass as kc_idp_hint. */
  provider?: string;
  display_name?: string;
  enforced?: boolean;
}

/** Asks whether the email's domain belongs to an organization with SSO. */
export async function discoverSSO(email: string): Promise<SSODiscovery> {
  return (await post<SSODiscovery>("sso/discover", { email })).data;
}
