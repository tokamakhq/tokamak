// Flow: API smoke (qa/flows/06-api-smoke.md)
import { test, expect } from '@playwright/test';
import { BASE_URL, anonymousApi, apiFor } from './fixtures';

test.describe('API smoke', () => {
  test('the gateway is healthy', async () => {
    const api = await anonymousApi();
    const r = await api.get('/healthz');
    expect(r.status(), await r.text()).toBe(200);
    const body = (await r.json()) as { status?: string; service?: string };
    expect(body.status).toBe('ok');
    expect(body.service).toBe('tokamak-gateway');
    await api.dispose();
  });

  test('the build is identifiable', async () => {
    // /v1/version sits behind the internal-access gate ("Access restricted to
    // internal and invited users only" for anonymous callers), so it is read
    // with the owner session.
    const api = await apiFor('owner');
    const r = await api.get('/v1/version');
    expect(r.status(), await r.text()).toBe(200);
    const body = (await r.json()) as { version?: string };
    expect(typeof body.version).toBe('string');
    expect(body.version?.length ?? 0).toBeGreaterThan(0);
    test.info().annotations.push({ type: 'version', description: body.version ?? '' });
    await api.dispose();
  });

  test('the auth configuration is coherent', async () => {
    const api = await anonymousApi();
    const r = await api.get('/v1/auth-config');
    expect(r.status(), await r.text()).toBe(200);
    const cfg = (await r.json()) as {
      auth_mode?: string;
      auth_url?: string;
      auth_realm?: string;
      auth_client_id?: string;
      oauth_redirect_uri?: string;
    };
    expect(['oauth', 'preview_local']).toContain(cfg.auth_mode);
    if (cfg.auth_mode === 'oauth') {
      for (const field of ['auth_url', 'auth_realm', 'auth_client_id', 'oauth_redirect_uri'] as const) {
        expect(cfg[field], `${field} is set under oauth`).toBeTruthy();
      }
      expect(new URL(cfg.oauth_redirect_uri as string).origin, 'the OAuth callback returns to the web app under test').toBe(
        new URL(BASE_URL).origin,
      );
    }
    await api.dispose();
  });

  test('a signed-in caller sees the model catalog', async () => {
    const api = await apiFor('owner');
    const r = await api.get('/v1/models');
    expect(r.status(), await r.text()).toBe(200);
    const body = (await r.json()) as { object?: string; data?: { id?: string }[] };
    expect(body.object).toBe('list');
    expect(Array.isArray(body.data)).toBe(true);
    for (const m of body.data ?? []) expect(typeof m.id, 'every model has an id').toBe('string');
    test.info().annotations.push({ type: 'models', description: String(body.data?.length ?? 0) });
    await api.dispose();
  });
});
