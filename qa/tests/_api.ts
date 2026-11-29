// Shared, deterministic helpers for the API side of the flows. No model, no
// browser: plain fetch against the gateway the SPA calls. Self-contained on
// purpose: the e2e-runner specs import it, and must not pull in the Playwright
// fixtures module (and its import-time URL derivation) with it.

/**
 * The variable a credential is read from: the bare name, or under
 * E2E_CREDENTIAL_SCOPE=STAG `E2E_STAG_<rest>` and nothing else. Mirrors
 * fixtures.ts credentialVar.
 */
function credentialVar(name: string): string {
  const scope = process.env.E2E_CREDENTIAL_SCOPE?.trim();
  if (!scope) return name;
  if (!/^[A-Z][A-Z0-9]*$/.test(scope)) throw new Error(`E2E_CREDENTIAL_SCOPE must be upper-case letters and digits (got "${scope}")`);
  if (!name.startsWith('E2E_')) throw new Error(`not a credential variable: ${name}`);
  return `E2E_${scope}_${name.slice('E2E_'.length)}`;
}

function credential(name: string): string | null {
  const v = process.env[credentialVar(name)];
  return v && v.trim() ? v.trim() : null;
}

/**
 * The gateway origin: E2E_API_URL, or derived from the web origin the same
 * way the Playwright fixtures do (fixtures.ts deriveApiOrigin): the local
 * compose stack publishes the gateway on 8080, `tokamak.sh` is fronted by
 * `api.tokamak.sh`, and `<env>.tokamak.sh` by `api-<env>.tokamak.sh`.
 */
export function apiUrl(): string {
  const explicit = process.env.E2E_API_URL?.trim();
  if (explicit) return explicit.replace(/\/+$/, '');
  const web = process.env.APP_URL ?? process.env.QA_BASE_URL ?? 'http://127.0.0.1:3001';
  const u = new URL(web);
  const local = u.hostname === 'localhost' || u.hostname.endsWith('.localhost') || u.hostname.startsWith('127.') || u.hostname === '[::1]';
  if (local) return `${u.protocol}//localhost:8080`;
  if (u.hostname === 'tokamak.sh') return `${u.protocol}//api.tokamak.sh`;
  const m = /^([a-z0-9-]+)\.(tokamak\.sh|example\.com)$/.exec(u.hostname);
  if (m) return `${u.protocol}//api-${m[1]}.${m[2]}`;
  throw new Error(`cannot derive the gateway origin from ${web}; set E2E_API_URL`);
}

export interface Identity {
  id: string;
  email: string;
  name?: string;
  auth_method?: string;
  api_key_id?: string;
}

/**
 * A bearer for the owner. E2E_API_KEY when the environment provides one (the
 * dev sandbox); otherwise the deployment's preview login, which only a local
 * preview stack answers. Fails loudly, naming what to provision, instead of
 * letting every flow fail with a login timeout that reads like the product
 * being down.
 */
export async function ownerBearer(): Promise<string> {
  const key = credential('E2E_API_KEY');
  if (key) return key;
  const r = await fetch(`${apiUrl()}/auth/preview-login`, { method: 'POST', headers: { 'content-type': 'application/json' } });
  if (r.status !== 200) {
    throw new Error(
      `no ${credentialVar('E2E_API_KEY')} and POST /auth/preview-login answered ${r.status}: provision QA_SECRET_R<id>_${credentialVar('E2E_API_KEY')} on the server`,
    );
  }
  const body = (await r.json()) as { access_token?: string };
  if (!body.access_token) throw new Error('preview-login returned no access_token');
  return body.access_token;
}

export async function whoami(bearer: string): Promise<Identity> {
  const r = await fetch(`${apiUrl()}/v1/me/identity`, { headers: { authorization: `Bearer ${bearer}` } });
  if (r.status !== 200) throw new Error(`GET /v1/me/identity answered ${r.status}: ${(await r.text()).slice(0, 200)}`);
  return (await r.json()) as Identity;
}
