import { expect, test } from '@playwright/test';

test('operator sees applied controls and explicit unavailable reset actions', async ({ page }, info) => {
  await page.setViewportSize({ width: 1440, height: 1100 });
  await page.addInitScript(() => localStorage.setItem('admin-storage', JSON.stringify({ state: { isAdmin: true, hasInternalAccess: true, lastChecked: null }, version: 0 })));
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic operator', email: 'operator@example.invalid' },
    isAuthenticated: true, accessToken: 'synthetic-session', refreshToken: null,
  }, version: 0 })));
  const mutations: string[] = [];
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3147') return route.abort();
    if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
    if (route.request().method() !== 'GET') mutations.push(url.pathname);
    const send = (body: unknown) => route.fulfill({ contentType: 'application/json', body: JSON.stringify(body) });
    if (url.pathname === '/auth/me' || url.pathname === '/v1/me') return send({ id: '7', name: 'Synthetic operator', email: 'operator@example.invalid', is_admin: true });
    if (url.pathname === '/v1/admin/config') return send({ data: [{
      id: 1, config_key: 'STREAM_TIMEOUT', config_value: '2h', env_value: '1h', source: 'admin',
      is_sensitive: false, category: 'Inference', description: 'Whole-exchange ceiling',
      updated_by: 'operator@example.invalid', created_at: '', updated_at: '2026-10-05T00:00:00Z',
      service: 'core', runtime_name: 'STREAM_TIMEOUT', value_type: 'duration', default_value: '1h',
      applied_value: '1h0m0s', reload_class: 'restart', editable: true, pending_restart: true,
    }, {
      id: 2, config_key: 'INFERENCE_TRAFFIC_POLICY', config_value: '', env_value: '', source: 'env',
      is_sensitive: false, category: 'Inference', description: 'Traffic enforcement',
      service: 'core', applied_value: '', editable: false, pending_restart: false,
    }] });
    if (url.pathname === '/v1/me/permissions') return send({ data: { permissions: { 'platform:0': { 'admin.settings.manage': true } }, assignments: [] } });
    return send({ data: [] });
  });
  await page.goto('/platform-settings');
  const controls = page.getByRole('region', { name: 'Incident controls' });
  await expect(controls).toContainText('1h0m0s');
  await expect(controls).toContainText('Stored change awaits restart');
  await expect(controls).toContainText('Default policy (all enforcement on)');
  await expect(controls.getByRole('link', { name: 'Traffic limits' })).toHaveAttribute('href', '/traffic-limits');
  await expect(controls).toContainText('reset and active-cooldown release are not available');
  expect(mutations).toEqual([]);
  await page.screenshot({ path: info.outputPath('incident-controls.png'), fullPage: true });
});
