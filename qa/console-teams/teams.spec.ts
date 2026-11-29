import { expect, test } from '@playwright/test';

for (const scenario of ['allowed', 'denied', 'spend-outage']) {
  const tenantAccess = scenario !== 'denied';
  test(`console teams: ${scenario}`, async ({ page }, info) => {
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.addInitScript(() => {
      localStorage.setItem('admin-storage', JSON.stringify({ state: { isAdmin: true, hasInternalAccess: true, lastChecked: null }, version: 0 }));
      localStorage.setItem('auth-storage', JSON.stringify({ state: { user: { id: '7', name: 'Synthetic operator', email: 'operator@example.invalid' }, isAuthenticated: true, accessToken: 'synthetic-session', refreshToken: null }, version: 0 }));
    });
    const reads: string[] = [];
    const errors: string[] = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.route('**/*', async route => {
      const url = new URL(route.request().url());
      if (url.origin !== 'http://127.0.0.1:3149') return route.abort();
      if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
      expect(route.request().method()).toBe('GET');
      reads.push(url.pathname);
      const send = (body: unknown) => route.fulfill({ contentType: 'application/json', body: JSON.stringify(body) });
      if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic operator', email: 'operator@example.invalid', is_admin: true });
      if (url.pathname === '/v1/admin/organizations') return send({ data: [{ id: 42, public_id: 'org_synthetic', name: 'Synthetic Studio', slug: 'synthetic', enabled_features: {}, member_count: 2, archived: false }] });
      if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, active: true }] });
      if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: { 'platform:': { 'admin.workspace.manage': true }, ...(tenantAccess ? { 'org:42': { 'org.members.view': true, 'org.usage_limits.manage': true } } : {}) } } });
      if (url.pathname === '/v1/admin/active-org/teams') return send({ organization_id: 42, data: [{ internal_id: 10, organization_id: 42, name: 'Platform', archived: false, path_names: ['Engineering', 'Platform'] }, { internal_id: 11, organization_id: 42, name: 'Product', archived: false, path_names: ['Engineering', 'Product'] }] });
      if (url.pathname.endsWith('/analytics/breakdown')) {
        if (scenario === 'spend-outage') return route.fulfill({ status: 503, contentType: 'application/json', body: '{}' });
        return send({ organization_id: 42, rows: [{ key: '10', label: 'Platform', estimated_cost_usd: '12.340000000001', request_count: 27 }, { key: '11', label: 'Product', estimated_cost_usd: '4.56', request_count: 9 }], total: 2 });
      }
      return send({ data: [], permissions: {}, assignments: [] });
    });
    await page.goto('/organizations?org=42&tab=teams');
    const panel = page.getByRole('region', { name: 'Organization teams' });
    if (tenantAccess) {
      await expect(panel).toContainText('Engineering / Platform');
      if (scenario === 'spend-outage') {
        await expect(panel.getByRole('alert')).toContainText('Spend unavailable');
        await expect(panel.getByRole('table')).toHaveCount(0);
      } else {
        await expect(panel).toContainText('12.340000000001');
        await expect(panel).toContainText('Showing 2 of 2');
      }
      await page.screenshot({ path: info.outputPath('teams.png'), fullPage: true, animations: 'disabled' });
    } else {
      await expect(panel.getByRole('alert')).toContainText('org.members.view');
      expect(reads.some(path => path.startsWith('/v1/admin/active-org/'))).toBe(false);
    }
    expect(errors).toEqual([]);
  });
}
