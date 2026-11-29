// Shared plumbing for the Tokamak QA flows.
//
// Everything a flow needs to know about WHERE it runs is here, read from the
// environment a developer or CI sets:
//
//   QA_BASE_URL / PLAYWRIGHT_BASE_URL  the web app's origin
//   E2E_API_URL                        the gateway origin the SPA calls; derived
//                                      from the web origin when unset
//                                      (dev.example.com → api-dev.example.com,
//                                      localhost:3001 → localhost:8080)
//   E2E_API_KEY                        an inference key minted by an organization
//                                      OWNER: a credential for environments where
//                                      the identity provider is not reachable
//   E2E_USER_EMAIL / E2E_USER_PASSWORD an owner login for the real SSO ceremony,
//                                      usable where Keycloak is reachable
//   E2E_MEMBER_API_KEY, or
//   E2E_MEMBER_EMAIL / E2E_MEMBER_PASSWORD
//                                      the same, for a plain member of the SAME
//                                      organization; unlocks the member row of the
//                                      RBAC flow
//   E2E_AGENT_API_KEY                  a key of an existing agent (service account)
//                                      in that organization; the inference flow
//                                      calls models as it
//   E2E_INFERENCE_MODEL                the catalog model the inference flow calls;
//                                      a cheap one the deployment actually serves
//   E2E_CREDENTIAL_SCOPE               names the environment's credential set:
//                                      with `STAG`, every credential above is read
//                                      ONLY as E2E_STAG_<rest> (E2E_STAG_API_KEY,
//                                      E2E_STAG_MEMBER_API_KEY, …), so one set of
//                                      secrets cannot leak into another environment.
//
// Three ways to be signed in, decided once in seed.spec.ts:
//   preview   the deployment's auth runs in preview mode (a local compose stack
//             with compose.preview.yml). POST /auth/preview-login mints a session
//             for dev@tokamak.local, an owner; no credentials.
//   password  a real deployment whose identity provider this machine can reach.
//             The session comes from the SSO login form, and API calls carry the
//             session's bearer.
//   api_key   a real deployment whose identity provider this machine cannot
//             reach (a sandbox against dev). The key is seeded as the SPA's
//             session — the gateway accepts it as a bearer on every route the
//             SPA calls — and API calls carry it too.
// Roles without a way to sign in are reported as skipped, never as passed.
import { randomBytes } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { request, test, type APIRequestContext, type Page } from '@playwright/test';

export const BASE_URL = (
  process.env.QA_BASE_URL ??
  process.env.PLAYWRIGHT_BASE_URL ??
  'http://localhost:3001'
).replace(/\/+$/, '');

/**
 * The gateway origin for a web origin, when E2E_API_URL does not say. Local
 * stacks publish the gateway on :8080; deployments follow the
 * `<env>.tokamak.sh` → `api-<env>.tokamak.sh` convention, with the apex
 * mapping to `api.tokamak.sh`. Anything else must be named explicitly — a
 * guess here would send every API call to the wrong backend and every flow
 * would read as the product being down.
 */
function deriveApiOrigin(web: string): string {
  const u = new URL(web);
  if (isLocalTarget(web)) return `${u.protocol}//localhost:8080`;
  if (u.hostname === 'tokamak.sh') return `${u.protocol}//api.tokamak.sh`;
  const m = /^([a-z0-9-]+)\.(tokamak\.sh|example\.com)$/.exec(u.hostname);
  if (m) return `${u.protocol}//api-${m[1]}.${m[2]}`;
  throw new Error(`cannot derive the gateway origin from ${web}; set E2E_API_URL`);
}

export const API_URL = (process.env.E2E_API_URL ?? deriveApiOrigin(BASE_URL)).replace(/\/+$/, '');

/**
 * Whether a URL points at a local development target (loopback, *.localhost),
 * where a self-signed certificate is normal. Everywhere else TLS is verified:
 * real credentials cross the wire, and skipping validation would hand a login
 * to any interposed endpoint.
 */
export function isLocalTarget(url: string): boolean {
  const host = new URL(url).hostname;
  return host === 'localhost' || host.endsWith('.localhost') || host.startsWith('127.') || host === '[::1]';
}

/** The two standings the flows distinguish. Other fixture journeys also cover billing_admin and personal accounts. */
export type Role = 'owner' | 'member';
export const ROLES: Role[] = ['owner', 'member'];

export type AuthMode = 'preview' | 'password' | 'api_key';

/**
 * E2E_AUTH_MODE forces the sign-in method instead of detecting it, so a
 * developer can run the suite the way a sandbox will — `api_key` against a
 * local preview stack, with a locally minted key — before provisioning the
 * real secret. Anything else is rejected by the seed.
 */
export function forcedAuthMode(): AuthMode | null {
  const v = process.env.E2E_AUTH_MODE?.trim();
  if (!v) return null;
  if (v === 'preview' || v === 'password' || v === 'api_key') return v;
  throw new Error(`E2E_AUTH_MODE must be preview, password or api_key (got "${v}")`);
}

/** Unique per process, so anything the suite leaves behind names the run that made it. */
export const RUN_ID = `${Date.now().toString(36)}${randomBytes(2).toString('hex')}`;

// --------------------------------------------------------------- state files

export const AUTH_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '.auth');

export function authFile(role: Role): string {
  return path.join(AUTH_DIR, `${role}.json`);
}

export function stateFile(): string {
  return path.join(AUTH_DIR, 'suite.json');
}

export function ensureAuthDir(): void {
  mkdirSync(AUTH_DIR, { recursive: true });
}

/** A signed-in role as the deployment sees it: GET /v1/me/identity plus its org role. */
export interface Persona {
  email: string;
  userId: string;
  /** `jwt` or `api_key` — what the gateway reports for this session's credential. */
  authMethod: string;
  /** The role GET /v1/me/organizations reports in the organization the flows act in. */
  orgRole: string;
}

/** Written by seed.spec.ts; read by everything else. */
export interface SuiteState {
  /** How the suite signed in. */
  mode: AuthMode;
  /**
   * How the DEPLOYMENT authenticates (GET /v1/auth-config). Distinct from
   * `mode`: with E2E_AUTH_MODE=api_key against a preview stack the suite
   * holds a key while the app still signs every visitor in by itself, and the
   * unauthenticated-visitor scenarios must key off the deployment, not the
   * suite.
   */
  deploymentAuth: 'oauth' | 'preview_local';
  /** Roles a session exists for. */
  roles: Role[];
  /** The organization the flows act in: its public id (org_…), numeric id and name. */
  org: { publicId: string; id: number; name: string };
  personas: Partial<Record<Role, Persona>>;
}

export function loadState(): SuiteState {
  const p = stateFile();
  if (!existsSync(p)) {
    throw new Error(`no suite state at ${p}: the setup project (tests/seed.spec.ts) must run first`);
  }
  return JSON.parse(readFileSync(p, 'utf8')) as SuiteState;
}

// ----------------------------------------------------------------- credentials

/**
 * The variable a credential is read from. Unscoped, the name itself; under
 * E2E_CREDENTIAL_SCOPE=STAG, `E2E_API_KEY` is read as `E2E_STAG_API_KEY` and
 * nothing else — no fallback to the bare name, because a fallback is exactly
 * how one environment's key would end up driving another environment.
 */
export function credentialVar(name: string): string {
  const scope = process.env.E2E_CREDENTIAL_SCOPE?.trim();
  if (!scope) return name;
  if (!/^[A-Z][A-Z0-9]*$/.test(scope)) throw new Error(`E2E_CREDENTIAL_SCOPE must be upper-case letters and digits (got "${scope}")`);
  if (!name.startsWith('E2E_')) throw new Error(`not a credential variable: ${name}`);
  return `E2E_${scope}_${name.slice('E2E_'.length)}`;
}

/** A credential's value, trimmed; null when unset or blank. */
export function credential(name: string): string | null {
  const v = process.env[credentialVar(name)];
  return v && v.trim() ? v.trim() : null;
}

export function passwordCredentials(role: Role): { email: string; password: string } | null {
  const prefix = role === 'owner' ? 'E2E_USER' : 'E2E_MEMBER';
  const email = credential(`${prefix}_EMAIL`);
  const password = credential(`${prefix}_PASSWORD`);
  return email && password ? { email, password } : null;
}

export function apiKeyCredential(role: Role): string | null {
  return credential(role === 'owner' ? 'E2E_API_KEY' : 'E2E_MEMBER_API_KEY');
}

// ------------------------------------------------------------------- sessions

/** What the SPA's zustand `persist` middleware writes under `auth-storage` (stores/auth-store.ts). */
export interface SpaSession {
  user: { id: string; name: string; email: string; avatar?: string; pro: boolean };
  accessToken: string;
  refreshToken: string | null;
}

/**
 * Seed a session the way the SPA itself stores one, so the next navigation
 * finds the store hydrated and authenticated. Shape mirrors auth-store.ts;
 * a drift there shows up here as the login flow landing on /login.
 */
export async function seedSpaSession(page: Page, session: SpaSession): Promise<void> {
  await page.addInitScript(
    ({ session }) => {
      window.localStorage.setItem(
        'auth-storage',
        JSON.stringify({
          state: {
            user: session.user,
            isAuthenticated: true,
            accessToken: session.accessToken,
            refreshToken: session.refreshToken,
            isImpersonating: false,
            originalAdmin: null,
          },
          version: 0,
        }),
      );
    },
    { session },
  );
}

/** Read the claims of a JWT (no verification — a test helper). */
export function decodeJwt(token: string): Record<string, unknown> {
  const parts = token.split('.');
  if (parts.length !== 3) throw new Error('not a JWT');
  return JSON.parse(Buffer.from(parts[1].replace(/-/g, '+').replace(/_/g, '/'), 'base64').toString('utf8')) as Record<
    string,
    unknown
  >;
}

/**
 * Whether the identity provider a deployment names is reachable from HERE.
 * a deployment's Keycloak may resolve to a private address, so a sandbox
 * outside that network must not attempt the SSO ceremony there: it would time out in the
 * browser and read as the product being down.
 */
export async function idpReachable(authUrl: string, realm: string): Promise<boolean> {
  try {
    const r = await fetch(`${authUrl.replace(/\/+$/, '')}/realms/${realm}/.well-known/openid-configuration`, {
      signal: AbortSignal.timeout(8_000),
    });
    return r.ok;
  } catch {
    return false;
  }
}

/**
 * Sign in through the real SSO ceremony. The SPA sends the browser straight to
 * Keycloak with `kc_idp_hint=google` and `prompt=select_account`, so a human
 * goes login → Google → back without seeing Keycloak. A password login needs
 * Keycloak's own form, which that hint skips, so the authorization request is
 * rewritten in flight to drop both parameters. Nothing else changes — PKCE
 * state and redirect_uri are the SPA's — and Keycloak renders the page a user
 * without the hint would get: the username/password form beside the provider
 * buttons.
 */
export async function loginWithPassword(page: Page, email: string, password: string): Promise<void> {
  await page.route(/\/protocol\/openid-connect\/auth(\?|$)/, async (route) => {
    const target = new URL(route.request().url());
    target.searchParams.delete('kc_idp_hint');
    target.searchParams.delete('prompt');
    await route.continue({ url: target.toString() });
  });
  await page.goto('/login');
  await page.getByRole('button', { name: /continue with google/i }).click();
  const user = page.locator('#username, input[name="username"], input[name="email"]').first();
  await user.waitFor({ timeout: 30_000 });
  await user.fill(email);
  await page.locator('#password, input[name="password"]').first().fill(password);
  await page.locator('#kc-login, button[type="submit"]').first().click();
  // Back on the app, signed in: the callback route exchanges the code and
  // navigates away from /auth/callback and /login once the store says so.
  const origin = new URL(BASE_URL).origin;
  await page.waitForURL(
    (url) => url.origin === origin && !url.pathname.startsWith('/login') && !url.pathname.startsWith('/auth/'),
    { timeout: 60_000 },
  );
  await waitForSpaToken(page);
}

/**
 * Wait for the SPA to hold an access token. The post-login redirect lands
 * before the store has finished writing it; a storage snapshot taken on
 * arrival would capture a session with no token, and every later API call
 * would fail as unauthorized.
 */
export async function waitForSpaToken(page: Page): Promise<void> {
  await page.waitForFunction(
    () => {
      const raw = window.localStorage.getItem('auth-storage');
      if (!raw) return false;
      const state = (JSON.parse(raw) as { state?: { accessToken?: string | null } }).state;
      return Boolean(state?.accessToken);
    },
    undefined,
    { timeout: 30_000 },
  );
}

// ------------------------------------------------------------------------ API

function readSpaStore(role: Role): { accessToken?: string | null } {
  const state = JSON.parse(readFileSync(authFile(role), 'utf8')) as {
    origins?: { origin: string; localStorage: { name: string; value: string }[] }[];
  };
  for (const o of state.origins ?? []) {
    const item = o.localStorage.find((e) => e.name === 'auth-storage');
    if (item) return (JSON.parse(item.value) as { state: { accessToken?: string | null } }).state;
  }
  return {};
}

/** The bearer the SPA itself would send for this role's session. */
export function bearerFor(role: Role): string {
  const token = readSpaStore(role).accessToken;
  if (!token) throw new Error(`no session for ${role}: the setup project did not sign this role in`);
  return token;
}

export function apiHeaders(role: Role): Record<string, string> {
  return { Authorization: `Bearer ${bearerFor(role)}` };
}

/** An API client speaking as the role, at the gateway the SPA uses. */
export async function apiFor(role: Role): Promise<APIRequestContext> {
  return request.newContext({
    baseURL: API_URL,
    extraHTTPHeaders: { ...apiHeaders(role), accept: 'application/json' },
    ignoreHTTPSErrors: isLocalTarget(API_URL),
  });
}

/** An API client with no credential at all. */
export async function anonymousApi(): Promise<APIRequestContext> {
  return request.newContext({
    baseURL: API_URL,
    extraHTTPHeaders: { accept: 'application/json' },
    ignoreHTTPSErrors: isLocalTarget(API_URL),
  });
}

/** An API client presenting an arbitrary bearer (an API key under test, say). */
export async function apiWithBearer(token: string): Promise<APIRequestContext> {
  return request.newContext({
    baseURL: API_URL,
    extraHTTPHeaders: { Authorization: `Bearer ${token}`, accept: 'application/json' },
    ignoreHTTPSErrors: isLocalTarget(API_URL),
  });
}

// ------------------------------------------------------------- page evidence

/**
 * Record every server error the gateway answers while a page is driven. A
 * page that renders is not a pass: the SPA falls back to a second endpoint
 * when the first 500s, so the screen looks healthy while the network is full
 * of errors. The recorded list is the finding.
 *
 * One answer is not a failure: a 503 whose body says an optional capability is
 * switched off by configuration (see CONFIGURED_OFF). The page is built to show
 * that state, so it is recorded as a test annotation, never dropped silently.
 * Read the result through `settle()`, which waits for those bodies.
 */
export function watchServerErrors(page: Page): { errors: string[]; settle: () => Promise<string[]> } {
  const api = new URL(API_URL).host;
  const errors: string[] = [];
  const pending: Promise<void>[] = [];
  page.on('response', (res) => {
    let host = '';
    try {
      host = new URL(res.url()).host;
    } catch {
      return;
    }
    if (host !== api || res.status() < 500) return;
    const line = `${res.status()} ${res.request().method()} ${res.url()}`;
    errors.push(line);
    if (res.status() !== 503) return;
    pending.push(
      res
        .json()
        .then((body: { code?: string; error?: string }) => {
          const reason = configuredOff(body);
          if (!reason) return;
          errors.splice(errors.indexOf(line), 1);
          try {
            test.info().annotations.push({ type: 'configured off', description: `${line}: ${reason}` });
          } catch {
            // Outside a running test there is nowhere to record it.
          }
        })
        .catch(() => {}),
    );
  });
  return {
    errors,
    settle: async () => {
      await Promise.all(pending);
      return errors;
    },
  };
}

/**
 * 503 answers that name a configuration choice rather than a fault: the
 * deployment or the organization has not set an optional capability up. Each
 * entry is a `code` plus the exact error prefixes that mean "not configured";
 * the same code with any other message (a real outage) still fails the page.
 */
const CONFIGURED_OFF: Record<string, string[]> = {
  // Insights prompt summaries (core usage handler): no generator on this
  // deployment, or no summary model picked for the organization.
  summaries_unavailable: ['prompt summaries are not configured', 'no summary model is selected for this organization'],
};

function configuredOff(body: { code?: string; error?: string }): string | null {
  const prefixes = body.code ? CONFIGURED_OFF[body.code] : undefined;
  if (!prefixes || !body.error) return null;
  return prefixes.some((prefix) => body.error!.startsWith(prefix)) ? `${body.code}: ${body.error}` : null;
}

/** The shapes the flows read. Kept minimal on purpose: a flow asserts the fields it needs, not the whole contract. */
export interface Identity {
  id: string;
  email: string;
  name?: string;
  auth_method: string;
  api_key_id?: string;
  active_organization_id?: number;
  organization_id?: number;
  is_admin?: boolean;
}

export interface OrgMembership {
  id: number;
  public_id: string;
  name: string;
  role: string;
  active: boolean;
}

export interface ApiKeyRecord {
  id: string;
  name: string;
  status: string;
  key?: string;
  revoked_at?: string;
  organization_id?: number;
}
