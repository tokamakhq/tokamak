import { expect, test } from '@playwright/test';
import { resolve } from 'node:path';

test('budget delivery log distinguishes webhook retries from email', async ({ page }) => {
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic budget manager', email: 'manager@example.invalid' },
    isAuthenticated: true, accessToken: 'synthetic-session', refreshToken: null,
  }, version: 0 })));
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
    const send = (body: unknown) => route.fulfill({ contentType: 'application/json', body: JSON.stringify(body) });
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic budget manager', email: 'manager@example.invalid', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, public_id: 'org_synthetic', name: 'Synthetic Studio', active: true, role: 'billing_admin' }] });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: { 'org:42': { 'org.usage_limits.manage': true, 'org.billing.view': true } } } });
    if (url.pathname.endsWith('/usage-limits/workspace')) return send({ organization_id: 42, policies: [{ id: 1, name: 'Synthetic monthly budget', scope_kind: 'organization', scope_id: 42, allocation: 'shared', window_seconds: 86400, limit_usd: '100', enabled: true, enforcement_mode: 'block' }], targets: [], inherited: [], windows: [] });
    if (url.pathname.endsWith('/policies/1/breakdown')) return send({ policy_id: 1, period_start: '2026-10-01T00:00:00Z', by_member: [], by_model: [] });
    if (url.pathname.endsWith('/policies/1/events')) return send({ email_configured: true, events: [{ id: 1, policy_id: 1, threshold: 80, dimension: 'usd', used: '80', occurred_at: '2026-10-06T10:00:00Z', deliveries: [
      { channel: 'email', recipient: 'manager@example.invalid', status: 'sent', attempted_at: '2026-10-06T10:00:01Z' },
      { channel: 'webhook', recipient: 'endpoint:synthetic-revision', status: 'failed', error: 'webhook delivery failed', attempted_at: '2026-10-06T10:00:01Z' },
      { channel: 'webhook', recipient: 'endpoint:synthetic-revision', status: 'sent', attempted_at: '2026-10-06T10:01:01Z' },
    ] }] });
    return send({ data: [], items: [], assignments: [], permissions: {}, enabled: false });
  });
  await page.goto('/admin/organization/limits/1');
  const events = page.getByTestId('budget-events');
  await expect(events).toContainText('Email · manager@example.invalid');
  await expect(events.getByText('Webhook · endpoint:synthetic-revision')).toHaveCount(2);
  await expect(events.getByText('failed', { exact: true })).toHaveCount(1);
  await expect(events.getByText('sent', { exact: true })).toHaveCount(2);
  await events.scrollIntoViewIfNeeded();
  await page.screenshot({ path: resolve('../todos/screenshots/budget-webhook-deliveries.png'), fullPage: true });
  expect(errors).toEqual([]);
});
