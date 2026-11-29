import { expect, test, type Page } from '@playwright/test';

// Synthetic responses only: these tests never create a deployed organization.
async function fixture(page: Page, hasOrganizations = true) {
  const state = { creations: [] as { name: string }[], switches: [] as number[], createError: false, switchError: false, active: false };
  await page.addInitScript(() => {
    localStorage.setItem('auth-storage', JSON.stringify({ state: { user: { id: '7', name: 'Test Owner', email: 'owner@example.invalid', pro: false }, isAuthenticated: true, accessToken: 'synthetic-test-session', refreshToken: null }, version: 0 }));
  });
  await page.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
    if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
    const send = (data: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(data) });
    if (url.pathname === '/auth/me') return send({ id: '7', name: 'Test Owner', email: 'owner@example.invalid', enabled: true, roles: [] });
    if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
    if (url.pathname === '/v1/me/organizations') return send({ data: state.active
      ? [{ id: 99, public_id: 'new-studio', name: 'New Studio', active: true, role: 'owner' }]
      : hasOrganizations ? [{ id: 42, public_id: 'atlas', name: 'Atlas Studio', active: true, role: 'owner' }] : [] });
    if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: {} } });
    if (url.pathname === '/v1/organizations' && route.request().method() === 'POST') {
      const body = route.request().postDataJSON() as { name: string };
      state.creations.push(body);
      return state.createError ? send({ message: 'Organization creation is temporarily unavailable.' }, 503)
        : send({ data: { id: 99, public_id: 'new-studio', name: body.name, slug: 'new-studio' } }, 201);
    }
    if (url.pathname === '/v1/me/active-organization' && route.request().method() === 'PUT') {
      // Sign-in persists the implicit selection of the existing organization
      // before provisioning; that write is not a switch to the new organization.
      const requested = route.request().postDataJSON().organization_id as number;
      if (requested !== 99) return send({ active_organization_id: requested });
      state.switches.push(requested);
      if (state.switchError) return send({ message: 'Switch unavailable.' }, 503);
      state.active = true;
      return send({ active_organization_id: 99 });
    }
    return send({ message: 'Outside this fixture.' }, 503);
  });
  return state;
}

test('creation heading matches the customer journey and blank names focus an accessible error', async ({ page }) => {
  const state = await fixture(page);
  await page.goto('/organizations/create');
  await expect(page.getByRole('heading', { name: 'Create organization', exact: true })).toBeVisible();
  const input = page.getByRole('textbox', { name: 'Organization name' });
  await input.fill('   ');
  await page.getByRole('button', { name: 'Create organization', exact: true }).click();
  await expect(input).toBeFocused();
  await expect(input).toHaveAttribute('aria-invalid', 'true');
  await expect(input).toHaveAccessibleDescription(/Enter an organization name/);
  expect(state.creations).toEqual([]);
  await input.fill('New Studio');
  await expect(input).toHaveAttribute('aria-invalid', 'false');
  await expect(page.getByRole('alert')).toHaveCount(0);
  await expect(input).toHaveAccessibleDescription('Use a name your team will recognize.');
});

test('service errors are associated with the input and submit action, and clear on edit', async ({ page }) => {
  const state = await fixture(page);
  state.createError = true;
  await page.goto('/organizations/create');
  const input = page.getByRole('textbox', { name: 'Organization name' });
  const submit = page.getByRole('button', { name: 'Create organization', exact: true });
  await input.fill('New Studio');
  await submit.click();
  await expect(page.getByRole('alert')).toHaveText('Organization creation is temporarily unavailable.');
  await expect(input).toHaveAttribute('aria-invalid', 'true');
  await expect(input).toHaveAccessibleDescription(/Organization creation is temporarily unavailable/);
  await expect(submit).toHaveAccessibleDescription('Organization creation is temporarily unavailable.');
  await expect(input).toBeEnabled();
  await input.fill('Other Studio');
  await expect(page.getByRole('alert')).toHaveCount(0);
  await expect(input).toHaveAttribute('aria-invalid', 'false');
  expect(state.switches).toEqual([]);
});

test('failed switching preserves ownership and retries the existing organization once', async ({ page }) => {
  const state = await fixture(page);
  state.switchError = true;
  await page.goto('/organizations/create');
  await expect(page.getByRole('link', { name: 'Cancel', exact: true })).toBeVisible();
  await expect(page.getByRole('status')).toHaveText('You’ll be the owner. Your other organizations and their credit stay separate.');
  const input = page.getByRole('textbox', { name: 'Organization name' });
  await input.fill('  New Studio  ');
  await page.getByRole('button', { name: 'Create organization', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Opening organization…' })).toBeDisabled();
  await expect(page.getByRole('button', { name: 'Cancel', exact: true })).toBeDisabled();
  await expect(input).toBeDisabled();
  const retry = page.getByRole('button', { name: 'Retry switch', exact: true });
  await expect(retry).toBeEnabled();
  await expect(page.getByRole('heading', { name: 'Your organization is created', exact: true })).toBeVisible();
  await expect(page.getByRole('status')).toHaveText('You’re the owner. Retry switching to open your organization.');
  await expect(input).toHaveAccessibleDescription(/Organization created; switching is still pending/);
  await expect(retry).toHaveAccessibleDescription(/Organization created; switching is still pending/);
  state.switchError = false;
  await retry.click();
  await expect(page).toHaveURL('http://127.0.0.1:3127/');
  expect(state.creations).toEqual([{ name: 'New Studio' }]);
  expect(state.switches).toEqual([99, 99]);
});

for (const colorScheme of ['light', 'dark'] as const) {
  test(`first organization: ${colorScheme} narrow layout keeps creation reachable`, async ({ page }) => {
    await fixture(page, false);
    await page.emulateMedia({ colorScheme });
    await page.setViewportSize({ width: 320, height: 800 });
    await page.goto('/organizations/create');
    await expect(page.getByRole('heading', { name: 'Create organization', exact: true })).toBeVisible();
    await expect(page.getByRole('link', { name: 'Back to Home' })).toHaveCount(0);
    await expect(page.getByRole('link', { name: 'Cancel', exact: true })).toHaveCount(0);
    await expect(page.getByRole('status')).toHaveText('You’ll be the owner. Invite your team after creating your organization.');
    const input = await page.getByRole('textbox', { name: 'Organization name' }).boundingBox();
    const submit = page.getByRole('button', { name: 'Create organization', exact: true });
    await submit.scrollIntoViewIfNeeded();
    await expect(submit).toBeInViewport();
    expect(input?.height).toBeGreaterThanOrEqual(44);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  });
}
