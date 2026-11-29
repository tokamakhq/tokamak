import { expect, test } from '@playwright/test';

test('Insights displays distinct reconciliation denominators', async ({ page }, info) => {
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic owner', email: 'owner@example.invalid' }, isAuthenticated: true,
    accessToken: 'synthetic-session', refreshToken: null,
  }, version: 0 })));
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
    const send = (data: unknown) => route.fulfill({ contentType: 'application/json', body: JSON.stringify(data) });
    // Sign-in persists the implicit organization selection; it is the only write
    // besides the post-login bootstrap, answered as an excluded identity.
    if (url.pathname === '/v1/me/active-organization' && route.request().method() === 'PUT') return send({ active_organization_id: 42 });
    if (url.pathname === '/v1/me/bootstrap' && route.request().method() === 'POST') return send({ onboarding_eligible: false });
    expect(route.request().method()).toBe('GET');
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic owner', email: 'owner@example.invalid', enabled: true });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, public_id: 'synthetic', name: 'Synthetic Studio', active: true, role: 'owner' }] });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: { 'org:42': { 'org.admin': true, 'org.members.view': true, 'org.usage_limits.manage': true } } } });
    if (url.pathname === '/v1/me/org-features') return send({ organization_id: 42, features: { insights: true, insights_prompt_summaries: false } });
    if (url.pathname.endsWith('/activity/summary')) return send({
      period: { start_date: '2026-10-01', end_date: '2026-10-05' }, generated_at: '2026-10-05T00:00:00Z',
      sessions: 4, live_now: 0, prompts: 0, api_requests: 0, active_seconds: 0, lines_added: 0,
      lines_removed: 0, commits: 0, pull_requests: 0, members_with_telemetry: 1, members_in_scope: 1,
      telemetry_coverage: 1, by_client: [], members_without_telemetry: [], warnings: [],
      reconciliation: { usage_sessions: 2, usage_without_telemetry: 1, telemetry_sessions: 3, telemetry_without_usage: 2 },
    });
    if (url.pathname.endsWith('/sessions')) return send({ sessions: [], total: 0, next_offset: null, warnings: [] });
    if (url.pathname.endsWith('/activity/members')) return send({ members: [], total: 0, warnings: [] });
    if (url.pathname.endsWith('/activity/heatmap')) return send({ cells: [], members: [], max_active_minutes: 0, total_sessions: 0, warnings: [] });
    if (url.pathname.includes('/activity/')) return route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ error: 'Not part of this fixture' }) });
    return send({ data: [], items: [], assignments: [], permissions: {} });
  });
  await page.goto('/insights?scope=org');
  const panel = page.getByRole('region', { name: 'Session reconciliation' });
  await expect(panel).toContainText('50.0%');
  await expect(panel).toContainText('66.7%');
  await expect(panel).toContainText('1 of 2 sessions');
  await expect(panel).toContainText('2 of 3 sessions');
  expect(errors).toEqual([]);
  await panel.screenshot({ path: info.outputPath('reconciliation.png'), animations: 'disabled' });
});
