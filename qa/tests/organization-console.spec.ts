// Flow: organization console (qa/flows/02-organization-console.md)
import { test, expect, type BrowserContext, type Page } from '@playwright/test';
import { authFile, loadState, watchServerErrors } from './fixtures';

const PAGES: { name: string; path: string; destination?: string; heading: (org: string) => { name: string | RegExp; level?: number } }[] = [
  { name: 'Overview', path: '/admin/organization/overview', destination: '/', heading: () => ({ name: /^Good (morning|afternoon|evening)/, level: 1 }) },
  { name: 'API keys', path: '/admin/organization/api-keys', destination: '/account/api-keys', heading: () => ({ name: 'Your API keys' }) },
  { name: 'Members', path: '/admin/organization/members', destination: '/people/members', heading: () => ({ name: 'People', level: 1 }) },
  { name: 'Teams', path: '/admin/organization/teams', destination: '/people/teams', heading: () => ({ name: 'People', level: 1 }) },
  { name: 'Settings', path: '/admin/organization/settings', heading: () => ({ name: 'Organization settings' }) },
];

test.describe('Organization console', () => {
  let context: BrowserContext;
  let page: Page;

  test.beforeEach(async ({ browser }) => {
    context = await browser.newContext({ storageState: authFile('owner') });
    page = await context.newPage();
  });
  test.afterEach(async () => {
    await context.close();
  });

  test('the customer navigation groups working journeys', async () => {
    await page.goto('/admin/organization/overview');
    // Workspace: Home → Analytics → People → Agents. Organization: Budgets &
    // limits (the organization's limits for an owner), Billing & credits and
    // Settings. API keys are the owner's own and live in the Account area, not
    // in the rail.
    const items: Record<string, string> = {
      Home: '/',
      Analytics: '/analytics',
      People: '/people',
      Agents: '/agents',
      'Budgets & limits': '/admin/organization/limits',
      'Billing & credits': '/settings/billing',
      Settings: '/admin/organization/settings',
    };
    for (const [name, href] of Object.entries(items)) {
      const link = page.locator(`a[href="${href}"]`).first();
      await expect(link, `nav offers ${name} → ${href}`).toBeVisible();
      await expect(link).toHaveText(new RegExp(name.replace(/ /g, '\\s+'), 'i'));
    }
  });

  for (const p of PAGES) {
    test(`${p.name} renders without server errors`, async () => {
      const state = loadState();
      const net = watchServerErrors(page);
      await page.goto(p.path);
      await expect(page, `${p.name} keeps its canonical bookmark`).toHaveURL(new URL(p.destination ?? p.path, page.url()).href);
      const h = p.heading(state.org.name);
      await expect(page.getByRole('heading', h).first()).toBeVisible();
      // Let the page's data calls settle before judging the network.
      await page.waitForLoadState('networkidle').catch(() => {});
      expect(await net.settle(), `server errors while loading ${p.name}`).toEqual([]);
    });
  }

  test('the retired path redirects', async () => {
    await page.goto('/admin/organization/general');
    await expect(page).toHaveURL(/\/admin\/organization\/settings/);
    await expect(page.getByRole('heading', { name: 'Organization settings' }).first()).toBeVisible();
  });

  test('the members page lists the owner', async () => {
    const state = loadState();
    const email = state.personas.owner?.email ?? '';
    expect(email, 'the seed recorded the owner email').not.toBe('');
    await page.goto('/admin/organization/members');
    await expect(page).toHaveURL(/\/people\/members/);
    await expect(page.getByRole('heading', { name: 'People', level: 1 }).first()).toBeVisible();
    await expect(page.getByText(email, { exact: false }).first(), `roster shows ${email}`).toBeVisible();
  });
});
