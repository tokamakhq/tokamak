// Setup project: decide how this deployment is signed in to, sign each role in
// once, and save the sessions the flows reuse.
//
// This is also where the suite refuses to run blind. A deployment the suite
// cannot authenticate to fails HERE, naming the credential to provision,
// instead of failing every flow with a login timeout that reads like the
// product being down.
import { rmSync, writeFileSync } from 'node:fs';
import { test as setup, expect } from '@playwright/test';
import { effectiveOrganizationID } from './identity';
import {
  API_URL,
  BASE_URL,
  ROLES,
  type AuthMode,
  type Identity,
  type OrgMembership,
  type Persona,
  type Role,
  type SpaSession,
  type SuiteState,
  apiKeyCredential,
  authFile,
  credential,
  credentialVar,
  decodeJwt,
  ensureAuthDir,
  forcedAuthMode,
  idpReachable,
  loginWithPassword,
  passwordCredentials,
  seedSpaSession,
  stateFile,
  waitForSpaToken,
} from './fixtures';

interface AuthConfig {
  auth_mode: 'oauth' | 'preview_local';
  auth_url: string;
  auth_realm: string;
}

interface TokenResponse {
  access_token: string;
  refresh_token?: string;
}

async function getJson<T>(url: string, headers: Record<string, string> = {}): Promise<{ status: number; body: T | null; text: string }> {
  const r = await fetch(url, { headers: { accept: 'application/json', ...headers } });
  const text = await r.text();
  let body: T | null = null;
  try {
    body = JSON.parse(text) as T;
  } catch {
    body = null;
  }
  return { status: r.status, body, text };
}

/** Who a bearer is, as the gateway sees it. */
async function whoami(bearer: string): Promise<Identity> {
  const me = await getJson<Identity>(`${API_URL}/v1/me/identity`, { Authorization: `Bearer ${bearer}` });
  expect(me.status, `GET /v1/me/identity with the provided credential: ${me.text.slice(0, 200)}`).toBe(200);
  return me.body as Identity;
}

async function memberships(bearer: string): Promise<OrgMembership[]> {
  const r = await getJson<{ data?: OrgMembership[] }>(`${API_URL}/v1/me/organizations`, { Authorization: `Bearer ${bearer}` });
  expect(r.status, `GET /v1/me/organizations: ${r.text.slice(0, 200)}`).toBe(200);
  return r.body?.data ?? [];
}

function sessionFromTokens(tokens: TokenResponse, identity: Identity): SpaSession {
  let claims: Record<string, unknown> = {};
  try {
    claims = decodeJwt(tokens.access_token);
  } catch {
    // An API key is not a JWT; the identity endpoint says who it is instead.
  }
  return {
    user: {
      id: (claims.sub as string) ?? identity.id,
      name: (claims.name as string) ?? identity.name ?? identity.email,
      email: (claims.email as string) ?? identity.email,
      pro: false,
    },
    accessToken: tokens.access_token,
    refreshToken: tokens.refresh_token ?? null,
  };
}

setup('the deployment answers and a sign-in method exists', async ({ page, browser }) => {
  ensureAuthDir();
  for (const role of ROLES) rmSync(authFile(role), { force: true });
  rmSync(stateFile(), { force: true });

  // The web app serves its shell.
  const shell = await page.goto('/login');
  expect(shell?.status() ?? 0, `web app at ${BASE_URL}`).toBeLessThan(500);

  // The gateway says how this deployment authenticates.
  const cfg = await getJson<AuthConfig>(`${API_URL}/v1/auth-config`);
  expect(cfg.status, `GET ${API_URL}/v1/auth-config: ${cfg.text.slice(0, 200)}`).toBe(200);
  const auth = cfg.body as AuthConfig;

  // Pick the mode. Preview needs nothing. Otherwise a password login is
  // preferred where the identity provider is reachable from here, and an API
  // key is the fallback — the only option from a sandbox against dev.
  let mode: AuthMode;
  let idp = false;
  const forced = forcedAuthMode();
  if (forced) {
    mode = forced;
    if (mode === 'preview' && auth.auth_mode !== 'preview_local') {
      throw new Error(`E2E_AUTH_MODE=preview but ${API_URL} runs auth_mode=${auth.auth_mode}`);
    }
    if (mode === 'password') {
      if (!passwordCredentials('owner')) {
        throw new Error(`E2E_AUTH_MODE=password needs ${credentialVar('E2E_USER_EMAIL')} / ${credentialVar('E2E_USER_PASSWORD')}`);
      }
      idp = true;
    }
    if (mode === 'api_key' && !apiKeyCredential('owner')) throw new Error(`E2E_AUTH_MODE=api_key needs ${credentialVar('E2E_API_KEY')}`);
  } else if (auth.auth_mode === 'preview_local') {
    mode = 'preview';
  } else {
    idp = passwordCredentials('owner') ? await idpReachable(auth.auth_url, auth.auth_realm) : false;
    if (idp) mode = 'password';
    else if (apiKeyCredential('owner')) mode = 'api_key';
    else {
      const why = passwordCredentials('owner')
        ? `${credentialVar('E2E_USER_EMAIL')} / ${credentialVar('E2E_USER_PASSWORD')} were provided but the identity provider ${auth.auth_url} is not reachable from here, and no ${credentialVar('E2E_API_KEY')} was provided.`
        : `no ${credentialVar('E2E_API_KEY')} and no ${credentialVar('E2E_USER_EMAIL')} / ${credentialVar('E2E_USER_PASSWORD')} were provided.`;
      throw new Error(
        `${BASE_URL} authenticates through ${auth.auth_url} (auth_mode=${auth.auth_mode}) and ${why} ` +
          `Mint an inference API key as an organization owner on this deployment and declare ${credentialVar('E2E_API_KEY')} under the ` +
          `environment's secrets.`,
      );
    }
  }

  const roles: Role[] = [];
  const personas: Partial<Record<Role, Persona>> = {};
  const bearers: Partial<Record<Role, string>> = {};
  const identities: Partial<Record<Role, Identity>> = {};

  for (const role of ROLES) {
    // Init scripts and local storage belong to one persona only.
    const context = await browser.newContext();
    const page = await context.newPage();
    try {
      let tokens: TokenResponse | null = null;

      const sessionToken = credential(role === 'owner' ? 'E2E_SESSION_TOKEN' : 'E2E_MEMBER_SESSION_TOKEN');
      if (sessionToken) {
        tokens = { access_token: sessionToken };
      } else if (mode === 'preview' && role === 'owner') {
        const r = await fetch(`${API_URL}/auth/preview-login`, {
          method: 'POST',
          headers: { 'content-type': 'application/json' },
        });
        expect(r.status, 'POST /auth/preview-login').toBe(200);
        tokens = (await r.json()) as TokenResponse;
      } else if (mode === 'password' || (idp && passwordCredentials(role))) {
        const creds = passwordCredentials(role);
        if (creds) {
          await loginWithPassword(page, creds.email, creds.password);
          const raw = await page.evaluate(() => window.localStorage.getItem('auth-storage'));
          const state = (JSON.parse(raw ?? '{}') as { state?: { accessToken?: string; refreshToken?: string } }).state;
          tokens = { access_token: state?.accessToken ?? '', refresh_token: state?.refreshToken };
        }
      }
      if (!tokens) {
        const key = apiKeyCredential(role);
        if (key) tokens = { access_token: key };
      }
      if (!tokens?.access_token) continue; // reported as skipped by the flows that need the role

      const identity = await whoami(tokens.access_token);
      if (mode !== 'password' || !passwordCredentials(role)) {
        // Seed the store and load the app once so the saved storage state is
        // exactly what a signed-in browser holds.
        await seedSpaSession(page, sessionFromTokens(tokens, identity));
        await page.goto('/account');
        await waitForSpaToken(page);
      }
      const stored = await page.evaluate(() => JSON.parse(localStorage.getItem('auth-storage') ?? '{}').state?.accessToken);
      expect(stored === tokens.access_token, `${role} browser must retain its own credential`).toBe(true);
      await context.storageState({ path: authFile(role) });
      roles.push(role);
      bearers[role] = tokens.access_token;
      identities[role] = identity;
      personas[role] = { email: identity.email, userId: identity.id, authMethod: identity.auth_method, orgRole: '' };
    } finally {
      await context.close();
    }
  }
  expect(roles, 'at least the owner role must be signed in').toContain('owner');

  // Use the credential's effective organization. An API key stays bound to
  // its organization even when its owner's browser selects another one.
  const owned = await memberships(bearers.owner as string);
  const ownerOrg = effectiveOrganizationID(identities.owner);
  const active = owned.find((o) => o.id === ownerOrg);
  if (!active) {
    throw new Error(
      `the owner credential does not resolve to an organization it belongs to (memberships: ${owned.map((o) => o.public_id).join(', ') || 'none'}); ` +
        `set the session's active organization or provide a key bound to the intended organization`,
    );
  }
  if (!['owner', 'admin'].includes(active.role.toLowerCase())) {
    throw new Error(
      `the "owner" login is a ${active.role} of ${active.name} (${active.public_id}); the suite needs an owner or admin — ` +
        `mint ${credentialVar('E2E_API_KEY')} (or provide ${credentialVar('E2E_USER_EMAIL')} / ${credentialVar('E2E_USER_PASSWORD')}) for a login that owns the organization`,
    );
  }
  personas.owner!.orgRole = active.role;

  // Every other role must act in the same organization, or cross-tenant
  // answers would read as denials.
  for (const role of roles) {
    if (role === 'owner') continue;
    const mine = await memberships(bearers[role] as string);
    const here = mine.find((o) => o.public_id === active.public_id);
    const effectiveOrg = effectiveOrganizationID(identities[role]);
    if (!here || effectiveOrg !== active.id) {
      throw new Error(
        `${role} (${personas[role]?.email}) does not act in ${active.name} (${active.public_id}); ` +
          `every credential must resolve to the organization the owner acts in`,
      );
    }
    personas[role]!.orgRole = here.role;
  }

  const state: SuiteState = {
    mode,
    deploymentAuth: auth.auth_mode,
    roles,
    org: { publicId: active.public_id, id: active.id, name: active.name },
    personas,
  };
  writeFileSync(stateFile(), JSON.stringify(state, null, 2));
  console.log(
    `qa: ${BASE_URL} · api ${API_URL} · auth ${mode} · roles ${roles.join(', ')} · org ${active.name} (${active.public_id})`,
  );
});
