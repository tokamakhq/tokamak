import { expect, test, type Page } from '@playwright/test';
import path from 'node:path';

type Persona = 'owner' | 'admin' | 'billing' | 'member';
const resource = 'https://gateway.example.test/v1/mcp';
const scopes = ['tokamak.usage.read', 'tokamak.insights.read', 'tokamak.insights.summaries.read'];

const registeredClient = 'tmcp_client_AAAAAAAAAAAAAAAAAAAAAA';
const personalOrganization = { id: 77, public_id: 'synthetic-personal', name: 'Reviewer personal', active: false, is_personal: true, role: 'owner' };

async function fixture(page: Page, persona: Persona) {
  const state = { organization: 42, activityOrganization: 42, mcpEnabled: true, personalEnabled: true, revoked: false, fail: false, withPersonal: false, callback: 'https://attacker.example.test/callback', activityRequests: [] as string[], settingsWrites: [] as Record<string, unknown>[], approvals: [] as Record<string, unknown>[], errors: [] as string[], identityDomains: [] as string[] };
  page.on('pageerror', (error) => state.errors.push(error.message));
  await page.addInitScript(() => localStorage.setItem('auth-storage', JSON.stringify({ state: {
    user: { id: '7', name: 'Synthetic reviewer', email: 'reviewer@example.test', pro: false },
    isAuthenticated: true, accessToken: 'synthetic-session-not-a-credential', refreshToken: null,
  }, version: 0 })));
  await page.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    // The MCP client's own loopback callback: answered here so the test sees
    // the browser arrive with the code.
    if (url.origin === 'http://localhost:61234' || url.origin === 'http://127.0.0.1:51234') return route.fulfill({ status: 200, contentType: 'text/html', body: '<p>client callback received</p>' });
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/auth/') && !url.pathname.startsWith('/v1/')) return route.continue();
    const send = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Synthetic reviewer', email: 'reviewer@example.test', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, public_id: 'synthetic-org', name: 'Synthetic MCP Studio', active: true, role: persona === 'billing' ? 'billing_admin' : persona }, ...(state.withPersonal ? [personalOrganization] : [])] });
    if (url.pathname === '/v1/me/active-organization') return send({ active_organization_id: 42 });
    if (url.pathname === '/v1/me/mcp-activity' || url.pathname === '/v1/admin/active-org/mcp-activity') {
      state.activityRequests.push(url.pathname + url.search);
      const org = url.pathname.includes('/admin/');
      if (org && !['owner', 'admin'].includes(persona)) return send({ error: 'access_denied' }, 403);
      const older = url.searchParams.has('cursor');
      const denied = url.searchParams.get('outcome') === 'denied';
      return send({ organization_id: state.activityOrganization, scope: org ? 'organization' : 'self', since: '2026-10-13T00:00:00Z', retention_days: 30,
        summary: { requests: 12, successful: denied ? 0 : 10, denied: denied ? 12 : 1, failed: denied ? 0 : 1, average_duration_ms: 24, p95_duration_ms: 90 },
        records: [{ id: older ? '90' : '100', actor_id: org ? '8' : '7', created_at: '2026-10-14T10:00:00Z', request_id: 'synthetic-request-id', grant_id: 'synthetic-grant', trace_id: '', http_method: 'POST', http_status: 200, mcp_method: 'tools/call', tool: older ? 'tokamak_usage_series' : 'tokamak_usage_summary', outcome: denied ? 'denied' : 'success', duration_ms: 24 }], next_cursor: older ? undefined : '100' });
    }
    if (url.pathname === '/v1/me/org-features') return send({ organization_id: 42, features: { insights: true, insights_prompt_summaries: true } });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: {
      'platform:': { 'admin.workspace.manage': true },
      'org:42': { 'org.members.view': true, ...(persona !== 'member' ? { 'org.usage_limits.manage': true } : {}), ...(['owner', 'admin'].includes(persona) ? { 'org.admin': true } : {}) },
      'org:77': { 'org.members.view': true, 'org.usage_limits.manage': true, 'org.admin': true },
    } } });
    if (url.pathname === '/auth/mcp/config') {
      const organization = Number(url.searchParams.get('organization_id'));
      return send({ organization_id: organization, configured: true, enabled: organization === 77 ? state.personalEnabled : state.mcpEnabled, resource, authorization_endpoint: 'https://gateway.example.test/auth/mcp/authorize', registration_endpoint: 'https://gateway.example.test/auth/mcp/register', email_header: 'X-Tokamak-User-Email', scopes });
    }
    if (url.pathname.startsWith('/auth/mcp/clients/')) {
      const id = decodeURIComponent(url.pathname.slice('/auth/mcp/clients/'.length));
      if (id === 'tokamak-cli') return send({ client_id: id, name: 'Tokamak CLI', verified: true });
      if (id === registeredClient) return send({ client_id: id, name: 'Claude Code', verified: false });
      return send({ error: 'client_not_found' }, 404);
    }
    if (url.pathname === '/auth/mcp/organization-settings') {
      if (route.request().method() === 'PUT') {
        const body = route.request().postDataJSON() as { organization_id: number; enabled?: boolean; identity_domains?: string[] };
        state.settingsWrites.push(body);
        if (!['owner', 'admin'].includes(persona) || body.organization_id !== 42) return send({ error: 'access_denied' }, 403);
        if (body.identity_domains) state.identityDomains = body.identity_domains;
        if (body.enabled !== undefined) {
          state.mcpEnabled = body.enabled;
          if (!body.enabled) state.revoked = true;
        }
      }
      return send({ organization_id: 42, enabled: state.mcpEnabled, identity_domains: state.identityDomains });
    }
    if (url.pathname === '/v1/admin/active-org/settings') return send({ organization_id: 42, allowed_email_domains: ['corp.test', 'example.com'] });
    if (url.pathname === '/auth/mcp/connections') return state.fail ? send({ message: 'Synthetic auth unavailable' }, 503) : send({ organization_id: state.organization, connections: [{
      id: 'synthetic-grant', organization_id: state.organization, email: 'reviewer@example.test', client_id: 'tokamak-cli', scopes: scopes.slice(0, 2), resource,
      created_at: '2026-10-08T00:00:00Z', expires_at: '2026-11-07T00:00:00Z', last_used_at: '2026-10-08T12:00:00Z', revoked_at: state.revoked ? '2026-10-08T13:00:00Z' : null,
    }] });
    if (url.pathname === '/auth/mcp/connections/synthetic-grant' && route.request().method() === 'DELETE') { state.revoked = true; return route.fulfill({ status: 204 }); }
    if (url.pathname === '/auth/mcp/authorize' && route.request().method() === 'POST') {
      const body = route.request().postDataJSON() as Record<string, unknown>; state.approvals.push(body);
      return send({ redirect_uri: state.callback });
    }
    return send({ data: [], items: [], assignments: [], permissions: {} });
  });
  return state;
}

// An old CLI-printed consent link (organization pinned); it forwards to the
// standalone /mcp/authorize with the query intact.
function consentLink(organization = 42, page = '/settings/integrations/mcp') {
  return `${page}?${new URLSearchParams({ client_id: 'tokamak-cli', redirect_uri: 'http://127.0.0.1:51234/callback', response_type: 'code', code_challenge: 'a'.repeat(43), code_challenge_method: 'S256', resource, scope: scopes.join(' '), state: 'synthetic-state-long-enough', organization_id: String(organization) })}`;
}

// What auth's authorize redirect sends a standard MCP client (Claude Code)
// to: a self-registered client, a loopback callback, no organization_id.
function standardClientLink() {
  return `/mcp/authorize?${new URLSearchParams({ client_id: registeredClient, redirect_uri: 'http://localhost:61234/callback', response_type: 'code', code_challenge: 'b'.repeat(43), code_challenge_method: 'S256', resource, scope: scopes.join(' '), state: 'standard-client-state-0001' })}`;
}

test('organization owner toggles MCP and members see the disabled explanation', async ({ page }) => {
  const state = await fixture(page, 'owner');
  state.mcpEnabled = false;
  await page.goto('/admin/organization/mcp');
  const toggle = page.getByRole('switch', { name: 'Enable MCP for this organization' });
  await expect(toggle).toBeVisible();
  await expect(toggle).not.toBeChecked();
  await toggle.click();
  await expect(toggle).toBeChecked();
  expect(state.settingsWrites).toEqual([{ organization_id: 42, enabled: true }]);
  await toggle.click();
  await expect(toggle).not.toBeChecked();
  expect(state.revoked).toBe(true);
  await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-organization-settings.png'), fullPage: true });
  await page.goto(consentLink());
  await expect(page).toHaveURL(/\/mcp\/authorize\?/);
  await expect(page.getByText('MCP is turned off for Synthetic MCP Studio', { exact: false })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeDisabled();
  expect(state.errors).toEqual([]);
});

test('a member who is not an administrator is told to ask one when MCP is off', async ({ page }) => {
  const state = await fixture(page, 'member');
  state.mcpEnabled = false;
  await page.goto(consentLink());
  await expect(page.getByText('Ask an organization administrator', { exact: false })).toBeVisible();
  await expect(page.getByRole('button', { name: /^Enable MCP for/ })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeDisabled();
  expect(state.settingsWrites).toEqual([]);
});

test('an administrator turns MCP on from the consent page and approves', async ({ page }) => {
  const state = await fixture(page, 'owner');
  state.mcpEnabled = false;
  await page.goto(consentLink());
  await page.getByRole('button', { name: 'Enable MCP for Synthetic MCP Studio' }).click();
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeEnabled();
  expect(state.settingsWrites).toEqual([{ organization_id: 42, enabled: true }]);
  expect(state.errors).toEqual([]);
});

test('a standard MCP client connects to the personal organization in one approval', async ({ page }) => {
  const state = await fixture(page, 'owner');
  state.withPersonal = true;
  state.callback = `http://localhost:61234/callback?${new URLSearchParams({ code: 'tmcp_code_synthetic', state: 'standard-client-state-0001', iss: 'https://gateway.example.test' })}`;
  await page.goto(standardClientLink());
  await expect(page.getByRole('heading', { name: 'Connect Claude Code to Tokamak?' })).toBeVisible();
  await expect(page.getByText('Unverified client')).toBeVisible();
  await expect(page.getByTestId('mcp-redirect-host')).toHaveText('localhost:61234');
  await expect(page.getByText('reviewer@example.test')).toBeVisible();
  const organization = page.getByLabel('Organization the client may read');
  await expect(organization).toHaveValue('77');
  await expect(page.getByRole('checkbox', { name: /Generated summaries/ })).not.toBeChecked();
  await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-standalone-consent.png'), fullPage: true });
  await page.getByRole('button', { name: 'Approve', exact: true }).click();
  await expect(page).toHaveURL(/^http:\/\/localhost:61234\/callback\?code=tmcp_code_synthetic/);
  expect(state.approvals).toHaveLength(1);
  expect(state.approvals[0]).toMatchObject({ client_id: registeredClient, organization_id: 77, approve: true, scope: 'tokamak.usage.read tokamak.insights.read' });
  expect(state.errors).toEqual([]);
});

test('a standard MCP client can be denied and the member may pick another organization', async ({ page }) => {
  const state = await fixture(page, 'owner');
  state.withPersonal = true;
  state.callback = `http://localhost:61234/callback?${new URLSearchParams({ error: 'access_denied', state: 'standard-client-state-0001', iss: 'https://gateway.example.test' })}`;
  await page.goto(standardClientLink());
  await page.getByLabel('Organization the client may read').selectOption('42');
  await page.getByRole('button', { name: 'Deny', exact: true }).click();
  await expect(page).toHaveURL(/^http:\/\/localhost:61234\/callback\?error=access_denied/);
  // A denial sends the request as the client made it: no organization.
  expect(state.approvals[0]).toMatchObject({ client_id: registeredClient, approve: false });
  expect(state.approvals[0]).not.toHaveProperty('organization_id');
});

test('owner sets the identity domains an agent may treat as one person', async ({ page }) => {
  const state = await fixture(page, 'owner');
  await page.goto('/admin/organization/mcp');
  const save = page.getByRole('button', { name: 'Save identity domains' });
  await expect(page.getByRole('heading', { name: 'Same people on these domains' })).toBeVisible();
  await expect(save).toBeDisabled();
  const add = page.getByLabel('Add identity domain');
  await add.fill('@Corp.TEST');
  await add.press('Enter');
  await expect(page.getByText('Add at least one more domain', { exact: false })).toBeVisible();
  await expect(save).toBeDisabled();
  await page.getByRole('button', { name: 'Use enrollment domains' }).click();
  await expect(page.getByRole('button', { name: 'Remove identity domain example.com' })).toBeVisible();
  await page.getByRole('heading', { name: 'Same people on these domains' }).scrollIntoViewIfNeeded();
  await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-identity-domains.png') });
  await save.click();
  await expect(save).toBeDisabled();
  expect(state.settingsWrites).toEqual([{ organization_id: 42, identity_domains: ['corp.test', 'example.com'] }]);
  expect(state.mcpEnabled).toBe(true);
  await page.getByRole('button', { name: 'Remove identity domain corp.test' }).click();
  await page.getByRole('button', { name: 'Remove identity domain example.com' }).click();
  await save.click();
  await expect(save).toBeDisabled();
  expect(state.settingsWrites.at(-1)).toEqual({ organization_id: 42, identity_domains: [] });
  expect(state.errors).toEqual([]);
});

test('platform standing without org.admin cannot reach the organization switch', async ({ page }) => {
  const state = await fixture(page, 'member');
  await page.goto('/admin/organization/mcp');
  await expect(page.getByRole('switch', { name: 'Enable MCP for this organization' })).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Same people on these domains' })).toHaveCount(0);
  expect(state.settingsWrites).toEqual([]);
});

test('owner monitors organization calls, filters outcomes and pages through history', async ({ page }) => {
  const state = await fixture(page, 'owner');
  await page.goto('/settings/integrations/mcp');
  const activity = page.locator('section').filter({ has: page.getByRole('heading', { name: 'MCP activity', exact: true }) });
  await expect(activity.getByText('tokamak_usage_summary', { exact: true })).toBeVisible();
  await expect(page.getByLabel('Activity scope')).toHaveValue('organization');
  await page.getByLabel('Activity outcome').selectOption('denied');
  await expect(activity.getByRole('cell', { name: 'denied', exact: true })).toBeVisible();
  await activity.getByRole('button', { name: 'Older calls' }).click();
  await expect(activity.getByText('tokamak_usage_series', { exact: true })).toBeVisible();
  await activity.getByRole('button', { name: 'Latest calls' }).click();
  await page.getByLabel('Activity scope').selectOption('self');
  await expect(activity.getByRole('cell', { name: 'You', exact: true })).toBeVisible();
  expect(state.activityRequests.some((url) => url.startsWith('/v1/admin/active-org/mcp-activity'))).toBe(true);
  expect(state.activityRequests.some((url) => url.startsWith('/v1/me/mcp-activity'))).toBe(true);
  await activity.scrollIntoViewIfNeeded();
  await activity.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-activity.png') });
  expect(state.errors).toEqual([]);
});

test('member sees only own calls and rejects foreign organization activity', async ({ page }) => {
  const state = await fixture(page, 'member');
  await page.goto('/settings/integrations/mcp');
  await expect(page.getByRole('cell', { name: 'You', exact: true })).toBeVisible();
  await expect(page.getByLabel('Activity scope')).toHaveCount(0);
  expect(state.activityRequests.every((url) => url.startsWith('/v1/me/mcp-activity'))).toBe(true);
  state.activityOrganization = 99;
  await page.getByRole('button', { name: 'Refresh activity' }).click();
  await expect(page.getByRole('alert').filter({ hasText: 'MCP activity belongs to a different organization' })).toBeVisible();
});

for (const persona of ['owner', 'admin', 'billing', 'member'] as const) {
  test(`${persona} sees permission-based scope, configuration and provenance`, async ({ page }) => {
    const state = await fixture(page, persona);
    await page.goto('/settings/integrations/mcp');
    // The page is Organization settings → MCP now; the old path forwards there.
    await expect(page.getByRole('heading', { name: 'Organization settings' })).toBeVisible();
    await expect(page).toHaveURL(/\/admin\/organization\/mcp$/);
    await expect(page.getByText(persona === 'member' ? 'Your usage only' : 'Your usage and all members’ usage', { exact: true })).toBeVisible();
    await expect(page.getByText(['owner', 'admin'].includes(persona) ? 'Your insights and all members’ insights' : 'Your insights only', { exact: true })).toBeVisible();
    await expect(page.getByText('claude mcp add --transport http tokamak https://gateway.example.test/v1/mcp', { exact: true })).toBeVisible();
    await page.getByText('Alternative: the Tokamak CLI bridge (stdio)').click();
    await expect(page.getByText(/mcp login --name org-42/)).toBeVisible();
    await expect(page.getByText('No model generation is triggered by an MCP read.', { exact: false })).toBeVisible();
    await page.screenshot({ path: path.resolve('../todos/screenshots', `insights-mcp-ui-${persona}.png`), fullPage: true });
    if (persona === 'owner') {
      await page.locator('section').filter({ has: page.getByRole('heading', { name: 'Connect your client' }) }).screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-ui-configuration.png') });
      await page.getByRole('heading', { name: 'How data is provided' }).scrollIntoViewIfNeeded();
      await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-ui-data-flow.png'), fullPage: true });
    }
    expect(state.errors).toEqual([]);
  });
}

test('consent starts without summaries and rejects an untrusted callback', async ({ page }) => {
  const state = await fixture(page, 'owner');
  await page.goto(consentLink());
  const summaries = page.getByRole('checkbox', { name: /Generated summaries/ });
  await expect(summaries).not.toBeChecked();
  await page.getByRole('checkbox', { name: /Insights —/ }).uncheck();
  await expect(summaries).toBeDisabled();
  await page.getByRole('checkbox', { name: /Insights —/ }).check();
  await summaries.check();
  await expect(page.getByText('Verified client')).toBeVisible();
  await expect(page.getByLabel('Organization the client may read')).toHaveCount(0);
  await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-ui-consent.png'), fullPage: true });
  await page.getByRole('button', { name: 'Approve', exact: true }).click();
  await expect(page.getByRole('alert')).toContainText('authorization response did not match');
  expect(state.approvals).toHaveLength(1);
  expect(state.approvals[0].organization_id).toBe(42);
  expect(state.approvals[0].scope).toBe(scopes.join(' '));
  // The consent link names the old path; it lands on /mcp/authorize with its query.
  expect(page.url()).toContain('/mcp/authorize?');
  expect(page.url()).toContain('client_id=tokamak-cli');
  expect(page.url()).toContain('state=synthetic-state-long-enough');
  expect(state.errors).toEqual([]);
});

test('an old Organization settings consent link forwards with its query intact', async ({ page }) => {
  await fixture(page, 'owner');
  await page.goto(consentLink(42, '/admin/organization/mcp'));
  await expect(page).toHaveURL(/\/mcp\/authorize\?client_id=tokamak-cli&/);
  expect(new URL(page.url()).searchParams.get('organization_id')).toBe('42');
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeVisible();
});

test('revoke updates only the selected connection; mobile has no overflow', async ({ page }) => {
  const state = await fixture(page, 'member');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/settings/integrations/mcp');
  await page.getByRole('button', { name: 'Revoke', exact: true }).click();
  await expect(page.getByText('tokamak-cli · Revoked')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Revoke', exact: true })).toBeDisabled();
  expect(state.revoked).toBe(true);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  await page.screenshot({ path: path.resolve('../todos/screenshots/insights-mcp-ui-mobile.png'), fullPage: true });
});

test('foreign organization connections and consent are refused', async ({ page }) => {
  const state = await fixture(page, 'owner'); state.organization = 99;
  await page.goto('/settings/integrations/mcp');
  await expect(page.getByRole('alert').filter({ hasText: 'different organization' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Revoke', exact: true })).toHaveCount(0);
  await page.goto(consentLink(99));
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeDisabled();
  await expect(page.getByText('Organization 99 (you are not a member)')).toBeVisible();
  // Deny still works: it sends the original request, pinned organization
  // included, and returns to the client.
  state.callback = `http://127.0.0.1:51234/callback?${new URLSearchParams({ error: 'access_denied', state: 'synthetic-state-long-enough', iss: 'https://gateway.example.test' })}`;
  await page.getByRole('button', { name: 'Deny', exact: true }).click();
  await expect(page).toHaveURL(/^http:\/\/127\.0\.0\.1:51234\/callback\?error=access_denied/);
  expect(state.approvals).toHaveLength(1);
  expect(state.approvals[0]).toMatchObject({ client_id: 'tokamak-cli', organization_id: 99, approve: false });
});

test('a signed-out old settings consent link signs in and returns to the consent page', async ({ page }) => {
  await fixture(page, 'owner');
  await page.addInitScript(() => localStorage.removeItem('auth-storage'));
  const link = consentLink(42);
  await page.goto(link);
  await expect(page).toHaveURL(/\/login\?/);
  expect(new URL(page.url()).searchParams.get('redirect')).toBe(`/mcp/authorize${link.slice(link.indexOf('?'))}`);
});

test('a signed-out old settings consent link with its own redirect key still returns to the consent page', async ({ page }) => {
  await fixture(page, 'owner');
  await page.addInitScript(() => localStorage.removeItem('auth-storage'));
  const link = `${consentLink(42)}&redirect=%2Fdashboard`;
  await page.goto(link);
  await expect(page).toHaveURL(/\/login\?/);
  expect(new URL(page.url()).searchParams.get('redirect')).toBe(`/mcp/authorize${link.slice(link.indexOf('?'))}`);
});

test('malformed consent fails closed', async ({ page }) => {
  await fixture(page, 'owner');
  await page.goto(`${consentLink()}&organization_id=99`);
  await expect(page.getByText('Invalid authorization link', { exact: false })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Approve', exact: true })).toHaveCount(0);
});
