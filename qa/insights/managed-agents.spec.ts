import { expect, test, type Page } from '@playwright/test';

type Persona = 'owner' | 'team-admin' | 'member';

async function fixture(page: Page, persona: Persona) {
  const state = { organization: 42, listedOrganization: 42, requests: [] as string[], errors: [] as string[] };
  page.on('pageerror', (error) => state.errors.push(error.message));
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic reviewer', email: 'reviewer@example.invalid', pro: false },
    isAuthenticated: true, accessToken: 'synthetic-session-not-a-credential', refreshToken: null,
  }, version: 0 })));
  const agents = [
    { id: 'sa_0000000000000077', name: 'release-bot', description: 'Synthetic team fixture', team_id: 77, principal_user_id: 177 },
    { id: 'sa_0000000000000088', name: 'other-team-bot', description: 'Synthetic other-team fixture', team_id: 88, principal_user_id: 188 },
    { id: 'sa_0000000000000042', name: 'org-bot', description: 'Synthetic organization fixture', principal_user_id: 142 },
  ].map((agent) => ({ ...agent, status: 'active', revision: 1, active_keys: 1,
    created_at: '2026-10-01T00:00:00Z', updated_at: '2026-10-01T00:00:00Z',
    created_by: { name: 'Former creator', left_organization: true },
    can_manage: persona === 'owner' || (persona === 'team-admin' && agent.team_id === 77),
  }));
  const totals = { request_count: 12, total_prompt_tokens: 100, total_completion_tokens: 200, total_tokens: 300, estimated_cost_usd: '0.123456', active_keys: 1, active_models: 1 };
  await page.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/auth/') && !url.pathname.startsWith('/v1/')) return route.continue();
    state.requests.push(url.pathname + url.search);
    const send = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic reviewer', email: 'reviewer@example.invalid', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, public_id: 'synthetic-org', name: 'Synthetic Acceptance Studio', active: true, role: persona === 'owner' ? 'owner' : 'member' }] });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: {
      'org:42': { 'org.members.view': true, ...(persona === 'owner' ? { 'org.admin': true, 'org.agents.manage': true } : {}) },
      ...(persona === 'team-admin' ? { 'team:77': { 'team.admin': true, 'team.usage.view': true } } : {}),
    } } });
    if (url.pathname === '/auth/service-accounts') return send({ organization_id: state.listedOrganization, can_manage: persona !== 'member', can_manage_org_agents: persona === 'owner', manageable_team_ids: persona === 'team-admin' ? [77] : [], agents });
    if (url.pathname === '/v1/admin/active-org/teams') return send({ data: [
      { id: 'team_release', internal_id: 77, name: 'Release team', slug: 'release' },
      { id: 'team_other', internal_id: 88, name: 'Other team', slug: 'other' },
    ] });
    if (url.pathname.endsWith('/analytics/breakdown')) return send({ dimension: 'user', rows: agents.map((agent) => ({ ...totals, key: String(agent.principal_user_id), label: agent.name })), total: 3, limit: 200, offset: 0 });
    if (url.pathname.endsWith('/analytics/tools')) return send({ totals: { requests: 12 }, tools: [{ client: 'codex-cli', requests: 12 }] });
    if (url.pathname.endsWith('/capture-policy')) return send({ mode: 'off' });
    return send({ data: [], items: [], assignments: [], permissions: {} });
  });
  return state;
}

test('team admin only manages its exact team; observed Codex is not an agent classification', async ({ page }, info) => {
  const state = await fixture(page, 'team-admin');
  await page.goto('/agents');
  await expect(page.getByRole('button', { name: 'Actions for release-bot' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Actions for other-team-bot' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Actions for org-bot' })).toHaveCount(0);
  await expect(page.getByRole('row').filter({ hasText: 'release-bot' }).getByText('Codex CLI', { exact: true })).toBeVisible();
  await page.getByRole('button', { name: 'New agent', exact: true }).click();
  await expect(page.getByRole('radio', { name: /Organization/ })).toBeDisabled();
  await page.getByRole('combobox', { name: 'Team', exact: true }).click();
  await expect(page.getByRole('option', { name: 'Release team', exact: true })).toBeVisible();
  await expect(page.getByRole('option', { name: 'Other team', exact: true })).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(page.getByLabel(/runtime|classification/i)).toHaveCount(0);
  expect(state.requests.filter((url) => url.includes('/analytics/')).every((url) => !url.includes('/admin/active-org/'))).toBe(true);
  expect(state.errors).toEqual([]);
  await page.screenshot({ path: info.outputPath('exact-team-authority.png'), fullPage: true });
});

test('plain member sees agents but no management actions or privileged usage requests', async ({ page }, info) => {
  const state = await fixture(page, 'member');
  await page.goto('/agents');
  await expect(page.getByRole('link', { name: 'release-bot', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'New agent', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: /^Actions for/ })).toHaveCount(0);
  await expect(page.getByRole('status').filter({ hasText: 'Organization owners and admins' })).toBeVisible();
  expect(state.requests.filter((url) => url.includes('/analytics/'))).toEqual([]);
  expect(state.errors).toEqual([]);
  await page.screenshot({ path: info.outputPath('member-read-only.png'), fullPage: true });
});

test('a foreign-organization list grants neither names nor creation authority', async ({ page }) => {
  const state = await fixture(page, 'owner');
  state.listedOrganization = 99;
  const listResponse = page.waitForResponse('**/auth/service-accounts');
  await page.goto('/agents');
  await listResponse;
  await expect(page.getByText('No agents match these filters.', { exact: true })).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Agents', exact: true })).toBeVisible();
  await expect(page.getByRole('link', { name: 'release-bot', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'New agent', exact: true })).toHaveCount(0);
  expect(state.errors).toEqual([]);
});
