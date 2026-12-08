/**
 * OAuth 2.0 PKCE (Proof Key for Code Exchange) utilities for Keycloak integration
 */

import { LOCAL_STORAGE_KEY, URL_PARAM_VALUE, ROUTE } from "@/constants";
import { getAuthConfig, type IdentityProvider } from "@/services/auth-config-service";
import { isAllowedExternalRedirect } from "./external-redirect";

declare const TOKAMAK_API_BASE_URL: string;

/**
 * Generate a cryptographically secure random string for OAuth state/verifier
 */
function generateRandomString(length: number): string {
  const charset =
    "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~";
  const randomValues = new Uint8Array(length);
  crypto.getRandomValues(randomValues);
  return Array.from(randomValues)
    .map((val) => charset[val % charset.length])
    .join("");
}

/**
 * Generate SHA-256 hash of the code verifier for PKCE challenge
 */
async function sha256(plain: string): Promise<ArrayBuffer> {
  const encoder = new TextEncoder();
  const data = encoder.encode(plain);
  return crypto.subtle.digest("SHA-256", data);
}

/**
 * Base64-URL encode the hash
 */
function base64URLEncode(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  let binary = "";
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=/g, "");
}

/**
 * Generate PKCE code verifier and challenge
 */
export async function generatePKCE() {
  const codeVerifier = generateRandomString(128);
  const hashed = await sha256(codeVerifier);
  const codeChallenge = base64URLEncode(hashed);
  return { codeVerifier, codeChallenge };
}

/**
 * Generate OAuth state parameter
 */
export function generateState(): string {
  return generateRandomString(32);
}

type OAuthFlow = {
  codeVerifier: string;
  redirectUrl?: string;
  directGoogle?: boolean;
  createdAt: number;
};

const oauthFlowTTL = 10 * 60 * 1000;
const oauthStatePattern = /^[A-Za-z0-9._~-]{32}$/;

export function storeOAuthState(data: {
  state: string;
  codeVerifier: string;
  redirectUrl?: string;
  directGoogle?: boolean;
}) {
  if (!oauthStatePattern.test(data.state)) {
    throw new Error("Invalid OAuth state");
  }
  const localRedirect = data.redirectUrl?.startsWith("/") &&
    !data.redirectUrl.startsWith("//") &&
    !Array.from(data.redirectUrl).some(
      (character) => character === "\\" || character.charCodeAt(0) <= 32,
    );
  const redirectUrl = (localRedirect || (data.redirectUrl && isAllowedExternalRedirect(data.redirectUrl)))
    ? data.redirectUrl
    : undefined;
  sessionStorage.setItem(
    `${LOCAL_STORAGE_KEY.OAUTH_STATE}:${data.state}`,
    JSON.stringify({
      codeVerifier: data.codeVerifier,
      redirectUrl,
      createdAt: Date.now(),
      ...(data.directGoogle && { directGoogle: true }),
    } satisfies OAuthFlow),
  );
  localStorage.removeItem(LOCAL_STORAGE_KEY.OAUTH_STATE);
  localStorage.removeItem(LOCAL_STORAGE_KEY.OAUTH_CODE_VERIFIER);
  localStorage.removeItem(LOCAL_STORAGE_KEY.OAUTH_REDIRECT_URL);
}

export function retrieveOAuthState(state: string): {
  codeVerifier: string;
  redirectUrl?: string;
  directGoogle?: boolean;
} | null {
  if (!oauthStatePattern.test(state)) return null;
  try {
    const key = `${LOCAL_STORAGE_KEY.OAUTH_STATE}:${state}`;
    const stored = sessionStorage.getItem(key);
    if (!stored) return null;
    sessionStorage.removeItem(key);
    const flow: unknown = JSON.parse(stored);
    if (!flow || typeof flow !== "object") return null;
    const { codeVerifier, redirectUrl, createdAt, directGoogle } = flow as Partial<OAuthFlow>;
    if (
      typeof codeVerifier !== "string" ||
      !/^[A-Za-z0-9._~-]{43,128}$/.test(codeVerifier) ||
      typeof createdAt !== "number" ||
      !Number.isFinite(createdAt) ||
      createdAt > Date.now() ||
      Date.now() - createdAt >= oauthFlowTTL ||
      (redirectUrl !== undefined && typeof redirectUrl !== "string") ||
      (directGoogle !== undefined && typeof directGoogle !== "boolean")
    ) return null;
    return { codeVerifier, redirectUrl, ...(directGoogle && { directGoogle: true }) };
  } catch {
    return null;
  }
}

/**
 * Build the Keycloak authorization URL for a brokered identity provider.
 *
 * `provider` becomes `kc_idp_hint`, which sends the browser straight to that
 * provider instead of Keycloak's own page. Passing `null` omits the hint and
 * lands on the realm's hosted sign-in, which is the fallback when an account
 * has a step only Keycloak can complete (for example an administrator-
 * required one-time-password setup).
 */
export async function buildIdpAuthUrl(
  provider: IdentityProvider | string | null,
  redirectUrl?: string,
  loginHint?: string,
): Promise<string> {
  const cfg = await getAuthConfig();
  const { codeVerifier, codeChallenge } = await generatePKCE();
  const state = generateState();

  if (provider === "google" && cfg.google_direct && !loginHint) {
    const response = await postGoogle("start", { state, code_challenge: codeChallenge });
    if (!response.ok) throw new Error("Google sign-in could not start.");
    const { authorization_url } = await response.json() as { authorization_url: string };
    const url = new URL(authorization_url);
    if (url.origin !== "https://accounts.google.com" || url.pathname !== "/o/oauth2/v2/auth") {
      throw new Error("Invalid Google sign-in redirect.");
    }
    storeOAuthState({ state, codeVerifier, redirectUrl, directGoogle: true });
    return url.href;
  }
  storeOAuthState({ state, codeVerifier, redirectUrl });

  const authEndpoint = `${cfg.auth_url}/realms/${cfg.auth_realm}/protocol/openid-connect/auth`;

  const params = new URLSearchParams({
    client_id: cfg.auth_client_id,
    redirect_uri: cfg.oauth_redirect_uri,
    response_type: "code",
    scope: "openid profile email",
    state,
    code_challenge: codeChallenge,
    code_challenge_method: "S256",
  });
  if (provider) {
    params.set("kc_idp_hint", provider);
  }
  if (provider === "google" || provider === "microsoft") {
    // Both providers honour select_account, so a person signed in to several
    // Google or Microsoft accounts is asked which one to use.
    params.set("prompt", "select_account");
  }
  if (loginHint) {
    // An organization's own provider (single sign-on) receives the address
    // the person typed, so they are not asked for it twice.
    params.set("login_hint", loginHint);
  }

  return `${authEndpoint}?${params.toString()}`;
}

/**
 * Build Keycloak authorization URL for Google login
 */
export async function buildGoogleAuthUrl(
  redirectUrl?: string,
): Promise<string> {
  return buildIdpAuthUrl("google", redirectUrl);
}

/**
 * The token grants the browser is allowed to ask the backend to perform.
 * `client_id` and `redirect_uri` are deliberately absent: the backend fills
 * those in from its own config so a caller cannot redirect a code elsewhere.
 */
type OIDCTokenGrant =
  | { grant_type: "authorization_code"; code: string; code_verifier: string }
  | { grant_type: "refresh_token"; refresh_token: string };

/**
 * POST a grant to the backend's token proxy.
 *
 * This goes to Tokamak's own origin, NOT straight to Keycloak, and that is
 * load-bearing rather than incidental. A deployment can serve the app from a
 * public origin while Keycloak resolves to a private network address, and Chrome refuses
 * a public-origin `fetch()` aimed at a local-address subresource unless the
 * user has granted a per-origin, per-Chrome-profile permission — killing the
 * request with `net::ERR_FAILED` and "Permission was denied for this request
 * to access the `local` address space". The login-page redirect is a top-level
 * navigation and so is never blocked, which is why the symptom used to be a
 * perfectly good authorization code that could never be redeemed.
 *
 * Talking only to our own origin also keeps the code exchange off the
 * `getAuthConfig()` path, so a slow config probe can no longer eat into
 * Keycloak's 60-second authorization-code lifetime.
 */
async function postOIDCTokenGrant(
  grant: OIDCTokenGrant,
  failureLabel: string,
): Promise<OAuthTokenResponse> {
  const response = await fetch(`${TOKAMAK_API_BASE_URL}v1/auth/oidc/token`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify(grant),
  });

  if (!response.ok) {
    // Do not carry provider response bodies into UI errors or telemetry: they
    // can echo authorization codes, verifiers or other credential material.
    throw new Error(`${failureLabel} failed (${response.status})`);
  }

  return response.json();
}

function postGoogle(action: "start" | "token" | "link", body: Record<string, string>) {
  return fetch(`${TOKAMAK_API_BASE_URL}auth/google/${action}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    credentials: "include",
    body: JSON.stringify(body),
  });
}

export async function exchangeGoogleCode(
  code: string,
  state: string,
  codeVerifier: string,
): Promise<{ tokens: OAuthTokenResponse } | { linkEmail: string }> {
  const response = await postGoogle("token", { code, state, code_verifier: codeVerifier });
  if (response.status === 409) {
    const body = await response.json() as { code?: unknown; email?: unknown };
    if (body.code === "google_link_required" && typeof body.email === "string") {
      return { linkEmail: body.email };
    }
  }
  if (!response.ok) throw new Error("Google sign-in could not be verified.");
  return { tokens: await response.json() as OAuthTokenResponse };
}

export class GoogleLinkError extends Error {}

export async function linkGoogleAccount(password: string): Promise<OAuthTokenResponse> {
  const response = await postGoogle("link", { password });
  if (!response.ok) {
    const details = await response.json().catch(() => null) as { code?: unknown } | null;
    switch (details?.code) {
      case "google_link_expired":
        throw new GoogleLinkError("This Google sign-in has expired. Return to sign-in and start again.");
      case "invalid_credentials":
        throw new GoogleLinkError("That Tokamak password was rejected. Check your password and try again.");
      case "rate_limited":
        throw new GoogleLinkError("Too many attempts. Wait a minute and try again.");
      default:
        throw new GoogleLinkError("Your Google account could not be linked. Return to sign-in and start again.");
    }
  }
  return response.json();
}

/** Exchange a brokered authorization code for tokens. */
export async function exchangeCodeForTokens(
  code: string,
  codeVerifier: string,
): Promise<OAuthTokenResponse> {
  return postOIDCTokenGrant(
    { grant_type: "authorization_code", code, code_verifier: codeVerifier },
    "Token exchange",
  );
}

/**
 * Refresh Keycloak access token using refresh_token grant
 */
export async function refreshKeycloakToken(
  refreshToken: string,
): Promise<OAuthTokenResponse> {
  return postOIDCTokenGrant(
    { grant_type: "refresh_token", refresh_token: refreshToken },
    "Token refresh",
  );
}

/**
 * Refresh locally issued Tokamak tokens via the backend refresh endpoint.
 */
export async function refreshLocalToken(
  refreshToken: string,
): Promise<OAuthTokenResponse> {
  const response = await fetch(`${TOKAMAK_API_BASE_URL}auth/refresh-token`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ refresh_token: refreshToken }),
    credentials: "include",
  });

  if (!response.ok) {
    throw new Error(`Local token refresh failed (${response.status})`);
  }

  return response.json();
}

/**
 * Bootstrap a local preview session inside sandbox previews.
 */
export async function previewLogin(): Promise<OAuthTokenResponse> {
  const response = await fetch(`${TOKAMAK_API_BASE_URL}auth/preview-login`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    credentials: "include",
  });

  if (!response.ok) {
    throw new Error(`Preview login failed (${response.status})`);
  }

  return response.json();
}

/**
 * Whether a session token was issued by Tokamak itself (HS256: preview
 * login and emailed-code sign-in) rather than by Keycloak (RS256: Google,
 * Microsoft, password). The two refresh through different endpoints, and one
 * deployment can hold both kinds, so the token decides, not the deployment
 * mode. Returns null when the header cannot be read.
 */
export function isSelfIssuedSession(accessToken: string | null | undefined): boolean | null {
  if (!accessToken) return null;
  try {
    const header = JSON.parse(atob(accessToken.split(".")[0].replace(/-/g, "+").replace(/_/g, "/"))) as { alg?: unknown };
    if (typeof header.alg !== "string") return null;
    return header.alg.startsWith("HS");
  } catch {
    return null;
  }
}

/**
 * Decode JWT token to extract user info (without verification)
 * Note: This is for reading claims only. Token validation happens server-side.
 */
export function decodeJWT(token: string): Record<string, unknown> {
  try {
    const parts = token.split(".");
    if (parts.length !== 3) {
      throw new Error("Invalid JWT format");
    }

    const payload = parts[1];
    const binaryString = atob(payload.replace(/-/g, "+").replace(/_/g, "/"));
    const bytes = new Uint8Array(binaryString.length);
    for (let i = 0; i < binaryString.length; i++) {
      bytes[i] = binaryString.charCodeAt(i);
    }
    const decoder = new TextDecoder("utf-8");
    const decoded = decoder.decode(bytes);
    return JSON.parse(decoded);
  } catch (error) {
    // JWT decode error
    throw new Error("Failed to decode JWT token");
  }
}

// Loopback-redirect validation lives in ./external-redirect so it stays unit
// testable without pulling this file's auth-config dependencies.
export { isAllowedExternalRedirect };

/**
 * Resolves the post-login redirect destination from the current URL.
 * Returns undefined when no redirect is needed (e.g., plain homepage login).
 */
export function resolveLoginRedirect(): string | undefined {
  const url = new URL(window.location.href);
  const redirectParam = url.searchParams.get("redirect");
  const loginType = url.searchParams.get("type");

  if (loginType === URL_PARAM_VALUE.CLI) {
    return ROUTE.AUTH_CLI_CALLBACK;
  }

  if (
    redirectParam &&
    (redirectParam.startsWith("/") || isAllowedExternalRedirect(redirectParam))
  ) {
    return redirectParam;
  }

  return undefined;
}

/**
 * Extract user information from OAuth tokens
 */
export function extractUserFromTokens(
  tokens: OAuthTokenResponse,
): User & { accessToken: string; refreshToken: string } {
  const claims = decodeJWT(tokens.access_token);

  return {
    id: (claims.sub as string) || "",
    name:
      (claims.name as string) || (claims.preferred_username as string) || "",
    email: (claims.email as string) || "",
    avatar: (claims.picture as string) || undefined,
    pro: false,
    accessToken: tokens.access_token,
    refreshToken: tokens.refresh_token,
  };
}
