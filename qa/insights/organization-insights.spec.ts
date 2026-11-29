import { expect, test, type Page } from '@playwright/test';

const execution = '12345678-1234-4567-8901-123456789012';
const totals = { request_count: 20, total_prompt_tokens: 120, total_completion_tokens: 80, total_tokens: 200, estimated_cost_usd: '12.34', active_users: 2, active_keys: 2, active_models: 1 };
const period = { start_date: '2026-09-01', end_date: '2026-09-08' };
const outcomes = { count: 3, attributed: 2, attributed_cost_usd: '6.17', attributed_share: '0.5', attributed_tokens: 100, attributed_requests: 10, spend_per_outcome: '4.1133' };
type Persona = 'owner' | 'billing' | 'member' | 'personal' | 'platform';
async function fixture(page: Page, persona: Persona = 'owner') {
  const control = { org: 42, permissionError: false, summaryError: false, targetError: false, rankingError: false, rankingCount: 0, rankings: false, empty: false, missingExecution: false, evidenceStatus: 'final', evidenceOrg: '42', evidence404: false, evidenceCalls: 0, delayEvidence: false, urls: [] as string[], errors: [] as string[] };
  page.on('pageerror', (error) => control.errors.push(error.message));
  await page.addInitScript(() => {
    localStorage.setItem('auth-storage', JSON.stringify({ state: { user: { id: '7', name: 'Test Owner', email: 'owner@example.invalid', pro: false }, isAuthenticated: true, accessToken: 'synthetic-test-session', refreshToken: null }, version: 0 }));
  });
  await page.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
    control.urls.push(url.pathname + url.search);
    const send = (data: unknown, status = 200, headers = {}) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(data), headers });
    const name = control.org === 42 ? 'Atlas Studio' : 'Birch Studio';
    const admin = ['owner', 'billing', 'personal'].includes(persona);
    const grants = Object.fromEntries((admin ? ['org.usage_limits.manage', 'org.billing.view', ...(persona === 'billing' ? [] : ['org.admin', 'org.members.view'])] : ['org.members.view']).map((p) => [p, true]));
    if (url.pathname === '/auth/me') return send({ id: '7', email: 'owner@example.invalid', name: 'Test Owner', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, public_id: 'atlas', name: 'Atlas Studio', active: control.org === 42, role: persona === 'owner' ? 'owner' : 'member', is_personal: persona === 'personal' }, { id: 99, public_id: 'birch', name: 'Birch Studio', active: control.org === 99, role: 'member' }] });
    if (url.pathname === '/v1/me/permissions') return control.permissionError ? send({}, 503) : send({ data: { assignments: [], permissions: { [`org:${control.org}`]: grants, ...(persona === 'platform' ? { 'platform:': { 'org.usage_limits.manage': true, 'admin.workspace.manage': true } } : {}) } } });
    if (url.pathname === '/v1/me/active-organization') { control.org = route.request().postDataJSON().organization_id; return send({ active_organization_id: control.org }); }
    if (url.pathname.endsWith('/usage-limits/workspace')) return control.targetError ? send({}, 503) : send({ organization_id: control.org, policies: [{ id: 1, scope_kind: 'organization', scope_id: control.org, allocation: 'shared', window_seconds: 86400, limit_usd: '100.00000001', enabled: true, enforcement_mode: 'block' }], inherited: [{ id: 2, scope_kind: 'platform', allocation: 'shared', window_seconds: 86400, limit_requests: 1000, enabled: true, enforcement_mode: 'observe' }], targets: [{ scope_kind: 'user', id: 7, name: `${name} member` }, { scope_kind: 'user', id: 4, name: `${name} quiet member` }], windows: [] });
    if (url.pathname === '/v1/billing/credits') return send({ organization_id: control.org, currency: 'USD', available: '25.00', balance: '25.00', reserved: '0', billing_mode: 'enforce', as_of: '2026-09-08T00:00:00Z' }, 200, { 'X-Tokamak-Organization-Id': String(control.org) });
    if (url.pathname === '/v1/generation' || url.pathname === '/v1/generations') {
      control.evidenceCalls++;
      if (control.delayEvidence) await new Promise((resolve) => setTimeout(resolve, 1200));
      if (control.evidence404) return send({}, 404, { 'X-Tokamak-Organization-Id': control.evidenceOrg });
      const evidence = { id: execution, client_request_id: 'build-17', billing_status: control.evidenceStatus, total_cost: control.evidenceStatus === 'final' ? '0.12345678901234567890' : undefined, rated_cost: '0.2', authorized_amount: '1.00', currency: 'USD', model: 'sample-model', settlement_policy_version: 'policy-v3', pricing_version: 'price-v2', resolution: control.evidenceStatus === 'final' ? 'CAPTURE' : undefined };
      return send(url.pathname.endsWith('generations') ? { data: [evidence, { ...evidence, id: '22345678-1234-4567-8901-123456789012', billing_status: 'cancelled', total_cost: '0' }], has_more: true } : { data: evidence }, 200, { 'X-Tokamak-Organization-Id': control.evidenceOrg });
    }
    if (url.pathname.includes('/analytics/')) {
      const endpoint = url.pathname.split('/').at(-1);
      if (endpoint === 'breakdown' && control.rankingError) return send({}, 503);
      if (endpoint === 'breakdown' && control.rankings) {
        const dimension = url.searchParams.get('by');
        const records = control.rankingCount ? Array.from({ length: control.rankingCount }, (_, index) => ({ ...totals, key: String(100 + index), label: `Ranked member ${index}`, total_tokens: index * 100, estimated_cost_usd: String(100 - index), last_active_at: '2026-09-08T00:00:00Z' })) : dimension === 'user' ? [{ ...totals, key: '7', label: `${name} member`, last_active_at: '2026-09-08T00:00:00Z' }, { ...totals, key: '8', label: `${name} other member`, request_count: 40, total_tokens: 900, estimated_cost_usd: '4.00', last_active_at: '2026-09-08T00:00:00Z' }] : [{ ...totals, key: 'sample-model', label: 'sample-model', last_active_at: '2026-09-08T00:00:00Z' }];
        const sort = url.searchParams.get('sort');
        const score = (row: typeof records[number]) => sort === 'cost' ? Number(row.estimated_cost_usd) : sort === 'requests' ? row.request_count : row.total_tokens;
        records.sort((a, b) => score(b) - score(a));
        const offset = Number(url.searchParams.get('offset') || 0);
        const limit = Number(url.searchParams.get('limit') || 25);
        return send({ dimension, rows: records.slice(offset, offset + limit), total: records.length, limit, offset });
      }
      if (endpoint === 'summary') return control.summaryError ? send({}, 503) : send({ period, previous_period: period, current: { ...totals, request_count: control.empty ? 0 : 20, estimated_cost_usd: control.org === 99 ? '7.89' : '12.34' }, previous: totals });
      if (endpoint === 'breakdown') return send({ dimension: url.searchParams.get('by'), rows: control.empty ? [] : [{ ...totals, key: '7', label: `${name} member`, last_active_at: '2026-09-08T00:00:00Z' }], total: control.empty ? 0 : 1, limit: 5, offset: 0 });
      if (endpoint === 'reliability') return send({ request_count: 20, error_count: 2, error_rate: 0.1, stream_count: 5, cache_read_tokens: 0, cache_creation_tokens: 0, errors: [], avg_duration_ms: 100, p95_duration_ms: 150 });
      if (endpoint === 'series') return send({ granularity: url.searchParams.get('granularity') || 'day', points: control.rankings ? [{ ...totals, bucket_time: '2026-09-08T00:00:00Z' }] : [] });
      if (endpoint === 'value') return send({ period, previous_period: period, spend: totals, previous_spend: totals, outcomes, previous_outcomes: outcomes, by_kind: [], by_workload_class: [], recent: [{ id: 'outcome-1', kind: 'task_completed', title: 'Build completed', attribution: 'executions', attributed_cost_usd: '0.2', attributed_requests: 1, execution_ids: [execution], metrics: {}, occurred_at: '2026-09-08T00:00:00Z' }], metrics: {} });
      if (endpoint === 'requests') return send({ data: control.empty ? [] : [{ id: 1, execution_id: control.missingExecution ? undefined : execution, billing_status: 'final', model: 'sample-model', provider: 'sample-provider', api_key_id: 'key-7', created_at: '2026-09-08T00:00:00Z', usage_reported: true, prompt_tokens: 10, completion_tokens: 20, total_tokens: 30, estimated_cost_usd: '0.2', stream: false }] });
      // Other analytics products are unavailable here, never malformed success.
      return send({ error: 'Not part of this fixture' }, 503);
    }
    if (url.pathname === '/v1/admin/active-org/members') return send({ data: [{ user_id: 7, name: 'Test Member', email: 'member@example.invalid', role: 'member', is_owner: false }] });
    // Unrelated directory/keys/legacy sidebar reads are empty in this fixture.
    return send({ data: [], items: [], assignments: [], permissions: {} });
  });
  return control;
}

// Detail depth is a stored UI preference that defaults to Simple, which hides
// the Leaderboard, Efficiency, Budgets & policies and Value tabs. Specs that
// drive those tabs opt into Advanced the way a user's saved choice would.
async function advanced(page: Page) {
  await page.addInitScript(() => localStorage.setItem('ui-preferences-storage', JSON.stringify({ state: { detailMode: 'advanced' }, version: 0 })));
}

for (const persona of ['owner', 'billing', 'member', 'personal', 'platform'] as const) {
  test(`${persona}: scope and permission appropriate Home`, async ({ page }) => {
    const state = await fixture(page, persona);
    await page.goto('/');
    const organization = persona === 'owner' || persona === 'billing';
    // Home v2 is second person for everyone: the greeting h1, the glance
    // tiles and the caller's OWN metered usage (the me surface, pinned to the
    // active organization). An owner additionally reads the organization's
    // series for the wallet runway, never its summary.
    await expect(page.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible();
    await expect(page.getByTestId('home-glance')).toBeVisible();
    await expect(page.getByTestId('home-needs-you')).toBeVisible();
    const summaries = state.urls.filter((url) => url.includes('/analytics/summary'));
    expect(summaries.length).toBeGreaterThan(0);
    expect(summaries.every((url) => url.startsWith('/v1/usage/me/') && url.includes('organization_id=42'))).toBe(true);
    const orgReads = state.urls.filter((url) => url.startsWith('/v1/admin/active-org/usage/analytics/'));
    expect(orgReads.every((url) => url.includes('/series'))).toBe(true);
    expect(orgReads.length > 0).toBe(organization);
    await expect(page.getByRole('link', { name: 'Open Analytics' })).toHaveAttribute('href', new RegExp(`org=42&scope=${organization ? 'org' : 'me'}&range=7d`));
    expect(state.errors).toEqual([]);
  });
}

test('Home names no colleague: the member ranking lives in Analytics, not on Home', async ({ page }) => {
  await fixture(page);
  await page.goto('/');
  await expect(page.getByTestId('home-glance')).toBeVisible();
  await expect(page.getByText(/Atlas Studio member/)).toHaveCount(0);
  await page.getByRole('link', { name: 'Open Analytics' }).click();
  await expect(page).toHaveURL(/\/analytics\?/);
  const url = new URL(page.url());
  expect(Object.fromEntries(url.searchParams)).toMatchObject({ org: '42', scope: 'org', range: '7d', metric: 'cost' });
});

test('member filters retain names without usage, across periods and reloads', async ({ page }) => {
  const state = await fixture(page, 'billing');
  state.empty = true;
  await page.goto('/analytics?org=42&scope=org&tab=breakdown&member=4&range=7d');
  const chips = page.getByTestId('analytics-filters');
  await expect(chips).toContainText('Atlas Studio quiet member');
  await expect(chips.getByTitle('Atlas Studio quiet member (ID: 4)')).toBeVisible();
  await page.getByRole('radio', { name: '30 days', exact: true }).click();
  await page.reload();
  await expect(chips).toContainText('Atlas Studio quiet member');
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toMatchObject({ member: '4', range: '30d', org: '42' });
  expect(state.urls.some((url) => url.includes('/usage-limits/workspace'))).toBe(true);
  expect(state.urls.some((url) => url.includes('/members'))).toBe(false);
  expect(state.errors).toEqual([]);
});

test('member picker searches and clears filters without losing context on mobile', async ({ page }) => {
  const state = await fixture(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/analytics?org=42&scope=org&tab=breakdown&range=30d&model=sample-model');
  await page.getByRole('combobox', { name: /Filter by member/ }).click();
  await page.getByRole('combobox', { name: 'Search members', exact: true }).fill('quiet');
  await expect(page.getByRole('option', { name: 'Atlas Studio member', exact: true })).toHaveCount(0);
  await page.getByRole('option', { name: 'Atlas Studio quiet member', exact: true }).click();
  await expect(page.getByTestId('analytics-filters')).toContainText('Atlas Studio quiet member');
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toMatchObject({ member: '4', range: '30d', org: '42', model: 'sample-model' });
  await page.getByRole('combobox', { name: /Filter by member/ }).click();
  await page.getByRole('option', { name: 'All members', exact: true }).click();
  await expect(page.getByTestId('analytics-filters')).not.toContainText('quiet member');
  expect(new URL(page.url()).searchParams.has('member')).toBe(false);
  expect(new URL(page.url()).searchParams.get('model')).toBe('sample-model');
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  expect(state.errors).toEqual([]);
});

test('unavailable member names preserve the filter and recover on retry', async ({ page }) => {
  const state = await fixture(page);
  state.empty = true;
  state.targetError = true;
  await page.goto('/analytics?org=42&scope=org&tab=breakdown&member=4');
  await expect(page.getByTestId('analytics-filters')).toContainText('Name unavailable (#4)');
  await page.getByRole('combobox', { name: /Filter by member/ }).click();
  await expect(page.getByText('Member names could not be loaded.', { exact: true })).toBeVisible();
  state.targetError = false;
  await page.getByRole('button', { name: 'Retry member names' }).click();
  await expect(page.getByRole('option', { name: 'Atlas Studio quiet member', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByTestId('analytics-filters')).toContainText('Atlas Studio quiet member');
  expect(new URL(page.url()).searchParams.get('member')).toBe('4');
  expect(state.errors).toEqual([]);
});

test('member labels belong to the active organization', async ({ page }) => {
  await fixture(page);
  await page.goto('/analytics?org=42&scope=org&member=4');
  await expect(page.getByTestId('analytics-filters')).toContainText('Atlas Studio quiet member');
  await page.getByTestId('org-switcher-trigger').click();
  await page.getByRole('menuitem', { name: /Birch Studio/ }).click();
  await expect(page.getByTestId('home-glance')).toBeVisible();
  await expect(page.getByText(/Birch Studio/).first()).toBeVisible();
  await page.goto('/analytics?org=99&scope=org&member=4');
  await expect(page.getByTestId('analytics-filters')).toContainText('Birch Studio quiet member');
  await expect(page.getByTestId('analytics-filters')).not.toContainText('Atlas');
});

test('leaderboard displays refreshed agent names without access to the agent directory', async ({ page }, info) => {
  const state = await fixture(page, 'billing');
  await page.setViewportSize({ width: 1280, height: 1100 });
  const agentTotals = { ...totals, request_count: 10, total_prompt_tokens: 60, total_completion_tokens: 40, total_tokens: 100, estimated_cost_usd: '6.17' };
  await page.route('**/auth/service-accounts**', (route) => route.fulfill({ status: 403, json: { error: 'permission denied' } }));
  await page.route('**/analytics/breakdown?**', async (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get('by') !== 'user') return route.fallback();
    return route.fulfill({ json: { dimension: 'user', rows: [
      { ...agentTotals, key: '177', label: 'review-bot', principal_kind: 'agent', last_active_at: '2026-09-08T00:00:00Z' },
      { ...agentTotals, key: '188', label: 'release-bot-renamed', principal_kind: 'agent', last_active_at: '2026-09-08T00:00:00Z' },
    ], total: 2, limit: 25, offset: 0 } });
  });
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard&range=30d');
  await page.getByRole('radio', { name: 'Advanced detail' }).click();
  await page.getByRole('tab', { name: 'Leaderboard', exact: true }).click();
  const board = page.getByTestId('analytics-leaderboard');
  await expect(board.getByRole('button', { name: 'Open agent review-bot', exact: true })).toBeVisible();
  await expect(board.getByRole('button', { name: 'Open agent release-bot-renamed', exact: true })).toBeVisible();
  await expect(board).not.toContainText('Agent sa_');
  expect(state.errors).toEqual([]);
  await page.screenshot({ path: info.outputPath('agent-names-leaderboard.png'), fullPage: true });
});

test('leaderboard changes chart and order with metric, then opens member details', async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  state.rankings = true;
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard&range=30d');
  const board = page.getByTestId('analytics-leaderboard');
  await expect(board.getByRole('region', { name: 'Leading members by usage cost' })).toBeVisible();
  await expect(board.getByRole('row').nth(1)).toContainText('Atlas Studio member');
  await page.getByRole('radio', { name: 'Tokens', exact: true }).click();
  await expect(board.getByRole('region', { name: 'Leading members by tokens' })).toBeVisible();
  await expect(board.getByRole('row').nth(1)).toContainText('Atlas Studio other member');
  await board.getByRole('button', { name: 'Open member Atlas Studio member', exact: true }).click();
  await expect(page).toHaveURL(/analytics\/members\/7/);
  await expect(page.getByRole('heading', { name: 'Atlas Studio member', exact: true })).toBeVisible();
  await page.getByRole('tab', { name: 'Efficiency', exact: true }).click();
  await expect(page.getByTestId('analytics-efficiency')).toContainText('Usage cost / request');
  await expect(page.getByTestId('analytics-efficiency')).toContainText('$0.617');
  await expect(page.getByTestId('analytics-efficiency')).toContainText('2 / 3');
  await page.getByRole('link', { name: 'Back to leaderboard' }).click();
  await expect(page).toHaveURL(/tab=leaderboard/);
  expect(new URL(page.url()).searchParams.get('range')).toBe('30d');
  expect(state.errors).toEqual([]);
});

test('leaderboard pagination resets on sorting and refresh reloads its data', async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  state.rankings = true;
  state.rankingCount = 30;
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard');
  const board = page.getByTestId('analytics-leaderboard');
  await board.getByRole('button', { name: 'Next', exact: true }).click();
  await expect(board.getByRole('row').nth(1)).toContainText('Ranked member 25');
  await page.getByRole('radio', { name: 'Tokens', exact: true }).click();
  await expect(board.getByRole('row').nth(1)).toContainText('Ranked member 29');
  await expect(board.getByRole('button', { name: 'Previous', exact: true })).toBeDisabled();
  await expect(board.getByText(/No usage in this view ·/)).toHaveCount(0);
  state.rankingError = true;
  await page.getByRole('button', { name: 'Refresh', exact: true }).click();
  await expect(board.getByText('Rankings could not be loaded. This is not zero usage.')).toBeVisible();
  expect(state.errors).toEqual([]);
});

test('member policies refresh reports outages without retaining old limits', async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  await page.goto('/analytics/members/7?org=42&tab=policies');
  await expect(page.getByTestId('member-policies')).toContainText('100.00000001 USD');
  state.targetError = true;
  await page.getByRole('button', { name: 'Refresh', exact: true }).click();
  await expect(page.getByTestId('member-policies')).toContainText('Current policies could not be loaded.');
  await expect(page.getByTestId('member-policies')).not.toContainText('100.00000001 USD');
  expect(state.errors).toEqual([]);
});

test('member identity is pinned across hostile query params, filters, reloads and evidence', async ({ page }) => {
  const state = await fixture(page, 'billing');
  state.rankings = true;
  await page.goto('/analytics/members/7?org=42&scope=me&member=4&range=30d&tab=breakdown&by=model');
  await expect(page.getByRole('heading', { name: 'Atlas Studio member', exact: true })).toBeVisible();
  await page.getByRole('row', { name: 'Filter by model sample-model' }).press('Enter');
  await expect(page.getByRole('tab', { name: 'Requests', exact: true })).toHaveAttribute('data-state', 'active');
  await page.getByRole('button', { name: 'Remove Model filter' }).click();
  await page.reload();
  await page.getByLabel('Search loaded requests').fill(execution);
  await page.getByRole('button', { name: 'Show request details' }).click();
  await expect(page.getByText('policy-v3', { exact: true })).toBeVisible();
  const urls = state.urls.filter((url) => url.includes('/analytics/'));
  expect(urls.length).toBeGreaterThan(0);
  expect(urls.every((url) => new URL(url, 'http://local').searchParams.get('user_id') === '7')).toBe(true);
  expect(state.urls.some((url) => url.includes('/active-org/members'))).toBe(false);
  expect(state.errors).toEqual([]);
});

test('member policies are read-only and preserve exact limits', async ({ page }) => {
  const state = await fixture(page, 'billing');
  await advanced(page);
  await page.goto('/analytics/members/7?org=42&tab=policies');
  await expect(page.getByTestId('member-policies')).toContainText('100.00000001 USD');
  await expect(page.getByTestId('member-policies')).toContainText('Observe only');
  await expect(page.getByTestId('member-policies')).toContainText('Current configuration, independent of the analytics period');
  expect(state.urls.some((url) => url.includes('/active-org/members'))).toBe(false);
  expect(state.errors).toEqual([]);
});

test('inactive members can open details and ranking failures do not imply zero', async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  state.rankings = true;
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard');
  await page.getByText('No usage in this view · 1 members', { exact: true }).click();
  await page.getByRole('button', { name: 'Open member Atlas Studio quiet member' }).click();
  await expect(page.getByRole('heading', { name: 'Atlas Studio quiet member', exact: true })).toBeVisible();
  state.rankingError = true;
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard');
  await expect(page.getByText('Rankings could not be loaded. This is not zero usage.')).toBeVisible();
  await expect(page.getByText('No usage in this view · 1 members', { exact: true })).toHaveCount(0);
  expect(state.errors).toEqual([]);
});

for (const persona of ['member', 'platform'] as const) test(`${persona}: direct member details cannot escalate organization access`, async ({ page }) => {
  const state = await fixture(page, persona);
  await page.goto('/analytics/members/7?org=42&tab=requests');
  await expect(page.getByText(/Organization usage permission is required/)).toBeVisible();
  expect(state.urls.some((url) => url.includes('/admin/active-org/usage/analytics/'))).toBe(false);
  await expect(page.getByTestId('analytics-workspace')).toHaveCount(0);
});

test('member detail refuses a foreign or missing organization and malformed member ID', async ({ page }) => {
  await fixture(page);
  await page.goto('/analytics/members/7?org=99&tab=requests');
  await expect(page.getByText(/This link belongs to a different organization/)).toBeVisible();
  await expect(page.getByTestId('analytics-workspace')).toHaveCount(0);
  await page.goto('/analytics/members/7');
  await expect(page.getByText(/This member link needs an organization/)).toBeVisible();
  await expect(page.getByTestId('analytics-workspace')).toHaveCount(0);
  await page.goto('/analytics/members/invalid?org=42');
  await expect(page.getByText('This member identifier is invalid.')).toBeVisible();
});

test('member activity bucket opens the precise request window', async ({ page }) => {
  const state = await fixture(page);
  state.rankings = true;
  await page.goto('/analytics/members/7?org=42&range=custom&start=2026-09-08&end=2026-09-08&granularity=hour&metric=cost');
  await page.getByRole('button', { name: /· \$12.34/ }).click();
  await expect(page.getByRole('tab', { name: 'Requests', exact: true })).toHaveAttribute('data-state', 'active');
  await expect(page.getByText(/Exact request window \(UTC\)/)).toBeVisible();
  expect(new URL(page.url()).searchParams.get('start')).toBe('2026-09-08T00:00:00.000Z');
  expect(state.urls.some((url) => url.includes('/requests?') && decodeURIComponent(url).includes('2026-09-08T00:00:00.000Z'))).toBe(true);
  expect(state.errors).toEqual([]);
});

for (const width of [320, 390]) test(`${width}px leaderboard and member detail fit the screen`, async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  state.rankings = true;
  await page.setViewportSize({ width, height: 844 });
  await page.goto('/analytics?org=42&scope=org&tab=leaderboard');
  await expect(page.getByTestId('analytics-leaderboard')).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await page.getByRole('button', { name: 'Open member Atlas Studio member', exact: true }).click();
  await page.getByRole('tab', { name: 'Efficiency', exact: true }).click();
  await expect(page.getByTestId('analytics-efficiency')).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  expect(state.errors).toEqual([]);
});

test('request evidence is lazy, exact, and separate from an unknown HTTP result', async ({ page }) => {
  const state = await fixture(page);
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await expect(page.getByText('sample-model', { exact: true })).toBeVisible();
  expect(state.evidenceCalls).toBe(0);
  await expect(page.getByTestId('kpi-requests')).toHaveCount(0);
  await expect(page.getByText('Unknown', { exact: true })).toBeVisible();
  await page.getByText('sample-model', { exact: true }).click();
  await expect(page.getByText('0.12345678901234567890 USD', { exact: true })).toBeVisible();
  await expect(page.getByText('policy-v3', { exact: true })).toBeVisible();
  await expect(page.getByText(/authorization ceiling is not a charge/)).toBeVisible();
  expect(state.evidenceCalls).toBe(1);
  expect(state.errors).toEqual([]);
});

test('correlation lookup explains retention, truncation and non-unique caller IDs', async ({ page }) => {
  await fixture(page);
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await page.getByText('Find an execution or related attempts', { exact: true }).click();
  await page.getByLabel('Find by', { exact: true }).selectOption('correlation');
  await page.getByLabel('Client request ID', { exact: true }).fill('build-17');
  await page.getByRole('button', { name: 'Find evidence', exact: true }).click();
  await expect(page.getByText(/2 recorded generation/)).toBeVisible();
  await expect(page.getByText(/does not prove these are retries/)).toBeVisible();
  await expect(page.getByText(/newest 50 matches/)).toBeVisible();
});

test('foreign or missing organization assertions and missing executions fail closed', async ({ page }) => {
  const state = await fixture(page);
  state.evidenceOrg = '99';
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await page.getByText('sample-model', { exact: true }).click();
  await expect(page.getByText(/Cannot verify this evidence/)).toBeVisible();
  await expect(page.getByText('policy-v3', { exact: true })).toHaveCount(0);
  state.evidenceOrg = '42'; state.evidence404 = true;
  await page.getByRole('button', { name: 'Retry evidence' }).click();
  await expect(page.getByText(/Generation not found/)).toBeVisible();
});

test('outages are unknown and retryable; empty data is a distinct state', async ({ page }) => {
  // A member sees the spend tile (an owner sees the wallet there instead).
  const state = await fixture(page, 'member'); state.summaryError = true;
  await page.goto('/');
  // Home v2: a failed usage read is "Unavailable" on the spend tile, never a zero or a dash.
  await expect(page.getByTestId('home-spent')).toContainText('Unavailable');
  await expect(page.getByTestId('home-spent')).not.toContainText('$0.00');
  state.summaryError = false;
  await page.reload();
  await expect(page.getByTestId('home-spent')).toContainText('$12.34');
  await expect(page.getByTestId('home-spent')).not.toContainText('Unavailable');
});

test('permission outages do not silently demote an administrator', async ({ page }) => {
  const state = await fixture(page); state.permissionError = true;
  await page.goto('/');
  await expect(page.getByRole('button', { name: 'Retry access' })).toBeVisible();
  expect(state.urls.some((url) => url.includes('/analytics/'))).toBe(false);
  state.permissionError = false;
  await page.getByRole('button', { name: 'Retry access' }).click();
  await expect(page.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible();
});

test('switching organizations clears evidence and foreign links cannot select another tenant', async ({ page }) => {
  const state = await fixture(page);
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  state.delayEvidence = true;
  await page.getByText('sample-model', { exact: true }).click();
  await page.getByTestId('org-switcher-trigger').click();
  await page.getByRole('menuitem', { name: /Birch Studio/ }).click();
  await expect(page.getByTestId('home-glance')).toBeVisible();
  await expect(page.getByText(/Birch Studio/).first()).toBeVisible();
  await expect(page.getByText('policy-v3', { exact: true })).toHaveCount(0);
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await expect(page.getByText(/This link belongs to a different organization/)).toBeVisible();
  await expect(page.getByTestId('analytics-requests')).toHaveCount(0);
});

for (const width of [320, 390]) test(`${width}px Home and request investigation fit the viewport`, async ({ page }) => {
  const state = await fixture(page);
  await page.setViewportSize({ width, height: 844 });
  await page.goto('/');
  await expect(page.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible();
  await expect(page.getByTestId('home-glance')).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await page.getByText('sample-model', { exact: true }).click();
  await expect(page.getByText('policy-v3', { exact: true })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  expect(state.errors).toEqual([]);
});

test('reported outcome links to its execution while retaining organization and time', async ({ page }) => {
  const state = await fixture(page);
  await advanced(page);
  await page.goto('/analytics?org=42&scope=org&range=30d&tab=value');
  await page.getByText('1 reported execution(s)', { exact: true }).click();
  await page.getByRole('button', { name: `Inspect execution ${execution}` }).click();
  await expect(page).toHaveURL(/tab=requests/);
  await expect(page).toHaveURL(/range=30d/);
  await expect(page).toHaveURL(/org=42/);
  await expect(page.getByTestId('generation-lookup').getByText('policy-v3', { exact: true })).toBeVisible();
  expect(state.evidenceCalls).toBe(1);
  expect(state.errors).toEqual([]);
});

test('missing execution IDs cannot cause a fabricated join', async ({ page }) => {
  const state = await fixture(page); state.missingExecution = true;
  await page.goto('/analytics?org=42&scope=org&tab=requests');
  await page.getByRole('button', { name: 'Show request details' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByText(/No canonical execution ID was recorded/)).toBeVisible();
  expect(state.evidenceCalls).toBe(0);
});

for (const status of ['pending', 'not_billed', 'cancelled']) test(`${status} evidence does not invent a settled charge`, async ({ page }) => {
  const state = await fixture(page); state.evidenceStatus = status;
  await page.goto(`/analytics?org=42&scope=org&tab=requests&execution=${execution}`);
  const lookup = page.getByTestId('generation-lookup');
  await expect(lookup.getByText(status, { exact: true })).toBeVisible();
  await expect(lookup.locator('div').filter({ has: page.locator('dt').filter({ hasText: /^Customer charge$/ }) }).last()).toContainText('Not recorded');
  await expect(lookup.getByText('1.00 USD', { exact: true })).toBeVisible();
  expect(state.errors).toEqual([]);
});

test('light theme and keyboard navigation retain accessible investigation controls', async ({ page }) => {
  const state = await fixture(page);
  await page.emulateMedia({ colorScheme: 'light' });
  await page.goto('/');
  await page.getByRole('link', { name: 'Open Analytics' }).focus();
  await expect(page.getByRole('link', { name: 'Open Analytics' })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Analytics', exact: true })).toBeVisible();
  await page.getByRole('tab', { name: 'Requests', exact: true }).click();
  await page.getByRole('button', { name: 'Show request details' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByText('policy-v3', { exact: true })).toBeVisible();
  expect(state.errors).toEqual([]);
});

// The old Organization member directory (with its "View spending for" action)
// moved to People: the member's name is the link to their detail page, and the
// usage figures are shown only to a caller with organization usage access.
for (const persona of ['owner', 'member'] as const) test(`${persona}: member directory usage respects analytics permission`, async ({ page }) => {
  await fixture(page, persona);
  await page.goto('/people/members');
  await expect(page.getByText('Test Member', { exact: true }).first()).toBeVisible();
  const notice = page.getByText(/Usage figures need organization usage access/);
  if (persona === 'owner') {
    await expect(notice).toHaveCount(0);
    const link = page.getByRole('link', { name: 'Test Member', exact: true });
    await expect(link).toHaveAttribute('href', /people\/members\/7/);
    await link.click();
    await expect(page).toHaveURL(/people\/members\/7/);
  } else await expect(notice).toBeVisible();
});
