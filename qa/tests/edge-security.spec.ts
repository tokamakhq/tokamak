// Flow: Edge security headers and CORS (qa/flows/11-edge-security.md)
//
// What a browser is told about the web app and the gateway before any page
// logic runs. Reads only: a handful of GETs and OPTIONS preflights.
import { test, expect } from '@playwright/test';
import { API_URL, BASE_URL, anonymousApi } from './fixtures';

const FOREIGN_ORIGIN = 'https://qa-foreign.example';

async function headersOf(url: string): Promise<Record<string, string>> {
  const r = await fetch(url, { redirect: 'manual' });
  expect(r.status, `GET ${url}`).toBeLessThan(400);
  const h: Record<string, string> = {};
  r.headers.forEach((v, k) => (h[k] = v));
  return h;
}

async function preflight(path: string, origin: string): Promise<{ status: number; headers: Record<string, string> }> {
  const api = await anonymousApi();
  const r = await api.fetch(path, {
    method: 'OPTIONS',
    headers: { Origin: origin, 'Access-Control-Request-Method': 'POST', 'Access-Control-Request-Headers': 'authorization,content-type' },
  });
  const out = { status: r.status(), headers: r.headers() };
  await api.dispose();
  return out;
}

test.describe('Edge security', () => {
  for (const p of ['/', '/login', '/account']) {
    test(`the web app sends browser hardening headers on ${p}`, async () => {
      const h = await headersOf(`${BASE_URL}${p}`);
      expect(h['x-content-type-options'], 'MIME sniffing is off').toBe('nosniff');
      const framing = (h['x-frame-options'] ?? '').toUpperCase();
      const csp = h['content-security-policy'] ?? '';
      expect(
        ['DENY', 'SAMEORIGIN'].includes(framing) || /frame-ancestors\s+('none'|'self')/.test(csp),
        `the app cannot be framed by another site (x-frame-options "${framing}", csp "${csp}")`,
      ).toBe(true);
      expect(csp, 'plugins are disabled').toMatch(/object-src\s+'none'/);
      expect(csp, 'a <base> tag cannot re-point relative URLs').toMatch(/base-uri\s+'self'|base-uri\s+'none'/);
      expect(h['referrer-policy'], 'a referrer policy is set').toBeTruthy();
      if (!/script-src/.test(csp)) {
        test.info().annotations.push({ type: 'hardening', description: `${p}: the CSP sets no script-src ("${csp}")` });
      }
    });
  }

  test('the gateway sends API hardening headers', async () => {
    const h = await headersOf(`${API_URL}/healthz`);
    expect(h['x-content-type-options']).toBe('nosniff');
    expect((h['x-frame-options'] ?? '').toUpperCase()).toBe('DENY');
  });

  test('CORS: the web app is a credentialed origin; a foreign origin never is', async () => {
    const own = await preflight('/v1/me/identity', new URL(BASE_URL).origin);
    expect(own.status, 'preflight from the web app').toBeLessThan(300);
    expect(own.headers['access-control-allow-origin'], 'the web app origin is echoed').toBe(new URL(BASE_URL).origin);
    expect(own.headers['access-control-allow-credentials']).toBe('true');

    for (const path of ['/v1/me/identity', '/v1/chat/completions', '/v1/admin/active-org/members']) {
      const foreign = await preflight(path, FOREIGN_ORIGIN);
      const allowOrigin = foreign.headers['access-control-allow-origin'];
      const credentials = foreign.headers['access-control-allow-credentials'];
      // A bearer API may answer `*` (the browser then sends no cookies); what
      // must never happen is echoing a foreign origin with credentials, which
      // lets any site read responses made with the visitor's cookies.
      expect(allowOrigin, `${path}: a foreign origin is not echoed back`).not.toBe(FOREIGN_ORIGIN);
      expect(
        credentials === 'true' && allowOrigin !== undefined && allowOrigin !== '*',
        `${path}: a foreign origin is never granted credentials (allow-origin ${allowOrigin}, credentials ${credentials})`,
      ).toBe(false);
    }
  });

  test('an anonymous foreign-origin read of a private route is refused', async () => {
    const api = await anonymousApi();
    const r = await api.get('/v1/me/identity', { headers: { Origin: FOREIGN_ORIGIN } });
    expect(r.status(), await r.text()).toBe(401);
    await api.dispose();
  });
});
