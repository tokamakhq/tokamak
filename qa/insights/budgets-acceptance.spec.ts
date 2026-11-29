import { expect, test, type Page } from '@playwright/test';

async function fixture(page: Page) {
  const state = { used: '5', remaining: '5', responseOrganization: 42, fail: false, failOrganization: false, calls: 0 };
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic member', email: 'member@example.invalid', pro: false },
    isAuthenticated: true, accessToken: 'synthetic-session-not-a-credential', refreshToken: null,
  }, version: 0 })));
  await page.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/auth/') && !url.pathname.startsWith('/v1/')) return route.continue();
    const send = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic member', email: 'member@example.invalid', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return state.failOrganization
      ? send({ message: 'Synthetic organization service unavailable' }, 503)
      : send({ data: [{ id: 42, public_id: 'synthetic-org', name: 'Synthetic Budget Studio', active: true, role: 'member' }] });
    if (url.pathname === '/v1/me/active-organization') return send({ active_organization_id: 42 });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: { 'org:42': { 'org.members.view': true } } } });
    if (url.pathname === '/v1/usage/limits/mine') {
      state.calls++;
      if (state.fail) return send({ message: 'Synthetic budget service unavailable' }, 503);
      return send({ organization_id: state.responseOrganization, budgets: [{
        policy: { id: 1, name: 'Opus seven-day team budget', scope_kind: 'team', scope_id: 77, organization_id: 42, allocation: 'shared', window_kind: 'rolling', rolling_days: 7, window_seconds: 604800, time_zone: 'UTC', model_patterns: ['anthropic/claude-opus-*'], limit_usd: '10', enabled: true, enforcement_mode: 'block' },
        applies_via: 'team', team: { id: 77, name: 'Release team' }, subject_key: 'shared',
        used: { cost_usd: state.used, requests: 1, total_tokens: 0 }, reserved: { cost_usd: '0', requests: 0, total_tokens: 0 },
        remaining: { cost_usd: state.remaining, requests: 0, total_tokens: 0 }, limit: { cost_usd: '10', requests: 0, total_tokens: 0 },
        period_start: '2026-09-29T00:00:00Z', period_end: '2026-10-06T00:00:00Z', next_release_usd: '5', your_spend_usd: state.used,
      }] });
    }
    return send({ data: [], items: [], assignments: [], permissions: {} });
  });
  return state;
}

test('member sees rolling Opus remaining, team scope and the exhausted state', async ({ page }, info) => {
  const state = await fixture(page);
  await page.goto('/settings/usage');
  const budget = page.getByTestId('my-budget-1');
  await expect(budget.getByText('50% used', { exact: true })).toBeVisible();
  await expect(budget.getByText('$5.00', { exact: true })).toBeVisible();
  await expect(budget.getByText('anthropic/claude-opus-*', { exact: true })).toBeVisible();
  await expect(budget.getByText('Release team', { exact: true })).toBeVisible();
  await expect(budget).toContainText('Requests stop at the limit.');
  await expect(page.getByTestId('my-budgets')).toContainText('X-Tokamak-Budget-Remaining: 5.00');
  await page.screenshot({ path: info.outputPath('rolling-team-remaining.png'), fullPage: true });
  state.used = '10'; state.remaining = '0';
  await page.getByRole('button', { name: 'Refresh', exact: true }).click();
  await expect(budget.getByText('Over', { exact: true })).toBeVisible();
  await expect(budget.getByText('$0.00', { exact: true })).toBeVisible();
  await page.screenshot({ path: info.outputPath('budget-exhausted.png'), fullPage: true });
});

test('a foreign-organization response never displays its budget', async ({ page }) => {
  const state = await fixture(page); state.responseOrganization = 99;
  await page.goto('/settings/usage');
  await expect(page.getByRole('alert')).toContainText('budget response did not match the active organization');
  await expect(page.getByTestId('my-budget-1')).toHaveCount(0);
});

test('failed refresh removes stale amounts rather than claiming a current allowance', async ({ page }) => {
  const state = await fixture(page);
  await page.goto('/settings/usage');
  await expect(page.getByTestId('my-budget-1')).toBeVisible();
  state.fail = true;
  await page.getByRole('button', { name: 'Refresh', exact: true }).click();
  await expect(page.getByRole('alert')).toBeVisible();
  await expect(page.getByTestId('my-budget-1')).toHaveCount(0);
  await expect(page.getByText(/No budget applies/)).toHaveCount(0);
});

test('failed organization lookup shows unavailable instead of an endless budget skeleton', async ({ page }, info) => {
  const state = await fixture(page);
  state.failOrganization = true;
  const organizationResponse = page.waitForResponse('**/v1/me/organizations');
  await page.goto('/settings/usage');
  await organizationResponse;
  // Sign-in verifies the memberships before the app opens. A failed lookup now
  // stops on the account-setup recovery screen (with a retry) rather than on a
  // Budgets page that has no organization: either way no skeleton spins and no
  // budget is requested or shown.
  await expect(page.getByRole('alert')).toContainText('Your organizations could not be verified (503)');
  await expect(page.getByRole('button', { name: 'Retry account setup' })).toBeVisible();
  await expect(page.getByTestId('my-budgets')).toHaveCount(0);
  await expect(page.locator('[data-slot="skeleton"]')).toHaveCount(0);
  await expect(page.getByTestId('my-budget-1')).toHaveCount(0);
  expect(state.calls).toBe(0);
  await page.screenshot({ path: info.outputPath('organization-unavailable.png'), fullPage: true });
});
