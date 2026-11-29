// Flow: Every customer page renders (qa/flows/10-page-sweep.md)
//
// Flows 02 and 05 pin the pages a journey depends on, with their headings.
// This one is the net under them: every static route the web app ships is
// opened as the owner and must render without a 5xx behind it, an uncaught
// exception in the page, the router's error screen, or a bounce to /login.
//
// The route list is read from tokamak-web/src/routes at collection time, so a
// page added to the app is swept on the next run without anyone editing this
// file. Dynamic routes ($id segments) need an object to point at and are left
// to the flows that create one; the sign-in, OAuth callback and invitation
// routes belong to the login flow.
import { existsSync, readdirSync, statSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';
import { API_URL, BASE_URL, apiFor, authFile, credentialVar, loadState, watchServerErrors } from './fixtures';

const ROUTES_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'tokamak-web', 'src', 'routes');

/** Routes another flow owns, or that start a ceremony instead of rendering a page. */
const EXCLUDED = [/^\/login$/, /^\/auth(\/|$)/, /^\/invites(\/|$)/, /^\/cli\/authorize$/];

/**
 * A TanStack file route as a URL path: `.` and `/` separate segments, a
 * trailing `_` only un-nests the layout, `index` is the parent path, and a
 * leading `_` is a pathless layout. Returns null for a dynamic route.
 */
export function routePath(file: string): string | null {
  const segments: string[] = [];
  for (const raw of file.replace(/\.tsx$/, '').split(/[/.]/)) {
    if (raw.startsWith('$')) return null;
    const seg = raw.replace(/_$/, '');
    if (seg === 'index' || seg.startsWith('_') || seg === '') continue;
    segments.push(seg);
  }
  return `/${segments.join('/')}`;
}

function staticRoutes(): string[] {
  if (!existsSync(ROUTES_DIR)) return [];
  const files: string[] = [];
  const walk = (dir: string) => {
    for (const name of readdirSync(dir)) {
      const full = path.join(dir, name);
      if (statSync(full).isDirectory()) walk(full);
      else if (name.endsWith('.tsx') && !/\.(test|spec|stories)\.tsx$/.test(name) && name !== '__root.tsx') {
        files.push(path.relative(ROUTES_DIR, full).split(path.sep).join('/'));
      }
    }
  };
  walk(ROUTES_DIR);
  const paths = new Set<string>();
  for (const f of files) {
    const p = routePath(f);
    if (p && !EXCLUDED.some((re) => re.test(p))) paths.add(p);
  }
  return [...paths].sort();
}

const ROUTES = staticRoutes();

/** Of these gateway paths, the ones that refuse the owner's credential because it is not a person's account login. */
async function accountLoginOnly(paths: string[]): Promise<string[]> {
  if (!paths.length) return [];
  const api = await apiFor('owner');
  const out: string[] = [];
  try {
    for (const p of paths) {
      const r = await api.get(p);
      if (r.status() === 401 && /account login required/i.test(await r.text())) out.push(`GET ${p}`);
    }
  } finally {
    await api.dispose();
  }
  return out;
}

/**
 * Of these gateway paths, the ones a 403 refused because the suite's inference
 * key cannot invoke a management/billing route (`inference_key_on_management_route`).
 * These pages render — they are not bounced — but their data is a management
 * concern, so an inference-key run never exercises it: the page shows a "could
 * not load" banner that is the CORRECT answer for this credential. The sweep
 * records the route as not covered rather than passing it as if the feature
 * worked. A human-session run (E2E_STAG_SESSION_TOKEN) covers these for real.
 */
async function managementOnly(paths: string[]): Promise<string[]> {
  if (!paths.length) return [];
  const api = await apiFor('owner');
  const out: string[] = [];
  try {
    for (const p of paths) {
      const r = await api.get(p);
      if (r.status() !== 403) continue;
      const body = await r.text();
      if (/inference_key_on_management_route/.test(body) || /inference api keys cannot invoke/i.test(body) || /management key or a signed-in session/i.test(body)) {
        out.push(`GET ${p}`);
      }
    }
  } finally {
    await api.dispose();
  }
  return out;
}

test.describe('Page sweep', () => {
  test('the route list was found', () => {
    expect(ROUTES.length, `no routes under ${ROUTES_DIR}; the sweep needs the tokamak-web sources beside qa/`).toBeGreaterThan(10);
    test.info().annotations.push({ type: 'routes', description: `${ROUTES.length}: ${ROUTES.join(' ')}` });
  });

  for (const route of ROUTES) {
    test(`${route} renders`, async ({ browser }) => {
      const context = await browser.newContext({ storageState: authFile('owner') });
      const page = await context.newPage();
      const pageErrors: string[] = [];
      page.on('pageerror', (e) => pageErrors.push(String(e.message ?? e).slice(0, 300)));
      const net = watchServerErrors(page);
      // Some routes (MCP consent and connections) accept only a person's
      // account login and answer an API-key principal 401 "account login
      // required"; the SPA reads that as an expired session and signs out.
      // That is the suite's credential, not the product, so it is recorded.
      // The 401s are noted here and re-asked with the same credential after a
      // bounce: once the SPA has left the page, its responses' bodies are gone.
      const unauthorized = new Set<string>();
      const forbidden = new Set<string>();
      page.on('response', (r) => {
        if (r.request().method() !== 'GET' || new URL(r.url()).host !== new URL(API_URL).host) return;
        if (r.status() === 401) unauthorized.add(new URL(r.url()).pathname);
        if (r.status() === 403) forbidden.add(new URL(r.url()).pathname);
      });
      try {
        const res = await page.goto(route);
        expect(res?.status() ?? 0, `${route}: the shell is served`).toBeLessThan(400);
        await page.waitForLoadState('networkidle', { timeout: 20_000 }).catch(() => {});
        const landed = new URL(page.url());
        if (landed.pathname.startsWith('/login') && loadState().mode === 'api_key') {
          const refused = await accountLoginOnly([...unauthorized]);
          test.skip(
            refused.length > 0,
            `${route} needs a person's account login, which an API-key principal is not (refused: ${refused.join(', ')}); ` +
              `run with ${credentialVar('E2E_SESSION_TOKEN')} or a password login to sweep it`,
          );
        }
        expect(landed.origin, `${route}: stays on the web app`).toBe(new URL(BASE_URL).origin);
        expect(landed.pathname, `${route}: the owner session is honoured, not bounced to sign-in`).not.toMatch(/^\/login/);
        if (landed.pathname !== route) test.info().annotations.push({ type: 'redirect', description: `${route} → ${landed.pathname}` });
        // A page whose data is a management/billing concern cannot be exercised
        // by an inference-key session: the gateway answers 403
        // `inference_key_on_management_route` and the page shows "could not
        // load". That 403 is the correct answer for this credential, so the
        // page is not failed — but it is recorded as NOT COVERED, so a green
        // run is not read as "this console page works". Run the suite with
        // E2E_STAG_SESSION_TOKEN (a human session) to cover it for real.
        if (loadState().mode === 'api_key') {
          const management = await managementOnly([...forbidden]);
          if (management.length > 0) {
            test.info().annotations.push({
              type: 'not covered (needs a human session)',
              description: `${route}: inference-key auth cannot reach ${management.join(', ')}`,
            });
          }
        }
        // TanStack's default error component ("Something went wrong!") is what
        // an uncaught render error leaves on screen.
        await expect(page.getByText(/^Something went wrong!?$/), `${route}: the router's error screen`).toHaveCount(0);
        expect(pageErrors, `${route}: uncaught exceptions in the page`).toEqual([]);
        expect(await net.settle(), `${route}: server errors behind the page`).toEqual([]);
      } finally {
        await context.close();
      }
    });
  }
});
