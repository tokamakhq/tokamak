/**
 * The console's half of Tokamak's email-and-password sign-in: sign-in only.
 * Sign-up, email confirmation and password reset live in the customer app;
 * the console links there instead of duplicating them.
 *
 * Keycloak stays the credential store: the session is the same OIDC token
 * pair the redirect flow returns, stored and refreshed the same way.
 */

declare const TOKAMAK_API_BASE_URL: string;

export class PasswordAuthError extends Error {
  readonly code: string;
  readonly status: number;

  constructor(code: string, message: string, status: number) {
    super(message);
    this.name = "PasswordAuthError";
    this.code = code;
    this.status = status;
  }
}

export async function passwordLogin(email: string, password: string): Promise<OAuthTokenResponse> {
  let response: Response;
  try {
    response = await fetch(`${TOKAMAK_API_BASE_URL}auth/password/login`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ email, password }),
      credentials: "omit",
    });
  } catch {
    throw new PasswordAuthError("network_error", "Could not reach Tokamak. Check your connection and try again.", 0);
  }
  let data: unknown = null;
  try {
    data = await response.json();
  } catch {
    data = null;
  }
  if (!response.ok) {
    const record = (data ?? {}) as { code?: string; error?: string };
    const code = record.code ?? (response.status >= 500 ? "identity_provider_unavailable" : "internal_error");
    throw new PasswordAuthError(code, record.error || "Sign-in failed. Try again.", response.status);
  }
  return data as OAuthTokenResponse;
}

async function postAuth<T>(path: string, body: unknown): Promise<T> {
  let response: Response;
  try {
    response = await fetch(`${TOKAMAK_API_BASE_URL}auth/${path}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      credentials: "omit",
    });
  } catch {
    throw new PasswordAuthError("network_error", "Could not reach Tokamak. Check your connection and try again.", 0);
  }
  let data: unknown = null;
  try {
    data = await response.json();
  } catch {
    data = null;
  }
  if (!response.ok) {
    const record = (data ?? {}) as { code?: string; error?: string };
    const code = record.code ?? (response.status >= 500 ? "identity_provider_unavailable" : "internal_error");
    throw new PasswordAuthError(code, record.error || "Sign-in failed. Try again.", response.status);
  }
  return data as T;
}

/** Emails a one-time sign-in code. Same answer for every address. */
export async function startEmailCode(email: string): Promise<{ challenge_id: string; expires_in: number }> {
  return postAuth("email-code/start", { email });
}

/** Redeems the typed code for a (Tokamak-issued) session. */
export async function verifyEmailCode(challengeId: string, code: string): Promise<OAuthTokenResponse> {
  return postAuth("email-code/verify", { challenge_id: challengeId, code });
}
