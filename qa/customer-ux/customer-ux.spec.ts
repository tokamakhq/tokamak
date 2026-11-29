import { readFile } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { test, expect, type Page, type APIRequestContext } from '@playwright/test';
import { API_URL, BASE_URL, isLocalTarget, seedSpaSession, type SpaSession } from '../tests/fixtures';

// Explicitly opt in: these identities and organizations belong to the disposable
// compose.customer-ux stack. Never impersonate users on a deployed environment.
test.use({ trace: 'off', actionTimeout: 15000, navigationTimeout: 30000 });

test.describe('Disposable customer journeys', () => {
  test.skip(process.env.E2E_CUSTOMER_UX !== '1', 'requires the seeded customer UX stack');
  test.beforeEach(() => {
    expect(isLocalTarget(BASE_URL) && isLocalTarget(API_URL), 'local fixtures only').toBe(true);
    expect(BASE_URL, 'the named isolated customer stack').toBe('http://localhost:33001');
    expect(API_URL, 'the named isolated gateway').toBe('http://localhost:38080');
  });

  async function login(page: Page, request: APIRequestContext, persona = 'owner', org = 1) {
    const response = await request.post(`${API_URL}/auth/preview-login`, { data: {} });
    expect(response.status()).toBe(200);
    let session = await response.json() as { access_token: string; refresh_token?: string; user: SpaSession['user'] };
    if (persona !== 'owner') {
      const impersonated = await request.post(`${API_URL}/v1/admin/users/impersonate`, {
        headers: { Authorization: `Bearer ${session.access_token}` }, data: { email: `ux-${persona}@example.invalid` },
      });
      expect(impersonated.status()).toBe(200);
      session = await impersonated.json();
    }
    const headers = { Authorization: `Bearer ${session.access_token}` };
    const selected = await request.put(`${API_URL}/v1/me/active-organization`, { headers, data: { organization_id: org } });
    expect(selected.status()).toBe(200);
    const identityResponse = await request.get(`${API_URL}/v1/me/identity`, { headers });
    expect(identityResponse.status()).toBe(200);
    const identity = await identityResponse.json() as { id: string; email: string; name: string };
    const user = { ...identity, pro: false };
    await seedSpaSession(page, { user, accessToken: session.access_token, refreshToken: session.refresh_token ?? null });
    return headers;
  }

  for (const persona of ['owner', 'member', 'billing', 'custom', 'personal']) {
    test(`${persona}: Home and permission-appropriate navigation`, async ({ page, request }) => {
      await login(page, request, persona, persona === 'personal' ? 3 : 1);
      await page.goto('/');
      // Home v2: the h1 is a greeting; the glance card links into Analytics for the last 7 days.
      await expect(page.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible();
      await expect(page.getByTestId('home-glance')).toBeVisible();
      const canBill = ['owner', 'billing', 'personal'].includes(persona);
      const canPeople = persona !== 'billing';
      await expect(page.locator('a[href="/settings/billing"]').first()).toHaveCount(canBill ? 1 : 0);
      await expect(page.locator('a[href="/people"]').first()).toHaveCount(canPeople ? 1 : 0);
      await expect(page.getByRole('link', { name: 'Open Analytics' })).toHaveAttribute('href', /range=7d/);
      await page.getByTestId('org-switcher-trigger').click();
      await page.getByRole('menuitem', { name: 'Create organization', exact: true }).click();
      await expect(page).toHaveURL(/\/organizations\/create/);
      await expect(page.getByRole('heading', { name: 'Create organization', exact: true })).toBeVisible();
    });
  }

  test('member reads people and teams but cannot mutate or open billing', async ({ page, request }) => {
    await login(page, request, 'member');
    await page.goto('/admin/organization/members');
    await expect(page.getByText('ux-member@example.invalid', { exact: true }).first()).toBeVisible();
    await expect(page.getByRole('button', { name: /Invite member/ })).toHaveCount(0);
    await page.goto('/admin/organization/teams');
    await expect(page.getByText('Atlas Research', { exact: true }).first()).toBeVisible();
    await expect(page.getByRole('button', { name: 'Create team', exact: true })).toHaveCount(0);
    await page.goto('/settings/billing');
    await expect(page.getByText(/permission|cannot|do not have/i).first()).toBeVisible();
    await expect(page.getByRole('button', { name: 'Review purchase' })).toHaveCount(0);
  });

  test('receipt downloads authenticated HTML for the selected payer', async ({ page, request }) => {
    await login(page, request);
    await page.goto('/settings/billing');
    const downloadEvent = page.waitForEvent('download');
    await page.getByRole('button', { name: 'Download receipt', exact: true }).first().click();
    const download = await downloadEvent;
    expect(download.suggestedFilename()).toMatch(/^tokamak-receipt-.*\.html$/);
    expect(await download.failure()).toBeNull();
    const file = await download.path();
    expect(file).not.toBeNull();
    const html = await readFile(file!, 'utf8');
    expect(html).toContain('org_7174cee46d194478');
    expect(html).toContain('10.80');
  });

  test('fresh recipient joins selected teams after SMTP failure and retry', async ({ page, request, browser }) => {
    const headers = await login(page, request);
    const project = execFileSync('docker', ['inspect', '--format', '{{ index .Config.Labels "com.docker.compose.project" }}', 'tokamak-customer-ux-api-db-1'], { encoding: 'utf8' }).trim();
    expect(project).toBe('tokamak-customer-ux');
    const suffix = Date.now().toString();
    const email = `ux-fresh-${suffix}@example.invalid`;
    // Identity-only fixture. Tenant grants and platform admission must flow
    // through the actual invitation APIs; there are no RBAC/financial writes.
    execFileSync('docker', ['exec', '-i', 'tokamak-customer-ux-api-db-1', 'psql', '-v', 'ON_ERROR_STOP=1', '-U', 'tokamak', '-d', 'tokamak'], {
      input: `BEGIN; INSERT INTO tokamak_auth.users (auth_provider,issuer,subject,username,email,name) VALUES ('preview_local','customer-ux-fixture','fresh-${suffix}','ux-fresh-${suffix}','${email}','UX Fresh'); INSERT INTO llm_api.users (id,auth_provider,issuer,subject,username,email,name) SELECT id,auth_provider,issuer,subject,username,email,name FROM tokamak_auth.users WHERE email='${email}'; SELECT setval(pg_get_serial_sequence('llm_api.users','id'),(SELECT max(id) FROM llm_api.users),true); COMMIT;`,
      encoding: 'utf8',
    });
    const impersonated = await request.post(`${API_URL}/v1/admin/users/impersonate`, { headers, data: { email } });
    expect(impersonated.status()).toBe(200);
    const session = await impersonated.json() as { access_token: string; user: SpaSession['user'] };
    const recipientHeaders = { Authorization: `Bearer ${session.access_token}` };
    const before = await request.get(`${API_URL}/v1/me/organizations`, { headers: recipientHeaders });
    expect(before.status()).toBe(200);
    const memberships = await before.json() as { data: { id: number }[] };
    expect(memberships.data.some(org => org.id === 1), 'not yet an Atlas member').toBe(false);
    const approvalCount = execFileSync('docker', ['exec', 'tokamak-customer-ux-api-db-1', 'psql', '-At', '-U', 'tokamak', '-d', 'tokamak', '-c', `SELECT count(*) FROM tokamak_auth.invite_requests WHERE email='${email}' AND status IN ('approved','used')`], { encoding: 'utf8' }).trim();
    expect(approvalCount, 'fresh identity has no preapproved invitation').toBe('0');
    try {
      execFileSync('docker', ['stop', '-t', '1', 'tokamak-customer-ux-mailpit-1']);
      await page.goto('/admin/organization/members#invite');
      await page.getByLabel('Email address to invite').fill(email);
      await page.getByRole('checkbox', { name: 'Atlas Research', exact: true }).check();
      await page.getByRole('button', { name: 'Create invitation', exact: true }).click();
      await expect(page.getByText(/Email failed/).first()).toBeVisible();
    } finally {
      execFileSync('docker', ['start', 'tokamak-customer-ux-mailpit-1']);
    }
    await expect.poll(async () => (await request.get('http://localhost:38025/api/v1/info')).status()).toBe(200);
    await page.getByRole('button', { name: `Edit teams for ${email}`, exact: true }).click();
    await page.getByRole('group', { name: `Teams for ${email}` }).getByRole('checkbox', { name: 'Atlas Engineering', exact: true }).check();
    await page.getByRole('button', { name: 'Save teams', exact: true }).click();
    await page.getByRole('button', { name: `Retry email for ${email}`, exact: true }).click();
    await expect(page.getByRole('button', { name: `Retry email for ${email}`, exact: true })).toHaveCount(0);
    const messages = await (await request.get('http://localhost:38025/api/v1/messages')).json() as { messages: { ID: string; To: { Address: string }[] }[] };
    const message = messages.messages.find(item => item.To.some(to => to.Address === email));
    expect(message).toBeDefined();
    const mail = await (await request.get(`http://localhost:38025/api/v1/message/${message!.ID}`)).json() as { Text: string };
    const token = /\/invites\/(invtok_[a-z0-9]+)/.exec(mail.Text)?.[1];
    expect(Boolean(token), 'delivered message contains the recipient invitation').toBe(true);
    const context = await browser.newContext();
    const recipient = await context.newPage();
    try {
      await seedSpaSession(recipient, { user: session.user, accessToken: session.access_token, refreshToken: null });
      await recipient.goto(`/invites/${token}`);
      await expect(recipient.getByRole('heading', { name: 'Join UX Atlas' })).toBeVisible();
      await expect(recipient.getByText('Atlas Research', { exact: true })).toBeVisible();
      await expect(recipient.getByText('Atlas Engineering', { exact: true })).toBeVisible();
      await recipient.getByRole('button', { name: 'Accept invitation', exact: true }).click();
      await recipient.getByRole('button', { name: 'Open organization', exact: true }).click();
      await expect(async () => {
        if (await recipient.getByRole('button', { name: 'Open organization', exact: true }).isVisible()) await recipient.getByRole('button', { name: 'Open organization', exact: true }).click();
        await expect(recipient.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible({ timeout: 1000 });
      }).toPass({ intervals: [1000], timeout: 20000 });
      await expect(recipient.getByTestId('org-switcher-trigger')).toHaveAccessibleName(/UX Atlas/);
      for (const team of [1, 2]) {
        const roster = await (await request.get(`${API_URL}/v1/admin/active-org/teams/${team}/members`, { headers })).json() as { data: { user_id: number }[] };
        expect(roster.data.some(member => String(member.user_id) === String(session.user.id))).toBe(true);
      }
      await request.put(`${API_URL}/v1/me/active-organization`, { headers, data: { organization_id: 2 } });
      try {
        for (const status of ['revoked', 'expired']) {
          const created = await request.post(`${API_URL}/v1/admin/active-org/invites`, { headers, data: { email, role: 'member', team_ids: [] } });
          expect(created.status()).toBe(201);
          const { data: invitation } = await created.json() as { data: { id: string; accept_url: string } };
          expect(invitation.id).toMatch(/^inv_[a-z0-9]+$/);
          if (status === 'revoked') {
            expect((await request.delete(`${API_URL}/v1/admin/active-org/invites/${invitation.id}`, { headers })).status()).toBe(204);
          } else {
            // Time travel only this disposable nonfinancial invitation fixture.
            execFileSync('docker', ['exec', 'tokamak-customer-ux-api-db-1', 'psql', '-v', 'ON_ERROR_STOP=1', '-U', 'tokamak', '-d', 'tokamak', '-c', `UPDATE tokamak_auth.invite_requests SET expires_at=now()-interval '1 second' WHERE id='${invitation.id}' AND email='${email}'`]);
          }
          await recipient.goto(new URL(invitation.accept_url, BASE_URL).href);
          await expect(recipient.getByRole('alert')).toContainText(new RegExp(status, 'i'));
          await expect(recipient.getByRole('button', { name: 'Accept invitation', exact: true })).toHaveCount(0);
          await expect(recipient.getByRole('button', { name: 'Retry lookup', exact: true })).toBeVisible();
        }
      } finally {
        await request.put(`${API_URL}/v1/me/active-organization`, { headers, data: { organization_id: 1 } });
      }
    } finally {
      await context.close();
    }
  });

  test('analytics errors, foreign team and bookmarked organization recover explicitly', async ({ page, request }) => {
    await login(page, request, 'member');
    await page.route('**/v1/usage/me/teams', route => route.fulfill({ status: 503, contentType: 'application/json', body: '{"error":"fixture unavailable"}' }));
    await page.goto('/analytics?scope=team&team=1&org=1&range=30d');
    await expect(page.getByText('Team names could not be loaded. This does not mean there are no teams.')).toBeVisible();
    await page.unroute('**/v1/usage/me/teams');
    await page.getByRole('button', { name: /Retry/ }).first().click();
    await expect(page.getByText('Team names could not be loaded. This does not mean there are no teams.')).toHaveCount(0);
    await page.goto('/analytics?scope=team&team=3&org=1&range=30d');
    await expect(page.getByText(/The selected team is unavailable/)).toBeVisible();
    await page.goto('/analytics?scope=me&org=2&range=30d');
    await expect(page.getByText(/This link belongs to a different organization/)).toBeVisible();
    await page.getByRole('button', { name: 'Show UX Atlas usage' }).click();
    await expect(page).toHaveURL(/org=1/);
    await expect(page).toHaveURL(/range=30d/);
  });

  test('a late credit response cannot appear under another organization', async ({ page, request }) => {
    const headers = await login(page, request);
    const credits = await (await request.get(`${API_URL}/v1/billing/credits`, { headers })).json() as { available: string };
    const [whole, decimals = ""] = credits.available.split('.');
    const atlasCredit = `$${whole}.${decimals.replace(/0+$/, '').padEnd(2, '0')}`;
    expect(atlasCredit).not.toBe('$0.00');

    let release: () => void = () => {};
    const held = new Promise<void>(resolve => { release = resolve; });
    let captured: () => void = () => {};
    const started = new Promise<void>(resolve => { captured = resolve; });
    let first = true;
    await page.route('**/v1/billing/credits', async route => {
      if (!first) return route.continue();
      first = false;
      const response = await route.fetch();
      captured();
      await held;
      await route.fulfill({ response });
    });
    try {
      await page.goto('/settings/billing');
      await Promise.race([started, new Promise((_, reject) => setTimeout(() => reject(new Error('Expected held request did not start')), 15000))]);
      await page.getByTestId('org-switcher-trigger').click();
      await page.getByRole('menuitem', { name: 'UX Borealis', exact: true }).click();
      await expect(page.getByTestId('org-switcher-trigger')).toHaveAccessibleName(/UX Borealis/);
      release();
      await expect(page.getByText(atlasCredit, { exact: true })).toHaveCount(0);
      await expect(page.getByRole('button', { name: 'Download receipt' })).toHaveCount(0);
    } finally {
      release();
      await request.put(`${API_URL}/v1/me/active-organization`, { headers, data: { organization_id: 1 }, timeout: 10000 });
    }
  });

  test('a pending budget save refuses a changed organization without creating a policy', async ({ page, request }) => {
    const headers = await login(page, request);
    const endpoint = `${API_URL}/v1/admin/active-org/usage-limits/policies?expected_organization_id=1`;
    const before = await (await request.get(endpoint, { headers })).json() as { policies: { id: number }[] };
    let release: () => void = () => {};
    const held = new Promise<void>(resolve => { release = resolve; });
    let captured: () => void = () => {};
    const started = new Promise<void>(resolve => { captured = resolve; });
    let payload: unknown;
    await page.route('**/usage-limits/policies?**', async route => {
      if (route.request().method() !== 'POST') return route.continue();
      payload = route.request().postDataJSON() as unknown;
      captured();
      await held;
      await route.abort().catch(() => {});
    });
    try {
      await page.goto('/admin/organization/limits#set-budget');
      await page.getByLabel('Usage budget (USD)', { exact: true }).fill('9.876543');
      await page.getByRole('button', { name: 'Review budget', exact: true }).click();
      await page.getByRole('button', { name: 'Save budget', exact: true }).click();
      await Promise.race([started, new Promise((_, reject) => setTimeout(() => reject(new Error('Expected held request did not start')), 15000))]);
      await page.getByTestId('org-switcher-trigger').click();
      await page.getByRole('menuitem', { name: 'UX Borealis', exact: true }).click();
      await expect(page.getByTestId('org-switcher-trigger')).toHaveAccessibleName(/UX Borealis/);
      release();
      // Switching navigates away and cancels the browser submission. Also
      // exercise a delayed transport dispatch with that exact captured body.
      expect((await request.post(endpoint, { headers, data: payload, timeout: 10000 })).status()).toBe(409);
      await expect(page.getByText('9.876543', { exact: false })).toHaveCount(0);
    } finally {
      release();
      await request.put(`${API_URL}/v1/me/active-organization`, { headers, data: { organization_id: 1 }, timeout: 10000 });
    }
    const after = await (await request.get(endpoint, { headers })).json() as { policies: { id: number }[] };
    expect(after.policies.map(policy => policy.id)).toEqual(before.policies.map(policy => policy.id));
  });

  test('keyboard commands reach creation forms and request details open without a mouse', async ({ page, request }) => {
    await login(page, request);
    for (const [command, path] of [['Create organization', '/organizations/create'], ['Create team', '/admin/organization/teams#create-team'], ['Create invitation', '/admin/organization/members#invite'], ['Create API key', '/account/api-keys#create-key'], ['Set budget', '/admin/organization/limits#set-budget']]) {
      await page.goto('/');
      await expect(page.getByTestId('org-switcher-trigger')).toHaveAccessibleName(/UX Atlas/);
      await page.keyboard.press('Control+k');
      await page.getByRole('combobox').fill(command);
      await expect(page.getByRole('option', { name: command, exact: true })).toHaveAttribute('aria-selected', 'true');
      await page.keyboard.press('Enter');
      await expect(page).toHaveURL(new URL(path, BASE_URL).href);
      await expect(page.getByRole('combobox', { name: /Search/ })).toHaveCount(0);
    }
    await page.goto('/analytics?scope=me&org=1&range=30d&tab=requests');
    const expand = page.getByRole('button', { name: 'Show request details', exact: true }).first();
    await expect(expand).toBeVisible();
    await expand.focus();
    await page.keyboard.press('Enter');
    await expect(page.getByText('Request id', { exact: true }).first()).toBeVisible();
    await page.getByRole('button', { name: 'Hide request details', exact: true }).first().focus();
    await page.keyboard.press('Space');
    await expect(page.getByRole('button', { name: 'Hide request details', exact: true })).toHaveCount(0);
  });

  for (const width of [320, 390]) {
    test(`customer journeys fit ${width}px with named controls`, async ({ page, request }) => {
      await login(page, request);
      await page.setViewportSize({ width, height: 844 });
      for (const path of ['/', '/account/api-keys', '/organizations/create', '/admin/organization/members#invite', '/admin/organization/teams', '/admin/organization/limits#set-budget', '/analytics?scope=me&org=1', '/settings/billing', '/cli']) {
        await page.goto(path);
        await expect(page.getByRole('heading', { level: 1 }).first()).toBeVisible();
        await page.waitForLoadState('networkidle');
        const overflow = await page.evaluate(() => Array.from(document.querySelectorAll<HTMLElement>('main, main > *, [role="dialog"]')).filter(el => el.clientWidth > 0 && el.scrollWidth > el.clientWidth + 2 && getComputedStyle(el).overflowX !== 'hidden').map(el => el.tagName + ':' + el.className));
        expect(overflow, path).toEqual([]);
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 2), path).toBe(true);
        const unnamed = await page.getByRole('button', { name: '', exact: true }).count();
        expect(unnamed, `unnamed buttons on ${path}`).toBe(0);
      }
    });
  }

  test('theme choices persist and primary button text retains contrast', async ({ page, request }) => {
    await login(page, request);
    await page.goto('/account/api-keys');
    for (const theme of ['Dark', 'Light']) {
      await page.getByRole('button', { name: /account menu$/ }).click();
      await page.getByRole('menuitemradio', { name: theme, exact: true }).click();
      await page.keyboard.press('Escape');
      await expect(page.locator('html')).toHaveClass(theme === 'Dark' ? /dark/ : /light/);
      await page.reload();
      await expect(page.locator('html')).toHaveClass(theme === 'Dark' ? /dark/ : /light/);
      const button = page.getByRole('button', { name: 'Create API key', exact: true });
      for (const hovered of [false, true]) {
        if (hovered) await button.hover();
        else await page.mouse.move(0, 0);
        const contrast = await button.evaluate(element => {
          const style = getComputedStyle(element);
          const brightness = Number(/brightness\(([\d.]+)\)/.exec(style.filter)?.[1] ?? 1);
          const luminance = (color: string) => {
            const channels = color.match(/[\d.]+/g)?.slice(0, 3).map(value => Math.min(255, Number(value) * brightness) / 255) ?? [];
            const linear = channels.map(value => value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4);
            return linear[0] * 0.2126 + linear[1] * 0.7152 + linear[2] * 0.0722;
          };
          const values = [luminance(style.color), luminance(style.backgroundColor)].sort((a, b) => a - b);
          return (values[1] + 0.05) / (values[0] + 0.05);
        });
        expect(contrast, `${theme}, hover=${hovered}`).toBeGreaterThanOrEqual(4.5);
      }
    }
  });
});
